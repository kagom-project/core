package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"

	"github.com/kagom-project/core/internal/identity"
)

func TestInstalledCombatPersistentGame(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "packages")
	archive := filepath.Join(filepath.Dir(artifacts(t)), "dist", "combat-query.zip")
	install := func(archive string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(artifacts(t), "addon-install"), "-root", root, "-zip", archive)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("addon-install: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	path := install(archive)
	if again := install(archive); again != path {
		t.Fatal("repeated install", again)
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
	checkStatus := func(m *addonmanager.Manager, enabled bool, state, reason string) {
		t.Helper()
		got, err := settings.Status(ctx, "combat", m)
		if err != nil || got.Enabled != enabled || got.State != state || got.Reason != reason {
			t.Fatal("runtime status", got, err)
		}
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
	defer m.Close()
	checkStatus(m, false, "INACTIVE", "DISABLED")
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
	checkStatus(m, true, "READY", "")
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
	nextPath := install(nextArchive)
	if nextPath == path {
		t.Fatal("install updated distribution", nextPath)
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

	checkStatus(m, true, "READY", "")
	if err := m.Kill(); err != nil {
		t.Fatal(err)
	}
	<-m.Exited()
	checkStatus(m, true, "BLOCKED", "PROCESS_STOPPED")
	if err := settings.SetEnabled(ctx, m, false); err != nil {
		t.Fatal(err)
	}
	checkStatus(m, false, "INACTIVE", "PROCESS_STOPPED")
	if err := settings.SetEnabled(ctx, m, true); err != nil {
		t.Fatal(err)
	}
	checkStatus(m, true, "BLOCKED", "PROCESS_STOPPED")
	retry := platformInput("attack-after-stop", a.ID, b.ID, principal.RecoveryEpoch)
	if _, err := p.Execute(ctx, one.Token, retry, d.Revision); err == nil {
		t.Fatal("stopped addon admitted action")
	}
	m.Close()
	if failed, err := settings.Start(ctx, filepath.Join(dir, "missing.json"), nil); err == nil || failed != nil {
		t.Fatal("missing manifest started")
	}
	checkStatus(nil, true, "BLOCKED", "NOT_RUNNING")
	m, err = settings.Start(ctx, path, []string{"stats.read"})
	if err != nil {
		t.Fatal(err)
	}
	checkStatus(m, true, "BLOCKED", "CAPABILITY_MISSING")
	m.Close()
	m = start()
	defer m.Close()
	checkStatus(m, true, "READY", "")
	p, err = engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	target, err = p.Get(ctx, one.Token, b.ID)
	if err != nil || target.Stats["sample.hp"] != 20 {
		t.Fatal(target, err)
	}
	saved, err = p.Lookup(ctx, one.Token, input)
	if err != nil || saved.ExecutionID != result.ExecutionID {
		t.Fatal(saved, err)
	}
}
