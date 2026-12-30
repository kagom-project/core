package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kagom-project/core/internal/engine"
)

const testToken = "test-only-token-0123456789abcdef0123456789"

func TestHTTPAuthenticationFailureKeepsEventPending(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	producer := openProducer(t, filepath.Join(dir, "producer.db"), true)
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	server := receiverServer(t, inbox)
	badToken := "different-test-token-0123456789abcdef0123456789"
	badSink, err := NewHTTPSink(server.URL+"/events", badToken)
	if err != nil {
		t.Fatal(err)
	}
	defer badSink.Close()
	now := time.Now()
	worker := NewWorker(producer, badSink)
	worker.Now = func() time.Time { return now }
	result, err := worker.Step(ctx)
	if err != nil || result.State != "retry" || !strings.Contains(result.Error, "401") || strings.Contains(result.Error, badToken) {
		t.Fatal(result, err)
	}
	if n, err := producer.DeliveryCounts(ctx, now); err != nil || n != (engine.DeliveryCounts{Pending: 1}) {
		t.Fatal(n, err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{}) {
		t.Fatal(n, err)
	}
	worker.Sink = httpSink(t, server.URL+"/events")
	now = now.Add(time.Second)
	result, err = worker.Step(ctx)
	if err != nil || result.State != "delivered" || result.Attempt != 2 {
		t.Fatal(result, err)
	}
}

func wireEvent() engine.Delivery {
	return engine.Delivery{EventID: "publisher:1", RequestID: "request", Type: "combat.attack", Payload: []byte(`{"actorId":"actor-001","targetId":"actor-002"}`), Attempt: 1}
}
func receiverServer(t *testing.T, inbox *Inbox) *httptest.Server {
	t.Helper()
	handler, err := NewHTTPReceiver(inbox, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}
func httpSink(t *testing.T, endpoint string) *HTTPSink {
	t.Helper()
	s, err := NewHTTPSink(endpoint, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestHTTPDeliveryAndCanonicalReplay(t *testing.T) {
	ctx := context.Background()
	inbox := openReceiver(t, filepath.Join(t.TempDir(), "receiver.db"))
	server := receiverServer(t, inbox)
	sink := httpSink(t, server.URL+"/events")
	d := wireEvent()
	// Simulate a pre-HTTP receiver containing whitespace and large integer data.
	d.Payload = []byte("{\n\"n\":9007199254740993,\"text\":\"<value>\"\n}")
	if err := inbox.Send(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.db.Exec("UPDATE inbox_events SET payload_json=? WHERE event_id=?", []byte(d.Payload), d.EventID); err != nil {
		t.Fatal(err)
	}
	d.Attempt = 2
	if err := sink.Send(ctx, d); err != nil {
		t.Fatal(err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
}

func TestHTTPReceiverRejectsInvalidRequests(t *testing.T) {
	cases := []struct {
		name   string
		status int
		change func(*EnvelopeV1, *http.Request, *[]byte)
	}{
		{"missing auth", 401, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Del("Authorization") }},
		{"wrong auth", 401, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Set("Authorization", "Bearer wrong") }},
		{"wrong method", 405, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Method = "GET" }},
		{"wrong path", 404, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.URL.Path = "/other" }},
		{"wrong media", 415, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Set("Content-Type", "text/plain") }},
		{"compressed", 415, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Set("Content-Encoding", "gzip") }},
		{"missing key", 400, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Del("Idempotency-Key") }},
		{"wrong key", 400, func(_ *EnvelopeV1, r *http.Request, _ *[]byte) { r.Header.Set("Idempotency-Key", "other") }},
		{"unknown version", 400, func(e *EnvelopeV1, _ *http.Request, _ *[]byte) { e.SchemaVersion = 2 }},
		{"unknown type", 400, func(e *EnvelopeV1, _ *http.Request, _ *[]byte) { e.Type = "admin" }},
		{"negative ordinal", 400, func(e *EnvelopeV1, _ *http.Request, _ *[]byte) { e.Ordinal = -1 }},
		{"null payload", 400, func(e *EnvelopeV1, _ *http.Request, _ *[]byte) { e.Payload = []byte(`null`) }},
		{"array payload", 400, func(e *EnvelopeV1, _ *http.Request, _ *[]byte) { e.Payload = []byte(`[]`) }},
		{"unknown field", 400, func(_ *EnvelopeV1, _ *http.Request, raw *[]byte) { *raw = []byte(`{"schemaVersion":1,"unknown":true}`) }},
		{"trailing JSON", 400, func(_ *EnvelopeV1, _ *http.Request, raw *[]byte) { *raw = []byte(`{} {}`) }},
		{"oversized", 413, func(_ *EnvelopeV1, _ *http.Request, raw *[]byte) {
			*raw = []byte(`{"payload":"` + strings.Repeat("x", maxEnvelopeBytes) + `"}`)
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			inbox := openReceiver(t, filepath.Join(t.TempDir(), "receiver.db"))
			handler, err := NewHTTPReceiver(inbox, testToken)
			if err != nil {
				t.Fatal(err)
			}
			e := envelope(wireEvent())
			r := httptest.NewRequest("POST", "http://127.0.0.1/events", nil)
			r.Header.Set("Authorization", "Bearer "+testToken)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", e.EventID)
			var override []byte
			test.change(&e, r, &override)
			raw, _ := json.Marshal(e)
			if override != nil {
				raw = override
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			r.ContentLength = int64(len(raw))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatal(w.Code, w.Body.String())
			}
			if n, err := inbox.Counts(context.Background()); err != nil || n != (InboxCounts{}) {
				t.Fatal(n, err)
			}
		})
	}
}

func TestHTTPConflictDoesNotAcknowledge(t *testing.T) {
	inbox := openReceiver(t, filepath.Join(t.TempDir(), "receiver.db"))
	server := receiverServer(t, inbox)
	sink := httpSink(t, server.URL+"/events")
	d := wireEvent()
	if err := sink.Send(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	d.Payload = []byte(`{"changed":true}`)
	if err := sink.Send(context.Background(), d); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatal(err)
	}
	if n, err := inbox.Counts(context.Background()); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
}

func TestHTTPAcknowledgmentValidation(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		media, body string
	}{
		{"wrong ID", 200, "application/json", `{"schemaVersion":1,"eventId":"wrong","accepted":true}`},
		{"wrong version", 200, "application/json", `{"schemaVersion":2,"eventId":"publisher:1","accepted":true}`},
		{"rejected", 200, "application/json", `{"schemaVersion":1,"eventId":"publisher:1","accepted":false}`},
		{"generic success", 202, "application/json", `{}`},
		{"wrong media", 200, "text/html", `ok`},
		{"trailing", 200, "application/json", `{"schemaVersion":1,"eventId":"publisher:1","accepted":true} {}`},
		{"unknown field", 200, "application/json", `{"schemaVersion":1,"eventId":"publisher:1","accepted":true,"unexpected":1}`},
		{"too large", 200, "application/json", strings.Repeat("x", 4097)},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", test.media)
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			if err := httpSink(t, server.URL+"/events").Send(context.Background(), wireEvent()); err == nil {
				t.Fatal("bad acknowledgment accepted")
			}
		})
	}
}

func TestHTTPRedirectAndEndpointBoundaries(t *testing.T) {
	var forwarded atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL+"/events", 307) }))
	defer redirect.Close()
	if err := httpSink(t, redirect.URL+"/events").Send(context.Background(), wireEvent()); err == nil {
		t.Fatal("redirect accepted")
	}
	if forwarded.Load() != 0 {
		t.Fatal("token forwarded")
	}
	for _, endpoint := range []string{"http://example.com:80/events", "http://0.0.0.0:80/events", "http://localhost:80/events", "http://127.0.0.1:80/events?token=secret", "http://user:secret@127.0.0.1:80/events", "https://127.0.0.1:80/events"} {
		if _, err := NewHTTPSink(endpoint, testToken); err == nil {
			t.Fatal("endpoint accepted", endpoint)
		}
	}
	if listener, err := ListenLoopback("0.0.0.0:0"); err == nil {
		listener.Close()
		t.Fatal("public listener accepted")
	}
}

func TestHTTPTimeoutAndFailureRetry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openProducer(t, filepath.Join(dir, "producer.db"), true)
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	handler, err := NewHTTPReceiver(inbox, testToken)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	now := time.Now()
	worker := NewWorker(s, httpSink(t, server.URL+"/events"))
	worker.Lease = 100 * time.Millisecond
	worker.Now = func() time.Time { return now }
	result, err := worker.Step(ctx)
	if err != nil || result.State != "retry" {
		t.Fatal(result, err)
	}
	// Only the first attempt intentionally has a tiny network deadline. The
	// successful retry includes SQLite fsync and must not be a 50ms benchmark
	// when race instrumentation and Windows bind mounts are in use.
	worker.Lease = 10 * time.Second
	now = now.Add(time.Second)
	result, err = worker.Step(ctx)
	if err != nil || result.State != "delivered" || result.Attempt != 2 {
		t.Fatal(result, err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
}

func TestHTTPLostAcknowledgmentRedeliversOnce(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openProducer(t, filepath.Join(dir, "producer.db"), true)
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	handler, err := NewHTTPReceiver(inbox, testToken)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			record := httptest.NewRecorder()
			handler.ServeHTTP(record, r)
			if record.Code != 200 {
				t.Error(record.Code)
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	now := time.Now()
	worker := NewWorker(s, httpSink(t, server.URL+"/events"))
	worker.Now = func() time.Time { return now }
	result, err := worker.Step(ctx)
	if err != nil || result.State != "retry" {
		t.Fatal(result, err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
	now = now.Add(time.Second)
	result, err = worker.Step(ctx)
	if err != nil || result.State != "delivered" || result.Attempt != 2 {
		t.Fatal(result, err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal("duplicate HTTP receipt", n, err)
	}
}
