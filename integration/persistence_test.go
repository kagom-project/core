package integration

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kagom-project/core/internal/engine"
)

func TestSQLiteCoreProcessRestarts(t *testing.T) {
	root := artifacts(t)
	core := filepath.Join(root, "core")
	manifest := packageManifest(t, "v1")
	db := filepath.Join(t.TempDir(), "game.db")
	for _, step := range []struct {
		id, version string
		en, hp      int64
		counts      engine.Counts
	}{
		{"persisted", "1", 20, 60, engine.Counts{Results: 1, Mutations: 2, Outbox: 1}},
		{"persisted", "1", 20, 60, engine.Counts{Results: 1, Mutations: 2, Outbox: 1}},
		{"next", "2", 10, 20, engine.Counts{Results: 2, Mutations: 4, Outbox: 2}},
	} {
		output, err := exec.Command(core, "--manifest", manifest, "--db", db, "--request-id", step.id, "--actor-version", step.version, "--target-version", step.version).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(output))
		}
		var result struct {
			State  map[string]engine.Actor `json:"state"`
			Counts engine.Counts           `json:"counts"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err, string(output))
		}
		if result.State["actor-001"].Stats["en"] != step.en || result.State["actor-002"].Stats["hp"] != step.hp || result.Counts != step.counts {
			t.Fatal(string(output))
		}
		t.Logf("Core restart request=%s expectedVersion=%s: EN=%d HP=%d records=%+v", step.id, step.version, step.en, step.hp, result.Counts)
	}
	if output, err := exec.Command(core, "--manifest", manifest, "--db", db, "--request-id", "stale").CombinedOutput(); err == nil {
		t.Fatal("stale request accepted", string(output))
	}
	store, err := engine.OpenSQLite(context.Background(), db, engine.InitialActors())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := engine.NewWithStore(nil, store)
	if readState(t, e)["actor-001"].Stats["en"] != 10 || readCounts(t, e) != (engine.Counts{Results: 2, Mutations: 4, Outbox: 2}) {
		t.Fatal("rejected stale request changed database")
	}
}
