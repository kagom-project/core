package integration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"game-platform-poc/core/internal/addonmanager"
	"game-platform-poc/core/internal/engine"
)

func TestTwoDefinitionsOneCombatProcess(t *testing.T) {
	path := packageManifest(t, "v1")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest addonmanager.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Capabilities = []string{"stats.read", "stats.adjust"}
	raw, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	m, err := addonmanager.Start(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	root := filepath.Dir(artifacts(t))
	for _, tc := range []struct {
		file, energy, health   string
		wantEnergy, wantHealth int64
	}{
		{"combat-energy.json", "game.en", "game.hp", 20, 60},
		{"combat-stamina.json", "game.stamina", "game.vitality", 65, 175},
	} {
		t.Run(tc.file, func(t *testing.T) {
			f, err := os.Open(filepath.Join(root, "examples", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			d, err := engine.LoadDefinition(f)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			e, err := engine.NewConfigured(m.Client, d)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err = e.Execute(ctx, request("one", 1, 1)); err != nil {
				t.Fatal(err)
			}
			if _, err = e.Execute(ctx, request("one", 1, 1)); err != nil {
				t.Fatal(err)
			}
			state, err := e.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			counts, err := e.Counts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if state["actor-001"].Stats[tc.energy] != tc.wantEnergy || state["actor-002"].Stats[tc.health] != tc.wantHealth || counts.Results != 1 || counts.Mutations != 2 || counts.Outbox != 1 {
				t.Fatal(state, counts)
			}
			if _, err = e.Execute(ctx, request("stale", 1, 1)); !errors.Is(err, engine.ErrConflict) {
				t.Fatal(err)
			}
			d.Energy.Initial = d.Cost - 1
			e, err = engine.NewConfigured(m.Client, d)
			if err != nil {
				t.Fatal(err)
			}
			res, err := e.Execute(ctx, request("low", 1, 1))
			if err != nil || res.Rejection != "INSUFFICIENT_EN" {
				t.Fatal(res, err)
			}
			counts, _ = e.Counts(ctx)
			if counts.Mutations != 0 || counts.Outbox != 0 {
				t.Fatal(counts)
			}
		})
	}
}
