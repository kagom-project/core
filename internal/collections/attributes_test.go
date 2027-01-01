package collections

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

func TestInstanceAttributes(t *testing.T) {
	c, s, g, v := fixture()
	typ := c.Types["blade"]
	typ.Attributes = map[string]AttributeDefinition{"upgrade.level": {Min: 0, Max: 2, Initial: 0}}
	c.Types["blade"] = typ
	b := s[bag]
	b.SetAttributes("blade-a", typ.InitialAttributes())
	b.SetAttributes("blade-b", typ.InitialAttributes())
	s[bag] = b
	g.Update = map[AttributeAccess]bool{{bag, "blade", "upgrade.level"}: true}
	g.MaxAttributeDelta = 1
	u := AdjustAttribute{bag, "blade-a", "upgrade.level", 1}
	next, e := c.ApplyEffects(s, g, v, nil, nil, nil, nil, u)
	if e != nil || next[bag].Attributes["blade-a"]["upgrade.level"] != 1 || next[bag].Attributes["blade-b"]["upgrade.level"] != 0 || s[bag].Attributes["blade-a"]["upgrade.level"] != 0 || next[bag].Version != 2 {
		t.Fatal(next, e)
	}
	for _, bad := range []AdjustAttribute{{bag, "blade-a", "upgrade.level", 3}, {bag, "blade-a", "other", 1}, {store, "blade-a", "upgrade.level", 1}, {bag, "blade-a", "upgrade.level", -1}} {
		if _, e = c.ApplyEffects(s, g, v, nil, nil, nil, nil, bad); e == nil {
			t.Fatal("accepted", bad)
		}
	}
	if _, e = c.ApplyEffects(s, g, v, nil, nil, nil, nil, u, u); e == nil {
		t.Fatal("duplicate")
	}
	if _, e = c.ApplyEffects(s, g, v, []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 1}}, nil, nil, nil, u); e == nil {
		t.Fatal("move/update")
	}
	ctx := context.Background()
	db, e := sql.Open("sqlite", filepath.Join(t.TempDir(), "items.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = InstallSchema(ctx, tx); e != nil {
		t.Fatal(e)
	}
	if e = Bootstrap(ctx, tx, c, s); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	tx, e = db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	// Restrict to one owner as the actual runtime does.
	owner := Catalog{Types: c.Types, Limits: map[Ref]Limit{bag: c.Limits[bag], store: c.Limits[store]}}
	committed, e := CommitActorEffects(ctx, tx, owner, g, v, nil, nil, nil, nil, "actor-a", u)
	if e != nil || committed[bag].Attributes["blade-a"]["upgrade.level"] != 1 {
		t.Fatal(committed, e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	tx, e = db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	loaded, e := LoadActor(ctx, tx, "actor-a")
	if e != nil || !reflect.DeepEqual(loaded, committed) {
		t.Fatal(loaded, e)
	}
	moved, e := CommitActorMoves(ctx, tx, owner, g, map[Ref]uint64{bag: 2, store: 2}, []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 1}}, "actor-a")
	if e != nil || moved[store].Attributes["blade-a"]["upgrade.level"] != 1 || moved[bag].Attributes["blade-a"] != nil {
		t.Fatal(moved, e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
}
