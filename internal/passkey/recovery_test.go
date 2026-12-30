package passkey

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kagom-project/core/internal/identity"
)

func TestRecoveryJournalCrashSeamsAndDatabaseRollback(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"before-prepare", "after-prepare", "anchor-before-mutation", "after-mutation", "after-core-finish", "after-intent-cancel"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			corePath := filepath.Join(dir, "core.db")
			credentialPath := filepath.Join(dir, "auth.db")
			anchor := filepath.Join(dir, "anchor", "live.json")
			ids, e := identity.Open(ctx, corePath)
			if e != nil {
				t.Fatal(e)
			}
			defer ids.Close()
			a, e := Open(ctx, credentialPath, anchor, origin, ids, false)
			if e != nil {
				t.Fatal(e)
			}
			begin := func() identity.LoginTicket {
				ticket, e := ids.BeginLogin(ctx, a.Issuer())
				if e != nil {
					t.Fatal(e)
				}
				if _, e = a.AuthorizationURL(ticket); e != nil {
					t.Fatal(e)
				}
				return ticket
			}
			send := func(ticket identity.LoginTicket, path string, body []byte, status int) []byte {
				t.Helper()
				r := httptest.NewRequest("POST", origin+"/passkey/"+path, bytes.NewReader(body))
				r.AddCookie(&http.Cookie{Name: a.loginCookie, Value: ticket.State})
				r.Header.Set("Origin", origin)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Passkey-Intent", "1")
				w := httptest.NewRecorder()
				a.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s status %d want %d", path, w.Code, status)
				}
				return w.Body.Bytes()
			}
			// Complete provider registration, explicitly never redeem the initial callback.
			ticket := begin()
			v := newVirtual(t)
			o := send(ticket, "register/begin", jsonBytes(map[string]string{"name": "fixture"}), 200)
			var first struct {
				Recovery string
				Callback string
			}
			if json.Unmarshal(send(ticket, "register/finish", v.answer(t, o, true, true, origin), 200), &first) != nil {
				t.Fatal("enrollment")
			}
			user, e := a.get(ctx, "recovery_hash", hash(first.Recovery))
			if e != nil {
				t.Fatal(e)
			}
			account, e := ids.VerifiedAccountID(ctx, a.Issuer(), user.Subject)
			if e != nil || account != user.Account {
				t.Fatal("trusted enrollment missing before first callback")
			}
			// A real recovery ceremony has produced the new credential, then stop at a
			// durable seam using the same journal and anchor methods as production.
			nextKey := newVirtual(t)
			opt, challenge, e := a.auth.BeginRegistration(user)
			if e != nil {
				t.Fatal(e)
			}
			r := httptest.NewRequest("POST", origin, bytes.NewReader(nextKey.answer(t, jsonBytes(opt), true, true, origin)))
			cred, e := a.auth.FinishRegistration(user, *challenge, r)
			if e != nil {
				t.Fatal("new key verification")
			}
			raw, _ := json.Marshal(cred)
			newRecovery := secret(32)
			op := secret(32)
			seq := time.Now().UnixNano()
			if e = a.claimRecovery(ctx, user.Subject, hash(first.Recovery), op, seq); e != nil {
				t.Fatal(e)
			}
			if stage != "before-prepare" {
				if e = ids.PrepareChange(ctx, op, a.Issuer(), user.Subject, "recovery.use", seq); e != nil {
					t.Fatal("pre-callback recovery failed", e)
				}
			}
			if stage == "anchor-before-mutation" || stage == "after-mutation" || stage == "after-core-finish" || stage == "after-intent-cancel" {
				if e = a.beginAnchor(ctx, op, "recover", credentialRecord{Subject: user.Subject, Account: user.Account, Name: user.Name, RecoveryHash: hash(newRecovery), CredentialID: cred.ID, PublicKey: cred.PublicKey}); e != nil {
					t.Fatal(e)
				}
			}
			if stage == "after-mutation" || stage == "after-core-finish" {
				if e = a.mutateRecovery(ctx, user, op, seq, "recovery.use", *cred, raw, hash(newRecovery)); e != nil {
					t.Fatal(e)
				}
			}
			if stage == "after-core-finish" {
				if e = ids.FinishChange(ctx, op, a.Issuer(), user.Subject, false); e != nil {
					t.Fatal(e)
				}
			}
			if stage == "after-intent-cancel" {
				if e = a.reconcileOne(ctx, journalRecord{Subject: user.Subject, Account: user.Account, Operation: op, Stage: "intent", Sequence: seq, Kind: "recovery.use"}); e != nil {
					t.Fatal(e)
				}
			}
			if e = a.Close(); e != nil {
				t.Fatal(e)
			}
			a, e = Open(ctx, credentialPath, anchor, origin, ids, false)
			if e != nil {
				t.Fatal("restart unable to reconcile", e)
			}
			defer a.Close()
			current, e := a.get(ctx, "subject", user.Subject)
			if e != nil || current.Account != account {
				t.Fatal("account lost")
			}
			completed := stage == "after-mutation" || stage == "after-core-finish"
			expected := first.Recovery
			key := v
			if completed {
				expected = newRecovery
				key = nextKey
			}
			if _, e = a.get(ctx, "recovery_hash", hash(expected)); e != nil {
				t.Fatal("recovery proof unexpectedly lost")
			}
			if completed {
				if _, e = a.get(ctx, "recovery_hash", hash(first.Recovery)); e == nil {
					t.Fatal("old proof survived committed mutation")
				}
			}
			// Actual normal login after restart, with old key only if mutation absent.
			proofTicket := begin()
			options := send(proofTicket, "login/begin", []byte("{}"), 200)
			if len(send(proofTicket, "login/finish", key.answer(t, options, false, true, origin), 200)) == 0 {
				t.Fatal("reconciled credential unusable")
			}
			if completed {
				c, e := ids.LookupChange(ctx, op, a.Issuer(), user.Subject)
				if e != nil || c.Status != "completed" {
					t.Fatal("Core not completed")
				}
			}
			if stage == "after-prepare" || stage == "anchor-before-mutation" || stage == "after-intent-cancel" {
				c, e := ids.LookupChange(ctx, op, a.Issuer(), user.Subject)
				if e != nil || c.Status != "cancelled" {
					t.Fatal("Core not safely canceled")
				}
			}
		})
	}
}

// No external data is touched: all copied databases are created in t.TempDir.
func TestCredentialAnchorRejectsRestoredBothDatabases(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cp := filepath.Join(dir, "core.db")
	ap := filepath.Join(dir, "auth.db")
	anchor := filepath.Join(dir, "anchor", "live.json")
	ids, e := identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	a, e := Open(ctx, ap, anchor, origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	ceremony := func(kind string, args map[string]string) string {
		ticket, _ := ids.BeginLogin(ctx, a.Issuer())
		a.AuthorizationURL(ticket)
		request := func(path string, body []byte) []byte {
			r := httptest.NewRequest("POST", origin+"/passkey/"+path, bytes.NewReader(body))
			r.AddCookie(&http.Cookie{Name: a.loginCookie, Value: ticket.State})
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Passkey-Intent", "1")
			w := httptest.NewRecorder()
			a.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("enroll status %d", w.Code)
			}
			return w.Body.Bytes()
		}
		v := newVirtual(t)
		o := request(kind+"/begin", jsonBytes(args))
		var out struct{ Recovery string }
		if json.Unmarshal(request(kind+"/finish", v.answer(t, o, true, true, origin)), &out) != nil || len(out.Recovery) != 64 {
			t.Fatal("backup missing")
		}
		return out.Recovery
	}
	code := ceremony("register", map[string]string{"name": "before"})
	a.Close()
	ids.Close()
	beforeCore, e := os.ReadFile(cp)
	if e != nil {
		t.Fatal(e)
	}
	beforeAuth, e := os.ReadFile(ap)
	if e != nil {
		t.Fatal(e)
	}
	ids, e = identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	a, e = Open(ctx, ap, anchor, origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	newCode := ceremony("recover", map[string]string{"recovery": code}) // Account reserved; initial callback was never redeemed.
	if code == newCode {
		t.Fatal("backup was not rotated")
	}
	a.Close()
	ids.Close()
	if e = os.WriteFile(cp, beforeCore, 0600); e != nil {
		t.Fatal(e)
	}
	ids, e = identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	if opened, e := Open(ctx, ap, anchor, origin, ids, false); e == nil {
		opened.Close()
		t.Fatal("Core-only rollback accepted against credential recovery journal")
	}
	ids.Close()
	if e = os.WriteFile(ap, beforeAuth, 0600); e != nil {
		t.Fatal(e)
	}
	ids, e = identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	if opened, e := Open(ctx, ap, anchor, origin, ids, false); e == nil {
		opened.Close()
		t.Fatal("old credential database accepted against newer independent anchor")
	}
}

type slowRead struct {
	entered  chan struct{}
	released chan struct{}
}

func (s *slowRead) Read(p []byte) (int, error) { close(s.entered); <-s.released; return 0, io.EOF }
func TestSlowBodyDoesNotLockOtherFlow(t *testing.T) {
	ctx := context.Background()
	d := t.TempDir()
	ids, e := identity.Open(ctx, filepath.Join(d, "core.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	a, e := Open(ctx, filepath.Join(d, "auth.db"), filepath.Join(d, "anchor", "live.json"), origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	makeRequest := func(body io.Reader) *http.Request {
		ticket, e := ids.BeginLogin(ctx, a.Issuer())
		if e != nil {
			t.Fatal(e)
		}
		a.AuthorizationURL(ticket)
		r := httptest.NewRequest("POST", origin+"/passkey/login/begin", body)
		r.AddCookie(&http.Cookie{Name: a.loginCookie, Value: ticket.State})
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Passkey-Intent", "1")
		return r
	}
	slow := &slowRead{entered: make(chan struct{}), released: make(chan struct{})}
	slowR := makeRequest(slow)
	fastR := makeRequest(bytes.NewReader([]byte("{}")))
	done := make(chan struct{})
	go func() { a.ServeHTTP(httptest.NewRecorder(), slowR); close(done) }()
	<-slow.entered
	fast := make(chan int, 1)
	go func() { w := httptest.NewRecorder(); a.ServeHTTP(w, fastR); fast <- w.Code }()
	select {
	case status := <-fast:
		if status != 200 {
			t.Errorf("second flow status %d", status)
		}
	case <-time.After(time.Second):
		t.Error("slow body blocked other flow")
	}
	close(slow.released)
	<-done
}

func TestRestartDiscardsCoreOnlyRestoredSessions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cp := filepath.Join(dir, "core.db")
	ap := filepath.Join(dir, "auth.db")
	anchor := filepath.Join(dir, "anchor", "live.json")
	ids, e := identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	a, e := Open(ctx, ap, anchor, origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	ticket, e := ids.BeginLogin(ctx, a.Issuer())
	if e != nil {
		t.Fatal(e)
	}
	session, e := ids.CompleteLogin(ctx, ticket.State, identity.Verified{Issuer: a.Issuer(), Subject: "test-trusted-fixture", Nonce: ticket.Nonce})
	if e != nil {
		t.Fatal(e)
	}
	a.Close()
	ids.Close()
	backup, e := os.ReadFile(cp)
	if e != nil {
		t.Fatal(e)
	}
	ids, e = identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	if e = ids.Logout(ctx, session.Token); e != nil {
		t.Fatal(e)
	}
	ids.Close()
	if e = os.WriteFile(cp, backup, 0600); e != nil {
		t.Fatal(e)
	}
	ids, e = identity.Open(ctx, cp)
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	if _, e = ids.Resolve(ctx, session.Token); e != nil {
		t.Fatal("negative control: old core session was not restored")
	}
	a, e = Open(ctx, ap, anchor, origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	if _, e = ids.Resolve(ctx, session.Token); e == nil {
		t.Fatal("old restored core session survived adapter restart")
	}
}
func TestProviderFlowSlotsFollowCoreClientQuotaAndCancellation(t *testing.T) {
	ctx := context.Background()
	d := t.TempDir()
	ids, e := identity.Open(ctx, filepath.Join(d, "core.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	a, e := Open(ctx, filepath.Join(d, "auth.db"), filepath.Join(d, "anchor", "live.json"), origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	var current identity.LoginTicket
	count := 0
	for i := 0; i < 600; i++ {
		v, e := ids.BeginLoginForClient(ctx, a.Issuer(), "203.0.113.1")
		if e != nil {
			continue
		}
		if _, e = a.AuthorizationURL(v); e != nil {
			t.Fatal(e)
		}
		current = v
		count++
	}
	if count != 8 || len(a.flows) != 8 {
		t.Fatal("single source filled provider capacity")
	}
	b, e := ids.BeginLoginForClient(ctx, a.Issuer(), "203.0.113.2")
	if e != nil {
		t.Fatal("other client starved")
	}
	if _, e = a.AuthorizationURL(b); e != nil {
		t.Fatal(e)
	}
	old := current
	for i := 0; i < 600; i++ {
		if e = ids.CancelLogin(ctx, current.State); e != nil {
			t.Fatal(e)
		}
		a.CancelAuthorization(current.State)
		current, e = ids.BeginLoginForClient(ctx, a.Issuer(), "203.0.113.1")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = a.AuthorizationURL(current); e != nil {
			t.Fatal(e)
		}
	}
	if len(a.flows) != 9 {
		t.Fatal("cancel/recreate leaked provider flow")
	}
	req := httptest.NewRequest("GET", origin+"/passkey/", nil)
	req.AddCookie(&http.Cookie{Name: a.loginCookie, Value: old.State})
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatal("cancelled flow still accessible")
	}
	req = httptest.NewRequest("GET", origin+"/passkey/", nil)
	req.AddCookie(&http.Cookie{Name: a.loginCookie, Value: b.State})
	w = httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal("second client flow lost")
	}
}
func TestPrototypeSignupCapacityDoesNotBlockExistingLoginOptions(t *testing.T) {
	ctx := context.Background()
	d := t.TempDir()
	ids, e := identity.Open(ctx, filepath.Join(d, "core.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	a, e := Open(ctx, filepath.Join(d, "auth.db"), filepath.Join(d, "anchor", "live.json"), origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	tx, e := a.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < maxRegisteredAccounts; i++ {
		s := secret(32)
		if _, e = tx.Exec("INSERT INTO users(subject,account_id,name,credential,credential_id,recovery_hash) VALUES(?,?,?,?,?,?)", s, s, "capacity fixture", []byte("{}"), []byte(s), s); e != nil {
			tx.Rollback()
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	ticket, e := ids.BeginLoginForClient(ctx, a.Issuer(), "203.0.113.1")
	if e != nil {
		t.Fatal(e)
	}
	a.AuthorizationURL(ticket)
	call := func(path string) int {
		r := httptest.NewRequest("POST", origin+"/passkey/"+path, bytes.NewReader([]byte(`{"name":"fixture"}`)))
		r.AddCookie(&http.Cookie{Name: a.loginCookie, Value: ticket.State})
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Passkey-Intent", "1")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Code
	}
	if call("register/begin") != 503 {
		t.Fatal("capacity did not stop enrollment before passkey prompt")
	}
	if call("login/begin") != 200 {
		t.Fatal("signup cap denied existing login options")
	}
}
