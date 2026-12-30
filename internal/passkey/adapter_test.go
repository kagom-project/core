package passkey

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/kagom-project/core/internal/identity"
)

const origin = "https://game.example.test"

type virtual struct {
	k          *ecdsa.PrivateKey
	id, handle []byte
	count      uint32
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
func jsonBytes(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}
func newVirtual(t *testing.T) *virtual {
	t.Helper()
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	id := make([]byte, 32)
	rand.Read(id)
	return &virtual{k: k, id: id}
}
func (v *virtual) answer(t *testing.T, options []byte, register, uv bool, claimOrigin string) []byte {
	t.Helper()
	var opt struct {
		PublicKey struct {
			Challenge string
			User      struct{ ID string }
		}
	}
	if json.Unmarshal(options, &opt) != nil || opt.PublicKey.Challenge == "" {
		t.Fatal("invalid options")
	}
	kind := "webauthn.get"
	if register {
		kind = "webauthn.create"
	}
	cd := jsonBytes(map[string]any{"type": kind, "challenge": opt.PublicKey.Challenge, "origin": claimOrigin, "crossOrigin": false})
	rp := sha256.Sum256([]byte("game.example.test"))
	flags := byte(1)
	if uv {
		flags |= 4
	}
	if register {
		flags |= 64
	}
	v.count++
	ad := append(append([]byte{}, rp[:]...), flags)
	ad = binary.BigEndian.AppendUint32(ad, v.count)
	response := map[string]any{"clientDataJSON": b64(cd)}
	if register {
		v.handle, _ = base64.RawURLEncoding.DecodeString(opt.PublicKey.User.ID)
		ad = append(ad, make([]byte, 16)...)
		ad = binary.BigEndian.AppendUint16(ad, uint16(len(v.id)))
		ad = append(ad, v.id...)
		cose, e := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: v.k.PublicKey.X.FillBytes(make([]byte, 32)), -3: v.k.PublicKey.Y.FillBytes(make([]byte, 32))})
		if e != nil {
			t.Fatal(e)
		}
		ad = append(ad, cose...)
		obj, e := cbor.Marshal(map[string]any{"fmt": "none", "authData": ad, "attStmt": map[string]any{}})
		if e != nil {
			t.Fatal(e)
		}
		response["attestationObject"] = b64(obj)
	} else {
		h := sha256.Sum256(cd)
		digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
		sig, e := ecdsa.SignASN1(rand.Reader, v.k, digest[:])
		if e != nil {
			t.Fatal(e)
		}
		response["authenticatorData"] = b64(ad)
		response["signature"] = b64(sig)
		response["userHandle"] = b64(v.handle)
	}
	return jsonBytes(map[string]any{"id": b64(v.id), "rawId": b64(v.id), "type": "public-key", "clientExtensionResults": map[string]any{}, "response": response})
}
func TestPasskeyRealCryptoAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ids, e := identity.Open(ctx, filepath.Join(dir, "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	a, e := Open(ctx, filepath.Join(dir, "credentials.db"), filepath.Join(dir, "anchor", "credential.json"), origin, ids, false)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	begin := func() identity.LoginTicket {
		v, e := ids.BeginLogin(ctx, a.Issuer())
		if e != nil {
			t.Fatal(e)
		}
		if _, e = a.AuthorizationURL(v); e != nil {
			t.Fatal(e)
		}
		return v
	}
	send := func(ticket identity.LoginTicket, path string, body []byte, originHeader string, expected int) []byte {
		t.Helper()
		r := httptest.NewRequest("POST", origin+"/passkey/"+path, bytes.NewReader(body))
		r.AddCookie(&http.Cookie{Name: a.loginCookie, Value: ticket.State})
		r.Header.Set("Origin", originHeader)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Passkey-Intent", "1")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s: status=%d want=%d", path, w.Code, expected)
		}
		return w.Body.Bytes()
	}
	finish := func(ticket identity.LoginTicket, raw []byte) (identity.Session, string) {
		t.Helper()
		var v struct{ Callback, Recovery string }
		if json.Unmarshal(raw, &v) != nil {
			t.Fatal("bad result")
		}
		u, _ := url.Parse(v.Callback)
		if _, e := a.Exchange(ctx, secret(32), ticket); e == nil {
			t.Fatal("forged auth result accepted")
		}
		p, e := a.Exchange(ctx, u.Query().Get("code"), ticket)
		if e != nil {
			t.Fatal("valid proof rejected")
		}
		if _, e = a.Exchange(ctx, u.Query().Get("code"), ticket); e == nil {
			t.Fatal("auth code replay accepted")
		}
		s, e := ids.CompleteLogin(ctx, ticket.State, p)
		if e != nil {
			t.Fatal("Core login rejected")
		}
		return s, v.Recovery
	}
	register := func(v *virtual) (identity.Session, string) {
		ticket := begin()
		options := send(ticket, "register/begin", jsonBytes(map[string]string{"name": "同じ表示名"}), origin, 200)
		answer := v.answer(t, options, true, true, origin)
		raw := send(ticket, "register/finish", answer, origin, 200)
		send(ticket, "register/finish", answer, origin, 409)
		return finish(ticket, raw)
	}
	login := func(v *virtual) identity.Session {
		ticket := begin()
		options := send(ticket, "login/begin", []byte("{}"), origin, 200)
		return func() identity.Session {
			s, _ := finish(ticket, send(ticket, "login/finish", v.answer(t, options, false, true, origin), origin, 200))
			return s
		}()
	}
	va, vb := newVirtual(t), newVirtual(t)
	sa, codeA := register(va)
	sb, _ := register(vb)
	if sa.AccountID == sb.AccountID || len(codeA) != 64 {
		t.Fatal("registration isolation failed")
	}
	second := login(va)
	if second.AccountID != sa.AccountID {
		t.Fatal("login changed account")
	}
	// Safari/WebKit's documented appid:false no-op is the only permitted
	// unsolicited extension; every real cryptographic check must still run.
	withExtension := func(raw []byte, ext map[string]any) []byte {
		var response map[string]any
		if json.Unmarshal(raw, &response) != nil {
			t.Fatal("assertion fixture")
		}
		response["clientExtensionResults"] = ext
		return jsonBytes(response)
	}
	webkitTicket := begin()
	webkitOptions := send(webkitTicket, "login/begin", []byte("{}"), origin, 200)
	webkitSession, _ := finish(webkitTicket, send(webkitTicket, "login/finish", withExtension(va.answer(t, webkitOptions, false, true, origin), map[string]any{"appid": false}), origin, 200))
	if webkitSession.AccountID != sa.AccountID {
		t.Fatal("WebKit no-op changed account")
	}
	for _, ext := range []map[string]any{{"appid": true}, {"appid": nil}, {"appid": false, "remoteClientDataJSON": false}, {"other": false}} {
		key := begin()
		o := send(key, "login/begin", []byte("{}"), origin, 200)
		send(key, "login/finish", withExtension(va.answer(t, o, false, true, origin), ext), origin, 403)
	}
	key := begin()
	o := send(key, "login/begin", []byte("{}"), origin, 200)
	send(key, "login/finish", withExtension(va.answer(t, o, false, false, origin), map[string]any{"appid": false}), origin, 403)
	key = begin()
	o = send(key, "login/begin", []byte("{}"), origin, 200)
	send(key, "login/finish", withExtension(va.answer(t, o, false, true, "https://foreign.test"), map[string]any{"appid": false}), origin, 403)
	wrongSigner := newVirtual(t)
	wrongSigner.handle = va.handle
	wrongSigner.id = va.id
	key = begin()
	o = send(key, "login/begin", []byte("{}"), origin, 200)
	send(key, "login/finish", withExtension(wrongSigner.answer(t, o, false, true, origin), map[string]any{"appid": false}), origin, 403)
	// Wrong Origin/UV/challenge and foreign credential rejected, no token minted.
	ticket := begin()
	send(ticket, "login/begin", []byte("{}"), "https://foreign.test", 403)
	options := send(ticket, "login/begin", []byte("{}"), origin, 200)
	send(ticket, "login/finish", va.answer(t, options, false, false, origin), origin, 403)
	send(ticket, "login/finish", va.answer(t, options, false, true, origin), origin, 409)
	ticket = begin()
	options = send(ticket, "login/begin", []byte("{}"), origin, 200)
	send(ticket, "login/finish", va.answer(t, options, false, true, "https://foreign.test"), origin, 403)
	ticket = begin()
	options = send(ticket, "login/begin", []byte("{}"), origin, 200)
	fake := newVirtual(t)
	fake.handle = va.handle
	send(ticket, "login/finish", fake.answer(t, options, false, true, origin), origin, 403)
	ticket = begin()
	options = send(ticket, "login/begin", []byte("{}"), origin, 200)
	stale := va.answer(t, options, false, true, origin)
	send(ticket, "login/begin", []byte("{}"), origin, 200)
	send(ticket, "login/finish", stale, origin, 403)
	ticket = begin()
	options = send(ticket, "login/begin", []byte("{}"), origin, 200)
	a.flows[ticket.State].expiry = time.Now().Add(-time.Second)
	send(ticket, "login/finish", va.answer(t, options, false, true, origin), origin, 403)
	ticket = begin()
	send(ticket, "recover/begin", jsonBytes(map[string]string{"recovery": secret(32)}), origin, 403)
	if _, e = ids.Resolve(ctx, sa.Token); e != nil {
		t.Fatal("forged recovery revoked victim")
	}
	// Real recovery proof, new key, old credential and two old Core sessions revoked.
	// Failed new-key UV must not consume the backup or revoke any session.
	ticket = begin()
	options = send(ticket, "recover/begin", jsonBytes(map[string]string{"recovery": codeA}), origin, 200)
	failedKey := newVirtual(t)
	send(ticket, "recover/finish", failedKey.answer(t, options, true, false, origin), origin, 403)
	if _, e = ids.Resolve(ctx, sa.Token); e != nil {
		t.Fatal("failed new-key ceremony revoked old session")
	}
	// A pending old-key login result must not escape the epoch fence.
	pending := begin()
	options = send(pending, "login/begin", []byte("{}"), origin, 200)
	var oldResult struct{ Callback string }
	if json.Unmarshal(send(pending, "login/finish", va.answer(t, options, false, true, origin), origin, 200), &oldResult) != nil {
		t.Fatal("old result")
	}
	ticket = begin()
	newKey := newVirtual(t)
	options = send(ticket, "recover/begin", jsonBytes(map[string]string{"recovery": codeA}), origin, 200)
	raw := send(ticket, "recover/finish", newKey.answer(t, options, true, true, origin), origin, 200)
	var recovered struct{ Recovery string }
	json.Unmarshal(raw, &recovered)
	if recovered.Recovery == codeA || len(recovered.Recovery) != 64 {
		t.Fatal("recovery secret not rotated")
	}
	if _, e = ids.Resolve(ctx, sa.Token); e == nil {
		t.Fatal("old session survived")
	}
	if _, e = ids.Resolve(ctx, second.Token); e == nil {
		t.Fatal("second old session survived")
	}
	if _, e = ids.Resolve(ctx, webkitSession.Token); e == nil {
		t.Fatal("old WebKit session survived")
	}
	if _, e = ids.Resolve(ctx, sb.Token); e != nil {
		t.Fatal("other account revoked")
	}
	oldURL, _ := url.Parse(oldResult.Callback)
	oldProof, e := a.Exchange(ctx, oldURL.Query().Get("code"), pending)
	if e == nil {
		if _, e = ids.CompleteLogin(ctx, pending.State, oldProof); e == nil {
			t.Fatal("old pre-recovery auth result accepted")
		}
	}
	ticket = begin()
	send(ticket, "recover/begin", jsonBytes(map[string]string{"recovery": codeA}), origin, 403)
	ticket = begin()
	options = send(ticket, "login/begin", []byte("{}"), origin, 200)
	send(ticket, "login/finish", va.answer(t, options, false, true, origin), origin, 403)
	now := login(newKey)
	if now.AccountID != sa.AccountID {
		t.Fatal("recovery changed account identity")
	}
	// Lost backup-display recovery: fresh UV assertion under the new key,
	// no need for the previously displayed secret or an ambient Core session.
	rotateTicket := begin()
	rotateOptions := send(rotateTicket, "rotate/begin", []byte("{}"), origin, 200)
	send(rotateTicket, "rotate/finish", newKey.answer(t, rotateOptions, false, false, origin), origin, 403)
	if _, e = a.get(ctx, "recovery_hash", hash(recovered.Recovery)); e != nil {
		t.Fatal("failed reissue consumed valid backup")
	}
	if _, e = ids.Resolve(ctx, now.Token); e != nil {
		t.Fatal("failed reissue revoked session")
	}
	rotate := func() string {
		ticket := begin()
		o := send(ticket, "rotate/begin", []byte("{}"), origin, 200)
		var out struct{ Recovery string }
		if json.Unmarshal(send(ticket, "rotate/finish", newKey.answer(t, o, false, true, origin), origin, 200), &out) != nil || len(out.Recovery) != 64 {
			t.Fatal("reissue response absent")
		}
		return out.Recovery
	}
	firstRotated := rotate() // Simulate the response being lost on the client.
	if _, e = ids.Resolve(ctx, now.Token); e == nil {
		t.Fatal("rotation left old Core session alive")
	}
	if _, e = a.get(ctx, "recovery_hash", hash(recovered.Recovery)); e == nil {
		t.Fatal("old recovery proof remained valid")
	}
	secondRotated := rotate()
	if firstRotated == secondRotated {
		t.Fatal("reissue did not rotate")
	}
	if _, e = a.get(ctx, "recovery_hash", hash(firstRotated)); e == nil {
		t.Fatal("lost response code remained valid after reissue")
	}
	if _, e = ids.Resolve(ctx, sb.Token); e != nil {
		t.Fatal("rotation affected another account")
	}
	if login(newKey).AccountID != sa.AccountID {
		t.Fatal("reissue replaced account")
	}
	var stored string
	if e = a.db.QueryRow("SELECT recovery_hash FROM users WHERE subject=?", hex.EncodeToString(newKey.handle)).Scan(&stored); e != nil || stored == secondRotated || stored != hash(secondRotated) {
		t.Fatal("recovery proof not hashed")
	}
	if e = a.Close(); e != nil {
		t.Fatal("close adapter")
	}
	a, e = Open(ctx, filepath.Join(dir, "credentials.db"), filepath.Join(dir, "anchor", "credential.json"), origin, ids, false)
	if e != nil {
		t.Fatal("reopen adapter")
	}
	defer a.Close()
	if login(newKey).AccountID != sa.AccountID {
		t.Fatal("credential persistence changed account")
	}
	invalidAdapter, e := Open(ctx, filepath.Join(dir, "credentials.db"), filepath.Join(dir, "anchor", "credential.json"), "https://another.example.test", ids, false)
	if e == nil {
		invalidAdapter.Close()
		t.Fatal("credential database moved to another RP")
	}
	t.Log("PASS: actual ECDSA/WebAuthn registration and signed assertions; two identities; origin/UV/foreign key/replay denial; recovery rotates key and proof, old Core sessions revoked")
}
