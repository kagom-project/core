package integration

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/outbox"
)

func TestOutboxWorkerProcessRestarts(t *testing.T) {
	root := artifacts(t)
	dir := t.TempDir()
	producer := filepath.Join(dir, "producer.db")
	receiver := filepath.Join(dir, "receiver.db")
	manifest := packageManifest(t, "v1")
	seed := func(id, version string) {
		t.Helper()
		output, err := exec.Command(filepath.Join(root, "core"), "--manifest", manifest, "--db", producer, "--request-id", id, "--actor-version", version, "--target-version", version).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(output))
		}
	}
	deliver := func(expected string, receipts int) {
		t.Helper()
		output, err := exec.Command(filepath.Join(root, "outbox-worker"), "--db", producer, "--inbox", receiver, "--once").CombinedOutput()
		if err != nil {
			t.Fatal(err, string(output))
		}
		var result struct {
			Delivery outbox.Outcome        `json:"delivery"`
			Inbox    outbox.InboxCounts    `json:"inbox"`
			Outbox   engine.DeliveryCounts `json:"outbox"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err, string(output))
		}
		if result.Delivery.State != expected || result.Inbox.Receipts != receipts || result.Inbox.Events != receipts || result.Outbox.Delivered != receipts || result.Outbox.Pending != 0 || result.Outbox.Leased != 0 {
			t.Fatal(string(output))
		}
		t.Log(string(output))
	}
	seed("first", "1")
	deliver("delivered", 1)
	deliver("idle", 1)
	seed("second", "2")
	deliver("delivered", 2)
	deliver("idle", 2)
	s, err := engine.OpenSQLite(context.Background(), producer, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := engine.NewWithStore(nil, s)
	if readState(t, e)["actor-001"].Stats["en"] != 10 || readState(t, e)["actor-002"].Stats["hp"] != 20 || readCounts(t, e) != (engine.Counts{Results: 2, Mutations: 4, Outbox: 2}) {
		t.Fatal("worker changed game state")
	}
	if n, err := s.DeliveryCounts(context.Background(), time.Now()); err != nil || n.Delivered != 2 {
		t.Fatal(n, err)
	}
}
