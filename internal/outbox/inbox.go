package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/kagom-project/core/internal/engine"
	_ "modernc.org/sqlite"
)

var ErrEventCollision = errors.New("eventId reused with different content")

// Inbox is a local durable test receiver. Receipts represent the receiver's
// transactional effect; there are no external notifications or network calls.
type Inbox struct{ db *sql.DB }
type InboxCounts struct{ Events, Receipts int }

func OpenInbox(ctx context.Context, path string) (*Inbox, error) {
	if path == "" {
		return nil, errors.New("inbox path required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(absolute)
	if filepath.VolumeName(absolute) != "" && !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath}
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// A separate receiver database contains only the inbox and its receipt ledger.
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS inbox_events(event_id TEXT PRIMARY KEY,request_id TEXT NOT NULL,ordinal INTEGER NOT NULL,type TEXT NOT NULL,payload_json BLOB NOT NULL CHECK(json_valid(payload_json))); CREATE TABLE IF NOT EXISTS receipts(event_id TEXT PRIMARY KEY REFERENCES inbox_events(event_id),received_at INTEGER NOT NULL);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Inbox{db}, nil
}
func (s *Inbox) Close() error { return s.db.Close() }
func (s *Inbox) Send(ctx context.Context, d engine.Delivery) error {
	if d.EventID == "" || d.RequestID == "" || d.Type == "" || !json.Valid(d.Payload) {
		return errors.New("invalid delivery envelope")
	}
	canonical, err := canonicalPayload(d.Payload)
	if err != nil {
		return err
	}
	d.Payload = canonical
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "INSERT INTO inbox_events(event_id,request_id,ordinal,type,payload_json) VALUES(?,?,?,?,?) ON CONFLICT(event_id) DO NOTHING", d.EventID, d.RequestID, d.Ordinal, d.Type, []byte(d.Payload))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var request, eventType string
		var ordinal int
		var payload []byte
		if err := tx.QueryRowContext(ctx, "SELECT request_id,ordinal,type,payload_json FROM inbox_events WHERE event_id=?", d.EventID).Scan(&request, &ordinal, &eventType, &payload); err != nil {
			return err
		}
		stored, err := canonicalPayload(payload)
		if err != nil {
			return err
		}
		if request != d.RequestID || ordinal != d.Ordinal || eventType != d.Type || string(stored) != string(d.Payload) {
			return ErrEventCollision
		}
	} else {
		if _, err := tx.ExecContext(ctx, "INSERT INTO receipts(event_id,received_at) VALUES(?,?)", d.EventID, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Inbox) Counts(ctx context.Context) (InboxCounts, error) {
	var n InboxCounts
	err := s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM inbox_events),(SELECT count(*) FROM receipts)").Scan(&n.Events, &n.Receipts)
	return n, err
}
