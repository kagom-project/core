package outbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kagom-project/core/internal/engine"
)

const maxEnvelopeBytes = 64 * 1024
const schemaVersion = 1

// EnvelopeV1 carries stable event identity separately from delivery attempts.
// Game/aggregate identifiers and richer payload schemas are future contracts.
type EnvelopeV1 struct {
	SchemaVersion int             `json:"schemaVersion"`
	EventID       string          `json:"eventId"`
	RequestID     string          `json:"requestId"`
	Ordinal       int             `json:"ordinal"`
	Type          string          `json:"type"`
	Payload       json.RawMessage `json:"payload"`
	Attempt       int             `json:"attempt"`
}
type AcknowledgmentV1 struct {
	SchemaVersion int    `json:"schemaVersion"`
	EventID       string `json:"eventId"`
	Accepted      bool   `json:"accepted"`
}

func (e EnvelopeV1) validate() error {
	if e.SchemaVersion != schemaVersion || e.EventID == "" || len(e.EventID) > 128 || e.RequestID == "" || len(e.RequestID) > 128 || e.Ordinal < 0 || e.Type != "combat.attack" || e.Attempt < 1 {
		return errors.New("invalid event envelope")
	}
	for _, c := range e.EventID {
		if c < 33 || c > 126 {
			return errors.New("invalid eventId")
		}
	}
	var payload map[string]json.RawMessage
	if len(e.Payload) > 16*1024 || json.Unmarshal(e.Payload, &payload) != nil || payload == nil {
		return errors.New("payload must be a JSON object of at most 16KiB")
	}
	return nil
}
func envelope(d engine.Delivery) EnvelopeV1 {
	return EnvelopeV1{schemaVersion, d.EventID, d.RequestID, d.Ordinal, d.Type, d.Payload, d.Attempt}
}
func decodeOne(reader io.Reader, value any) error {
	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	err := dec.Decode(new(any))
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("trailing JSON data")
}

func canonicalPayload(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("trailing payload JSON")
	}
	return json.Marshal(value)
}

func validToken(token string) bool {
	if len(token) < 32 || len(token) > 256 {
		return false
	}
	for _, c := range token {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}
func LoadToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("--token-file required")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open token file")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return "", errors.New("invalid token file")
	}
	token := strings.TrimSpace(string(data))
	if !validToken(token) {
		return "", errors.New("token must contain 32 to 256 printable non-space ASCII characters")
	}
	return token, nil
}

// HTTPSink intentionally accepts only literal loopback HTTP endpoints for this
// PoC. No proxy, redirects, external endpoints or token-bearing URLs are used.
type HTTPSink struct {
	endpoint, token string
	client          *http.Client
}

func NewHTTPSink(endpoint, token string) (*HTTPSink, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("invalid delivery endpoint")
	}
	if u.Scheme != "http" || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.User != nil || u.Path != "/events" || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return nil, errors.New("endpoint must be a literal loopback HTTP address with a port and /events path")
	}
	if !validToken(token) {
		return nil, errors.New("invalid delivery token")
	}
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, ResponseHeaderTimeout: 2 * time.Second, MaxConnsPerHost: 4, DisableCompression: true}
	return &HTTPSink{endpoint, token, &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (s *HTTPSink) Close() error { s.client.CloseIdleConnections(); return nil }
func (s *HTTPSink) Send(ctx context.Context, d engine.Delivery) error {
	e := envelope(d)
	if err := e.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(raw) > maxEnvelopeBytes {
		return errors.New("event envelope too large")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(raw))
	if err != nil {
		return errors.New("cannot construct delivery request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Idempotency-Key", e.EventID)
	response, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("HTTP delivery failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP delivery status %d", response.StatusCode)
	}
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return errors.New("invalid acknowledgment content type")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(data) > 4096 {
		return errors.New("invalid acknowledgment size")
	}
	var ack AcknowledgmentV1
	if decodeOne(bytes.NewReader(data), &ack) != nil || ack.SchemaVersion != schemaVersion || ack.EventID != e.EventID || !ack.Accepted {
		return errors.New("invalid delivery acknowledgment")
	}
	return nil
}

// NewHTTPReceiver acknowledges only after the Inbox transaction has committed.
func NewHTTPReceiver(inbox *Inbox, token string) (http.Handler, error) {
	if inbox == nil || !validToken(token) {
		return nil, errors.New("inbox and valid token required")
	}
	expected := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		supplied := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(expected[:], supplied[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/events" || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
			http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxEnvelopeBytes)
		defer r.Body.Close()
		var e EnvelopeV1
		if err := decodeOne(r.Body, &e); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "envelope too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
			}
			return
		}
		if e.validate() != nil || r.Header.Get("Idempotency-Key") != e.EventID {
			http.Error(w, "invalid envelope or idempotency key", http.StatusBadRequest)
			return
		}
		d := engine.Delivery{EventID: e.EventID, RequestID: e.RequestID, Ordinal: e.Ordinal, Type: e.Type, Payload: e.Payload, Attempt: e.Attempt}
		if err := inbox.Send(r.Context(), d); err != nil {
			if errors.Is(err, ErrEventCollision) {
				http.Error(w, "eventId content conflict", http.StatusConflict)
			} else {
				http.Error(w, "receiver unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AcknowledgmentV1{schemaVersion, e.EventID, true})
	}), nil
}

func ListenLoopback(address string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("listen address must be a literal loopback IP and port")
	}
	return net.Listen("tcp", address)
}
