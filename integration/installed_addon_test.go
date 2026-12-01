package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"game-platform-poc/core/internal/addonmanager"
	"game-platform-poc/core/internal/engine"

	"game-platform-poc/core/internal/identity"
)

func TestInstalledCombatPersistentGame(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "packages")
	archive := filepath.Join(filepath.Dir(artifacts(t)), "dist", "combat-query.zip")
	path, err := addonmanager.InstallZIP(root, archive)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := addonmanager.InstallZIP(root, archive); err != nil || again != path {
		t.Fatal("repeated install", again, err)
	}
	settingsPath := filepath.Join(dir, "addons.db")
	settings, err := addonmanager.OpenSettings(ctx, settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { settings.Close() }()
	start := func() *addonmanager.Manager {
		t.Helper()
		m, err := settings.Start(ctx, path, []string{"stats.read", "stats.adjust"})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	d := platformDefinition(t)
	ops, err := identity.Open(ctx, filepath.Join(dir, "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	gamePath := filepath.Join(dir, "game.db")
	game, err := engine.OpenConfiguredSQLite(ctx, gamePath, d)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { game.Close() }()
	m := start()
	p, err := engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	one, two := platformSession(t, ops, "one"), platformSession(t, ops, "two")
	principal, err := ops.Resolve(ctx, one.Token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.CreateActor(ctx, one.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateActor(ctx, two.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
	if err != nil {
		t.Fatal(err)
	}
	input := platformInput("attack", a.ID, b.ID, principal.RecoveryEpoch)
	if _, err := p.Execute(ctx, one.Token, input, d.Revision); err == nil {
		t.Fatal("new installation admitted action before enable")
	}
	if err := settings.SetEnabled(ctx, m, true); err != nil {
		t.Fatal(err)
	}
	result, err := p.Execute(ctx, one.Token, input, d.Revision)
	m.Close()
	if err != nil || result.State != engine.RequestCommitted {
		t.Fatal(result, err)
	}
	game.Close()
	if err := settings.Close(); err != nil {
		t.Fatal(err)
	}
	settings, err = addonmanager.OpenSettings(ctx, settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if enabled, err := settings.Enabled(ctx, m.Manifest.AddonID); err != nil || !enabled {
		t.Fatal("enabled state not persisted", enabled, err)
	}
	game, err = engine.OpenConfiguredSQLite(ctx, gamePath, d)
	if err != nil {
		t.Fatal(err)
	}
	m = start()
	defer m.Close()
	p, err = engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := p.Lookup(ctx, one.Token, input)
	if err != nil || saved.ExecutionID != result.ExecutionID {
		t.Fatal(saved, err)
	}
	target, err := p.Get(ctx, one.Token, b.ID)
	if err != nil || target.Stats["sample.hp"] != 60 {
		t.Fatal(target, err)
	}
	if err := settings.SetEnabled(ctx, m, false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Execute(ctx, one.Token, platformInput("disabled", a.ID, b.ID, principal.RecoveryEpoch), d.Revision); err == nil {
		t.Fatal("disabled addon admitted action")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	m.Close()
	nextArchive := filepath.Join(filepath.Dir(artifacts(t)), "dist", "combat-query-next.zip")
	nextPath, err := addonmanager.InstallZIP(root, nextArchive)
	if err != nil || nextPath == path {
		t.Fatal("install updated distribution", nextPath, err)
	}
	if err := settings.Close(); err != nil {
		t.Fatal(err)
	}
	settings, err = addonmanager.OpenSettings(ctx, settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	path = nextPath
	m = start()
	defer m.Close()
	if m.Manifest.Version != "1.1.0" {
		t.Fatal("updated distribution not loaded")
	}
	p, err = engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	saved, err = p.Lookup(ctx, one.Token, input)
	if err != nil || saved.ExecutionID != result.ExecutionID {
		t.Fatal(saved, err)
	}
	if _, err := p.Execute(ctx, one.Token, platformInput("attack-next", a.ID, b.ID, principal.RecoveryEpoch), d.Revision); err == nil {
		t.Fatal("updated addon ignored saved disabled state")
	}
	if err := settings.SetEnabled(ctx, m, true); err != nil {
		t.Fatal(err)
	}
	second, err := p.Execute(ctx, one.Token, platformInput("attack-next", a.ID, b.ID, principal.RecoveryEpoch), d.Revision)
	if err != nil || second.State != engine.RequestCommitted {
		t.Fatal(second, err)
	}
	target, err = p.Get(ctx, one.Token, b.ID)
	if err != nil || target.Stats["sample.hp"] != 20 {
		t.Fatal(target, err)
	}
}
