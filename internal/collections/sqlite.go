package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
)

// InstallSchema is explicitly called by a future Core schema migration. It
// is not called on current game databases in this review slice.
func InstallSchema(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `CREATE TABLE item_collections(
 actor_id TEXT NOT NULL, collection_id TEXT NOT NULL, version TEXT NOT NULL,
 PRIMARY KEY(actor_id,collection_id));
 CREATE TABLE item_stacks(
 actor_id TEXT NOT NULL, collection_id TEXT NOT NULL, item_type TEXT NOT NULL,
 quantity INTEGER NOT NULL CHECK(quantity>0),
 PRIMARY KEY(actor_id,collection_id,item_type),
 FOREIGN KEY(actor_id,collection_id) REFERENCES item_collections(actor_id,collection_id));
 CREATE TABLE item_instances(
 instance_id TEXT PRIMARY KEY, actor_id TEXT NOT NULL, collection_id TEXT NOT NULL,
 item_type TEXT NOT NULL,
 FOREIGN KEY(actor_id,collection_id) REFERENCES item_collections(actor_id,collection_id));
 CREATE INDEX item_instances_actor ON item_instances(actor_id,collection_id);`)
	if e != nil {
		return e
	}
	if e = InstallInstanceHistory(ctx, tx); e != nil {
		return e
	}
	return InstallInstanceAttributes(ctx, tx)
}

// InstallInstanceHistory upgrades pre-lifecycle schema 6. No instances could
// be consumed before this migration. IDs remain reserved even after deletion.
func InstallInstanceHistory(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, `CREATE TABLE item_instance_ids(instance_id TEXT PRIMARY KEY);
 INSERT INTO item_instance_ids SELECT instance_id FROM item_instances;
 CREATE TRIGGER item_id_history_no_delete BEFORE DELETE ON item_instance_ids BEGIN SELECT RAISE(ABORT,'instance identity cannot be reused'); END;
 CREATE TRIGGER item_id_history_no_update BEFORE UPDATE ON item_instance_ids BEGIN SELECT RAISE(ABORT,'instance identity is immutable'); END;`)
	return e
}
func InstallInstanceAttributes(ctx context.Context, tx *sql.Tx) error {
	_, e := tx.ExecContext(ctx, "ALTER TABLE item_instances ADD COLUMN attributes_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(attributes_json))")
	return e
}
func recordNewIDs(ctx context.Context, tx *sql.Tx, before, after State) error {
	old := map[string]bool{}
	for _, v := range before {
		for id := range v.Instances {
			old[id] = true
		}
	}
	for _, v := range after {
		for id := range v.Instances {
			if !old[id] {
				if _, e := tx.ExecContext(ctx, "INSERT INTO item_instance_ids(instance_id) VALUES(?)", id); e != nil {
					return e
				}
			}
		}
	}
	return nil
}

// Bootstrap is only for an empty newly migrated ledger with a trusted catalog
// and initial state. It never resets an existing ledger.
func Bootstrap(ctx context.Context, tx *sql.Tx, c Catalog, s State) error {
	if e := c.Validate(s); e != nil {
		return e
	}
	var n int
	if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM item_collections").Scan(&n); e != nil {
		return e
	}
	if n != 0 {
		return ErrInvalid
	}
	for r, v := range s {
		if _, e := tx.ExecContext(ctx, "INSERT INTO item_collections VALUES(?,?,?)", r.ActorID, r.CollectionID, strconv.FormatUint(v.Version, 10)); e != nil {
			return e
		}
	}
	if e := recordNewIDs(ctx, tx, nil, s); e != nil {
		return e
	}
	return insertEntries(ctx, tx, s)
}

// Load returns the complete private ledger for Core validation only. An addon
// or player must never receive this unfiltered state. A later bounded query
// adapter will project selected authorized collections.
func Load(ctx context.Context, tx *sql.Tx) (State, error) { return load(ctx, tx, "") }

// LoadActor only reads the authenticated actor's own collections. Callers
// still validate against the published catalog and project scoped entries.
func LoadActor(ctx context.Context, tx *sql.Tx, actor string) (State, error) {
	if !validID(actor) {
		return nil, ErrInvalid
	}
	return load(ctx, tx, actor)
}
func load(ctx context.Context, tx *sql.Tx, actor string) (State, error) {
	query := func(sqlText string) (*sql.Rows, error) {
		if actor != "" {
			return tx.QueryContext(ctx, sqlText+" WHERE actor_id=?", actor)
		}
		return tx.QueryContext(ctx, sqlText)
	}
	s := State{}
	rows, e := query("SELECT actor_id,collection_id,version FROM item_collections")
	if e != nil {
		return nil, e
	}
	for rows.Next() {
		var r Ref
		var raw string
		if e = rows.Scan(&r.ActorID, &r.CollectionID, &raw); e != nil {
			rows.Close()
			return nil, e
		}
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || v == 0 || strconv.FormatUint(v, 10) != raw {
			rows.Close()
			return nil, ErrInvalid
		}
		s[r] = Collection{Version: v, Stacks: map[string]int64{}, Instances: map[string]string{}}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	rows, e = query("SELECT actor_id,collection_id,item_type,quantity FROM item_stacks")
	if e != nil {
		return nil, e
	}
	for rows.Next() {
		var r Ref
		var typ string
		var quantity int64
		if e = rows.Scan(&r.ActorID, &r.CollectionID, &typ, &quantity); e != nil {
			rows.Close()
			return nil, e
		}
		v, exists := s[r]
		if !exists {
			rows.Close()
			return nil, ErrInvalid
		}
		v.Stacks[typ] = quantity
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	rows, e = query("SELECT actor_id,collection_id,instance_id,item_type,attributes_json FROM item_instances")
	if e != nil {
		return nil, e
	}
	for rows.Next() {
		var r Ref
		var id, typ, raw string
		if e = rows.Scan(&r.ActorID, &r.CollectionID, &id, &typ, &raw); e != nil {
			rows.Close()
			return nil, e
		}
		v, exists := s[r]
		if !exists {
			rows.Close()
			return nil, ErrInvalid
		}
		v.Instances[id] = typ
		var attrs map[string]int64
		if e = json.Unmarshal([]byte(raw), &attrs); e != nil || attrs == nil {
			rows.Close()
			return nil, ErrInvalid
		}
		v.SetAttributes(id, attrs)
		s[r] = v
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	return s, nil
}

// CreateActor initializes a single new actor. Its caller must own the same
// transaction as creation of the actor profile. Existing collections cannot
// be reset or appended to.
func CreateActor(ctx context.Context, tx *sql.Tx, c Catalog, s State, actor string) error {
	if !validID(actor) {
		return ErrInvalid
	}
	if e := c.Validate(s); e != nil {
		return e
	}
	for r := range s {
		if r.ActorID != actor {
			return ErrInvalid
		}
	}
	var n int
	if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM item_collections WHERE actor_id=?", actor).Scan(&n); e != nil {
		return e
	}
	if n != 0 {
		return ErrInvalid
	}
	for r, v := range s {
		if _, e := tx.ExecContext(ctx, "INSERT INTO item_collections VALUES(?,?,?)", r.ActorID, r.CollectionID, strconv.FormatUint(v.Version, 10)); e != nil {
			return e
		}
	}
	if e := recordNewIDs(ctx, tx, nil, s); e != nil {
		return e
	}
	return insertEntries(ctx, tx, s)
}
func insertEntries(ctx context.Context, tx *sql.Tx, s State) error {
	for r, v := range s {
		for id, n := range v.Stacks {
			if _, e := tx.ExecContext(ctx, "INSERT INTO item_stacks VALUES(?,?,?,?)", r.ActorID, r.CollectionID, id, n); e != nil {
				return e
			}
		}
		for id, typ := range v.Instances {
			attrs := v.Attributes[id]
			if attrs == nil {
				attrs = map[string]int64{}
			}
			raw, e := json.Marshal(attrs)
			if e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO item_instances(instance_id,actor_id,collection_id,item_type,attributes_json) VALUES(?,?,?,?,?)", id, r.ActorID, r.CollectionID, typ, string(raw)); e != nil {
				return e
			}
		}
	}
	return nil
}

// CommitMoves participates in a caller-owned SQLite write transaction. The
// caller must commit the request log, item state, actor stats and outbox in
// that same transaction and roll it back on any failure. The savepoint also
// prevents a partially applied move from surviving a failed item adapter call.
func CommitMoves(ctx context.Context, tx *sql.Tx, c Catalog, scope Scope, expected map[Ref]uint64, moves []Move) (out State, err error) {
	return commitEffects(ctx, tx, c, scope, expected, moves, nil, nil, nil, "")
}

// CommitActorMoves is the owner-only execution path. It validates the actor's
// complete local state; global instance identity is enforced by the SQL key.
func CommitActorMoves(ctx context.Context, tx *sql.Tx, c Catalog, scope Scope, expected map[Ref]uint64, moves []Move, actor string) (State, error) {
	if !validID(actor) {
		return nil, ErrInvalid
	}
	for r := range c.Limits {
		if r.ActorID != actor {
			return nil, ErrForbidden
		}
	}
	return commitEffects(ctx, tx, c, scope, expected, moves, nil, nil, nil, actor)
}
func CommitActorEffects(ctx context.Context, tx *sql.Tx, c Catalog, scope Scope, expected map[Ref]uint64, moves []Move, creates []Create, consumes []Consume, allocate func() string, actor string, updates ...AdjustAttribute) (State, error) {
	if !validID(actor) {
		return nil, ErrInvalid
	}
	for r := range c.Limits {
		if r.ActorID != actor {
			return nil, ErrForbidden
		}
	}
	return commitEffects(ctx, tx, c, scope, expected, moves, creates, consumes, allocate, actor, updates...)
}
func commitEffects(ctx context.Context, tx *sql.Tx, c Catalog, scope Scope, expected map[Ref]uint64, moves []Move, creates []Create, consumes []Consume, allocate func() string, actor string, updates ...AdjustAttribute) (out State, err error) {
	before, e := load(ctx, tx, actor)
	if e != nil {
		return nil, e
	}
	next, e := c.ApplyEffects(before, scope, expected, moves, creates, consumes, allocate, updates...)
	if e != nil {
		return nil, e
	}
	changed := State{}
	for r, v := range next {
		if v.Version != before[r].Version {
			changed[r] = v
		}
	}
	if _, e = tx.ExecContext(ctx, "SAVEPOINT kagom_item_moves"); e != nil {
		return nil, e
	}
	defer func() {
		if err != nil {
			// Rollback must still be attempted if the request context was canceled.
			if _, e := tx.ExecContext(context.Background(), "ROLLBACK TO kagom_item_moves"); e != nil {
				err = fmt.Errorf("item rollback failed; abort transaction: %w", e)
			}
			_, _ = tx.ExecContext(context.Background(), "RELEASE kagom_item_moves")
		}
	}()
	if e = recordNewIDs(ctx, tx, before, next); e != nil {
		return nil, e
	}
	for r, v := range changed {
		result, e := tx.ExecContext(ctx, "UPDATE item_collections SET version=? WHERE actor_id=? AND collection_id=? AND version=?", strconv.FormatUint(v.Version, 10), r.ActorID, r.CollectionID, strconv.FormatUint(before[r].Version, 10))
		if e != nil {
			return nil, e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return nil, e
		}
		if n != 1 {
			return nil, ErrConflict
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM item_stacks WHERE actor_id=? AND collection_id=?", r.ActorID, r.CollectionID); e != nil {
			return nil, e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM item_instances WHERE actor_id=? AND collection_id=?", r.ActorID, r.CollectionID); e != nil {
			return nil, e
		}
	}
	if e = insertEntries(ctx, tx, changed); e != nil {
		return nil, e
	}
	if _, e = tx.ExecContext(ctx, "RELEASE kagom_item_moves"); e != nil {
		return nil, e
	}
	return next, nil
}
