package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kagom-project/addons-sdk/actioninput"
)

func playerSchema(defaultAmount string) InputSchema {
	return InputSchema{Profile: actioninput.Profile, JSON: []byte(`{"type":"object","properties":{"target":{"type":"string","x-gameType":"actor_ref"},"amount":{"type":"string","x-gameType":"int64","default":"` + defaultAmount + `"}},"required":["target"],"additionalProperties":false}`)}
}
func playerInput() PlayerInput {
	return PlayerInput{RequestID: "same", ActionID: "sample.attack", ActorID: "actor-001", Parameters: []byte(`{"target":"actor-002"}`)}
}
func requestManager(t *testing.T, s *SQLiteStore) *Requests {
	t.Helper()
	r, err := StartRequests(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func finalizeRequest(t *testing.T, r *Requests, c *Claim, status RequestState) {
	t.Helper()
	if err := r.store.transact(context.Background(), func(state stateTx) error {
		return r.commitClaim(state.(*sqliteTx), c, status, []byte(`{"outcome":"hit"}`))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPlayerRequestAccountIsolationSavedSchemaAndTTL(t *testing.T) {
	ctx := context.Background()
	s := configuredStore(t, filepath.Join(t.TempDir(), "game.db"), persistentDefinition(t))
	r := requestManager(t, s)
	now := time.Now().Truncate(time.Second)
	r.now = func() time.Time { return now }
	input, schema := playerInput(), playerSchema("1")
	c, view, err := r.Acquire(ctx, "account-one", input, &schema)
	if err != nil || c == nil || view.State != RequestProcessing {
		t.Fatal(c, view, err)
	}
	if duplicate, view, err := r.Acquire(ctx, "account-one", input, &schema); err != nil || duplicate != nil || view.State != RequestProcessing {
		t.Fatal("duplicate evaluator", duplicate, view, err)
	}
	other, _, err := r.Acquire(ctx, "account-two", input, &schema)
	if err != nil || other == nil || other.ExecutionID == c.ExecutionID {
		t.Fatal("accounts collided", other, err)
	}
	changed := input
	changed.ActorID = "actor-002"
	if _, _, err := r.Acquire(ctx, "account-one", changed, &schema); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	finalizeRequest(t, r, c, RequestCommitted)
	newSchema := playerSchema("2")
	if claim, view, err := r.Acquire(ctx, "account-one", input, &newSchema); err != nil || claim != nil || view.State != RequestCommitted || string(view.Result) != `{"outcome":"hit"}` {
		t.Fatal("reinterpreted old default", claim, view, err)
	}
	if view, err := r.Lookup(ctx, "different-account", input); err != nil || view.State != RequestUnavailable {
		t.Fatal("leaked result", view, err)
	}
	r.Retention = 2 * time.Hour
	now = now.Add(time.Hour)
	if view, err := r.Lookup(ctx, "account-one", input); err != nil || view.State != RequestUnavailable {
		t.Fatal("expiry extended", view, err)
	}
	fresh, _, err := r.Acquire(ctx, "account-one", input, &newSchema)
	if err != nil || fresh == nil || fresh.ExecutionID == c.ExecutionID {
		t.Fatal(fresh, err)
	}
	var oldResult string
	if err := s.db.QueryRow("SELECT result_json FROM player_executions WHERE id=?", c.ExecutionID).Scan(&oldResult); err != nil || oldResult != `{"outcome":"hit"}` {
		t.Fatal("old history removed", oldResult, err)
	}
	if view, err := r.Lookup(ctx, "account-two", input); err != nil || view.State != RequestProcessing {
		t.Fatal("expired unresolved request", view, err)
	}
}

func TestPlayerRequestRestartFencingAndExplicitRetry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "game.db")
	d := persistentDefinition(t)
	s := configuredStore(t, path, d)
	old := requestManager(t, s)
	input, schema := playerInput(), playerSchema("1")
	c, _, err := old.Acquire(ctx, "account", input, &schema)
	if err != nil {
		t.Fatal(err)
	}
	freshStore := configuredStore(t, path, d)
	fresh := requestManager(t, freshStore)
	view, err := fresh.Lookup(ctx, "account", input)
	if err != nil || view.State != RequestRetryable {
		t.Fatal(view, err)
	}
	if err := s.transact(ctx, func(state stateTx) error {
		return old.commitClaim(state.(*sqliteTx), c, RequestCommitted, []byte(`{}`))
	}); !errors.Is(err, ErrAttemptFenced) {
		t.Fatal("old process committed", err)
	}
	changed := playerSchema("2")
	if _, _, err = fresh.Acquire(ctx, "account", input, &changed); !errors.Is(err, ErrSchemaChanged) {
		t.Fatal(err)
	}
	retry, _, err := fresh.Acquire(ctx, "account", input, &schema)
	if err != nil || retry == nil || retry.Token == c.Token || retry.ExecutionID != c.ExecutionID {
		t.Fatal(retry, err)
	}
	if err := freshStore.transact(ctx, func(state stateTx) error {
		return fresh.commitClaim(state.(*sqliteTx), c, RequestCommitted, []byte(`{}`))
	}); !errors.Is(err, ErrAttemptFenced) {
		t.Fatal("old token committed", err)
	}
	finalizeRequest(t, fresh, retry, RequestRejected)
	if claim, view, err := fresh.Acquire(ctx, "account", input, nil); err != nil || claim != nil || view.State != RequestRejected {
		t.Fatal("replay needs enabled registration", claim, view, err)
	}
}

func TestPlayerRequestAtomicCommitFailureAndConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	s := configuredStore(t, filepath.Join(t.TempDir(), "game.db"), persistentDefinition(t))
	r := requestManager(t, s)
	input, schema := playerInput(), playerSchema("1")
	var wg sync.WaitGroup
	claims := make(chan *Claim, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claim, _, err := r.Acquire(ctx, "one", input, &schema)
			if err != nil {
				t.Error(err)
			}
			claims <- claim
		}()
	}
	wg.Wait()
	close(claims)
	var winner *Claim
	count := 0
	for claim := range claims {
		if claim != nil {
			winner = claim
			count++
		}
	}
	if count != 1 {
		t.Fatal("multiple evaluators", count)
	}
	e := NewWithStore(nil, s)
	before := readState(t, e)
	if _, err := s.db.Exec("CREATE TRIGGER fail_request_commit BEFORE UPDATE ON player_executions WHEN NEW.status='COMMITTED' BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
		t.Fatal(err)
	}
	err := s.transact(ctx, func(state stateTx) error {
		tx := state.(*sqliteTx)
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		a := actors["actor-001"]
		a.Version++
		a.Stats["game.stamina"]--
		if err = tx.putActor(a); err != nil {
			return err
		}
		if err = tx.putRecord(winner.ExecutionID, record{result: Result{Outcome: "hit"}}); err != nil {
			return err
		}
		return r.commitClaim(tx, winner, RequestCommitted, []byte(`{}`))
	})
	if err == nil || readState(t, e)["actor-001"].Version != before["actor-001"].Version || readCounts(t, e) != (Counts{}) {
		t.Fatal("partial commit", err)
	}
	view, err := r.Lookup(ctx, "one", input)
	if err != nil || view.State != RequestProcessing {
		t.Fatal(view, err)
	}
	if err := r.Retryable(ctx, winner); err != nil {
		t.Fatal(err)
	}
	if err := r.Retryable(ctx, winner); !errors.Is(err, ErrAttemptFenced) {
		t.Fatal("released token reused", err)
	}
}
