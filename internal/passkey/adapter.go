package passkey

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"
	"github.com/kagom-project/core/internal/identity"
)

type User struct {
	Subject, Name, Account string
	RecoveryHash           string
	Credential             wa.Credential
	Stored                 []byte
}

func (u User) WebAuthnID() []byte          { b, _ := hex.DecodeString(u.Subject); return b }
func (u User) WebAuthnName() string        { return u.Name }
func (u User) WebAuthnDisplayName() string { return u.Name }
func (u User) WebAuthnCredentials() []wa.Credential {
	if len(u.Credential.ID) == 0 {
		return nil
	}
	return []wa.Credential{u.Credential}
}

type flow struct {
	mu           sync.Mutex
	cancelled    bool
	count        int
	ticket       identity.LoginTicket
	expiry       time.Time
	ceremony     *wa.SessionData
	kind         string
	user         User
	recoveryHash string
	authorized   string
}
type Adapter struct {
	mu                                sync.Mutex
	securityMu                        sync.Mutex
	maintenance                       atomic.Bool
	gate                              chan struct{}
	anchorPath                        string
	db                                *sql.DB
	ids                               *identity.Store
	auth                              *wa.WebAuthn
	origin, host, issuer, loginCookie string
	flows                             map[string]*flow
}

// Early test-release cap; registration is bounded before provisioning an ID.
// Existing authentication/recovery does not depend on available signup slots.
const maxRegisteredAccounts = 1000

func secret(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic("entropy unavailable")
	}
	return hex.EncodeToString(b)
}
func hash(s string) string   { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func equal(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func Open(ctx context.Context, dbPath, anchorPath, origin string, ids *identity.Store, allowLoopback bool) (*Adapter, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || ids == nil || dbPath == "" || anchorPath == "" {
		return nil, errors.New("invalid passkey configuration")
	}
	secure := u.Scheme == "https"
	if !secure && !(allowLoopback && u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("HTTPS required")
	}
	auth, e := wa.New(&wa.Config{RPDisplayName: "RPG", RPID: u.Hostname(), RPOrigins: []string{origin}, AuthenticatorSelection: protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired}, AttestationPreference: protocol.PreferNoAttestation})
	if e != nil {
		return nil, e
	}
	_, dbStat := os.Stat(dbPath)
	_, anchorStat := os.Stat(anchorPath)
	newInstall := errors.Is(dbStat, os.ErrNotExist) && errors.Is(anchorStat, os.ErrNotExist)
	if !newInstall && (dbStat != nil || anchorStat != nil) {
		return nil, errors.New("credential database and independent anchor must both exist")
	}
	if e = os.MkdirAll(filepath.Dir(dbPath), 0700); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite", dbPath)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS users(subject TEXT PRIMARY KEY,account_id TEXT NOT NULL,name TEXT NOT NULL,credential BLOB NOT NULL,credential_id BLOB NOT NULL UNIQUE,recovery_hash TEXT NOT NULL UNIQUE,recovery_op TEXT, recovery_seq INTEGER,recovery_stage TEXT,recovery_kind TEXT);
 CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY,value TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS recovery_history(operation TEXT PRIMARY KEY,subject TEXT NOT NULL,sequence INTEGER NOT NULL,status TEXT NOT NULL,kind TEXT NOT NULL);`)
	if e != nil {
		db.Close()
		return nil, e
	}
	if e = os.Chmod(dbPath, 0600); e != nil {
		db.Close()
		return nil, e
	}
	issuer := origin + "/passkey"
	// Database bound to one RP/origin; never silently migrate credentials.
	if _, e = db.ExecContext(ctx, "INSERT OR IGNORE INTO settings VALUES('issuer',?)", issuer); e != nil {
		db.Close()
		return nil, e
	}
	var old string
	if e = db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='issuer'").Scan(&old); e != nil || old != issuer {
		db.Close()
		return nil, errors.New("passkey domain mismatch")
	}
	cookie := "game_login"
	if secure {
		cookie = "__Host-game-login"
	}
	a := &Adapter{db: db, anchorPath: anchorPath, gate: make(chan struct{}, 8), ids: ids, auth: auth, origin: origin, host: u.Host, issuer: issuer, loginCookie: cookie, flows: map[string]*flow{}}
	if newInstall {
		digest, e := a.digest(ctx)
		if e != nil {
			db.Close()
			return nil, e
		}
		if e = a.writeAnchor(anchorState{Current: digest}); e != nil {
			db.Close()
			return nil, e
		}
	}
	if e = a.reconcile(ctx); e != nil {
		db.Close()
		return nil, e
	}
	if e = ids.RevokeAllBrowserSessions(ctx); e != nil {
		db.Close()
		return nil, e
	}
	return a, nil
}
func (a *Adapter) Close() error   { return a.db.Close() }
func (a *Adapter) Issuer() string { return a.issuer }
func (a *Adapter) AuthorizationURL(t identity.LoginTicket) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for key, f := range a.flows {
		if f.mu.TryLock() {
			if now.After(f.expiry) {
				delete(a.flows, key)
			}
			f.mu.Unlock()
		}
	}
	if len(a.flows) >= 512 || len(t.State) != 52 || t.Nonce == "" {
		return "", identity.ErrUnauthenticated
	}
	a.flows[t.State] = &flow{ticket: t, expiry: now.Add(5 * time.Minute)}
	return a.origin + "/passkey/", nil
}
func (a *Adapter) Exchange(ctx context.Context, code string, t identity.LoginTicket) (identity.Verified, error) {
	a.mu.Lock()
	f := a.flows[t.State]
	a.mu.Unlock()
	if f == nil || a.maintenance.Load() {
		return identity.Verified{}, identity.ErrUnauthenticated
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f == nil || f.cancelled || time.Now().After(f.expiry) || f.ticket != t || !equal(f.authorized, hash(code)) || f.user.Subject == "" {
		return identity.Verified{}, identity.ErrUnauthenticated
	}
	a.removeFlow(t.State, f)
	f.authorized = ""
	return identity.Verified{Issuer: a.issuer, Subject: f.user.Subject, Nonce: t.Nonce, AuthTime: time.Now()}, nil
}
func (a *Adapter) CancelAuthorization(state string) {
	a.mu.Lock()
	f := a.flows[state]
	if f != nil {
		delete(a.flows, state)
	}
	a.mu.Unlock()
	if f != nil {
		f.mu.Lock()
		f.cancelled = true
		f.authorized = ""
		f.mu.Unlock()
	}
}
func (a *Adapter) get(ctx context.Context, col, value string) (User, error) {
	// Column is chosen by trusted code, not input.
	var u User
	var b []byte
	var op sql.NullString
	e := a.db.QueryRowContext(ctx, "SELECT subject,account_id,name,recovery_hash,credential,recovery_op FROM users WHERE "+col+"=?", value).Scan(&u.Subject, &u.Account, &u.Name, &u.RecoveryHash, &b, &op)
	if e != nil || op.Valid || json.Unmarshal(b, &u.Credential) != nil {
		return User{}, identity.ErrUnauthenticated
	}
	u.Stored = b
	return u, nil
}
func (a *Adapter) removeFlow(state string, f *flow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.flows[state] == f {
		delete(a.flows, state)
	}
}
func (a *Adapter) authorize(f *flow, u User) string {
	code := secret(32)
	f.user = u
	f.authorized = hash(code)
	f.expiry = time.Now().Add(time.Minute)
	return "/auth/callback?" + url.Values{"state": {f.ticket.State}, "code": {code}}.Encode()
}
func (a *Adapter) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.maintenance.Load() {
			fail(w, 503)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/passkey/") {
			a.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func fail(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }
func result(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	if r.Host != a.host || r.URL.RawPath != "" || r.URL.RawQuery != "" {
		fail(w, 403)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/passkey/app.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write([]byte(js))
		return
	}
	c, e := r.Cookie(a.loginCookie)
	if e != nil {
		fail(w, 403)
		return
	}
	a.mu.Lock()
	f := a.flows[c.Value]
	a.mu.Unlock()
	if f == nil || a.maintenance.Load() {
		fail(w, 403)
		return
	}
	// A slow or hostile request body is never read with any global or flow lock.
	if r.Method == "POST" {
		if r.Header.Get("Origin") != a.origin || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Passkey-Intent") != "1" {
			fail(w, 403)
			return
		}
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
		if e != nil {
			fail(w, 413)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f == nil || f.cancelled || time.Now().After(f.expiry) {
		fail(w, 403)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/passkey/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
		return
	}
	if r.Method != "POST" || r.Header.Get("Origin") != a.origin || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Passkey-Intent") != "1" {
		fail(w, 403)
		return
	}
	if f.count >= 20 {
		fail(w, 429)
		return
	}
	f.count++
	select {
	case a.gate <- struct{}{}:
		defer func() { <-a.gate }()
	default:
		fail(w, 429)
		return
	}
	if f.authorized != "" {
		fail(w, 409)
		return
	}
	switch r.URL.Path {
	case "/passkey/register/begin", "/passkey/recover/begin":
		if r.URL.Path == "/passkey/register/begin" {
			var count int
			if e = a.db.QueryRowContext(r.Context(), "SELECT count(*) FROM users").Scan(&count); e != nil || count >= maxRegisteredAccounts {
				fail(w, 503)
				return
			}
		}
		var v struct{ Name, Recovery string }
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if d.Decode(&v) != nil {
			fail(w, 400)
			return
		}
		u := User{Subject: secret(32), Name: strings.TrimSpace(v.Name)}
		kind := "register"
		if r.URL.Path == "/passkey/recover/begin" {
			kind = "recover"
			if len(v.Recovery) != 64 {
				fail(w, 403)
				return
			}
			h := hash(v.Recovery)
			u, e = a.get(r.Context(), "recovery_hash", h)
			if e != nil {
				fail(w, 403)
				return
			}
			f.recoveryHash = h
		} else if len([]rune(u.Name)) < 1 || len([]rune(u.Name)) > 50 {
			fail(w, 400)
			return
		}
		var options []wa.RegistrationOption
		if kind == "recover" {
			options = append(options, wa.WithExclusions([]protocol.CredentialDescriptor{u.Credential.Descriptor()}))
		}
		opt, s, e := a.auth.BeginRegistration(u, options...)
		if e != nil {
			fail(w, 400)
			return
		}
		f.kind = kind
		f.ceremony = s
		f.user = u
		f.expiry = time.Now().Add(3 * time.Minute)
		result(w, opt)
	case "/passkey/login/begin", "/passkey/rotate/begin":
		opt, s, e := a.auth.BeginDiscoverableLogin(wa.WithUserVerification(protocol.VerificationRequired))
		if e != nil {
			fail(w, 400)
			return
		}
		f.kind = strings.Split(r.URL.Path, "/")[2]
		f.ceremony = s
		f.expiry = time.Now().Add(3 * time.Minute)
		result(w, opt)
	case "/passkey/register/finish", "/passkey/recover/finish", "/passkey/login/finish", "/passkey/rotate/finish":
		kind := strings.Split(r.URL.Path, "/")[2]
		if f.ceremony == nil || f.kind != kind {
			fail(w, 409)
			return
		}
		s := *f.ceremony
		f.ceremony = nil // Consume even on malformed, rejected or replayed responses.
		ctx := r.Context()
		if kind == "login" || kind == "rotate" {
			var u User
			parsed, e := protocol.ParseCredentialRequestResponseBody(r.Body)
			if e != nil {
				fail(w, 403)
				return
			}
			// WebKit has been observed returning appid:false without requesting
			// it. Only this one no-op client boolean (on an assertion, no
			// requested extensions, no other outputs) may be normalized away.
			// W3C AppID false means the ordinary RP ID remains authoritative.
			// Leave all signed client/authenticator data untouched and retain
			// the upstream strict policy for every other output.
			outputs := &parsed.ClientExtensionResults
			present := outputs.Present()
			if len(s.Extensions.Requested) == 0 && len(present) == 1 && present[0] == "appid" && outputs.AppID != nil && !*outputs.AppID {
				outputs.AppID = nil
			}
			cred, e := a.auth.ValidateDiscoverableLogin(func(rawID, handle []byte) (wa.User, error) {
				var err error
				u, err = a.get(ctx, "subject", hex.EncodeToString(handle))
				return u, err
			}, s, parsed)
			if e != nil || cred.Authenticator.CloneWarning {
				fail(w, 403)
				return
			}
			b, e := json.Marshal(cred)
			if e != nil {
				fail(w, 500)
				return
			}
			if kind == "rotate" {
				if !a.securityMu.TryLock() {
					fail(w, 429)
					return
				}
				defer a.securityMu.Unlock()
				recovery := secret(32)
				h := hash(recovery)
				op := secret(32)
				seq := time.Now().UnixNano()
				if e = a.claimRotate(ctx, u, op, seq); e != nil {
					a.afterFailure()
					fail(w, 409)
					return
				}
				if e = a.ids.PrepareChange(ctx, op, a.issuer, u.Subject, "recovery.rotate", seq); e != nil {
					a.afterFailure()
					fail(w, 503)
					return
				}
				next := credentialRecord{Subject: u.Subject, Account: u.Account, Name: u.Name, RecoveryHash: h, CredentialID: cred.ID, PublicKey: cred.PublicKey}
				if e = a.beginAnchor(ctx, op, "rotate", next); e != nil {
					a.afterFailure()
					fail(w, 503)
					return
				}
				if e = a.mutateRecovery(ctx, u, op, seq, "recovery.rotate", *cred, b, h); e != nil {
					a.afterFailure()
					fail(w, 503)
					return
				}
				if e = a.reconcile(ctx); e != nil {
					a.afterFailure()
					fail(w, 503)
					return
				}
				a.removeFlow(c.Value, f)
				result(w, map[string]string{"recovery": recovery, "callback": "/"})
				return
			}
			updated, e := a.db.ExecContext(ctx, "UPDATE users SET credential=? WHERE subject=? AND credential_id=? AND credential=? AND recovery_op IS NULL", b, u.Subject, cred.ID, u.Stored)
			if e != nil {
				fail(w, 500)
				return
			}
			n, _ := updated.RowsAffected()
			if n != 1 {
				fail(w, 409)
				return
			}
			result(w, map[string]string{"callback": a.authorize(f, u)})
			return
		}
		cred, e := a.auth.FinishRegistration(f.user, s, r)
		if e != nil {
			fail(w, 403)
			return
		}
		if kind == "recover" && bytes.Equal(f.user.Credential.ID, cred.ID) {
			fail(w, 403)
			return
		}
		b, e := json.Marshal(cred)
		if e != nil {
			fail(w, 500)
			return
		}
		recovery := secret(32)
		h := hash(recovery)
		if !a.securityMu.TryLock() {
			fail(w, 429)
			return
		}
		defer a.securityMu.Unlock()
		if kind == "register" {
			var count int
			if e = a.db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&count); e != nil || count >= maxRegisteredAccounts {
				fail(w, 503)
				return
			}
		}
		account, e := a.ids.ReserveVerifiedAccount(ctx, a.issuer, f.user.Subject)
		if e != nil || (kind == "recover" && account != f.user.Account) {
			fail(w, 503)
			return
		}
		f.user.Account = account
		next := credentialRecord{Subject: f.user.Subject, Account: account, Name: f.user.Name, RecoveryHash: h, CredentialID: cred.ID, PublicKey: cred.PublicKey}
		op := secret(32)
		if kind == "register" {
			if e = a.beginAnchor(ctx, op, "register", next); e != nil {
				a.afterFailure()
				fail(w, 503)
				return
			}
			if _, e = a.db.ExecContext(ctx, "INSERT INTO users(subject,account_id,name,credential,credential_id,recovery_hash) VALUES(?,?,?,?,?,?)", f.user.Subject, account, f.user.Name, b, cred.ID, h); e != nil {
				a.afterFailure()
				fail(w, 409)
				return
			}
			if e = a.reconcile(ctx); e != nil {
				a.afterFailure()
				fail(w, 503)
				return
			}
			result(w, map[string]string{"recovery": recovery, "callback": a.authorize(f, f.user)})
			return
		}
		// An actual valid new WebAuthn credential and proof of the old recovery
		// secret precede the durable Core hold. Recovery is fail-closed on ambiguity.
		seq := time.Now().UnixNano()
		if e = a.claimRecovery(ctx, f.user.Subject, f.recoveryHash, op, seq); e != nil {
			a.afterFailure()
			fail(w, 403)
			return
		}
		if e = a.ids.PrepareChange(ctx, op, a.issuer, f.user.Subject, "recovery.use", seq); e != nil {
			a.afterFailure()
			fail(w, 503)
			return
		}
		if e = a.beginAnchor(ctx, op, "recover", next); e != nil {
			a.afterFailure()
			fail(w, 503)
			return
		}
		if e = a.mutateRecovery(ctx, f.user, op, seq, "recovery.use", *cred, b, h); e != nil {
			a.afterFailure()
			fail(w, 503)
			return
		}
		if e = a.reconcile(ctx); e != nil {
			a.afterFailure()
			fail(w, 503)
			return
		}
		a.removeFlow(c.Value, f) // Start a fresh Core login ticket after epoch change.
		result(w, map[string]string{"recovery": recovery, "callback": "/"})
		return
	default:
		fail(w, 404)
	}
}
