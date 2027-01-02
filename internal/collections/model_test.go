package collections

import (
	"context"
	"database/sql"
	"errors"
	"math"
	_ "modernc.org/sqlite"
	"path/filepath"
	"reflect"
	"testing"
)

var bag = Ref{"actor-a", "bag"}
var store = Ref{"actor-a", "storage"}
var other = Ref{"actor-b", "bag"}

func fixture() (Catalog, State, Scope, map[Ref]uint64) {
	c := Catalog{Types: map[string]ItemType{"ore": {Kind: Stackable, MaxStack: 10}, "herb": {Kind: Stackable, MaxStack: 4}, "blade": {Kind: Unique}}, Limits: map[Ref]Limit{bag: {3}, store: {3}, other: {2}}}
	s := State{bag: {Version: 1, Stacks: map[string]int64{"ore": 7}, Instances: map[string]string{"blade-a": "blade", "blade-b": "blade"}}, store: {Version: 2, Stacks: map[string]int64{"ore": 3}, Instances: map[string]string{}}, other: {Version: 1, Stacks: map[string]int64{}, Instances: map[string]string{}}}
	scope := Scope{Read: map[Ref]bool{bag: true, store: true}, Move: map[Route]bool{{bag, store}: true, {store, bag}: true}}
	return c, s, scope, map[Ref]uint64{bag: 1, store: 2}
}
func TestMoveAndPreservation(t *testing.T) {
	c, s, g, v := fixture()
	result, e := c.ApplyMoves(s, g, v, []Move{{From: bag, To: store, ItemType: "ore", Quantity: 4}, {From: bag, To: store, InstanceID: "blade-a", Quantity: 1}})
	if e != nil {
		t.Fatal(e)
	}
	if result[bag].Stacks["ore"] != 3 || result[store].Stacks["ore"] != 7 || result[store].Instances["blade-a"] != "blade" || result[bag].Instances["blade-b"] != "blade" || result[bag].Version != 2 || result[store].Version != 3 || result[other].Version != 1 {
		t.Fatal(result)
	}
	if s[bag].Stacks["ore"] != 7 || s[bag].Instances["blade-a"] != "blade" || s[store].Version != 2 {
		t.Fatal("original state changed")
	}
	if _, e = c.ApplyMoves(result, g, v, []Move{{From: bag, To: store, ItemType: "ore", Quantity: 1}}); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
}
func TestMoveRejections(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ops   []Move
		setup func(Catalog, State, Scope, map[Ref]uint64)
		want  error
	}{
		{"foreign", []Move{{From: bag, To: other, ItemType: "ore", Quantity: 1}}, nil, ErrForbidden},
		{"unread", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 1}}, func(c Catalog, s State, g Scope, v map[Ref]uint64) { delete(v, store) }, ErrConflict},
		{"overdraw", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 8}}, nil, ErrInsufficient},
		{"invalid quantity", []Move{{From: bag, To: store, ItemType: "ore", Quantity: math.MaxInt64}}, nil, ErrInsufficient},
		{"stack cap", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 7}}, func(c Catalog, s State, g Scope, v map[Ref]uint64) { s[store].Stacks["ore"] = 4 }, ErrCapacity},
		{"entry cap", []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 1}, {From: bag, To: store, InstanceID: "blade-b", Quantity: 1}}, func(c Catalog, s State, g Scope, v map[Ref]uint64) { c.Limits[store] = Limit{2} }, ErrCapacity},
		{"unique as stack", []Move{{From: bag, To: store, ItemType: "blade", Quantity: 1}}, nil, ErrInvalid},
		{"instance amount", []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 2}}, nil, ErrInvalid},
		{"double instance", []Move{{From: bag, To: store, InstanceID: "blade-a", Quantity: 1}, {From: store, To: bag, InstanceID: "blade-a", Quantity: 1}}, nil, ErrInvalid},
		{"double spend", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 4}, {From: bag, To: store, ItemType: "ore", Quantity: 4}}, nil, ErrInsufficient},
		{"cannot respend incoming", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 4}, {From: store, To: bag, ItemType: "ore", Quantity: 4}}, nil, ErrInsufficient},
		{"version limit", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 1}}, func(c Catalog, s State, g Scope, v map[Ref]uint64) {
			x := s[bag]
			x.Version = math.MaxUint64
			s[bag] = x
			v[bag] = x.Version
		}, ErrConflict},
		{"late failure", []Move{{From: bag, To: store, ItemType: "ore", Quantity: 1}, {From: bag, To: store, InstanceID: "absent", Quantity: 1}}, nil, ErrInsufficient},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, s, g, v := fixture()
			if tt.setup != nil {
				tt.setup(c, s, g, v)
			}
			original := State{}
			for r, x := range s {
				original[r] = copyCollection(x)
			}
			out, e := c.ApplyMoves(s, g, v, tt.ops)
			if out != nil || !errors.Is(e, tt.want) || !reflect.DeepEqual(original, s) {
				t.Fatal(out, e, s)
			}
		})
	}
}
func TestAtomicExchangeOrderIndependent(t *testing.T) {
	c, s, g, v := fixture()
	c.Limits[bag] = Limit{3}
	c.Limits[store] = Limit{1}
	delete(s[store].Stacks, "ore")
	s[store].Stacks["herb"] = 1 // both collections are full
	moves := []Move{{From: store, To: bag, ItemType: "herb", Quantity: 1}, {From: bag, To: store, InstanceID: "blade-a", Quantity: 1}}
	a, e := c.ApplyMoves(s, g, v, moves)
	if e != nil {
		t.Fatal(e)
	}
	moves[0], moves[1] = moves[1], moves[0]
	b, e := c.ApplyMoves(s, g, v, moves)
	if e != nil || !reflect.DeepEqual(a, b) {
		t.Fatal(a, b, e)
	}
}
func TestCatalogIntegrity(t *testing.T) {
	c, s, _, _ := fixture()
	s[other].Instances["blade-a"] = "blade"
	if e := c.Validate(s); !errors.Is(e, ErrInvalid) {
		t.Fatal("duplicate instance accepted", e)
	}
}
func TestSQLiteTransaction(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	open := func() *sql.DB {
		db, e := sql.Open("sqlite", path)
		if e != nil {
			t.Fatal(e)
		}
		db.SetMaxOpenConns(1)
		return db
	}
	db := open()
	begin := func() *sql.Tx {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal(e)
		}
		return tx
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	c, s, g, v := fixture()
	tx := begin()
	must(InstallSchema(ctx, tx))
	must(Bootstrap(ctx, tx, c, s))
	// Synthetic companion state: the future Core commit can write both its
	// existing stat row and collections using the same transaction.
	_, e := tx.ExecContext(ctx, "CREATE TABLE synthetic_stat(balance INTEGER NOT NULL); INSERT INTO synthetic_stat VALUES(100)")
	must(e)
	must(tx.Commit())
	moves := []Move{{From: bag, To: store, ItemType: "ore", Quantity: 4}, {From: bag, To: store, InstanceID: "blade-a", Quantity: 1}}
	tx = begin()
	_, e = CommitMoves(ctx, tx, c, g, v, moves)
	must(e)
	_, e = tx.ExecContext(ctx, "UPDATE synthetic_stat SET balance=90")
	must(e)
	must(tx.Rollback())
	tx = begin()
	got, e := Load(ctx, tx)
	must(e)
	if !reflect.DeepEqual(got, s) {
		t.Fatal("rollback failed", got)
	}
	var balance int
	must(tx.QueryRowContext(ctx, "SELECT balance FROM synthetic_stat").Scan(&balance))
	if balance != 100 {
		t.Fatal(balance)
	}
	// Force a SQL error after a ledger update, not a validation failure.
	_, e = tx.ExecContext(ctx, "CREATE TRIGGER fail_insert BEFORE INSERT ON item_instances WHEN NEW.collection_id='storage' BEGIN SELECT RAISE(ABORT,'fault injection'); END")
	must(e)
	if _, e = CommitMoves(ctx, tx, c, g, v, moves); e == nil {
		t.Fatal("expected injected failure")
	}
	got, e = Load(ctx, tx)
	must(e)
	if !reflect.DeepEqual(got, s) {
		t.Fatal("partially persisted failed move", got)
	}
	_, e = tx.ExecContext(ctx, "DROP TRIGGER fail_insert")
	must(e)
	_, e = CommitMoves(ctx, tx, c, g, v, moves)
	must(e)
	_, e = tx.ExecContext(ctx, "UPDATE synthetic_stat SET balance=90")
	must(e)
	must(tx.Commit())
	must(db.Close())
	db = open()
	defer db.Close()
	tx = begin()
	defer tx.Rollback()
	got, e = Load(ctx, tx)
	must(e)
	if got[bag].Stacks["ore"] != 3 || got[store].Stacks["ore"] != 7 || got[store].Instances["blade-a"] != "blade" {
		t.Fatal(got)
	}
	must(tx.QueryRowContext(ctx, "SELECT balance FROM synthetic_stat").Scan(&balance))
	if balance != 90 {
		t.Fatal(balance)
	}
	if _, e = CommitMoves(ctx, tx, c, g, v, moves); !errors.Is(e, ErrConflict) {
		t.Fatal("stale move succeeded", e)
	}
	if e = Bootstrap(ctx, tx, c, s); !errors.Is(e, ErrInvalid) {
		t.Fatal("reset allowed", e)
	}
}
