package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kagom-project/addons-sdk/combatconfig"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

func persistentDefinition(t *testing.T) Definition {
	t.Helper()
	d, err := LoadDefinition(strings.NewReader(validDefinition))
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func configuredRuntime() Runtime {
	return runtimeFunc(func(_ context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		var rules combatconfig.Rules
		if err := combatconfig.Decode(r.RulesJson, &rules); err != nil {
			return nil, err
		}
		energy := r.Actors[0].Stats[0].Value
		if energy-int64(rules.Cost) < int64(rules.EnergyFloor) {
			return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Rejected{Rejected: &pb.ActionRejection{ReasonCode: "INSUFFICIENT_EN"}}}, nil
		}
		return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjustment("actor-001", rules.EnergyStat, -int64(rules.Cost)), adjustment("actor-002", rules.HealthStat, -int64(rules.Damage))}, Events: []*pb.EventIntent{{Type: "combat.attack", PayloadJson: []byte(`{}`)}}}}}, nil
	})
}
func configuredStore(t *testing.T, path string, d Definition) *SQLiteStore {
	t.Helper()
	s, err := OpenConfiguredSQLite(context.Background(), path, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func TestConfiguredSQLiteBindingAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "configured.db")
	d := persistentDefinition(t)
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	first, err := e.Execute(ctx, request("durable"))
	if err != nil {
		t.Fatal(err)
	}
	before := readState(t, e)
	s.Close()
	for _, change := range []func(*Definition){func(d *Definition) { d.Revision = "test-2" }, func(d *Definition) { d.Cost++ }, func(d *Definition) { d.Energy.Initial++ }, func(d *Definition) { d.Health.ID = "other.hp" }} {
		other := d
		change(&other)
		if wrong, err := OpenConfiguredSQLite(ctx, path, other); err == nil {
			wrong.Close()
			t.Fatal("mismatch accepted")
		}
	}
	if wrong, err := OpenSQLite(ctx, path, InitialActors()); err == nil {
		wrong.Close()
		t.Fatal("configured DB opened in legacy mode")
	}
	s = configuredStore(t, path, d)
	e = NewWithStore(nil, s)
	replay, err := e.Execute(ctx, request("durable"))
	if err != nil || !reflect.DeepEqual(first, replay) || !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e) != (Counts{1, 2, 1}) {
		t.Fatal(replay, err)
	}
	if _, err = e.Replay(ctx, request("absent")); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err = e.Execute(ctx, request("stale")); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	changed := request("durable")
	changed.ExpectedVersions["actor-001"] = 2
	if _, err = e.Replay(ctx, changed); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	legacy := filepath.Join(t.TempDir(), "legacy.db")
	old := openStore(t, legacy)
	old.Close()
	if wrong, err := OpenConfiguredSQLite(ctx, legacy, d); err == nil {
		wrong.Close()
		t.Fatal("legacy reinterpreted")
	}
	old = openStore(t, legacy)
	if readState(t, NewWithStore(nil, old))["actor-001"].Stats["en"] != 30 {
		t.Fatal("legacy changed")
	}
}
func TestConfiguredSQLiteRejectionAndConcurrentReplay(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	d.Energy.Initial = d.Energy.Min
	path := filepath.Join(t.TempDir(), "rejected.db")
	s := configuredStore(t, path, d)
	e := NewWithStore(configuredRuntime(), s)
	res, err := e.Execute(ctx, request("low"))
	if err != nil || res.Rejection != "INSUFFICIENT_EN" {
		t.Fatal(res, err)
	}
	s.Close()
	s = configuredStore(t, path, d)
	res, err = NewWithStore(nil, s).Replay(ctx, request("low"))
	if err != nil || res.Rejection != "INSUFFICIENT_EN" || readCounts(t, NewWithStore(nil, s)) != (Counts{1, 0, 0}) {
		t.Fatal(res, err)
	}
	d = persistentDefinition(t)
	path = filepath.Join(t.TempDir(), "concurrent.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, store := range []*SQLiteStore{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := NewWithStore(configuredRuntime(), store).Execute(ctx, request("same"))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if readCounts(t, NewWithStore(nil, a)) != (Counts{1, 2, 1}) {
		t.Fatal("duplicate commit")
	}
}
func TestConfiguredSQLiteRollbackAndRPCBoundary(t *testing.T) {
	ctx := context.Background()
	d := persistentDefinition(t)
	for _, table := range []string{"action_results", "mutations", "outbox"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollback.db")
			s := configuredStore(t, path, d)
			if _, err := s.db.Exec("CREATE TRIGGER stop_write BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			e := NewWithStore(configuredRuntime(), s)
			if _, err := e.Execute(ctx, request("fail")); err == nil {
				t.Fatal("injection did not fail")
			}
			s.Close()
			s = configuredStore(t, path, d)
			e = NewWithStore(nil, s)
			if readCounts(t, e) != (Counts{}) || readState(t, e)["actor-001"].Version != 1 {
				t.Fatal("partial commit")
			}
		})
	}
	path := filepath.Join(t.TempDir(), "boundary.db")
	a := configuredStore(t, path, d)
	b := configuredStore(t, path, d)
	e := NewWithStore(runtimeFunc(func(ctx context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		// A separate writer can commit while RPC is evaluating. The final read-set
		// check must reject this now-stale plan, rather than hold the writer lock.
		err := b.transact(ctx, func(tx stateTx) error {
			actors, err := tx.actors()
			if err != nil {
				return err
			}
			actor := actors["actor-001"]
			actor.Version++
			return tx.putActor(actor)
		})
		if err != nil {
			return nil, err
		}
		return configuredRuntime().ExecuteAction(ctx, r)
	}), a)
	if _, err := e.Execute(ctx, request("race")); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if readCounts(t, e) != (Counts{}) {
		t.Fatal("stale plan committed")
	}
}
func TestConfiguredSQLiteProcessDeath(t *testing.T) {
	if phase := os.Getenv("CONFIGURED_DEATH_PHASE"); phase != "" {
		d := persistentDefinition(t)
		s := configuredStore(t, os.Getenv("CONFIGURED_DEATH_DB"), d)
		if phase == "before" {
			_ = s.transact(context.Background(), func(tx stateTx) error {
				a := d.initialActors()[0]
				a.Version = 2
				a.Stats[d.Energy.ID] = 20
				if err := tx.putActor(a); err != nil {
					return err
				}
				os.Exit(23)
				return nil
			})
		}
		if _, err := NewWithStore(configuredRuntime(), s).Execute(context.Background(), request("death")); err != nil {
			panic(err)
		}
		os.Exit(24)
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "death.db")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestConfiguredSQLiteProcessDeath$")
			cmd.Env = append(os.Environ(), "CONFIGURED_DEATH_PHASE="+phase, "CONFIGURED_DEATH_DB="+path)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			want := 23
			if phase == "after" {
				want = 24
			}
			if !errors.As(err, &exit) || exit.ExitCode() != want {
				t.Fatal(err, string(output))
			}
			s := configuredStore(t, path, persistentDefinition(t))
			e := NewWithStore(nil, s)
			if phase == "before" {
				if readCounts(t, e) != (Counts{}) || readState(t, e)["actor-001"].Version != 1 {
					t.Fatal("uncommitted survived")
				}
			} else {
				if _, err := e.Replay(context.Background(), request("death")); err != nil || readCounts(t, e) != (Counts{1, 2, 1}) || readState(t, e)["actor-001"].Version != 2 {
					t.Fatal("commit lost", err)
				}
			}
		})
	}
}
