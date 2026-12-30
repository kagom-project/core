package integration

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func artifacts(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("POC_ARTIFACTS")
	if dir == "" {
		t.Skip("set POC_ARTIFACTS after scripts/build.sh to run real-process tests")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("distribution target is linux/amd64")
	}
	return dir
}
func installZip(t *testing.T, name, dir string) string {
	t.Helper()
	r, err := zip.OpenReader(name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	seen := map[string]bool{}
	for _, f := range r.File {
		if (f.Name != "combat" && f.Name != "manifest.json") || seen[f.Name] || f.UncompressedSize64 > 32*1024*1024 {
			t.Fatal("invalid test package", f.Name)
		}
		seen[f.Name] = true
		input, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(io.LimitReader(input, 32*1024*1024+1))
		input.Close()
		if err != nil || len(data) > 32*1024*1024 {
			t.Fatal("package size/read error", err)
		}
		mode := os.FileMode(0600)
		if f.Name == "combat" {
			mode = 0700
		}
		if err := os.WriteFile(filepath.Join(dir, f.Name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 {
		t.Fatal("incomplete package")
	}
	return filepath.Join(dir, "manifest.json")
}
func packageManifest(t *testing.T, mode string) string {
	t.Helper()
	root := artifacts(t)
	dir := t.TempDir()
	if mode == "v1" || mode == "v2" {
		return installZip(t, filepath.Join(filepath.Dir(root), "dist", "combat-"+mode+".zip"), dir)
	}
	data, err := os.ReadFile(filepath.Join(root, "fault-"+mode))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := os.WriteFile(filepath.Join(dir, "combat"), data, 0700); err != nil {
		t.Fatal(err)
	}
	m := addonmanager.Manifest{AddonID: "combat", Version: "1.0.0", ProtocolVersion: "1", OS: "linux", Arch: "amd64", Executable: "combat", SHA256: hex.EncodeToString(sum[:]), Actions: []string{"combat.attack"}, Capabilities: []string{"stat.adjust:en", "stat.adjust:hp"}}
	b, _ := json.Marshal(m)
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func start(t *testing.T, mode string) *addonmanager.Manager {
	t.Helper()
	m, err := addonmanager.Start(context.Background(), packageManifest(t, mode))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}
func request(id string, a, b uint64) engine.Request {
	return engine.Request{RequestID: id, Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": a, "actor-002": b}}
}

func TestUDSAttackReplayStaleAndInsufficientEN(t *testing.T) {
	m := start(t, "v1")
	if m.Description.AddonVersion != "1.0.0" {
		t.Fatal(m.Description)
	}
	e := engine.New(m.Client, engine.InitialActors())
	r := request("req-001", 1, 1)
	first, err := e.Execute(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if readState(t, e)["actor-001"].Stats["en"] != 20 || readState(t, e)["actor-002"].Stats["hp"] != 60 {
		t.Fatal(readState(t, e))
	}
	t.Log("fixed attack: EN30 -> 20, HP100 -> 60; Describe and Health passed over UDS")
	second, err := e.Execute(context.Background(), r)
	if err != nil || !reflect.DeepEqual(first, second) || readCounts(t, e).Outbox != 1 {
		t.Fatal("replay", second, err)
	}
	if _, err := e.Execute(context.Background(), request("stale", 1, 1)); !errors.Is(err, engine.ErrConflict) {
		t.Fatal(err)
	}
	initial := engine.InitialActors()
	initial[0].Stats["en"] = 5
	low := engine.New(m.Client, initial)
	before := readState(t, low)
	rejected, err := low.Execute(context.Background(), request("low", 1, 1))
	if err != nil || rejected.Rejection != "INSUFFICIENT_EN" || !reflect.DeepEqual(before, readState(t, low)) || readCounts(t, low).Outbox != 0 {
		t.Fatal(rejected, err)
	}
}

func TestCrashDuringRPCAndExplicitRecovery(t *testing.T) {
	m := start(t, "crash")
	e := engine.New(m.Client, engine.InitialActors())
	before := readState(t, e)
	_, err := e.Execute(context.Background(), request("crash", 1, 1))
	if status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	select {
	case <-m.Exited():
	case <-time.After(time.Second):
		t.Fatal("exit not observed")
	}
	if !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e).Outbox != 0 {
		t.Fatal("partial commit")
	}
	healthy := start(t, "v1")
	recovered := engine.New(healthy.Client, engine.InitialActors())
	if _, err := recovered.Execute(context.Background(), request("crash", 1, 1)); err != nil {
		t.Fatal(err)
	}
	t.Log("exit(17) during ExecuteAction: Unavailable, unchanged state; explicit restart succeeds")
}

func TestDeadlineAndKilledProcess(t *testing.T) {
	slow := start(t, "delay")
	e := engine.New(slow.Client, engine.InitialActors())
	before := readState(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.Execute(ctx, request("deadline", 1, 1)); status.Code(err) != codes.DeadlineExceeded {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e).Outbox != 0 {
		t.Fatal("deadline mutated state")
	}
	healthy := start(t, "v1")
	if err := healthy.Kill(); err != nil {
		t.Fatal(err)
	}
	<-healthy.Exited()
	e = engine.New(healthy.Client, engine.InitialActors())
	if _, err := e.Execute(context.Background(), request("killed", 1, 1)); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, readState(t, e)) {
		t.Fatal("killed process mutated state")
	}
}

func TestStartupAndCompatibilityRejections(t *testing.T) {
	for _, mode := range []string{"describe", "startup-exit"} {
		t.Run(mode, func(t *testing.T) {
			m, err := addonmanager.Start(context.Background(), packageManifest(t, mode))
			if err == nil {
				m.Close()
				t.Fatal("expected rejection")
			}
		})
	}
	for _, name := range []string{"protocol", "os", "arch", "checksum", "version", "capability"} {
		t.Run(name, func(t *testing.T) {
			path := packageManifest(t, "v1")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var m addonmanager.Manifest
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "protocol":
				m.ProtocolVersion = "2"
			case "os":
				m.OS = "windows"
			case "arch":
				m.Arch = "arm64"
			case "checksum":
				m.SHA256 = "bad"
			case "version":
				m.Version = "9"
			case "capability":
				m.Capabilities = []string{"admin"}
			}
			b, _ = json.Marshal(m)
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			manager, err := addonmanager.Start(context.Background(), path)
			if err == nil {
				manager.Close()
				t.Fatal("incompatible package accepted")
			}
		})
	}
}

func TestZIPBinaryReplacementWithoutRebuildingCore(t *testing.T) {
	root := artifacts(t)
	core := filepath.Join(root, "core")
	before, err := os.ReadFile(core)
	if err != nil {
		t.Fatal(err)
	}
	coreHash := sha256.Sum256(before)
	dir := t.TempDir()
	for _, test := range []struct {
		version string
		hp      int64
	}{{"v1", 60}, {"v2", 50}} {
		manifest := installZip(t, filepath.Join(filepath.Dir(root), "dist", "combat-"+test.version+".zip"), dir)
		output, err := exec.Command(core, "--manifest", manifest).Output()
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			State map[string]engine.Actor `json:"state"`
			Addon struct {
				Version string `json:"addon_version"`
			} `json:"addon"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err, string(output))
		}
		if result.State["actor-002"].Stats["hp"] != test.hp || result.State["actor-001"].Stats["en"] != 20 {
			t.Fatal(string(output))
		}
		t.Logf("same Core executable with %s: HP=%d addon=%s", test.version, test.hp, result.Addon.Version)
	}
	after, err := os.ReadFile(core)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(after) != coreHash {
		t.Fatal("Core changed")
	}
	t.Logf("unchanged Core SHA256: %x", coreHash)
}

func readState(t *testing.T, e *engine.Engine) map[string]engine.Actor {
	t.Helper()
	state, err := e.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return state
}
func readCounts(t *testing.T, e *engine.Engine) engine.Counts {
	t.Helper()
	counts, err := e.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return counts
}
