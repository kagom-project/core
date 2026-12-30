package passkey

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	wa "github.com/go-webauthn/webauthn/webauthn"
	"github.com/kagom-project/core/internal/identity"
)

type credentialRecord struct {
	Subject, Account, Name, RecoveryHash string
	CredentialID, PublicKey              []byte
}
type anchorState struct{ Current, Before, After, Operation, Subject, Account, Kind string }
type journalRecord struct {
	Subject, Account, Operation, Stage, Kind string
	Sequence                                 int64
}

func (a *Adapter) records(ctx context.Context) ([]credentialRecord, error) {
	rows, e := a.db.QueryContext(ctx, "SELECT subject,account_id,name,recovery_hash,credential_id,credential FROM users ORDER BY subject")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []credentialRecord{}
	for rows.Next() {
		var r credentialRecord
		var raw []byte
		var c wa.Credential
		if e = rows.Scan(&r.Subject, &r.Account, &r.Name, &r.RecoveryHash, &r.CredentialID, &raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &c); e != nil {
			return nil, e
		}
		r.PublicKey = c.PublicKey
		out = append(out, r)
	}
	return out, rows.Err()
}
func recordHash(rows []credentialRecord) string {
	sort.Slice(rows, func(i, j int) bool { return rows[i].Subject < rows[j].Subject })
	raw, _ := json.Marshal(rows)
	return hash(string(raw))
}
func (a *Adapter) digest(ctx context.Context) (string, error) {
	r, e := a.records(ctx)
	if e != nil {
		return "", e
	}
	return recordHash(r), nil
}
func (a *Adapter) readAnchor() (anchorState, error) {
	var s anchorState
	b, e := os.ReadFile(a.anchorPath)
	if e != nil {
		return s, e
	}
	if len(b) > 4096 || json.Unmarshal(b, &s) != nil {
		return s, errors.New("invalid credential anchor")
	}
	if s.Operation == "" {
		if len(s.Current) != 64 {
			return s, errors.New("invalid stable anchor")
		}
	} else if len(s.Before) != 64 || len(s.After) != 64 || s.Subject == "" || s.Account == "" || (s.Kind != "register" && s.Kind != "recover" && s.Kind != "rotate") {
		return s, errors.New("invalid pending anchor")
	}
	return s, nil
}
func (a *Adapter) writeAnchor(s anchorState) error {
	if e := os.MkdirAll(filepath.Dir(a.anchorPath), 0700); e != nil {
		return e
	}
	p, e := os.CreateTemp(filepath.Dir(a.anchorPath), ".passkey-anchor-")
	if e != nil {
		return e
	}
	name := p.Name()
	defer os.Remove(name)
	b, e := json.Marshal(s)
	if e == nil {
		_, e = p.Write(b)
	}
	if e == nil {
		e = p.Sync()
	}
	if closeErr := p.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = os.Rename(name, a.anchorPath); e != nil {
		return e
	}
	if runtime.GOOS != "windows" {
		d, e := os.Open(filepath.Dir(a.anchorPath))
		if e != nil {
			return e
		}
		defer d.Close()
		return d.Sync()
	}
	return nil
}
func (a *Adapter) beginAnchor(ctx context.Context, op, kind string, next credentialRecord) error {
	prior, e := a.readAnchor()
	if e != nil || prior.Operation != "" {
		return errors.New("credential anchor unavailable")
	}
	rows, e := a.records(ctx)
	if e != nil {
		return e
	}
	before := recordHash(rows)
	if before != prior.Current {
		return errors.New("credential rollback")
	}
	found := false
	for i, r := range rows {
		if r.Subject == next.Subject {
			if kind != "recover" && kind != "rotate" {
				return errors.New("duplicate enrollment")
			}
			rows[i] = next
			found = true
		}
	}
	if !found {
		if kind != "register" {
			return errors.New("missing recovery user")
		}
		rows = append(rows, next)
	}
	return a.writeAnchor(anchorState{Before: before, After: recordHash(rows), Operation: op, Subject: next.Subject, Account: next.Account, Kind: kind})
}
func (a *Adapter) pending(ctx context.Context) ([]journalRecord, error) {
	rows, e := a.db.QueryContext(ctx, "SELECT subject,account_id,recovery_op,recovery_stage,recovery_seq,recovery_kind FROM users WHERE recovery_op IS NOT NULL")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []journalRecord
	for rows.Next() {
		var j journalRecord
		if e = rows.Scan(&j.Subject, &j.Account, &j.Operation, &j.Stage, &j.Sequence, &j.Kind); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (a *Adapter) reconcileOne(ctx context.Context, j journalRecord) error {
	core, e := a.ids.LookupChange(ctx, j.Operation, a.issuer, j.Subject)
	absent := errors.Is(e, identity.ErrConflict)
	if e != nil && !absent {
		return e
	}
	if (j.Kind != "recovery.use" && j.Kind != "recovery.rotate") || !absent && (core.Kind != j.Kind || core.Sequence != j.Sequence) {
		return errors.New("security journal mismatch")
	}
	switch j.Stage {
	case "intent":
		if !absent && core.Status == "prepared" {
			if e = a.ids.FinishChange(ctx, j.Operation, a.issuer, j.Subject, true); e != nil {
				return e
			}
		}
		if !absent && core.Status != "prepared" && core.Status != "cancelled" {
			return errors.New("unmutated provider has completed Core recovery")
		}
	case "mutated":
		if absent {
			return errors.New("mutated credential missing Core recovery")
		}
		if core.Status == "prepared" {
			if e = a.ids.FinishChange(ctx, j.Operation, a.issuer, j.Subject, false); e != nil {
				return e
			}
		} else if core.Status != "completed" {
			return errors.New("mutated credential has cancelled Core recovery")
		}
	default:
		return errors.New("unknown recovery journal stage")
	}
	tx, e := a.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if j.Stage == "intent" {
		status := "cancelled"
		if absent {
			status = "abandoned"
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO recovery_history VALUES(?,?,?,?,?)", j.Operation, j.Subject, j.Sequence, status, j.Kind); e != nil {
			return e
		}
	}
	res, e := tx.ExecContext(ctx, "UPDATE users SET recovery_op=NULL,recovery_seq=NULL,recovery_stage=NULL,recovery_kind=NULL WHERE subject=? AND recovery_op=? AND recovery_stage=? AND recovery_kind=?", j.Subject, j.Operation, j.Stage, j.Kind)
	if e != nil {
		return e
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return errors.New("journal changed")
	}
	return tx.Commit()
}
func (a *Adapter) reconcile(ctx context.Context) error {
	s, e := a.readAnchor()
	if e != nil {
		return e
	}
	actual, e := a.digest(ctx)
	if e != nil {
		return e
	}
	pending, e := a.pending(ctx)
	if e != nil {
		return e
	}
	if s.Operation == "" {
		if actual != s.Current {
			return errors.New("credential anchor rollback mismatch")
		}
	} else {
		if actual != s.Before && actual != s.After {
			return errors.New("pending credential anchor mismatch")
		}
		acct, e := a.ids.VerifiedAccountID(ctx, a.issuer, s.Subject)
		if e != nil || acct != s.Account {
			return errors.New("anchor Core account mismatch")
		}
		if s.Kind == "recover" || s.Kind == "rotate" {
			wantedKind := "recovery.use"
			if s.Kind == "rotate" {
				wantedKind = "recovery.rotate"
			}
			matching := false
			for _, j := range pending {
				if j.Operation == s.Operation && j.Subject == s.Subject && j.Account == s.Account && j.Kind == wantedKind {
					matching = true
					if (actual == s.Before && j.Stage != "intent") || (actual == s.After && j.Stage != "mutated") {
						return errors.New("anchor recovery stage mismatch")
					}
				}
			}
			if !matching {
				// A cleared journal requires its durable terminal record. Missing
				// history cannot be confused with an aborted operation after restore.
				var status, kind string
				if e = a.db.QueryRowContext(ctx, "SELECT status,kind FROM recovery_history WHERE operation=? AND subject=?", s.Operation, s.Subject).Scan(&status, &kind); e != nil || kind != wantedKind {
					return errors.New("pending anchor history missing")
				}
				if actual == s.Before && (status != "abandoned" && status != "cancelled") || actual == s.After && status != "completed" {
					return errors.New("pending anchor history mismatch")
				}
			}
		}
	}
	for _, j := range pending {
		if e = a.reconcileOne(ctx, j); e != nil {
			return e
		}
	}
	rows, e := a.records(ctx)
	if e != nil {
		return e
	}
	for _, r := range rows {
		acct, e := a.ids.VerifiedAccountID(ctx, a.issuer, r.Subject)
		if e != nil || acct != r.Account {
			return errors.New("Core account mapping rollback mismatch")
		}
	}
	history, e := a.db.QueryContext(ctx, "SELECT operation,subject,sequence,status,kind FROM recovery_history")
	if e != nil {
		return e
	}
	for history.Next() {
		var id, sub, status, kind string
		var seq int64
		if e = history.Scan(&id, &sub, &seq, &status, &kind); e != nil {
			history.Close()
			return e
		}
		c, e := a.ids.LookupChange(ctx, id, a.issuer, sub)
		ok := (kind == "recovery.use" || kind == "recovery.rotate") && (status == "abandoned" && errors.Is(e, identity.ErrConflict) || (status == "completed" || status == "cancelled") && e == nil && c.Status == status && c.Sequence == seq && c.Kind == kind)
		if !ok {
			history.Close()
			return errors.New("Core recovery history rollback mismatch")
		}
	}
	e = history.Err()
	history.Close()
	if e != nil {
		return e
	}
	if s.Operation != "" {
		return a.writeAnchor(anchorState{Current: actual})
	}
	return nil
}
func (a *Adapter) afterFailure() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if e := a.reconcile(ctx); e != nil {
		a.maintenance.Store(true)
	}
}
func (a *Adapter) claimRecovery(ctx context.Context, subject, proof, op string, seq int64) error {
	r, e := a.db.ExecContext(ctx, "UPDATE users SET recovery_op=?,recovery_seq=?,recovery_stage='intent',recovery_kind='recovery.use' WHERE subject=? AND recovery_hash=? AND recovery_op IS NULL", op, seq, subject, proof)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return identity.ErrForbidden
	}
	return nil
}
func (a *Adapter) claimRotate(ctx context.Context, u User, op string, seq int64) error {
	r, e := a.db.ExecContext(ctx, "UPDATE users SET recovery_op=?,recovery_seq=?,recovery_stage='intent',recovery_kind='recovery.rotate' WHERE subject=? AND recovery_hash=? AND credential_id=? AND credential=? AND recovery_op IS NULL", op, seq, u.Subject, u.RecoveryHash, u.Credential.ID, u.Stored)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return identity.ErrForbidden
	}
	return nil
}
func (a *Adapter) mutateRecovery(ctx context.Context, u User, op string, seq int64, kind string, cred wa.Credential, raw []byte, h string) error {
	tx, e := a.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.ExecContext(ctx, "UPDATE users SET credential=?,credential_id=?,recovery_hash=?,recovery_stage='mutated' WHERE subject=? AND recovery_op=? AND recovery_stage='intent' AND recovery_kind=?", raw, cred.ID, h, u.Subject, op, kind)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return errors.New("recovery intent missing")
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO recovery_history VALUES(?,?,?,'completed',?)", op, u.Subject, seq, kind); e != nil {
		return e
	}
	return tx.Commit()
}
