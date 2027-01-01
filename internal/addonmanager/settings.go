package addonmanager

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kagom-project/core/internal/execution"
	_ "modernc.org/sqlite"
)

// Settings stores operator intent independently of process health.
// The database is dedicated to addon settings.
type Settings struct {
	db *sql.DB
}

func OpenSettings(ctx context.Context, path string) (*Settings, error) {
	if path == "" {
		return nil, errors.New("addon settings database required")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{
		"PRAGMA synchronous=FULL",
		"CREATE TABLE IF NOT EXISTS addon_settings(addon_id TEXT PRIMARY KEY, enabled INTEGER NOT NULL CHECK(enabled IN (0,1)))",
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Settings{db: db}, nil
}

func (s *Settings) Close() error { return s.db.Close() }

func (s *Settings) Enabled(ctx context.Context, addonID string) (bool, error) {
	var enabled bool
	err := s.db.QueryRowContext(ctx, "SELECT enabled FROM addon_settings WHERE addon_id=?", addonID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return enabled, err
}

func (s *Settings) save(ctx context.Context, addonID string, enabled bool) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO addon_settings(addon_id,enabled) VALUES(?,?) ON CONFLICT(addon_id) DO UPDATE SET enabled=excluded.enabled", addonID, enabled)
	return err
}

// Start loads the saved setting. Installing an addon alone does not enable it.
func (s *Settings) Start(ctx context.Context, manifestPath string, granted []string) (*Manager, error) {
	manifest, executable, err := validateManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	enabled, err := s.Enabled(ctx, manifest.AddonID)
	if err != nil {
		return nil, err
	}
	if manifest.ProtocolVersion != "2" || len(manifest.Requires) != 0 {
		return nil, errors.New("managed single-addon settings require protocol 2 without dependencies")
	}
	return startValidated(ctx, manifest, executable, execution.Policy{Enabled: enabled, Granted: granted})
}

// SetEnabled is called by the owning Core process after operator authorization.
func (s *Settings) SetEnabled(ctx context.Context, manager *Manager, enabled bool) error {
	return manager.SetEnabled(enabled, func() error {
		return s.save(ctx, manager.Manifest.AddonID, enabled)
	})
}

// RuntimeStatus contains the persisted operator intent and runtime-only
// admission status. Full game readiness additionally requires game checks.
type RuntimeStatus struct {
	Enabled bool
	State   string
	Reason  string
}

// Status reads a running manager atomically with its admission policy.
// A missing manager represents an installed addon that has not started.
func (s *Settings) Status(ctx context.Context, addonID string, m *Manager) (RuntimeStatus, error) {
	if m != nil {
		if m.Manifest.AddonID != addonID || m.hub == nil {
			return RuntimeStatus{}, errors.New("runtime identity or protocol mismatch")
		}
		enabled, reason := m.hub.RuntimeStatus()
		return runtimeStatus(enabled, reason), nil
	}
	enabled, err := s.Enabled(ctx, addonID)
	if err != nil {
		return RuntimeStatus{}, err
	}
	return runtimeStatus(enabled, "NOT_RUNNING"), nil
}

func runtimeStatus(enabled bool, reason string) RuntimeStatus {
	state := "BLOCKED"
	if !enabled {
		state = "INACTIVE"
	}
	if enabled && reason == "" {
		state = "READY"
	}
	return RuntimeStatus{Enabled: enabled, State: state, Reason: reason}
}
