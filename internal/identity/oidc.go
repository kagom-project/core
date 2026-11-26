package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type OIDCConfig struct {
	Issuer, ClientID, ClientSecret, RedirectURL string
	AllowLoopbackHTTP                           bool
}
type OIDC struct {
	issuer, clientID string
	oauth            oauth2.Config
	verify           *oidc.IDTokenVerifier
	client           *http.Client
}
type boundedBody struct {
	io.Reader
	closer io.Closer
}

func (b boundedBody) Close() error { return b.closer.Close() }

type oidcTransport struct {
	base          http.RoundTripper
	allowLoopback bool
}

func secureEndpoint(raw string, allowLoopback bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return allowLoopback && u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}
func (t oidcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !secureEndpoint(r.URL.String(), t.allowLoopback) {
		return nil, fmt.Errorf("insecure identity endpoint")
	}
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if response.ContentLength > 1024*1024 {
		response.Body.Close()
		return nil, fmt.Errorf("identity response too large")
	}
	response.Body = boundedBody{Reader: io.LimitReader(response.Body, 1024*1024+1), closer: response.Body}
	return response, nil
}

func NewOIDC(ctx context.Context, c OIDCConfig) (*OIDC, error) {
	if c.ClientID == "" || len(c.ClientID) > 256 || !secureEndpoint(c.Issuer, c.AllowLoopbackHTTP) || !secureEndpoint(c.RedirectURL, c.AllowLoopbackHTTP) {
		return nil, ErrUnauthenticated
	}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.RawQuery != "" {
		return nil, ErrUnauthenticated
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: oidcTransport{base: http.DefaultTransport, allowLoopback: c.AllowLoopbackHTTP}, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("identity endpoint redirect rejected") }}
	discoveryCtx := oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(discoveryCtx, c.Issuer)
	if err != nil {
		return nil, fmt.Errorf("identity discovery unavailable")
	}
	endpoint := provider.Endpoint()
	if !secureEndpoint(endpoint.AuthURL, c.AllowLoopbackHTTP) || !secureEndpoint(endpoint.TokenURL, c.AllowLoopbackHTTP) {
		return nil, ErrUnauthenticated
	}
	return &OIDC{issuer: c.Issuer, clientID: c.ClientID, client: client, oauth: oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: endpoint, RedirectURL: c.RedirectURL, Scopes: []string{oidc.ScopeOpenID}}, verify: provider.VerifierContext(discoveryCtx, &oidc.Config{ClientID: c.ClientID, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256}})}, nil
}

func (c *OIDC) Issuer() string { return c.issuer }
func (c *OIDC) AuthorizationURL(t LoginTicket) (string, error) {
	if len(t.State) != 52 || t.Nonce != ticket(t.State).Nonce || t.Verifier != ticket(t.State).Verifier {
		return "", ErrUnauthenticated
	}
	return c.oauth.AuthCodeURL(t.State, oidc.Nonce(t.Nonce), oauth2.S256ChallengeOption(t.Verifier)), nil
}

// Exchange is server-side code+PKCE exchange. It never accepts a browser's
// self-asserted account ID, Role or an unverified ID-token payload.
func (c *OIDC) Exchange(ctx context.Context, code string, t LoginTicket) (Verified, error) {
	if code == "" || len(code) > 4096 || len(t.State) != 52 || t.Nonce != ticket(t.State).Nonce || t.Verifier != ticket(t.State).Verifier {
		return Verified{}, ErrUnauthenticated
	}
	ctx = oidc.ClientContext(ctx, c.client)
	tokens, err := c.oauth.Exchange(ctx, code, oauth2.VerifierOption(t.Verifier))
	if err != nil {
		return Verified{}, fmt.Errorf("identity exchange unavailable")
	}
	raw, ok := tokens.Extra("id_token").(string)
	if !ok || len(raw) > 32*1024 {
		return Verified{}, ErrUnauthenticated
	}
	idToken, err := c.verify.Verify(ctx, raw)
	if err != nil {
		return Verified{}, ErrUnauthenticated
	}
	now := time.Now()
	if idToken.Issuer != c.issuer || idToken.Subject == "" || len(idToken.Subject) > 256 || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(t.Nonce)) != 1 || !idToken.Expiry.After(now) || idToken.IssuedAt.After(now.Add(time.Minute)) {
		return Verified{}, ErrUnauthenticated
	}
	var claims struct {
		AuthorizedParty string      `json:"azp"`
		AuthTime        json.Number `json:"auth_time"`
	}
	if err = idToken.Claims(&claims); err != nil {
		return Verified{}, ErrUnauthenticated
	}
	if (len(idToken.Audience) > 1 && claims.AuthorizedParty != c.clientID) || (claims.AuthorizedParty != "" && claims.AuthorizedParty != c.clientID) {
		return Verified{}, ErrUnauthenticated
	}
	proof := Verified{Issuer: idToken.Issuer, Subject: idToken.Subject, Nonce: idToken.Nonce}
	if strings.TrimSpace(string(claims.AuthTime)) != "" {
		seconds, err := claims.AuthTime.Int64()
		if err != nil || seconds < 1 || seconds > now.Add(time.Minute).Unix() {
			return Verified{}, ErrUnauthenticated
		}
		proof.AuthTime = time.Unix(seconds, 0)
	}
	return proof, nil
}
