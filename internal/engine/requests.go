package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kagom-project/addons-sdk/actioninput"
)

var (
	ErrRequestCapacity = errors.New("too many unresolved requests")
	ErrSchemaChanged   = errors.New("retry requires a new requestId after schema change")
	ErrAttemptFenced   = errors.New("execution attempt no longer owns request")
)

type PlayerInput struct {
	RecoveryEpoch                string
	RequestID, ActionID, ActorID string
	Parameters                   json.RawMessage
}
type InputSchema struct {
	Profile string
	JSON    []byte
}
type RequestState string

const (
	RequestProcessing  RequestState = "PROCESSING"
	RequestRetryable   RequestState = "RETRYABLE"
	RequestCommitted   RequestState = "COMMITTED"
	RequestRejected    RequestState = "REJECTED"
	RequestUnavailable RequestState = "UNAVAILABLE"
)

type RequestView struct {
	State       RequestState    `json:"state"`
	ExecutionID string          `json:"executionId,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
}
type Claim struct {
	ExecutionID, Token, Instance, AccountID, RequestID string
	Parameters                                         json.RawMessage
}
type Requests struct {
	store     *SQLiteStore
	instance  string
	now       func() time.Time
	Retention time.Duration
}

// StartRequests is called ONCE per Core boot. It fences older Core attempts
// before classifying their processing requests as explicitly retryable.
// It never invokes an addon or automatically evaluates a pending Action.
func StartRequests(ctx context.Context, store *SQLiteStore) (*Requests, error) {
	if store == nil || store.definition == nil {
		return nil, fmt.Errorf("configured SQLite store required")
	}
	r := &Requests{store: store, instance: rand.Text() + rand.Text(), now: time.Now, Retention: time.Hour}
	err := store.transact(ctx, func(state stateTx) error {
		t := state.(*sqliteTx)
		_, err := t.tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS player_runtime(singleton INTEGER PRIMARY KEY CHECK(singleton=1),schema_version INTEGER NOT NULL,instance TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS player_executions(id TEXT PRIMARY KEY,account_id TEXT NOT NULL,action_id TEXT NOT NULL,actor_id TEXT NOT NULL,schema_profile TEXT NOT NULL,schema_json BLOB NOT NULL,normalization TEXT NOT NULL,canonical BLOB NOT NULL,fingerprint BLOB NOT NULL,status TEXT NOT NULL CHECK(status IN ('PROCESSING','RETRYABLE','COMMITTED','REJECTED')),instance TEXT NOT NULL,attempt_token TEXT NOT NULL,result_json BLOB,committed_at INTEGER,retention_seconds INTEGER,expires_at INTEGER);
CREATE TABLE IF NOT EXISTS player_requests(account_id TEXT NOT NULL,request_id TEXT NOT NULL,execution_id TEXT NOT NULL REFERENCES player_executions(id),PRIMARY KEY(account_id,request_id));
CREATE INDEX IF NOT EXISTS player_execution_status ON player_executions(status,account_id);
CREATE TRIGGER IF NOT EXISTS player_result_immutable BEFORE UPDATE ON player_executions WHEN OLD.status IN ('COMMITTED','REJECTED') BEGIN SELECT RAISE(ABORT,'immutable committed execution'); END;
CREATE TRIGGER IF NOT EXISTS player_execution_no_delete BEFORE DELETE ON player_executions BEGIN SELECT RAISE(ABORT,'execution is long-term history'); END;`)
		if err != nil {
			return err
		}
		var version int
		err = t.tx.QueryRowContext(ctx, "SELECT schema_version FROM player_runtime WHERE singleton=1").Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && version != 1 {
			return fmt.Errorf("unsupported player request schema")
		}
		if _, err = t.tx.ExecContext(ctx, "INSERT INTO player_runtime VALUES(1,1,?) ON CONFLICT(singleton) DO UPDATE SET instance=excluded.instance", r.instance); err != nil {
			return err
		}
		_, err = t.tx.ExecContext(ctx, "UPDATE player_executions SET status='RETRYABLE',attempt_token='',instance=? WHERE status='PROCESSING'", r.instance)
		return err
	})
	return r, err
}

type storedExecution struct {
	id, account, action, actor, profile, normalization, status, instance, attempt string
	schema, canonical, fingerprint, result                                        []byte
	expires                                                                       sql.NullInt64
}

func loadExecution(ctx context.Context, tx *sql.Tx, account, request string) (*storedExecution, error) {
	var e storedExecution
	err := tx.QueryRowContext(ctx, `SELECT e.id,e.account_id,e.action_id,e.actor_id,e.schema_profile,e.schema_json,e.normalization,e.canonical,e.fingerprint,e.status,e.instance,e.attempt_token,e.result_json,e.expires_at FROM player_requests r JOIN player_executions e ON e.id=r.execution_id WHERE r.account_id=? AND r.request_id=?`, account, request).Scan(&e.id, &e.account, &e.action, &e.actor, &e.profile, &e.schema, &e.normalization, &e.canonical, &e.fingerprint, &e.status, &e.instance, &e.attempt, &e.result, &e.expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}
func canonicalInput(input PlayerInput, schema InputSchema) ([]byte, []byte, error) {
	s, err := actioninput.Compile(schema.Profile, schema.JSON)
	if err != nil {
		return nil, nil, err
	}
	parameters, err := s.Normalize(input.Parameters)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(struct {
		ActionID   string          `json:"actionId"`
		ActorID    string          `json:"actorId"`
		Parameters json.RawMessage `json:"parameters"`
	}{input.ActionID, input.ActorID, parameters})
	return raw, parameters, err
}
func canonicalSchema(raw []byte) ([]byte, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
func (r *Requests) active(ctx context.Context, tx *sql.Tx) error {
	var instance string
	if err := tx.QueryRowContext(ctx, "SELECT instance FROM player_runtime WHERE singleton=1").Scan(&instance); err != nil {
		return err
	}
	if instance != r.instance {
		return ErrAttemptFenced
	}
	return nil
}

// Acquire first checks the existing account/key and its original schema. The
// current schema is consulted only for new execution or an explicit retry.
// A nil claim means a saved result/PROCESSING response, never a new evaluation.
func (r *Requests) Acquire(ctx context.Context, account string, input PlayerInput, current *InputSchema) (*Claim, RequestView, error) {
	if account == "" || len(account) > 128 || input.RequestID == "" || len(input.RequestID) > 128 || input.ActionID == "" || len(input.ActionID) > 128 || input.ActorID == "" || len(input.ActorID) > 128 || len(input.Parameters) > actioninput.MaxPayload {
		return nil, RequestView{}, ErrInvalid
	}
	var claim *Claim
	var view RequestView
	err := r.store.transact(ctx, func(state stateTx) error {
		t := state.(*sqliteTx)
		if err := r.active(ctx, t.tx); err != nil {
			return err
		}
		saved, err := loadExecution(ctx, t.tx, account, input.RequestID)
		if err != nil {
			return err
		}
		if saved != nil && saved.expires.Valid && saved.expires.Int64 <= r.now().Unix() {
			// Expire ONLY the key mapping. Mutation/Event history retains the
			// old execution ID and result; unresolved work has no such expiry.
			if _, err = t.tx.ExecContext(ctx, "DELETE FROM player_requests WHERE account_id=? AND request_id=?", account, input.RequestID); err != nil {
				return err
			}
			saved = nil
		}
		var canonical, parameters []byte
		if saved != nil {
			if saved.normalization != "action-input.v1" {
				return fmt.Errorf("stored normalization unavailable")
			}
			if _, err := actioninput.Compile(saved.profile, saved.schema); err != nil {
				return fmt.Errorf("stored schema unavailable")
			}
			canonical, parameters, err = canonicalInput(input, InputSchema{Profile: saved.profile, JSON: saved.schema})
			if err != nil {
				return ErrRequestReuse
			}
			fingerprint := sha256.Sum256(canonical)
			if string(saved.canonical) != string(canonical) || string(saved.fingerprint) != string(fingerprint[:]) {
				return ErrRequestReuse
			}
			view = RequestView{State: RequestState(saved.status), ExecutionID: saved.id, Result: append([]byte(nil), saved.result...)}
			if view.State != RequestRetryable {
				return nil
			}
			if current == nil {
				return ErrSchemaChanged
			}
			if _, err := actioninput.Compile(current.Profile, current.JSON); err != nil {
				return ErrInvalid
			}
			oldSchema, err := canonicalSchema(saved.schema)
			if err != nil {
				return err
			}
			newSchema, err := canonicalSchema(current.JSON)
			if err != nil {
				return err
			}
			if saved.profile != current.Profile || string(oldSchema) != string(newSchema) {
				return ErrSchemaChanged
			}
		} else {
			if current == nil {
				return ErrInvalid
			}
			canonical, parameters, err = canonicalInput(input, *current)
			if err != nil {
				return ErrInvalid
			}
			var pending, allPending int
			if err = t.tx.QueryRowContext(ctx, "SELECT count(*) FROM player_executions WHERE account_id=? AND status IN ('PROCESSING','RETRYABLE')", account).Scan(&pending); err != nil {
				return err
			}
			if err = t.tx.QueryRowContext(ctx, "SELECT count(*) FROM player_executions WHERE status IN ('PROCESSING','RETRYABLE')").Scan(&allPending); err != nil {
				return err
			}
			if pending >= 32 || allPending >= 512 {
				return ErrRequestCapacity
			}
		}
		claim = &Claim{ExecutionID: "execution-" + rand.Text(), Token: rand.Text() + rand.Text(), Instance: r.instance, AccountID: account, RequestID: input.RequestID, Parameters: append([]byte(nil), parameters...)}
		if saved != nil {
			claim.ExecutionID = saved.id
			if _, err = t.tx.ExecContext(ctx, "UPDATE player_executions SET status='PROCESSING',instance=?,attempt_token=? WHERE id=?", r.instance, claim.Token, saved.id); err != nil {
				return err
			}
		} else {
			fingerprint := sha256.Sum256(canonical)
			if _, err = t.tx.ExecContext(ctx, `INSERT INTO player_executions(id,account_id,action_id,actor_id,schema_profile,schema_json,normalization,canonical,fingerprint,status,instance,attempt_token) VALUES(?,?,?,?,?,?,'action-input.v1',?,?,'PROCESSING',?,?)`, claim.ExecutionID, account, input.ActionID, input.ActorID, current.Profile, current.JSON, canonical, fingerprint[:], r.instance, claim.Token); err != nil {
				return err
			}
			if _, err = t.tx.ExecContext(ctx, "INSERT INTO player_requests VALUES(?,?,?)", account, input.RequestID, claim.ExecutionID); err != nil {
				return err
			}
		}
		view = RequestView{State: RequestProcessing, ExecutionID: claim.ExecutionID}
		return nil
	})
	if err != nil {
		return nil, RequestView{}, err
	}
	return claim, view, nil
}

func (r *Requests) Lookup(ctx context.Context, account string, input PlayerInput) (RequestView, error) {
	var view = RequestView{State: RequestUnavailable}
	err := r.store.transact(ctx, func(state stateTx) error {
		t := state.(*sqliteTx)
		saved, err := loadExecution(ctx, t.tx, account, input.RequestID)
		if err != nil {
			return err
		}
		if saved == nil || (saved.expires.Valid && saved.expires.Int64 <= r.now().Unix()) {
			return nil
		}
		if saved.normalization != "action-input.v1" {
			return fmt.Errorf("stored normalization unavailable")
		}
		if _, err := actioninput.Compile(saved.profile, saved.schema); err != nil {
			return fmt.Errorf("stored schema unavailable")
		}
		canonical, _, err := canonicalInput(input, InputSchema{Profile: saved.profile, JSON: saved.schema})
		if err != nil || string(canonical) != string(saved.canonical) {
			return ErrRequestReuse
		}
		view = RequestView{State: RequestState(saved.status), ExecutionID: saved.id, Result: append([]byte(nil), saved.result...)}
		return nil
	})
	return view, err
}

func (r *Requests) checkClaim(t *sqliteTx, c *Claim) error {
	if c == nil || c.Instance != r.instance {
		return ErrAttemptFenced
	}
	if err := r.active(t.ctx, t.tx); err != nil {
		return err
	}
	var status, instance, token, account string
	if err := t.tx.QueryRowContext(t.ctx, "SELECT status,instance,attempt_token,account_id FROM player_executions WHERE id=?", c.ExecutionID).Scan(&status, &instance, &token, &account); err != nil {
		return err
	}
	if status != "PROCESSING" || instance != r.instance || token != c.Token || account != c.AccountID {
		return ErrAttemptFenced
	}
	return nil
}

// commitClaim MUST run inside the same game transaction as Actor, Mutation and
// Outbox writes. Result is already a Core-constructed safe public projection.
func (r *Requests) commitClaim(t *sqliteTx, c *Claim, status RequestState, result json.RawMessage) error {
	if status != RequestCommitted && status != RequestRejected {
		return ErrInvalid
	}
	if len(result) > actioninput.MaxPayload || !json.Valid(result) || r.Retention < time.Second || r.Retention > 24*time.Hour {
		return ErrInvalid
	}
	if err := r.checkClaim(t, c); err != nil {
		return err
	}
	now := r.now().Unix()
	retention := int64(r.Retention / time.Second)
	_, err := t.tx.ExecContext(t.ctx, "UPDATE player_executions SET status=?,result_json=?,committed_at=?,retention_seconds=?,expires_at=? WHERE id=?", string(status), []byte(result), now, retention, now+retention, c.ExecutionID)
	return err
}

func (r *Requests) Retryable(ctx context.Context, c *Claim) error {
	return r.store.transact(ctx, func(state stateTx) error {
		t := state.(*sqliteTx)
		if err := r.checkClaim(t, c); err != nil {
			return err
		}
		_, err := t.tx.ExecContext(ctx, "UPDATE player_executions SET status='RETRYABLE',attempt_token='' WHERE id=?", c.ExecutionID)
		return err
	})
}
