package addonmanager

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxPackageBytes = 64 << 20

// InstallZIP installs an immutable, content-addressed package under a
// dedicated operator-owned directory. Activation is a separate operation.
func InstallZIP(root, archive string) (string, error) {
	input, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPackageBytes {
		return "", errors.New("invalid package size or type")
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	reader, err := zip.NewReader(input, info.Size())
	if err != nil {
		return "", err
	}
	// The current manifest describes exactly two flat files.
	if len(reader.File) != 2 {
		return "", errors.New("package must contain manifest and executable")
	}
	seen := map[string]bool{}
	var total uint64
	for _, file := range reader.File {
		name := file.Name
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:") ||
			filepath.Base(name) != name || !file.Mode().IsRegular() || seen[strings.ToLower(name)] {
			return "", errors.New("invalid package entry")
		}
		seen[strings.ToLower(name)] = true
		if file.UncompressedSize64 > maxPackageBytes-total {
			return "", errors.New("package exceeds expanded size limit")
		}
		total += file.UncompressedSize64
		if err := extractPackageFile(stage, file); err != nil {
			return "", err
		}
	}
	manifest, executable, err := validateManifest(filepath.Join(stage, "manifest.json"))
	if err != nil {
		return "", err
	}
	if manifest.Executable == "manifest.json" || len(seen) != 2 || !seen[strings.ToLower(manifest.Executable)] {
		return "", errors.New("package executable missing")
	}
	if err = os.Chmod(executable, 0700); err != nil {
		return "", err
	}
	// Derive the destination from the exact validated files, not ZIP metadata.
	data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	destination := filepath.Join(root, hex.EncodeToString(digest[:]))
	path := filepath.Join(destination, "manifest.json")
	if err = os.Rename(stage, destination); err != nil {
		// Concurrent or repeated installs of identical content are idempotent.
		existing, readErr := os.ReadFile(path)
		if readErr != nil || string(existing) != string(data) {
			return "", err
		}
		if _, _, readErr = validateManifest(path); readErr != nil {
			return "", readErr
		}
	}
	return path, nil
}

func extractPackageFile(dir string, file *zip.File) error {
	source, err := file.Open()
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(filepath.Join(dir, file.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(target, io.LimitReader(source, int64(file.UncompressedSize64)+1))
	closeErr := target.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if uint64(n) != file.UncompressedSize64 {
		return errors.New("package entry size mismatch")
	}
	return nil
}
