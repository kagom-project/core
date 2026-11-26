package engine

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestActorCreationValuesIdentityAndCollections(t *testing.T) {
	ctx := context.Background()
	d := modeledDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	s := configuredStore(t, path, d)
	catalog, err := s.ActorTypes(ctx)
	if err != nil || catalog.CollectionVersions["game.npc"] != "1" {
		t.Fatal(catalog, err)
	}
	actor, err := s.CreateActor(ctx, "npc-1", "game.npc", d.Revision)
	if err != nil || actor.Actor.Version != 1 || actor.ActorType != "game.npc" || actor.CreatedRevision != d.Revision || actor.CollectionVersion != 2 || actor.Actor.Stats["game.score"] != 0 {
		t.Fatal(actor, err)
	}
	before := copyActor(actor.Actor)
	if _, err = s.CreateActor(ctx, "npc-1", "game.npc", d.Revision); !errors.Is(err, ErrActorExists) {
		t.Fatal(err)
	}
	if _, err = s.CreateActor(ctx, "wrong-revision", "game.npc", "old-revision"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err = s.CreateActor(ctx, "wrong-type", "missing", d.Revision); !errors.Is(err, ErrActorType) {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("DELETE FROM actor_profiles WHERE actor_id='npc-1'"); err == nil {
		t.Fatal("actor identity forgotten")
	}
	e := NewWithStore(configuredRuntime(), s)
	r := request("wrong-binding")
	r.TargetID = "npc-1"
	r.ExpectedVersions = map[string]uint64{"actor-001": 1, "npc-1": 1}
	if _, err = e.Execute(ctx, r); !errors.Is(err, ErrInvalid) {
		t.Fatal("wrong ActorType binding accepted", err)
	}
	if _, err = e.Execute(ctx, request("hit")); err != nil {
		t.Fatal(err)
	}
	catalog, _ = s.ActorTypes(ctx)
	if catalog.CollectionVersions["dev.source"] != "2" || catalog.CollectionVersions["dev.target"] != "2" || catalog.CollectionVersions["game.npc"] != "2" {
		t.Fatal(catalog)
	}
	s.Close()
	s = configuredStore(t, path, d)
	again, err := s.Actor(ctx, "npc-1")
	if err != nil || !reflect.DeepEqual(before, again.Actor) || again.CreatedRevision != d.Revision {
		t.Fatal(again, err)
	}
}
func TestConcurrentActorCreationDoesNotOverwrite(t *testing.T) {
	ctx := context.Background()
	d := modeledDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, s := range []*SQLiteStore{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.CreateActor(ctx, "same-id", "game.npc", d.Revision)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins, duplicates := 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errors.Is(err, ErrActorExists) {
			duplicates++
		} else {
			t.Fatal(err)
		}
	}
	catalog, _ := a.ActorTypes(ctx)
	if wins != 1 || duplicates != 1 || catalog.CollectionVersions["game.npc"] != "2" {
		t.Fatal(wins, duplicates, catalog)
	}
}
func TestActorCreationRollbackAndVersionExhaustion(t *testing.T) {
	ctx := context.Background()
	d := modeledDefinition(t)
	for _, table := range []string{"actors", "actor_profiles", "actor_type_versions"} {
		t.Run(table, func(t *testing.T) {
			s := configuredStore(t, filepath.Join(t.TempDir(), "game.db"), d)
			operation := "INSERT"
			if table == "actor_type_versions" {
				operation = "UPDATE"
			}
			if _, err := s.db.Exec("CREATE TRIGGER fail_create BEFORE " + operation + " ON " + table + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateActor(ctx, "failed", "game.npc", d.Revision); err == nil {
				t.Fatal("fault ignored")
			}
			if _, err := s.Actor(ctx, "failed"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("partial identity", err)
			}
			state := readState(t, NewWithStore(nil, s))
			catalog, _ := s.ActorTypes(ctx)
			if len(state) != 2 || catalog.CollectionVersions["game.npc"] != "1" {
				t.Fatal("partial create", state, catalog)
			}
		})
	}
	s := configuredStore(t, filepath.Join(t.TempDir(), "limits.db"), d)
	max := strconv.FormatUint(math.MaxUint64, 10)
	if _, err := s.db.Exec("UPDATE actor_type_versions SET version=? WHERE type_id IN ('game.npc','dev.source')", max); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateActor(ctx, "overflow", "game.npc", d.Revision); !errors.Is(err, ErrVersionLimit) {
		t.Fatal(err)
	}
	e := NewWithStore(configuredRuntime(), s)
	if _, err := e.Execute(ctx, request("overflow-action")); !errors.Is(err, ErrVersionLimit) {
		t.Fatal(err)
	}
	if readCounts(t, e) != (Counts{}) || readState(t, e)["actor-001"].Version != 1 || len(readState(t, e)) != 2 {
		t.Fatal("overflow partly committed")
	}
	catalog, _ := s.ActorTypes(ctx)
	if catalog.CollectionVersions["dev.source"] != max || catalog.CollectionVersions["dev.target"] != "1" {
		t.Fatal(catalog)
	}
}
func TestCreatePublishOrderingUsesCommitRevision(t *testing.T) {
	for _, first := range []string{"create", "publish"} {
		t.Run(first, func(t *testing.T) {
			ctx := context.Background()
			d := persistentDefinition(t)
			d.Health.Max = 200
			path := filepath.Join(t.TempDir(), "game.db")
			a := configuredStore(t, path, d)
			b := configuredStore(t, path, d)
			next := d
			next.Revision = "test-2"
			next.Health.Initial = 120
			p := saveCandidate(t, a, next)
			held, release := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- a.transact(ctx, func(tx stateTx) error {
					t := tx.(*sqliteTx)
					if first == "create" {
						var actor ActorInfo
						if err := a.createActorInTransaction(t, "ordered", "dev.target", "", &actor); err != nil {
							return err
						}
					} else {
						var revision Definition
						if err := a.publishInTransaction(t, p.DraftVersion, p.Active.Revision, &revision); err != nil {
							return err
						}
					}
					close(held)
					<-release
					return nil
				})
			}()
			<-held
			secondDone := make(chan error, 1)
			go func() {
				if first == "create" {
					_, err := b.Publish(ctx, p.DraftVersion, p.Active.Revision)
					secondDone <- err
				} else {
					_, err := b.CreateActor(ctx, "ordered", "dev.target", "")
					secondDone <- err
				}
			}()
			select {
			case err := <-secondDone:
				t.Fatalf("second operation bypassed writer gate: %v", err)
			case <-time.After(30 * time.Millisecond):
			}
			close(release)
			if err := <-firstDone; err != nil {
				t.Fatal(err)
			}
			if err := <-secondDone; err != nil {
				t.Fatal(err)
			}
			actor, err := b.Actor(ctx, "ordered")
			want := int64(100)
			revision := d.Revision
			if first == "publish" {
				want = 120
				revision = next.Revision
			}
			if err != nil || actor.Actor.Stats[d.Health.ID] != want || actor.CreatedRevision != revision {
				t.Fatal(actor, err)
			}
			if readState(t, NewWithStore(nil, b))["actor-002"].Stats[d.Health.ID] != 100 {
				t.Fatal("existing actor reset")
			}
		})
	}
}
func TestActorCreationPreventsUnsafeTypeEdits(t *testing.T) {
	ctx := context.Background()
	d := modeledDefinition(t)
	for _, kind := range []string{"remove-stat", "add-stat", "delete-type", "delete-stat"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "game.db")
			a := configuredStore(t, path, d)
			b := configuredStore(t, path, d)
			next := cloneDefinition(d)
			next.Revision = "test-2"
			switch kind {
			case "remove-stat":
				next.ActorModel.ActorTypes[2].Stats = []string{d.Health.ID}
				delete(next.ActorModel.ActorTypes[2].Initial, "game.score")
			case "add-stat":
				next.ActorModel.ActorTypes[2].Stats = append(next.ActorModel.ActorTypes[2].Stats, d.Energy.ID)
				next.ActorModel.ActorTypes[2].Initial[d.Energy.ID] = 30
			case "delete-type":
				next.ActorModel.ActorTypes = next.ActorModel.ActorTypes[:2]
			case "delete-stat":
				next.ActorModel.ActorTypes[2].Stats = []string{d.Health.ID}
				delete(next.ActorModel.ActorTypes[2].Initial, "game.score")
				next.ActorModel.Stats = next.ActorModel.Stats[:2]
			}
			p := saveCandidate(t, a, next)
			// The type was empty when the candidate was saved; another connection creates
			// an actor before publish's final validation.
			if _, err := b.CreateActor(ctx, "npc-raced", "game.npc", d.Revision); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrDefinition) {
				t.Fatal("existing actor lost schema", err)
			}
			current, _ := a.Publication(ctx)
			if current.Active.Revision != d.Revision {
				t.Fatal(current)
			}
		})
	}
	// With no actors in the edited type, removing a Stat is permitted. Creation
	// after publication must use the new exact membership and initial values.
	path := filepath.Join(t.TempDir(), "empty.db")
	s := configuredStore(t, path, d)
	next := cloneDefinition(d)
	next.Revision = "test-2"
	next.ActorModel.ActorTypes[2].Stats = []string{d.Health.ID}
	delete(next.ActorModel.ActorTypes[2].Initial, "game.score")
	publishCandidate(t, s, next)
	actor, err := s.CreateActor(ctx, "new-schema", "game.npc", next.Revision)
	if err != nil || len(actor.Actor.Stats) != 1 {
		t.Fatal(actor, err)
	}
	deleted := cloneDefinition(next)
	deleted.Revision = "test-3"
	deleted.ActorModel.ActorTypes = deleted.ActorModel.ActorTypes[:2]
	p := saveCandidate(t, s, deleted)
	if _, err = s.Publish(ctx, p.DraftVersion, p.Active.Revision); !errors.Is(err, ErrDefinition) {
		t.Fatal(err)
	}
}
func TestActorSchema4MigrationPreservesStateAndHistory(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	first, err := e.Execute(ctx, request("old-result"))
	if err != nil {
		t.Fatal(err)
	}
	next := d
	next.Revision = "test-2"
	next.Damage = 20
	publishCandidate(t, s, next)
	before := readState(t, e)
	counts := readCounts(t, e)
	if _, err = s.db.Exec("DROP TABLE actor_profiles; DROP TABLE actor_type_versions; PRAGMA user_version=4"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = configuredStore(t, path, d)
	e = NewWithStore(nil, s)
	again, err := e.Execute(ctx, request("old-result"))
	if err != nil || !reflect.DeepEqual(first, again) || !reflect.DeepEqual(before, readState(t, e)) || counts != readCounts(t, e) {
		t.Fatal(again, err)
	}
	actor, err := s.Actor(ctx, "actor-002")
	if err != nil || actor.ActorType != "dev.target" || actor.CreatedRevision != d.Revision {
		t.Fatal(actor, err)
	}
	p, _ := s.Publication(ctx)
	if p.Active != next {
		t.Fatal("active lost")
	}
}
func TestActorTypeCollectionKeepsHistoryAcrossRemoval(t *testing.T) {
	ctx := context.Background()
	d := modeledDefinition(t)
	s := configuredStore(t, filepath.Join(t.TempDir(), "game.db"), d)
	next := cloneDefinition(d)
	next.Revision = "test-2"
	next.ActorModel.ActorTypes = next.ActorModel.ActorTypes[:2]
	publishCandidate(t, s, next)
	if _, err := s.CreateActor(ctx, "removed", "game.npc", next.Revision); !errors.Is(err, ErrActorType) {
		t.Fatal(err)
	}
	restore := cloneDefinition(d)
	restore.Revision = "test-3"
	publishCandidate(t, s, restore)
	actor, err := s.CreateActor(ctx, "restored-type", "game.npc", restore.Revision)
	if err != nil || actor.CollectionVersion != 2 {
		t.Fatal(actor, err)
	}
}

func TestActorMigrationRefusesAmbiguousLegacyData(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "ambiguous.db")
	s := configuredStore(t, path, d)
	if _, err := s.db.Exec(`DROP TABLE actor_profiles; DROP TABLE actor_type_versions; PRAGMA user_version=4; INSERT INTO actors VALUES('unknown','1','{}')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if wrong, err := OpenConfiguredSQLite(ctx, path, d); !errors.Is(err, ErrDefinition) {
		if wrong != nil {
			wrong.Close()
		}
		t.Fatal("guessed an ActorType", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, actors, metadata int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM actors").Scan(&actors); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='actor_profiles'").Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	if version != 4 || actors != 3 || metadata != 0 {
		t.Fatal("partial migration", version, actors, metadata)
	}
}
func TestActorCreationProcessDeath(t *testing.T) {
	if phase := os.Getenv("ACTOR_DEATH_PHASE"); phase != "" {
		d := modeledDefinition(t)
		s := configuredStore(t, os.Getenv("ACTOR_DEATH_DB"), d)
		if phase == "before" {
			_ = s.transact(context.Background(), func(tx stateTx) error {
				var actor ActorInfo
				if err := s.createActorInTransaction(tx.(*sqliteTx), "crash-created", "game.npc", d.Revision, &actor); err != nil {
					return err
				}
				os.Exit(23)
				return nil
			})
		}
		if _, err := s.CreateActor(context.Background(), "crash-created", "game.npc", d.Revision); err != nil {
			panic(err)
		}
		os.Exit(24)
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			d := modeledDefinition(t)
			path := filepath.Join(t.TempDir(), "death.db")
			s := configuredStore(t, path, d)
			s.Close()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestActorCreationProcessDeath$")
			cmd.Env = append(os.Environ(), "ACTOR_DEATH_PHASE="+phase, "ACTOR_DEATH_DB="+path)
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
			actor, err := s.Actor(context.Background(), "crash-created")
			catalog, _ := s.ActorTypes(context.Background())
			if phase == "before" {
				if !errors.Is(err, sql.ErrNoRows) || catalog.CollectionVersions["game.npc"] != "1" || len(readState(t, NewWithStore(nil, s))) != 2 {
					t.Fatal(actor, err, catalog)
				}
			} else if err != nil || actor.CollectionVersion != 2 || catalog.CollectionVersions["game.npc"] != "2" {
				t.Fatal(actor, err, catalog)
			}
		})
	}
}

func TestActualPublishTransactionBlocksActorUpdate(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	path := filepath.Join(t.TempDir(), "gate.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	next := d
	next.Revision = "test-2"
	p := saveCandidate(t, a, next)
	held, release, entered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	published, updated := make(chan error, 1), make(chan error, 1)
	go func() {
		published <- a.transact(ctx, func(tx stateTx) error {
			var out Definition
			if err := a.publishInTransaction(tx.(*sqliteTx), p.DraftVersion, p.Active.Revision, &out); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	go func() {
		updated <- b.transact(ctx, func(tx stateTx) error {
			close(entered)
			actors, err := tx.actors()
			if err != nil {
				return err
			}
			actor := actors["actor-001"]
			actor.Version++
			return tx.putActor(actor)
		})
	}()
	select {
	case <-entered:
		t.Fatal("actor writer entered uncommitted publish")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	if err := <-updated; err != nil {
		t.Fatal(err)
	}
	p, err := b.Publication(ctx)
	if err != nil || p.Active.Revision != next.Revision {
		t.Fatal(p, err)
	}
}
