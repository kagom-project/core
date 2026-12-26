// Package identity owns Core's current account/session/authorization records.
// Its database is operational data and must not be rolled back with game data.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrUnauthenticated = errors.New("authentication required")
	ErrForbidden       = errors.New("operation not authorized")
	ErrPending         = errors.New("security operation pending")
	ErrConflict        = errors.New("identity operation conflict")
)

type Verified struct {
	Issuer, Subject, Nonce string
	AuthTime               time.Time
}
type Principal struct{ AccountID, SessionID, AuthEpoch, Purpose, RecoveryEpoch string }
type LoginTicket struct{ State, Nonce, Verifier string }
type Session struct {
	Token, AccountID string
	Expires          time.Time
}
type Store struct {
	mu  sync.Mutex
	db  *sql.DB
	now func() time.Time
}

func secret() string             { return rand.Text() + rand.Text() }
func digest(value string) string { h := sha256.Sum256([]byte(value)); return hex.EncodeToString(h[:]) }
func ticket(raw string) LoginTicket {
	return LoginTicket{State: raw, Nonce: digest("nonce:" + raw), Verifier: digest("pkce:" + raw)}
}
func (s *Store) Close() error { return s.db.Close() }

func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("operational database path required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, err
	}
	uri := filepath.ToSlash(absolute)
	if filepath.VolumeName(absolute) != "" {
		uri = "/" + uri
	}
	u := url.URL{Scheme: "file", Path: uri}
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {"foreign_keys(1)", "journal_mode(WAL)", "synchronous(FULL)", "busy_timeout(5000)"}}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, now: time.Now}
	err = s.transact(ctx, func(tx *sql.Tx) error {
		var gameTables int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='actors'").Scan(&gameTables); err != nil {
			return err
		}
		if gameTables != 0 {
			return fmt.Errorf("identity database must be separate from game database")
		}
		_, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS identity_metadata(singleton INTEGER PRIMARY KEY CHECK(singleton=1), schema_version INTEGER NOT NULL, security_serial INTEGER NOT NULL, recovery_epoch TEXT NOT NULL);
INSERT INTO identity_metadata SELECT 1,1,1,lower(hex(randomblob(32))) WHERE NOT EXISTS(SELECT 1 FROM identity_metadata);
CREATE TABLE IF NOT EXISTS accounts(id TEXT PRIMARY KEY,issuer TEXT NOT NULL,subject TEXT NOT NULL,auth_epoch TEXT NOT NULL,changed_serial INTEGER NOT NULL,state TEXT NOT NULL CHECK(state IN ('active','blocked')),hold_operation TEXT,UNIQUE(issuer,subject));
CREATE TABLE IF NOT EXISTS sessions(token_hash TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts(id),auth_epoch TEXT NOT NULL,purpose TEXT NOT NULL CHECK(purpose IN ('player','owner')),created_at INTEGER NOT NULL,last_seen INTEGER NOT NULL,expires_at INTEGER NOT NULL,idle_seconds INTEGER NOT NULL,revoked INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS sessions_account ON sessions(account_id);
CREATE TABLE IF NOT EXISTS login_attempts(state_hash TEXT PRIMARY KEY,issuer TEXT NOT NULL,created_serial INTEGER NOT NULL,expires_at INTEGER NOT NULL,consumed INTEGER NOT NULL DEFAULT 0,client_key TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS security_operations(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts(id),issuer TEXT NOT NULL,subject TEXT NOT NULL,kind TEXT NOT NULL,sequence INTEGER NOT NULL,status TEXT NOT NULL CHECK(status IN ('prepared','completed','cancelled')));
CREATE TABLE IF NOT EXISTS actor_grants(actor_id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts(id),epoch TEXT NOT NULL,status TEXT NOT NULL CHECK(status IN ('pending','active','revoked')),create_request TEXT NOT NULL,actor_type TEXT NOT NULL,UNIQUE(account_id,create_request));`)
		if err != nil {
			return err
		}
		cols, e := tx.QueryContext(ctx, "PRAGMA table_info(login_attempts)")
		if e != nil {
			return e
		}
		hasClient := false
		for cols.Next() {
			var cid, notnull, pk int
			var name, typ string
			var defaultValue sql.NullString
			if e = cols.Scan(&cid, &name, &typ, &notnull, &defaultValue, &pk); e != nil {
				cols.Close()
				return e
			}
			if name == "client_key" {
				hasClient = true
			}
		}
		e = cols.Err()
		cols.Close()
		if e != nil {
			return e
		}
		if !hasClient {
			if _, e = tx.ExecContext(ctx, "ALTER TABLE login_attempts ADD COLUMN client_key TEXT NOT NULL DEFAULT ''"); e != nil {
				return e
			}
		}
		if _, e = tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS login_attempts_client ON login_attempts(client_key,expires_at)"); e != nil {
			return e
		}
		var version int
		if err = tx.QueryRowContext(ctx, "SELECT schema_version FROM identity_metadata WHERE singleton=1").Scan(&version); err != nil {
			return err
		}
		if version != 1 {
			return fmt.Errorf("unsupported identity schema")
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	if err = os.Chmod(absolute, 0600); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// transact also serializes operational changes with a single Core's final game
// transaction. Callbacks must not perform network requests or invoke addons.
func (s *Store) transact(ctx context.Context, f func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) BeginLogin(ctx context.Context, issuer string) (LoginTicket, error) {
	return s.beginLogin(ctx, issuer, "")
}

// BeginLoginForClient is invoked by the HTTP boundary with a trusted client
// identifier (not request-supplied). Only its digest is persisted. The per-client
// outstanding quota protects the global ticket budget from a single source.
func (s *Store) BeginLoginForClient(ctx context.Context, issuer, client string) (LoginTicket, error) {
	if client == "" || len(client) > 128 {
		return LoginTicket{}, ErrUnauthenticated
	}
	return s.beginLogin(ctx, issuer, digest("client:"+client))
}
func (s *Store) beginLogin(ctx context.Context, issuer, clientKey string) (LoginTicket, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme == "" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || len(issuer) > 2048 {
		return LoginTicket{}, ErrUnauthenticated
	}
	t := ticket(secret())
	err = s.transact(ctx, func(tx *sql.Tx) error {
		// Expired challenges carry no execution/result history and can be removed.
		if _, err := tx.ExecContext(ctx, "DELETE FROM login_attempts WHERE expires_at<=? OR consumed=1", s.now().Unix()); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM login_attempts").Scan(&count); err != nil {
			return err
		}
		if count >= 1024 {
			return ErrPending
		}
		if clientKey != "" {
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM login_attempts WHERE client_key=?", clientKey).Scan(&count); err != nil {
				return err
			}
			if count >= 8 {
				return ErrPending
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO login_attempts(state_hash,issuer,created_serial,expires_at,consumed,client_key) SELECT ?,?,security_serial,?,0,? FROM identity_metadata WHERE singleton=1", digest(t.State), issuer, s.now().Add(5*time.Minute).Unix(), clientKey)
		return err
	})
	return t, err
}
func (s *Store) CancelLogin(ctx context.Context, state string) error {
	if len(state) != 52 {
		return ErrUnauthenticated
	}
	return s.transact(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "DELETE FROM login_attempts WHERE state_hash=?", digest(state))
		return e
	})
}

// LoginContext is used by the OIDC callback after matching its browser cookie.
// A missing/expired ticket is not turned into an implicit new login.
func (s *Store) LoginContext(ctx context.Context, state string) (LoginTicket, error) {
	if len(state) != 52 {
		return LoginTicket{}, ErrUnauthenticated
	}
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var expires int64
		var consumed int
		err := tx.QueryRowContext(ctx, "SELECT expires_at,consumed FROM login_attempts WHERE state_hash=?", digest(state)).Scan(&expires, &consumed)
		if err != nil || consumed != 0 || expires <= s.now().Unix() {
			return ErrUnauthenticated
		}
		return nil
	})
	return ticket(state), err
}

// ReserveVerifiedAccount is used only by trusted authentication adapters after
// a verified enrollment or recovery ceremony. It issues no session, actor or
// game permission. Reserving before the initial callback permits revocation and
// fencing even when that callback did not complete.
func (s *Store) ReserveVerifiedAccount(ctx context.Context, issuer, subject string) (string, error) {
	if issuer == "" || len(issuer) > 2048 || subject == "" || len(subject) > 256 {
		return "", ErrForbidden
	}
	var id string
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var state string
		e := tx.QueryRowContext(ctx, "SELECT id,state FROM accounts WHERE issuer=? AND subject=?", issuer, subject).Scan(&id, &state)
		if e == nil {
			if state != "active" {
				return ErrForbidden
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		id = "account-" + rand.Text()
		_, e = tx.ExecContext(ctx, "INSERT INTO accounts(id,issuer,subject,auth_epoch,changed_serial,state) VALUES(?,?,?,'1',0,'active')", id, issuer, subject)
		return e
	})
	return id, err
}

// VerifiedAccountID is an adapter-only reconciliation query, never a player API.
func (s *Store) VerifiedAccountID(ctx context.Context, issuer, subject string) (string, error) {
	var id string
	e := s.db.QueryRowContext(ctx, "SELECT id FROM accounts WHERE issuer=? AND subject=?", issuer, subject).Scan(&id)
	return id, e
}

// RevokeAllBrowserSessions is required when restarting an independently
// anchored identity adapter. Previously persisted cookies/tickets are not
// resurrected after any operational database restore. Security operation
// journals and actor grants are never reset.
func (s *Store) RevokeAllBrowserSessions(ctx context.Context) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "UPDATE sessions SET revoked=1"); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "UPDATE login_attempts SET consumed=1")
		return e
	})
}

// CompleteLogin accepts only a verified identity from a trusted server adapter.
// It is not an HTTP endpoint accepting self-asserted issuer/subject claims.
func (s *Store) CompleteLogin(ctx context.Context, state string, proof Verified) (Session, error) {
	if len(state) != 52 || proof.Issuer == "" || proof.Subject == "" || len(proof.Subject) > 256 || proof.Nonce != ticket(state).Nonce {
		return Session{}, ErrUnauthenticated
	}
	out := Session{Token: secret(), Expires: s.now().Add(24 * time.Hour)}
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var issuer string
		var serial, expires int64
		var consumed int
		if err := tx.QueryRowContext(ctx, "SELECT issuer,created_serial,expires_at,consumed FROM login_attempts WHERE state_hash=?", digest(state)).Scan(&issuer, &serial, &expires, &consumed); err != nil || issuer != proof.Issuer || consumed != 0 || expires <= s.now().Unix() {
			return ErrUnauthenticated
		}
		var epoch, accountState string
		var changed int64
		var hold sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT id,auth_epoch,changed_serial,state,hold_operation FROM accounts WHERE issuer=? AND subject=?", proof.Issuer, proof.Subject).Scan(&out.AccountID, &epoch, &changed, &accountState, &hold)
		if errors.Is(err, sql.ErrNoRows) {
			out.AccountID = "account-" + rand.Text()
			epoch = "1"
			accountState = "active"
			if _, err = tx.ExecContext(ctx, "INSERT INTO accounts(id,issuer,subject,auth_epoch,changed_serial,state) VALUES(?,?,?,?,?,'active')", out.AccountID, proof.Issuer, proof.Subject, epoch, serial); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if accountState != "active" {
			return ErrForbidden
		}
		if hold.Valid {
			return ErrPending
		}
		if changed > serial {
			return ErrUnauthenticated
		}
		if _, err = tx.ExecContext(ctx, "UPDATE login_attempts SET consumed=1 WHERE state_hash=?", digest(state)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO sessions(token_hash,account_id,auth_epoch,purpose,created_at,last_seen,expires_at,idle_seconds) VALUES(?,?,?,'player',?,?,?,?)", digest(out.Token), out.AccountID, epoch, s.now().Unix(), s.now().Unix(), out.Expires.Unix(), int64(2*time.Hour/time.Second))
		return err
	})
	if err != nil {
		return Session{}, err
	}
	return out, nil
}

func (s *Store) principal(ctx context.Context, tx *sql.Tx, token, purpose string) (Principal, error) {
	if len(token) != 52 || (purpose != "player" && purpose != "owner") {
		return Principal{}, ErrUnauthenticated
	}
	p := Principal{SessionID: digest(token)}
	var sessionEpoch, state string
	var expires, lastSeen, idle int64
	var revoked int
	var hold sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT a.id,a.auth_epoch,a.state,a.hold_operation,s.auth_epoch,s.purpose,s.expires_at,s.last_seen,s.idle_seconds,s.revoked,m.recovery_epoch FROM sessions s JOIN accounts a ON a.id=s.account_id JOIN identity_metadata m ON m.singleton=1 WHERE s.token_hash=?`, p.SessionID).Scan(&p.AccountID, &p.AuthEpoch, &state, &hold, &sessionEpoch, &p.Purpose, &expires, &lastSeen, &idle, &revoked, &p.RecoveryEpoch)
	if err != nil || revoked != 0 || p.Purpose != purpose || sessionEpoch != p.AuthEpoch || expires <= s.now().Unix() || lastSeen+idle <= s.now().Unix() {
		return Principal{}, ErrUnauthenticated
	}
	if state != "active" {
		return Principal{}, ErrForbidden
	}
	if hold.Valid {
		return Principal{}, ErrPending
	}
	return p, nil
}

// WithSession is the final authorization guard. The callback may perform a
// short game transaction while revocation waits for this same Core mutex.
// Never hold it across an addon RPC or authentication-service network request.
func (s *Store) WithSession(ctx context.Context, token, purpose string, f func(Principal) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		p, err := s.principal(ctx, tx, token, purpose)
		if err != nil {
			return err
		}
		if err = f(p); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET last_seen=? WHERE token_hash=?", s.now().Unix(), p.SessionID)
		return err
	})
}
func (s *Store) Resolve(ctx context.Context, token string) (Principal, error) {
	var p Principal
	err := s.WithSession(ctx, token, "player", func(value Principal) error { p = value; return nil })
	return p, err
}
func (s *Store) Logout(ctx context.Context, token string) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		if len(token) != 52 {
			return ErrUnauthenticated
		}
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET revoked=1 WHERE token_hash=?", digest(token))
		return err
	})
}

func bump(epoch string) (string, error) {
	n, err := strconv.ParseUint(epoch, 10, 64)
	if err != nil || n == 0 || n == ^uint64(0) || strconv.FormatUint(n, 10) != epoch {
		return "", ErrConflict
	}
	return strconv.FormatUint(n+1, 10), nil
}

// PrepareChange is a trusted auth-service adapter API, not a Player operation.
// Its durable ACK is returned only after all prior sessions are revoked.
func (s *Store) PrepareChange(ctx context.Context, id, issuer, subject, kind string, sequence int64) error {
	switch kind {
	case "passkey.add", "passkey.remove", "recovery.use", "recovery.rotate", "logout.all", "account.stop":
	default:
		return ErrConflict
	}
	if id == "" || len(id) > 128 || issuer == "" || subject == "" || sequence <= 0 {
		return ErrConflict
	}
	return s.transact(ctx, func(tx *sql.Tx) error {
		var oi, osub, okind string
		var seq int64
		err := tx.QueryRowContext(ctx, "SELECT issuer,subject,kind,sequence FROM security_operations WHERE id=?", id).Scan(&oi, &osub, &okind, &seq)
		if err == nil {
			if oi != issuer || osub != subject || okind != kind || seq != sequence {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var account, epoch string
		var hold sql.NullString
		if err = tx.QueryRowContext(ctx, "SELECT id,auth_epoch,hold_operation FROM accounts WHERE issuer=? AND subject=?", issuer, subject).Scan(&account, &epoch, &hold); err != nil {
			return ErrForbidden
		}
		if hold.Valid {
			return ErrPending
		}
		var previous int64
		if err = tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM security_operations WHERE account_id=?", account).Scan(&previous); err != nil {
			return err
		}
		if sequence <= previous {
			return ErrConflict
		}
		next, err := bump(epoch)
		if err != nil {
			return err
		}
		changed, err := tx.ExecContext(ctx, "UPDATE identity_metadata SET security_serial=security_serial+1 WHERE singleton=1 AND security_serial<9223372036854775807")
		if err != nil {
			return err
		}
		count, err := changed.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrConflict
		}
		var serial int64
		if err = tx.QueryRowContext(ctx, "SELECT security_serial FROM identity_metadata WHERE singleton=1").Scan(&serial); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE accounts SET auth_epoch=?,changed_serial=?,hold_operation=? WHERE id=?", next, serial, id, account); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE sessions SET revoked=1 WHERE account_id=?", account); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO security_operations VALUES(?,?,?,?,?,?,'prepared')", id, account, issuer, subject, kind, sequence)
		return err
	})
}

// SecurityChange records the durable outcome of one Core security operation.
type SecurityChange struct {
	ID, Kind, Status string
	Sequence         int64
}

// LookupChange is for the trusted authentication adapter. It reports Core's
// record only; it does not establish the outcome of the provider's operation.
func (s *Store) LookupChange(ctx context.Context, id, issuer, subject string) (SecurityChange, error) {
	var change SecurityChange
	err := s.db.QueryRowContext(ctx,
		"SELECT id,kind,status,sequence FROM security_operations WHERE id=? AND issuer=? AND subject=?",
		id, issuer, subject).Scan(&change.ID, &change.Kind, &change.Status, &change.Sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityChange{}, ErrConflict
	}
	if err != nil {
		return SecurityChange{}, err
	}
	return change, nil
}

// FinishChange is called only after the adapter verified durable provider state
// outside our transaction. Cancelling never restores old sessions/epochs.
func (s *Store) FinishChange(ctx context.Context, id, issuer, subject string, cancelled bool) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		var account, storedIssuer, storedSubject, kind, state string
		if err := tx.QueryRowContext(ctx, "SELECT account_id,issuer,subject,kind,status FROM security_operations WHERE id=?", id).Scan(&account, &storedIssuer, &storedSubject, &kind, &state); err != nil || storedIssuer != issuer || storedSubject != subject {
			return ErrConflict
		}
		next := "completed"
		if cancelled {
			next = "cancelled"
		}
		if state != "prepared" {
			if state != next {
				return ErrConflict
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE security_operations SET status=? WHERE id=?", next, id); err != nil {
			return err
		}
		stop := kind == "account.stop" && !cancelled
		result, err := tx.ExecContext(ctx, "UPDATE accounts SET hold_operation=NULL,state=CASE WHEN ? THEN 'blocked' ELSE state END WHERE id=? AND hold_operation=?", stop, account, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
}
