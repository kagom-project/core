package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// This is a protocol test IdP, never a distribution/login implementation.
func oidcFixture(t *testing.T, mode string) (*OIDC, *Store, func(LoginTicket) string) {
	t.Helper()
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	issuer := "http://" + server.Listener.Addr().String()
	type authorization struct{ nonce, challenge, subject string }
	var mu sync.Mutex
	codes := map[string]authorization{}
	counter := 0
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "test-key", "alg": "RS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
		case "/authorize":
			if r.URL.Query().Get("code_challenge_method") != "S256" || r.URL.Query().Get("response_type") != "code" {
				http.Error(w, "invalid test authorization", 400)
				return
			}
			mu.Lock()
			counter++
			code := fmt.Sprintf("code-%d", counter)
			codes[code] = authorization{nonce: r.URL.Query().Get("nonce"), challenge: r.URL.Query().Get("code_challenge"), subject: fmt.Sprintf("subject-%d", counter)}
			mu.Unlock()
			redirect, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
			q := redirect.Query()
			q.Set("code", code)
			q.Set("state", r.URL.Query().Get("state"))
			redirect.RawQuery = q.Encode()
			http.Redirect(w, r, redirect.String(), 302)
		case "/token":
			_ = r.ParseForm()
			mu.Lock()
			authorization, ok := codes[r.Form.Get("code")]
			delete(codes, r.Form.Get("code"))
			mu.Unlock()
			hash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if !ok || base64.RawURLEncoding.EncodeToString(hash[:]) != authorization.challenge {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			claims := map[string]any{"iss": issuer, "sub": authorization.subject, "aud": "game-client", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "nonce": authorization.nonce, "roles": []string{"Owner"}}
			switch mode {
			case "wrong-nonce":
				claims["nonce"] = "other"
			case "wrong-audience":
				claims["aud"] = "other"
			case "wrong-issuer":
				claims["iss"] = "https://wrong.example"
			case "expired":
				claims["exp"] = time.Now().Add(-time.Minute).Unix()
			case "wrong-azp":
				claims["aud"] = []string{"game-client", "other"}
				claims["azp"] = "other"
			case "future-iat":
				claims["iat"] = time.Now().Add(time.Hour).Unix()
			}
			header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-key"})
			body, _ := json.Marshal(claims)
			unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
			digest := sha256.Sum256([]byte(unsigned))
			signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
			if err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			if mode == "bad-signature" {
				signature[0] ^= 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "test-only", "token_type": "Bearer", "expires_in": 60, "id_token": unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)})
		default:
			http.NotFound(w, r)
		}
	})
	server.Start()
	t.Cleanup(server.Close)
	client, err := NewOIDC(ctx, OIDCConfig{Issuer: issuer, ClientID: "game-client", RedirectURL: "https://core.example/auth/callback", AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	s := newStore(t, filepath.Join(t.TempDir(), "operations.db"))
	authorize := func(ticket LoginTicket) string {
		t.Helper()
		link, err := client.AuthorizationURL(ticket)
		if err != nil {
			t.Fatal(err)
		}
		httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		response, err := httpClient.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		redirect, err := response.Location()
		if err != nil || redirect.Query().Get("state") != ticket.State {
			t.Fatal("invalid state", err)
		}
		return redirect.Query().Get("code")
	}
	return client, s, authorize
}

func TestOIDCVerifiedSubjectJoinAndInvalidTokens(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"valid", "wrong-nonce", "wrong-audience", "wrong-issuer", "expired", "wrong-azp", "bad-signature", "future-iat"} {
		t.Run(mode, func(t *testing.T) {
			client, s, authorize := oidcFixture(t, mode)
			ticket, err := s.BeginLogin(ctx, client.Issuer())
			if err != nil {
				t.Fatal(err)
			}
			code := authorize(ticket)
			proof, err := client.Exchange(ctx, code, ticket)
			if mode != "valid" {
				if err == nil {
					t.Fatal("invalid proof accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			one, err := s.CompleteLogin(ctx, ticket.State, proof)
			if err != nil {
				t.Fatal(err)
			}
			second, _ := s.BeginLogin(ctx, client.Issuer())
			proof, err = client.Exchange(ctx, authorize(second), second)
			if err != nil {
				t.Fatal(err)
			}
			two, err := s.CompleteLogin(ctx, second.State, proof)
			if err != nil || one.AccountID == two.AccountID {
				t.Fatal(one.AccountID, two.AccountID, err)
			}
			if _, err = s.Resolve(ctx, one.Token); err != nil {
				t.Fatal(err)
			}
			if _, err = client.Exchange(ctx, code, ticket); err == nil {
				t.Fatal("authorization code reused")
			}
		})
	}
}
