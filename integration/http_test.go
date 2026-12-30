package integration

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/outbox"
)

func startReceiver(t *testing.T, binary, inbox, token string) string {
	t.Helper()
	cmd := exec.Command(binary, "--inbox", inbox, "--token-file", token, "--listen", "127.0.0.1:0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	type ready struct {
		Endpoint string `json:"endpoint"`
	}
	readyChan := make(chan ready, 1)
	errors := make(chan error, 1)
	go func() {
		var r ready
		if err := json.NewDecoder(stdout).Decode(&r); err != nil {
			errors <- err
			return
		}
		readyChan <- r
	}()
	select {
	case r := <-readyChan:
		if r.Endpoint == "" {
			t.Fatal("missing endpoint")
		}
		return r.Endpoint
	case err := <-errors:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("receiver readiness timeout")
	}
	return ""
}

func TestHTTPWorkerAndReceiverProcesses(t *testing.T) {
	root := artifacts(t)
	dir := t.TempDir()
	producer := filepath.Join(dir, "producer.db")
	receiver := filepath.Join(dir, "receiver.db")
	tokenPath := filepath.Join(dir, "test.token")
	if err := os.WriteFile(tokenPath, []byte("test-only-token-0123456789abcdef0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := packageManifest(t, "v1")
	output, err := exec.Command(filepath.Join(root, "core"), "--manifest", manifest, "--db", producer).CombinedOutput()
	if err != nil {
		t.Fatal(err, string(output))
	}
	endpoint := startReceiver(t, filepath.Join(root, "http-receiver"), receiver, tokenPath)
	for _, expected := range []string{"delivered", "idle"} {
		output, err := exec.Command(filepath.Join(root, "outbox-worker"), "--db", producer, "--endpoint", endpoint, "--token-file", tokenPath, "--once").CombinedOutput()
		if err != nil {
			t.Fatal(err, string(output))
		}
		var result struct {
			Delivery outbox.Outcome        `json:"delivery"`
			Outbox   engine.DeliveryCounts `json:"outbox"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err, string(output))
		}
		if result.Delivery.State != expected || result.Outbox.Delivered != 1 || result.Outbox.Pending != 0 || result.Outbox.Leased != 0 {
			t.Fatal(string(output))
		}
		t.Log(string(output))
	}
	inbox, err := outbox.OpenInbox(context.Background(), receiver)
	if err != nil {
		t.Fatal(err)
	}
	defer inbox.Close()
	if n, err := inbox.Counts(context.Background()); err != nil || n != (outbox.InboxCounts{Events: 1, Receipts: 1}) {
		t.Fatal(n, err)
	}
	s, err := engine.OpenSQLite(context.Background(), producer, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := engine.NewWithStore(nil, s)
	if readState(t, e)["actor-001"].Stats["en"] != 20 || readState(t, e)["actor-002"].Stats["hp"] != 60 || readCounts(t, e) != (engine.Counts{Results: 1, Mutations: 2, Outbox: 1}) {
		t.Fatal("HTTP delivery changed game state")
	}
}
