package engine

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

func saveCandidate(t *testing.T, s *SQLiteStore, d Definition) Publication {
	t.Helper()
	p, err := s.Publication(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p, err = s.SaveDraft(context.Background(), p.DraftVersion, p.Active.Revision, d)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func publishCandidate(t *testing.T, s *SQLiteStore, d Definition) {
	t.Helper()
	p := saveCandidate(t, s, d)
	if _, err := s.Publish(context.Background(), p.DraftVersion, p.Active.Revision); err != nil {
		t.Fatal(err)
	}
}
func TestPublicationLifecycleReplayAndBootstrap(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "game.db")
	d := persistentDefinition(t)
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	first, err := e.Execute(ctx, request("before-publish"))
	if err != nil {
		t.Fatal(err)
	}
	next := d
	next.Revision = "test-2"
	next.Damage = 20
	next.Energy.Initial = 40
	p := saveCandidate(t, s, next)
	before := readState(t, e)
	if p.Active.Revision != d.Revision {
		t.Fatal("draft changed active")
	}
	if _, err = s.Publish(ctx, p.DraftVersion, p.Active.Revision); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, readState(t, e)) {
		t.Fatal("publish modified existing actors")
	}
	// The old engine must follow the DB's Active Revision on each new evaluation.
	r := request("after-publish")
	r.ExpectedVersions = map[string]uint64{"actor-001": 2, "actor-002": 2}
	if _, err = e.Execute(ctx, r); err != nil {
		t.Fatal(err)
	}
	if readState(t, e)["actor-002"].Stats[d.Health.ID] != 40 {
		t.Fatal("used bootstrap rules")
	}
	got, err := NewWithStore(nil, s).Execute(ctx, request("before-publish"))
	if err != nil || !reflect.DeepEqual(first, got) {
		t.Fatal("re-evaluated replay", err)
	}
	if readCounts(t, e) != (Counts{2, 4, 2}) {
		t.Fatal("duplicate")
	}
	historic, err := s.Revision(ctx, d.Revision)
	if err != nil || historic != d {
		t.Fatal(historic, err)
	}
	if _, err = s.db.Exec("UPDATE game_revisions SET definition_json=definition_json"); err == nil {
		t.Fatal("revision mutable")
	}
	s.Close()
	s = configuredStore(t, path, d)
	p, err = s.Publication(ctx)
	if err != nil || p.Active != next {
		t.Fatal(p, err)
	}
	if wrong, err := OpenConfiguredSQLite(ctx, path, next); err == nil {
		wrong.Close()
		t.Fatal("bootstrap identity silently changed")
	}
	// An explicit client expectation cannot silently execute a newer ruleset.
	r = request("old-view")
	r.ExpectedRevision = d.Revision
	r.ExpectedVersions = map[string]uint64{"actor-001": 3, "actor-002": 3}
	if _, err := NewWithStore(configuredRuntime(), s).Execute(ctx, r); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}
func TestPublicationCASAndNoRevisionReuse(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	next := d
	next.Revision = "test-2"
	p := saveCandidate(t, a, next)
	edited := next
	edited.Damage = 20
	if _, err := b.SaveDraft(ctx, p.DraftVersion, p.Active.Revision, edited); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrConflict) {
		t.Fatal("stale draft published", err)
	}
	p, _ = a.Publication(ctx)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, s := range []*SQLiteStore{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := s.Publish(ctx, p.DraftVersion, p.Active.Revision); results <- err }()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatal(wins, conflicts)
	}
	p = saveCandidate(t, a, d)
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrRevisionUsed) {
		t.Fatal("revision reused", err)
	}
	rollback := d
	rollback.Revision = "test-3"
	publishCandidate(t, a, rollback)
	p, _ = a.Publication(ctx)
	if p.Active != rollback {
		t.Fatal(p)
	}
	// Draft CAS is also shared across connections.
	p0 := p
	results = make(chan error, 2)
	for _, s := range []*SQLiteStore{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.SaveDraft(ctx, p0.DraftVersion, p0.Active.Revision, next)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins, conflicts = 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatal(wins, conflicts)
	}
}
func TestPublicationVsInFlightAction(t *testing.T) {
	for _, mode := range []string{"success", "rejection", "failed-publish", "round-trip"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			d := persistentDefinition(t)
			path := filepath.Join(t.TempDir(), "game.db")
			a := configuredStore(t, path, d)
			b := configuredStore(t, path, d)
			next := d
			next.Revision = "test-2"
			next.Damage = 20
			if mode == "failed-publish" {
				next.Health.Max = 80
				next.Health.Initial = 80
			}
			p := saveCandidate(t, b, next)
			e := NewWithStore(runtimeFunc(func(ctx context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
				_, err := b.Publish(ctx, p.DraftVersion, p.Active.Revision)
				if mode == "failed-publish" {
					if !errors.Is(err, ErrDefinition) {
						t.Fatalf("expected incompatible state: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if mode == "round-trip" {
					copy := d
					copy.Revision = "test-3"
					publishCandidate(t, b, copy)
				}
				if mode == "rejection" {
					return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Rejected{Rejected: &pb.ActionRejection{ReasonCode: "INSUFFICIENT_EN"}}}, nil
				}
				return configuredRuntime().ExecuteAction(ctx, r)
			}), a)
			_, err := e.Execute(ctx, request("in-flight"))
			if mode == "failed-publish" {
				if err != nil || readCounts(t, e) != (Counts{1, 2, 1}) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrConflict) || readCounts(t, e) != (Counts{}) || readState(t, e)["actor-001"].Version != 1 {
				t.Fatal("stale result committed", err)
			}
		})
	}
}
func TestPublicationValidatesLatestValuesAndRollsBack(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	next := d
	next.Revision = "test-2"
	next.Health.Max = 80
	next.Health.Initial = 80
	p := saveCandidate(t, a, next)
	// Initially invalid against HP100, then attack commits HP60 before publish.
	e := NewWithStore(configuredRuntime(), b)
	if _, err := e.Execute(ctx, request("first")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); err != nil {
		t.Fatal(err)
	}
	next.Health.Max = 50
	next.Health.Initial = 40
	next.Revision = "test-3"
	p = saveCandidate(t, a, next)
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrDefinition) {
		t.Fatal("HP60 exceeded max50", err)
	}
	if _, err := a.Revision(ctx, next.Revision); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("failed revision left behind", err)
	}
	next.Revision = "test-4"
	next.Health.Max = 100
	next.Health.Initial = 100
	p = saveCandidate(t, a, next)
	if _, err := a.db.Exec(`CREATE TRIGGER fail_active BEFORE UPDATE OF active_revision ON game_publication BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); err == nil {
		t.Fatal("missing fault")
	}
	if _, err := a.Revision(ctx, next.Revision); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("partial publish", err)
	}
	current, _ := a.Publication(ctx)
	if current.Active.Revision != "test-2" {
		t.Fatal(current)
	}
}
func TestPublicationSharesWriterGate(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	next := d
	next.Revision = "test-2"
	p := saveCandidate(t, a, next)
	held := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	writer := make(chan error, 1)
	go func() {
		writer <- a.transact(ctx, func(tx stateTx) error {
			close(held)
			<-release
			actors, err := tx.actors()
			if err != nil {
				return err
			}
			actor := actors["actor-002"]
			actor.Version++
			return tx.putActor(actor)
		})
	}()
	<-held
	published := make(chan error, 1)
	go func() { _, err := b.Publish(ctx, p.DraftVersion, p.Active.Revision); published <- err }()
	select {
	case err := <-published:
		t.Fatalf("publish bypassed writer gate: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	if err := <-writer; err != nil {
		t.Fatal(err)
	}
	if err := <-published; err != nil {
		t.Fatal(err)
	}
}
func TestPublicationSchema3MigrationPreservesHistory(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	first, err := e.Execute(ctx, request("before-migration"))
	if err != nil {
		t.Fatal(err)
	}
	var publisher string
	if err = s.db.QueryRow("SELECT publisher_id FROM outbox_metadata").Scan(&publisher); err != nil {
		t.Fatal(err)
	}
	// Reconstruct exactly the previous schema's additive boundary, preserving data.
	if _, err = s.db.Exec(`DROP TABLE actor_profiles; DROP TABLE actor_type_versions; DROP TABLE game_publication; DROP TABLE game_revisions; PRAGMA user_version=3`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = configuredStore(t, path, d)
	e = NewWithStore(nil, s)
	got, err := e.Execute(ctx, request("before-migration"))
	if err != nil || !reflect.DeepEqual(first, got) || readCounts(t, e) != (Counts{1, 2, 1}) {
		t.Fatal(got, err)
	}
	var after string
	if err = s.db.QueryRow("SELECT publisher_id FROM outbox_metadata").Scan(&after); err != nil || after != publisher {
		t.Fatal("publisher identity changed", err)
	}
	p, _ := s.Publication(ctx)
	if p.Active != d || p.DraftVersion != 1 {
		t.Fatal(p)
	}
}
func TestPublicationProcessDeath(t *testing.T) {
	if phase := os.Getenv("PUBLISH_DEATH_PHASE"); phase != "" {
		s := configuredStore(t, os.Getenv("PUBLISH_DEATH_DB"), persistentDefinition(t))
		p, _ := s.Publication(context.Background())
		if phase == "before" {
			_ = s.transact(context.Background(), func(tx stateTx) error {
				t := tx.(*sqliteTx)
				if _, err := t.tx.ExecContext(t.ctx, "INSERT INTO game_revisions VALUES('uncommitted',?)", `{"revision":"uncommitted"}`); err != nil {
					return err
				}
				os.Exit(23)
				return nil
			})
		}
		if _, err := s.Publish(context.Background(), p.DraftVersion, p.Active.Revision); err != nil {
			panic(err)
		}
		os.Exit(24)
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			d := persistentDefinition(t)
			path := filepath.Join(t.TempDir(), "death.db")
			s := configuredStore(t, path, d)
			next := d
			next.Revision = "test-2"
			saveCandidate(t, s, next)
			s.Close()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestPublicationProcessDeath$")
			cmd.Env = append(os.Environ(), "PUBLISH_DEATH_PHASE="+phase, "PUBLISH_DEATH_DB="+path)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			want := 23
			if phase == "after" {
				want = 24
			}
			if !errors.As(err, &exit) || exit.ExitCode() != want {
				t.Fatal(err, string(output))
			}
			s = configuredStore(t, path, d)
			p, err := s.Publication(context.Background())
			expected := d.Revision
			if phase == "after" {
				expected = next.Revision
			}
			if err != nil || p.Active.Revision != expected {
				t.Fatal(p, err)
			}
			if _, err = s.Revision(context.Background(), "uncommitted"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("uncommitted revision survived", err)
			}
		})
	}
}

func TestPublicationRejectsStateChangedAfterDraft(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	update := func(value int64) {
		t.Helper()
		if err := b.transact(ctx, func(tx stateTx) error {
			actors, err := tx.actors()
			if err != nil {
				return err
			}
			actor := actors["actor-002"]
			actor.Version++
			actor.Stats[d.Health.ID] = value
			return tx.putActor(actor)
		}); err != nil {
			t.Fatal(err)
		}
	}
	update(40)
	next := d
	next.Revision = "test-2"
	next.Health.Max = 50
	next.Health.Initial = 40
	p := saveCandidate(t, a, next)
	update(60)
	if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrDefinition) {
		t.Fatal(err)
	}
	current, _ := a.Publication(ctx)
	if current.Active != d {
		t.Fatal("invalid active")
	}
	if _, err := a.Revision(ctx, next.Revision); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("partial revision", err)
	}
}
func TestPublicationWriterWaitIsBounded(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	next := d
	next.Revision = "test-2"
	p := saveCandidate(t, a, next)
	if _, err := b.db.Exec("PRAGMA busy_timeout=30"); err != nil {
		t.Fatal(err)
	}
	if err := a.transact(ctx, func(tx stateTx) error {
		started := time.Now()
		if _, err := b.Publish(ctx, p.DraftVersion, p.Active.Revision); err == nil {
			t.Fatal("writer contention ignored")
		}
		if time.Since(started) > time.Second {
			t.Fatal("busy timeout not respected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, _ := b.Publication(ctx)
	if current.Active != d {
		t.Fatal("contention changed active")
	}
}
