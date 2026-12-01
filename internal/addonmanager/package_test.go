package addonmanager

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestInstallZIPValidation(t *testing.T) {
	for _, mode := range []string{"valid", "checksum-mismatch", "incompatible-protocol", "missing-file", "duplicate-entry"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			archive := filepath.Join(dir, "test.zip")
			f, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			w := zip.NewWriter(f)
			content := []byte("fixture executable")
			sum := sha256.Sum256(content)
			m := Manifest{AddonID: "combat", Version: "1.0.0", ProtocolVersion: "2", OS: runtime.GOOS,
				Arch: runtime.GOARCH, Executable: "combat", SHA256: hex.EncodeToString(sum[:]),
				Actions: []string{"combat.attack"}, Capabilities: []string{"stats.read", "stats.adjust"}}
			if mode == "checksum-mismatch" {
				m.SHA256 = ""
			}
			if mode == "incompatible-protocol" {
				m.ProtocolVersion = "unknown"
			}
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			add := func(name string, value []byte) {
				t.Helper()
				entry, err := w.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := entry.Write(value); err != nil {
					t.Fatal(err)
				}
			}
			add("manifest.json", data)
			if mode != "missing-file" {
				name := "combat"
				if mode == "duplicate-entry" {
					name = "manifest.json"
				}
				add(name, content)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "installed")
			path, err := InstallZIP(root, archive)
			if mode == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				if again, err := InstallZIP(root, archive); err != nil || again != path {
					t.Fatal("repeat install", again, err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid package accepted")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatal("invalid package left installed data", err)
			}
		})
	}
}
