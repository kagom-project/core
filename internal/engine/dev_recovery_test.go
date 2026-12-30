package engine

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

func recoveryRequest(id, revision string, source, target uint64) Request {
	return Request{RequestID: id, Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedRevision: revision, ExpectedVersions: map[string]uint64{"actor-001": source, "actor-002": target}}
}

func TestDevRecoveryInvalidatesInFlightAttack(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e, err := NewConfigured(runtimeFunc(func(ctx context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		close(entered)
		<-release
		return configuredRuntime().ExecuteAction(ctx, r)
	}), d)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := e.Execute(ctx, request("in-flight")); done <- err }()
	<-entered
	if _, err := e.DevRecover(ctx, recoveryRequest("recovery", d.Revision, 1, 1), false); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrConflict) {
		t.Fatal("stale attack overwrote recovery", err)
	}
	if readCounts(t, e) != (Counts{1, 1, 0}) {
		t.Fatal(readCounts(t, e))
	}
}

func TestDevRecoveryPersistenceReplayAndHistory(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	if _, err := e.Execute(ctx, request("attack")); err != nil {
		t.Fatal(err)
	}
	// Publish new maxima; recovery follows Active, not the bootstrap/initial.
	next := d
	next.Revision = "recovery-2"
	next.Energy.Max = 120
	next.Health.Max = 150
	publishCandidate(t, s, next)
	r := recoveryRequest("recovery", next.Revision, 2, 2)
	if _, err := e.DevRecover(ctx, recoveryRequest("stale-revision", d.Revision, 2, 2), false); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	first, err := e.DevRecover(ctx, r, false)
	if err != nil || first.Outcome != "recovered" {
		t.Fatal(first, err)
	}
	state := readState(t, e)
	if state["actor-001"].Stats[d.Energy.ID] != 120 || state["actor-002"].Stats[d.Health.ID] != 150 || state["actor-001"].Version != 3 || readCounts(t, e) != (Counts{2, 4, 1}) {
		t.Fatal(state, readCounts(t, e))
	}
	catalog, _ := s.ActorTypes(ctx)
	if catalog.CollectionVersions["dev.source"] != "3" || catalog.CollectionVersions["dev.target"] != "3" {
		t.Fatal(catalog)
	}
	// A new full-health recovery records a result, but makes no mutations.
	if _, err = e.DevRecover(ctx, recoveryRequest("already-full", next.Revision, 3, 3), false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(state, readState(t, e)) || readCounts(t, e) != (Counts{3, 4, 1}) {
		t.Fatal("no-op changed actors")
	}
	// Same ID across attack/recovery must never turn a replay into a write.
	if _, err = e.Execute(ctx, r); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	attackID := r
	attackID.RequestID = "attack"
	if _, err = e.DevRecover(ctx, attackID, false); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	changed := r
	changed.ExpectedRevision = d.Revision
	if _, err = e.DevRecover(ctx, changed, false); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	s.Close()
	s = configuredStore(t, path, d)
	e = NewWithStore(nil, s) // no Addon is needed for recovery/replay
	// Replay returns the original version even after later operations/restart.
	got, err := e.DevRecover(ctx, r, true)
	if err != nil || !reflect.DeepEqual(first, got) || !reflect.DeepEqual(state, readState(t, e)) || readCounts(t, e) != (Counts{3, 4, 1}) {
		t.Fatal(got, err)
	}
	if _, err = e.DevRecover(ctx, recoveryRequest("unknown-old-run", next.Revision, 3, 3), true); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestDevRecoveryRollbackAndConcurrentRequests(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	for _, table := range []string{"actors", "actor_type_versions", "action_results", "mutations"} {
		t.Run(table, func(t *testing.T) {
			s := configuredStore(t, filepath.Join(t.TempDir(), "game.db"), d)
			e := NewWithStore(configuredRuntime(), s)
			if _, err := e.Execute(ctx, request("attack")); err != nil {
				t.Fatal(err)
			}
			before := readState(t, e)
			catalog, _ := s.ActorTypes(ctx)
			op := "INSERT"
			if table == "actor_type_versions" {
				op = "UPDATE"
			}
			// Failing at the last mutation exercises rollback of both actors,
			// their collections, and the already-inserted result/first mutation.
			condition := ""
			if table == "mutations" {
				condition = " WHEN NEW.ordinal=1"
			}
			if _, err := s.db.Exec("CREATE TRIGGER fail_recovery BEFORE " + op + " ON " + table + condition + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.DevRecover(ctx, recoveryRequest("recover", d.Revision, 2, 2), false); err == nil {
				t.Fatal("injected failure ignored")
			}
			afterCatalog, _ := s.ActorTypes(ctx)
			if !reflect.DeepEqual(before, readState(t, e)) || !reflect.DeepEqual(catalog, afterCatalog) || readCounts(t, e) != (Counts{1, 2, 1}) {
				t.Fatal("partial recovery")
			}
		})
	}
	for _, sameID := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "game.db")
		a := configuredStore(t, path, d)
		b := configuredStore(t, path, d)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i, store := range []*SQLiteStore{a, b} {
			id := "same"
			if !sameID && i == 1 {
				id = "other"
			}
			wg.Add(1)
			go func(id string, store *SQLiteStore) {
				defer wg.Done()
				_, err := NewWithStore(nil, store).DevRecover(ctx, recoveryRequest(id, d.Revision, 1, 1), false)
				errs <- err
			}(id, store)
		}
		wg.Wait()
		close(errs)
		success, conflict := 0, 0
		for err := range errs {
			if err == nil {
				success++
			} else if errors.Is(err, ErrConflict) {
				conflict++
			} else {
				t.Fatal(err)
			}
		}
		wantSuccess := 1
		if sameID {
			wantSuccess = 2
		}
		if success != wantSuccess || success+conflict != 2 || readCounts(t, NewWithStore(nil, a)) != (Counts{1, 1, 0}) {
			t.Fatal(success, conflict)
		}
	}
}
