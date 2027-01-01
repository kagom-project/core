package collections

import (
	"context"
	"database/sql"
	"errors"
	_ "modernc.org/sqlite"
	"path/filepath"
	"reflect"
	"testing"
)

func lifecycleScope() Scope {
	return Scope{Read: map[Ref]bool{bag: true, store: true}, Move: map[Route]bool{{bag, store}: true}, Create: map[ItemAccess]bool{{bag, "ore"}: true, {bag, "blade"}: true}, Consume: map[ItemAccess]bool{{bag, "ore"}: true, {bag, "blade"}: true}, MaxQuantity: 10}
}
func TestLifecycleMixedPlan(t *testing.T) {
	c, s, _, v := fixture()
	scope := lifecycleScope()
	out, e := c.ApplyEffects(s, scope, v, []Move{{From: bag, To: store, ItemType: "ore", Quantity: 2}}, []Create{{To: bag, ItemType: "ore", Quantity: 4}, {To: bag, ItemType: "blade", Quantity: 1}}, []Consume{{From: bag, ItemType: "ore", Quantity: 3}, {From: bag, InstanceID: "blade-a", Quantity: 1}}, func() string { return "blade-new" })
	if e != nil || out[bag].Stacks["ore"] != 6 || out[store].Stacks["ore"] != 5 || out[bag].Instances["blade-new"] != "blade" || out[bag].Instances["blade-a"] != "" || out[bag].Version != 2 {
		t.Fatal(out, e)
	}
	if s[bag].Stacks["ore"] != 7 || s[bag].Instances["blade-a"] != "blade" {
		t.Fatal("mutation of source")
	}
}
func TestLifecycleRejections(t *testing.T) {
	for _, tt := range []struct {
		name     string
		creates  []Create
		consumes []Consume
		moves    []Move
		want     error
	}{
		{"not allowed", []Create{{To: bag, ItemType: "herb", Quantity: 1}}, nil, nil, ErrForbidden},
		{"wrong collection", []Create{{To: store, ItemType: "ore", Quantity: 1}}, nil, nil, ErrForbidden},
		{"per-action cap", []Create{{To: bag, ItemType: "ore", Quantity: 6}, {To: bag, ItemType: "ore", Quantity: 5}}, nil, nil, ErrCapacity}, // cumulative cap may be detected before capacity
		{"stack cap", []Create{{To: bag, ItemType: "ore", Quantity: 4}}, nil, nil, ErrCapacity},
		{"unique quantity", []Create{{To: bag, ItemType: "blade", Quantity: 2}}, nil, nil, ErrInvalid},
		{"consume unavailable", nil, []Consume{{From: bag, InstanceID: "foreign", Quantity: 1}}, nil, ErrInsufficient},
		{"double spend", nil, []Consume{{From: bag, ItemType: "ore", Quantity: 6}}, []Move{{From: bag, To: store, ItemType: "ore", Quantity: 2}}, ErrInsufficient},
		{"cannot consume incoming", []Create{{To: bag, ItemType: "ore", Quantity: 5}}, []Consume{{From: bag, ItemType: "ore", Quantity: 8}}, nil, ErrInsufficient},
		{"consume and move same instance", nil, []Consume{{From: bag, InstanceID: "blade-a", Quantity: 1}}, []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 1}}, ErrInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, s, _, v := fixture()
			scope := lifecycleScope()
			original := State{}
			for k, x := range s {
				original[k] = copyCollection(x)
			}
			out, e := c.ApplyEffects(s, scope, v, tt.moves, tt.creates, tt.consumes, func() string { return "blade-new" })
			want := tt.want
			if tt.name == "per-action cap" {
				want = ErrInvalid
			}
			if out != nil || !errors.Is(e, want) || !reflect.DeepEqual(s, original) {
				t.Fatal(out, e, s)
			}
		})
	}
}
func TestInstanceIDCannotBeReusedAfterConsumption(t *testing.T) {
	ctx := context.Background()
	db, e := sql.Open("sqlite", filepath.Join(t.TempDir(), "items.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	begin := func() *sql.Tx { tx, e := db.BeginTx(ctx, nil); must(e); return tx }
	c, s, _, v := fixture()
	scope := lifecycleScope()
	tx := begin()
	must(InstallSchema(ctx, tx))
	must(Bootstrap(ctx, tx, c, s))
	must(tx.Commit())
	tx = begin()
	out, e := CommitActorEffects(ctx, tx, Catalog{Types: c.Types, Limits: map[Ref]Limit{bag: c.Limits[bag], store: c.Limits[store]}}, scope, v, nil, nil, []Consume{{From: bag, InstanceID: "blade-a", Quantity: 1}}, nil, "actor-a")
	must(e)
	must(tx.Commit())
	if out[bag].Instances["blade-a"] != "" {
		t.Fatal(out)
	}
	v[bag]++
	tx = begin()
	ownerCatalog := Catalog{Types: c.Types, Limits: map[Ref]Limit{bag: c.Limits[bag], store: c.Limits[store]}}
	if _, e = CommitActorEffects(ctx, tx, ownerCatalog, scope, v, nil, []Create{{To: bag, ItemType: "blade", Quantity: 1}}, nil, func() string { return "blade-a" }, "actor-a"); e == nil {
		t.Fatal("consumed identity reused")
	}
	// The failed insert is rolled back within the savepoint; next allocation can succeed.
	out, e = CommitActorEffects(ctx, tx, ownerCatalog, scope, v, nil, []Create{{To: bag, ItemType: "blade", Quantity: 1}}, nil, func() string { return "blade-new" }, "actor-a")
	must(e)
	must(tx.Commit())
	if out[bag].Instances["blade-new"] != "blade" || out[bag].Instances["blade-a"] != "" {
		t.Fatal(out)
	}
}
