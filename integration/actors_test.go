package integration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"
)

func TestCreatedActorsWithRealCombatAndPublish(t *testing.T) {
	root := filepath.Dir(artifacts(t))
	ctx := context.Background()
	f, err := os.Open(filepath.Join("..", "testdata", "actor-types-energy.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := engine.LoadDefinition(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	m, err := addonmanager.Start(ctx, filepath.Join(root, "dist", "configured", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	path := filepath.Join(t.TempDir(), "game.db")
	s, err := engine.OpenConfiguredSQLite(ctx, path, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	target, err := s.CreateActor(ctx, "spawned-target", "game.monster", d.Revision)
	if err != nil || target.Actor.Stats[d.Health.ID] != 100 {
		t.Fatal(target, err)
	}
	e := engine.NewWithStore(m.Client, s)
	r := request("typed-combat", 1, 1)
	r.TargetID = target.Actor.ID
	r.ExpectedVersions = map[string]uint64{"actor-001": 1, target.Actor.ID: 1}
	r.ExpectedRevision = d.Revision
	result, err := e.Execute(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := e.State(ctx)
	catalog, _ := s.ActorTypes(ctx)
	if state["actor-001"].Stats[d.Energy.ID] != 20 || state[target.Actor.ID].Stats[d.Health.ID] != 60 || state["actor-002"].Stats[d.Health.ID] != 100 || catalog.CollectionVersions["game.monster"] != "3" {
		t.Fatal(state, catalog)
	}
	// Modify only the new-actor template; all existing values must be maintained.
	next := d
	model := d.EffectiveActorModel()
	next.ActorModel = &model
	next.Revision = "typed-2"
	next.Health.Max = 200
	next.Health.Initial = 120
	for i := range model.Stats {
		if model.Stats[i].ID == d.Health.ID {
			model.Stats[i].Max = 200
		}
	}
	for i := range model.ActorTypes {
		if model.ActorTypes[i].ID == "game.monster" {
			model.ActorTypes[i].Initial[d.Health.ID] = 120
		}
	}
	publishDefinition(t, s, next)
	after, err := s.CreateActor(ctx, "spawned-after", "game.monster", next.Revision)
	if err != nil || after.Actor.Stats[d.Health.ID] != 120 || after.CreatedRevision != next.Revision {
		t.Fatal(after, err)
	}
	old, err := s.Actor(ctx, target.Actor.ID)
	if err != nil || old.Actor.Stats[d.Health.ID] != 60 || old.CreatedRevision != d.Revision {
		t.Fatal(old, err)
	}
	before, _ := s.ActorTypes(ctx)
	replay, err := engine.NewWithStore(nil, s).Execute(ctx, r)
	if err != nil || !reflect.DeepEqual(result, replay) {
		t.Fatal(replay, err)
	}
	unchanged, _ := s.ActorTypes(ctx)
	if !reflect.DeepEqual(before.CollectionVersions, unchanged.CollectionVersions) {
		t.Fatal("replay changed collections")
	}
	stale := request("old-creation-view", 2, 1)
	stale.TargetID = after.Actor.ID
	stale.ExpectedVersions = map[string]uint64{"actor-001": 2, after.Actor.ID: 1}
	stale.ExpectedRevision = d.Revision
	if _, err = e.Execute(ctx, stale); !errors.Is(err, engine.ErrConflict) {
		t.Fatal(err)
	}
	npc, err := s.CreateActor(ctx, "npc-target", "game.npc", next.Revision)
	if err != nil {
		t.Fatal(err)
	}
	wrong := request("wrong-type", 2, 1)
	wrong.TargetID = npc.Actor.ID
	wrong.ExpectedVersions = map[string]uint64{"actor-001": 2, npc.Actor.ID: 1}
	if _, err = e.Execute(ctx, wrong); !errors.Is(err, engine.ErrInvalid) {
		t.Fatal("same stat bypassed ActorType binding", err)
	}
	s.Close()
	s, err = engine.OpenConfiguredSQLite(ctx, path, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	persisted, err := s.Actor(ctx, after.Actor.ID)
	if err != nil || persisted.Actor.Stats[d.Health.ID] != 120 || persisted.CreatedRevision != next.Revision {
		t.Fatal(persisted, err)
	}
	if _, err = engine.NewWithStore(nil, s).Execute(ctx, r); err != nil {
		t.Fatal(err)
	}
}
