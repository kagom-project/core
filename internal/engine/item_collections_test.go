package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kagom-project/addons-sdk/configjson"
	"github.com/kagom-project/core/internal/collections"
)

func itemDefinition(t *testing.T) Definition {
	t.Helper()
	f, e := os.Open(filepath.Join("..", "..", "testdata", "player-sample.json"))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	d, e := LoadDefinition(f)
	if e != nil {
		t.Fatal(e)
	}
	typ := d.Runtime.PlayerActorTypes[0]
	d.ItemCollections = &ItemCollectionModel{Types: map[string]ItemTypeModel{"ore": {Kind: collections.Stackable, MaxStack: 10}, "blade": {Kind: collections.Unique, MaxStack: 0}}, ActorCollections: map[string]map[string]CollectionTemplate{typ: {"bag": {MaxEntries: 4, Stacks: map[string]configjson.Integer{"ore": 7}, Instances: []string{"blade", "blade"}}, "box": {MaxEntries: 3}}}}
	policy := d.Runtime.ActorPolicies[typ]
	policy.OwnerCollections = []string{"bag", "box"}
	d.Runtime.ActorPolicies[typ] = policy
	return d
}
func TestItemCollectionBootstrapAndNewActor(t *testing.T) {
	ctx := context.Background()
	d := itemDefinition(t)
	if e := d.Validate(); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(t.TempDir(), "game.db")
	s, e := OpenConfiguredSQLite(ctx, path, d)
	if e != nil {
		t.Fatal(e)
	}
	typ := d.Runtime.PlayerActorTypes[0]
	if _, e = s.CreateActor(ctx, "actor-new", typ, d.Revision); e != nil {
		t.Fatal(e)
	}
	var version int
	if e = s.db.QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != 8 {
		t.Fatal(version, e)
	}
	get := func(s *SQLiteStore, actor string) collections.State {
		t.Helper()
		var state collections.State
		e := s.transact(ctx, func(tx stateTx) error { _, s, e := tx.(*sqliteTx).actorItemState(d, actor, typ); state = s; return e })
		if e != nil {
			t.Fatal(e)
		}
		return state
	}
	original := get(s, "actor-new")
	bag := original[collections.Ref{ActorID: "actor-new", CollectionID: "bag"}]
	if bag.Version != 1 || bag.Stacks["ore"] != 7 || len(bag.Instances) != 2 {
		t.Fatal(original)
	}
	if _, e = s.CreateActor(ctx, "actor-next", typ, d.Revision); e != nil {
		t.Fatal(e)
	}
	other := get(s, "actor-next")[collections.Ref{ActorID: "actor-next", CollectionID: "bag"}]
	for id := range bag.Instances {
		if other.Instances[id] != "" {
			t.Fatal("instance reused between actors")
		}
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenConfiguredSQLite(ctx, path, d)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if !reflect.DeepEqual(original, get(s, "actor-new")) {
		t.Fatal("reboot reset item state")
	}
}
func TestItemCollectionModelValidation(t *testing.T) {
	d := itemDefinition(t)
	copy := cloneDefinition(d)
	typ := copy.Runtime.PlayerActorTypes[0]
	copy.ItemCollections.ActorCollections[typ]["bag"].Stacks["ore"] = 11
	if e := copy.Validate(); e == nil {
		t.Fatal("oversized stack allowed")
	}
	if e := d.Validate(); e != nil {
		t.Fatal("clone mutated original", e)
	}
	copy = cloneDefinition(d)
	p := copy.Runtime.ActorPolicies[typ]
	p.OwnerCollections = append(p.OwnerCollections, "hidden")
	copy.Runtime.ActorPolicies[typ] = p
	if e := copy.Validate(); e == nil {
		t.Fatal("undefined collection projection")
	}
	copy = cloneDefinition(d)
	copy.ItemCollections.Types["ore"] = ItemTypeModel{Kind: collections.Stackable, MaxStack: 20}
	if e := validatePublishedState(d, copy, map[string]Actor{}, map[string]actorProfile{}); e == nil {
		t.Fatal("unmigrated model update accepted")
	}
}
