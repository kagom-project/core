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
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"game-platform-poc/core/internal/identity"
	"github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"
)

type User struct {
	Subject, Name string
	Credential    wa.Credential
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
	db                                *sql.DB
	ids                               *identity.Store
	auth                              *wa.WebAuthn
	origin, host, issuer, loginCookie string
	flows                             map[string]*flow
	window                            time.Time
	count                             int
}

func secret(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic("entropy unavailable")
	}
	return hex.EncodeToString(b)
}
func hash(s string) string   { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func equal(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func Open(ctx context.Context, dbPath, origin string, ids *identity.Store, allowLoopback bool) (*Adapter, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || ids == nil || dbPath == "" {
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
	if e = os.MkdirAll(filepath.Dir(dbPath), 0700); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite", dbPath)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS users(subject TEXT PRIMARY KEY,name TEXT NOT NULL,credential BLOB NOT NULL,credential_id BLOB NOT NULL UNIQUE,recovery_hash TEXT NOT NULL UNIQUE,recovery_op TEXT, recovery_seq INTEGER);
 CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY,value TEXT NOT NULL);`)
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
	return &Adapter{db: db, ids: ids, auth: auth, origin: origin, host: u.Host, issuer: issuer, loginCookie: cookie, flows: map[string]*flow{}}, nil
}
func (a *Adapter) Close() error   { return a.db.Close() }
func (a *Adapter) Issuer() string { return a.issuer }
func (a *Adapter) AuthorizationURL(t identity.LoginTicket) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for key, f := range a.flows {
		if now.After(f.expiry) {
			delete(a.flows, key)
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
	defer a.mu.Unlock()
	f := a.flows[t.State]
	if f == nil || time.Now().After(f.expiry) || f.ticket != t || !equal(f.authorized, hash(code)) || f.user.Subject == "" {
		return identity.Verified{}, identity.ErrUnauthenticated
	}
	delete(a.flows, t.State)
	return identity.Verified{Issuer: a.issuer, Subject: f.user.Subject, Nonce: t.Nonce, AuthTime: time.Now()}, nil
}
func (a *Adapter) get(ctx context.Context, col, value string) (User, error) {
	// Column is chosen by trusted code, not input.
	var u User
	var b []byte
	var op sql.NullString
	e := a.db.QueryRowContext(ctx, "SELECT subject,name,credential,recovery_op FROM users WHERE "+col+"=?", value).Scan(&u.Subject, &u.Name, &b, &op)
	if e != nil || op.Valid || json.Unmarshal(b, &u.Credential) != nil {
		return User{}, identity.ErrUnauthenticated
	}
	return u, nil
}
func (a *Adapter) allow() bool {
	now := time.Now()
	if now.Sub(a.window) > time.Minute {
		a.window = now
		a.count = 0
	}
	if a.count >= 120 {
		return false
	}
	a.count++
	return true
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
	defer a.mu.Unlock()
	f := a.flows[c.Value]
	if f == nil || time.Now().After(f.expiry) {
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
	if !a.allow() {
		fail(w, 429)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if f.authorized != "" {
		fail(w, 409)
		return
	}
	switch r.URL.Path {
	case "/passkey/register/begin", "/passkey/recover/begin":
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
	case "/passkey/login/begin":
		opt, s, e := a.auth.BeginDiscoverableLogin(wa.WithUserVerification(protocol.VerificationRequired))
		if e != nil {
			fail(w, 400)
			return
		}
		f.kind = "login"
		f.ceremony = s
		f.expiry = time.Now().Add(3 * time.Minute)
		result(w, opt)
	case "/passkey/register/finish", "/passkey/recover/finish", "/passkey/login/finish":
		kind := strings.Split(r.URL.Path, "/")[2]
		if f.ceremony == nil || f.kind != kind {
			fail(w, 409)
			return
		}
		s := *f.ceremony
		f.ceremony = nil // Consume even on malformed, rejected or replayed responses.
		ctx := r.Context()
		if kind == "login" {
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
			if _, e = a.db.ExecContext(ctx, "UPDATE users SET credential=? WHERE subject=? AND recovery_op IS NULL", b, u.Subject); e != nil {
				fail(w, 500)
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
		if kind == "register" {
			if _, e = a.db.ExecContext(ctx, "INSERT INTO users(subject,name,credential,credential_id,recovery_hash) VALUES(?,?,?,?,?)", f.user.Subject, f.user.Name, b, cred.ID, h); e != nil {
				fail(w, 409)
				return
			}
			result(w, map[string]string{"recovery": recovery, "callback": a.authorize(f, f.user)})
			return
		}
		// An actual valid new WebAuthn credential and proof of the old recovery
		// secret precede the durable Core hold. Recovery is fail-closed on ambiguity.
		op := secret(32)
		seq := time.Now().UnixNano()
		tx, e := a.db.BeginTx(ctx, nil)
		if e != nil {
			fail(w, 500)
			return
		}
		change, e := tx.ExecContext(ctx, "UPDATE users SET recovery_op=?,recovery_seq=? WHERE subject=? AND recovery_hash=? AND recovery_op IS NULL", op, seq, f.user.Subject, f.recoveryHash)
		if e != nil {
			tx.Rollback()
			fail(w, 409)
			return
		}
		n, _ := change.RowsAffected()
		if n != 1 {
			tx.Rollback()
			fail(w, 403)
			return
		}
		if e = tx.Commit(); e != nil {
			fail(w, 500)
			return
		}
		if e = a.ids.PrepareChange(ctx, op, a.issuer, f.user.Subject, "recovery.use", seq); e != nil {
			fail(w, 503)
			return
		}
		if _, e = a.db.ExecContext(ctx, "UPDATE users SET credential=?,credential_id=?,recovery_hash=? WHERE subject=? AND recovery_op=?", b, cred.ID, h, f.user.Subject, op); e != nil {
			fail(w, 503)
			return
		}
		if e = a.ids.FinishChange(ctx, op, a.issuer, f.user.Subject, false); e != nil {
			fail(w, 503)
			return
		}
		if _, e = a.db.ExecContext(ctx, "UPDATE users SET recovery_op=NULL,recovery_seq=NULL WHERE subject=? AND recovery_op=?", f.user.Subject, op); e != nil {
			fail(w, 503)
			return
		}
		delete(a.flows, c.Value) // Start a fresh Core login ticket after epoch change.
		result(w, map[string]string{"recovery": recovery, "callback": "/"})
		return
	default:
		fail(w, 404)
	}
}
