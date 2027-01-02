package engine

import (
	"context"
	"github.com/kagom-project/core/internal/collections"
	"path/filepath"
	"reflect"
	"testing"
)

func TestVersionSixItemHistoryMigration(t *testing.T) {
	ctx := context.Background()
	d := itemDefinition(t)
	path := filepath.Join(t.TempDir(), "game.db")
	s, e := OpenConfiguredSQLite(ctx, path, d)
	if e != nil {
		t.Fatal(e)
	}
	typ := d.Runtime.PlayerActorTypes[0]
	if _, e = s.CreateActor(ctx, "actor-migrate", typ, d.Revision); e != nil {
		t.Fatal(e)
	}
	get := func(s *SQLiteStore) collections.State {
		t.Helper()
		var out collections.State
		e := s.transact(ctx, func(tx stateTx) error {
			_, x, err := tx.(*sqliteTx).actorItemState(d, "actor-migrate", typ)
			out = x
			return err
		})
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	before := get(s)
	if _, e = s.db.Exec("ALTER TABLE item_instances DROP COLUMN attributes_json; DROP TABLE item_instance_ids; PRAGMA user_version=6"); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenConfiguredSQLite(ctx, path, d)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if !reflect.DeepEqual(before, get(s)) {
		t.Fatal("migration changed inventory")
	}
	var version, history, instances int
	if e = s.db.QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != 8 {
		t.Fatal(version, e)
	}
	if e = s.db.QueryRow("SELECT count(*) FROM item_instance_ids").Scan(&history); e != nil {
		t.Fatal(e)
	}
	if e = s.db.QueryRow("SELECT count(*) FROM item_instances").Scan(&instances); e != nil || history != instances {
		t.Fatal(history, instances, e)
	}
}
