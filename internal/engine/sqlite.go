package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"

	pb "game-platform-poc/protocol/gen/addonv1"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

// SQLiteStore owns a single connection. Separate stores sharing a file serialize
// their commit checks with BEGIN IMMEDIATE, not a process-local mutex.
type SQLiteStore struct{ db *sql.DB }
type sqliteTx struct {
	ctx context.Context
	tx  *sql.Tx
}

func OpenSQLite(ctx context.Context, path string, initial []Actor) (*SQLiteStore, error) {
	if path == "" {
		return nil, errors.New("database path required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &SQLiteStore{db: db}
	err = s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		var version int
		if err := t.tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version == 2 {
			return nil
		}
		if version != 0 && version != 1 {
			return fmt.Errorf("unsupported database schema: %d", version)
		}
		if version == 0 {
			const schema = `
CREATE TABLE actors (actor_id TEXT PRIMARY KEY, version TEXT NOT NULL, stats_json BLOB NOT NULL CHECK(json_valid(stats_json)));
CREATE TABLE action_results (request_id TEXT PRIMARY KEY, fingerprint BLOB NOT NULL CHECK(length(fingerprint)=32), result_json BLOB NOT NULL CHECK(json_valid(result_json)));
CREATE TABLE mutations (request_id TEXT NOT NULL REFERENCES action_results(request_id), ordinal INTEGER NOT NULL, operation BLOB NOT NULL, PRIMARY KEY(request_id,ordinal));
CREATE TABLE outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT NOT NULL REFERENCES action_results(request_id), ordinal INTEGER NOT NULL, type TEXT NOT NULL, payload_json BLOB NOT NULL CHECK(json_valid(payload_json)), UNIQUE(request_id,ordinal));
PRAGMA user_version=1;`
			if _, err := t.tx.ExecContext(ctx, schema); err != nil {
				return err
			}
			for _, a := range initial {
				if err := tx.putActor(a); err != nil {
					return err
				}
			}
		}
		// Existing v1 events become pending without changing their IDs or data.
		const migration = `
ALTER TABLE outbox ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN next_attempt_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN lease_token TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox ADD COLUMN lease_until INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN delivered_at INTEGER;
ALTER TABLE outbox ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
CREATE INDEX outbox_pending ON outbox(delivered_at,next_attempt_at,lease_until,id);
CREATE TABLE outbox_metadata(singleton INTEGER PRIMARY KEY CHECK(singleton=1),publisher_id TEXT NOT NULL UNIQUE);
PRAGMA user_version=2;`
		if _, err := t.tx.ExecContext(ctx, migration); err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(ctx, "INSERT INTO outbox_metadata(singleton,publisher_id) VALUES(1,?)", rand.Text()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *SQLiteStore) Close() error { return s.db.Close() }
func (s *SQLiteStore) transact(ctx context.Context, f func(stateTx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(&sqliteTx{ctx, tx}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
func (t *sqliteTx) actors() (map[string]Actor, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT actor_id,version,stats_json FROM actors")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Actor{}
	for rows.Next() {
		var a Actor
		var version string
		var stats []byte
		if err := rows.Scan(&a.ID, &version, &stats); err != nil {
			return nil, err
		}
		a.Version, err = strconv.ParseUint(version, 10, 64)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(stats, &a.Stats); err != nil {
			return nil, err
		}
		out[a.ID] = a
	}
	return out, rows.Err()
}
func (t *sqliteTx) lookup(id string) (*record, error) {
	var fingerprint, raw []byte
	err := t.tx.QueryRowContext(t.ctx, "SELECT fingerprint,result_json FROM action_results WHERE request_id=?", id).Scan(&fingerprint, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(fingerprint) != 32 {
		return nil, errors.New("invalid stored fingerprint")
	}
	var r record
	copy(r.fingerprint[:], fingerprint)
	if err := json.Unmarshal(raw, &r.result); err != nil {
		return nil, err
	}
	return &r, nil
}
func (t *sqliteTx) putActor(a Actor) error {
	raw, err := json.Marshal(a.Stats)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "INSERT INTO actors(actor_id,version,stats_json) VALUES(?,?,?) ON CONFLICT(actor_id) DO UPDATE SET version=excluded.version,stats_json=excluded.stats_json", a.ID, strconv.FormatUint(a.Version, 10), raw)
	return err
}
func (t *sqliteTx) putRecord(id string, r record) error {
	raw, err := json.Marshal(r.result)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "INSERT INTO action_results(request_id,fingerprint,result_json) VALUES(?,?,?)", id, r.fingerprint[:], raw)
	return err
}
func (t *sqliteTx) appendMutation(id string, ordinal int, m *pb.Mutation) error {
	raw, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "INSERT INTO mutations(request_id,ordinal,operation) VALUES(?,?,?)", id, ordinal, raw)
	return err
}
func (t *sqliteTx) appendEvent(id string, ordinal int, e *pb.EventIntent) error {
	_, err := t.tx.ExecContext(t.ctx, "INSERT INTO outbox(request_id,ordinal,type,payload_json) VALUES(?,?,?,?)", id, ordinal, e.Type, e.PayloadJson)
	return err
}
func (t *sqliteTx) counts() (Counts, error) {
	var n Counts
	err := t.tx.QueryRowContext(t.ctx, "SELECT (SELECT count(*) FROM action_results),(SELECT count(*) FROM mutations),(SELECT count(*) FROM outbox)").Scan(&n.Results, &n.Mutations, &n.Outbox)
	return n, err
}
