package integration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/execution"
	"google.golang.org/grpc"
)

func typedManifest(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.Dir(artifacts(t)), "dist", "query", "manifest.json")
}

type typedHookRuntime struct {
	*addonmanager.Manager
	before, after func()
}

func (r *typedHookRuntime) ExecuteAction(ctx context.Context, request *pb.ExecuteActionRequest, opts ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	if len(request.Actors) != 0 || request.ContextHandle == "" {
		return nil, errors.New("typed path leaked initial snapshots")
	}
	if r.before != nil {
		r.before()
	}
	response, err := r.Manager.ExecuteAction(ctx, request, opts...)
	if r.after != nil {
		r.after()
	}
	return response, err
}

func TestTypedQueryCommitValidatesReadsRevisionAndInstance(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"change-before-read", "change-after-read", "publish-after-read", "unrelated-create", "stop-before-commit"} {
		t.Run(mode, func(t *testing.T) {
			m := typedManager(t)
			d := queryDefinition(t, "energy")
			store, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(t.TempDir(), "game.db"), d)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			runtime := &typedHookRuntime{Manager: m}
			e := engine.NewWithStore(runtime, store)
			recoverActors := func() {
				heal := request("concurrent-heal", 1, 1)
				heal.ExpectedRevision = d.Revision
				if _, err := e.DevRecover(ctx, heal, false); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "change-before-read":
				runtime.before = recoverActors
			case "change-after-read":
				runtime.after = recoverActors
			case "publish-after-read":
				runtime.after = func() {
					next := d
					next.Revision = "query-new-2"
					p, err := store.SaveDraft(ctx, 1, d.Revision, next)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = store.Publish(ctx, p.DraftVersion, d.Revision); err != nil {
						t.Fatal(err)
					}
				}
			case "unrelated-create":
				runtime.after = func() {
					if _, err := store.CreateActor(ctx, "unrelated", "dev.target", d.Revision); err != nil {
						t.Fatal(err)
					}
				}
			case "stop-before-commit":
				runtime.after = func() {
					if err := m.Kill(); err != nil {
						t.Fatal(err)
					}
				}
			}
			_, err = e.Execute(ctx, request("evaluating", 1, 1))
			switch mode {
			case "unrelated-create":
				if err != nil || readCounts(t, e).Results != 1 {
					t.Fatal("collection version blocked individual get", err)
				}
			case "stop-before-commit":
				if err == nil || readCounts(t, e) != (engine.Counts{}) {
					t.Fatal("stopped process plan committed", err)
				}
			default:
				if !errors.Is(err, engine.ErrConflict) {
					t.Fatal("conflict not reported", err)
				}
				want := 0
				if mode == "change-before-read" || mode == "change-after-read" {
					want = 1
				}
				if readCounts(t, e).Results != want || readCounts(t, e).Outbox != 0 {
					t.Fatal("stale plan committed", readCounts(t, e))
				}
			}
		})
	}
}

func TestTypedQueryInvalidRegistrationAndIgnoredQueryFailure(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"typed-describe", "query-ignore-error", "crash", "delay"} {
		t.Run(mode, func(t *testing.T) {
			path := packageManifest(t, mode)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var manifest addonmanager.Manifest
			if err = json.Unmarshal(raw, &manifest); err != nil {
				t.Fatal(err)
			}
			manifest.ProtocolVersion = "2"
			manifest.Capabilities = []string{"stats.read", "stats.adjust"}
			raw, _ = json.Marshal(manifest)
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			m, err := addonmanager.StartWithPolicy(ctx, path, execution.Policy{Enabled: true, Granted: []string{"stats.read", "stats.adjust"}})
			if mode == "typed-describe" {
				if err == nil {
					m.Close()
					t.Fatal("invalid registration accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			d := queryDefinition(t, "energy")
			store, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(t.TempDir(), "game.db"), d)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			e := engine.NewWithStore(m, store)
			before := readState(t, e)
			if _, err = e.Execute(ctx, request("failed", 1, 1)); err == nil || !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e) != (engine.Counts{}) {
				t.Fatal("invalid/failed attempt committed", err, readCounts(t, e))
			}
		})
	}
}
func typedManager(t *testing.T) *addonmanager.Manager {
	t.Helper()
	m, err := addonmanager.StartWithPolicy(context.Background(), typedManifest(t), execution.Policy{Enabled: true, Granted: []string{"stats.read", "stats.adjust"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}
func queryDefinition(t *testing.T, name string) engine.Definition {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "testdata", "combat-"+name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := engine.LoadDefinition(f)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTypedQueryCombatPublishRecoveryAndRestart(t *testing.T) {
	ctx := context.Background()
	m := typedManager(t)
	if m.Description.ProtocolVersion != "2" || len(m.Description.Actions) != 1 {
		t.Fatal(m.Description)
	}
	for _, name := range []string{"energy", "stamina"} {
		t.Run(name, func(t *testing.T) {
			d := queryDefinition(t, name)
			path := filepath.Join(t.TempDir(), "game.db")
			store, err := engine.OpenConfiguredSQLite(ctx, path, d)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { store.Close() }()
			e := engine.NewWithStore(m, store)
			r := request("typed-hit", 1, 1)
			r.ExpectedRevision = d.Revision
			result, err := e.Execute(ctx, r)
			if err != nil || result.Outcome != "hit" {
				t.Fatal(result, err)
			}
			state := readState(t, e)
			if state["actor-001"].Stats[d.Energy.ID] != int64(d.Energy.Initial-d.Cost) || state["actor-002"].Stats[d.Health.ID] != int64(d.Health.Initial-d.Damage) || readCounts(t, e) != (engine.Counts{Results: 1, Mutations: 2, Outbox: 1}) {
				t.Fatal(state, readCounts(t, e))
			}
			if _, err = e.Execute(ctx, request("stale", 1, 1)); !errors.Is(err, engine.ErrConflict) {
				t.Fatal(err)
			}
			next := d
			next.Revision = "query-published-2"
			next.Damage = 1
			publication, err := store.SaveDraft(ctx, 1, d.Revision, next)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.Publish(ctx, publication.DraftVersion, d.Revision); err != nil {
				t.Fatal(err)
			}
			if got, err := e.Execute(ctx, r); err != nil || !reflect.DeepEqual(result, got) {
				t.Fatal("replay under new registration/revision", got, err)
			}
			heal := request("typed-recovery", 2, 2)
			heal.ExpectedRevision = next.Revision
			if _, err = e.DevRecover(ctx, heal, false); err != nil {
				t.Fatal(err)
			}
			healed := readState(t, e)
			if healed["actor-001"].Stats[d.Energy.ID] != int64(d.Energy.Max) || healed["actor-002"].Stats[d.Health.ID] != int64(d.Health.Max) {
				t.Fatal(healed)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = engine.OpenConfiguredSQLite(ctx, path, d)
			if err != nil {
				t.Fatal(err)
			}
			e = engine.NewWithStore(m, store)
			if _, err = e.DevRecover(ctx, heal, true); err != nil || !reflect.DeepEqual(healed, readState(t, e)) {
				t.Fatal(err)
			}
			if got, err := e.Execute(ctx, r); err != nil || !reflect.DeepEqual(result, got) {
				t.Fatal(got, err)
			}
			attack := request("after-recovery", healed["actor-001"].Version, healed["actor-002"].Version)
			attack.ExpectedRevision = next.Revision
			if _, err = e.Execute(ctx, attack); err != nil {
				t.Fatal(err)
			}
			if readState(t, e)["actor-002"].Stats[d.Health.ID] != int64(d.Health.Max)-1 {
				t.Fatal("published damage not used")
			}
		})
	}
}

func TestTypedQueryRegistrationDoesNotGrantAndProcessStop(t *testing.T) {
	ctx := context.Background()
	d := queryDefinition(t, "energy")
	blocked, err := addonmanager.Start(ctx, typedManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	e, err := engine.NewConfigured(blocked, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Execute(ctx, request("no-grant", 1, 1)); err == nil || readCounts(t, e).Results != 0 {
		t.Fatal("registration granted execution", err)
	}
	m := typedManager(t)
	e, err = engine.NewConfigured(m, d)
	if err != nil {
		t.Fatal(err)
	}
	r := request("saved", 1, 1)
	result, err := e.Execute(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Kill(); err != nil {
		t.Fatal(err)
	}
	<-m.Exited()
	if got, err := e.Execute(ctx, r); err != nil || !reflect.DeepEqual(result, got) {
		t.Fatal("saved result lost with process", got, err)
	}
	before := readState(t, e)
	if _, err = e.Execute(ctx, request("after-kill", 2, 2)); err == nil || !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e).Results != 1 {
		t.Fatal("stopped instance executed", err)
	}
}
