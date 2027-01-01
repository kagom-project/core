package addonmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/kagom-project/core/internal/execution"
)

func fixtureManifest(t *testing.T, m Manifest) string {
	t.Helper()
	dir := t.TempDir()
	binary := []byte("not a runnable executable; this is an admission-only test")
	sum := sha256.Sum256(binary)
	m.OS = runtime.GOOS
	m.Arch = runtime.GOARCH
	m.Executable = "fixture"
	m.SHA256 = hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(dir, m.Executable), binary, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func typed(id string) Manifest {
	return Manifest{AddonID: id, Version: "1.0.0", ProtocolVersion: "2", Actions: []string{id + ".run"}, Capabilities: []string{"stats.read", "stats.adjust"}}
}
func TestGenericAdmission(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(*Manifest)
		valid bool
	}{
		{"typed multiple actions", func(m *Manifest) { m.Actions = append(m.Actions, "currency.transfer") }, true},
		{"foreign namespace", func(m *Manifest) { m.Actions = []string{"combat.attack"} }, false},
		{"duplicate", func(m *Manifest) { m.Actions = append(m.Actions, m.Actions[0]) }, false},
		{"empty namespace suffix", func(m *Manifest) { m.Actions = []string{"currency."} }, false},
		{"malformed id", func(m *Manifest) { m.AddonID = "../currency" }, false},
		{"unexpected capability", func(m *Manifest) { m.Capabilities = append(m.Capabilities, "db.write") }, false},
		{"legacy noncombat", func(m *Manifest) { m.ProtocolVersion = "1" }, false},
		{"dependency declaration", func(m *Manifest) { m.Requires = []Dependency{{AddonID: "inventory", Version: "1.0.0"}} }, true},
		{"self dependency", func(m *Manifest) { m.Requires = []Dependency{{AddonID: "currency", Version: "1.0.0"}} }, false},
		{"duplicate dependency", func(m *Manifest) {
			m.Requires = []Dependency{{AddonID: "inventory", Version: "1.0.0"}, {AddonID: "inventory", Version: "1.0.0"}}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := typed("currency")
			c.edit(&m)
			_, _, err := validateManifest(fixtureManifest(t, m))
			if (err == nil) != c.valid {
				t.Fatal(err)
			}
		})
	}
}
func TestExplicitDependencyOrder(t *testing.T) {
	inventory, currency, shop := typed("inventory"), typed("currency"), typed("shop")
	shop.Requires = []Dependency{{"inventory", "1.0.0"}, {"currency", "1.0.0"}}
	order, err := orderManifests([]Manifest{shop, inventory, currency})
	if err != nil || !reflect.DeepEqual(order, []string{"currency", "inventory", "shop"}) {
		t.Fatal(order, err)
	}
	for _, set := range [][]Manifest{{shop, currency}, {shop, currency, inventory, inventory}} {
		if _, err := orderManifests(set); err == nil {
			t.Fatal("invalid set accepted")
		}
	}
	wrong := inventory
	wrong.Version = "2.0.0"
	if _, err := orderManifests([]Manifest{shop, currency, wrong}); err == nil {
		t.Fatal("version mismatch accepted")
	}
	inventory.Requires = []Dependency{{"shop", "1.0.0"}}
	if _, err := orderManifests([]Manifest{shop, currency, inventory}); err == nil {
		t.Fatal("cycle accepted")
	}
}
func TestDependentAddonCannotStartAlone(t *testing.T) {
	m := typed("shop")
	m.Requires = []Dependency{{"currency", "1.0.0"}}
	path := fixtureManifest(t, m)
	policy := execution.Policy{Enabled: true, Granted: m.Capabilities}
	if x, err := StartWithPolicy(context.Background(), path, policy); err == nil || x != nil {
		t.Fatal("dependency skipped")
	}
	if x, err := StartSet(context.Background(), []SetEntry{{path, policy}}); err == nil || x != nil {
		t.Fatal("missing dependency started")
	}
}
