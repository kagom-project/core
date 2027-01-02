// Package player is the experimental server-side embedding API for Kagom Core.
// It accepts server-verified sessions and player intents, never effect plans.
package player

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/kagom-project/core/internal/addonmanager"
	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/execution"
	"github.com/kagom-project/core/internal/identity"
)

// Config is trusted host configuration. The data directory must be dedicated
// to one Core instance and must not contain an existing application's saves.
type Config struct {
	DataDir             string
	Definition          io.Reader
	ManifestPath        string
	GrantedCapabilities []string
}

// These are the existing validated, visibility-filtered player contracts.
type (
	PlayerInput      = engine.PlayerInput
	State            = engine.PlayerState
	Actor            = engine.PublicActor
	ActionForm       = engine.ActionForm
	RequestView      = engine.RequestView
	RequestState     = engine.RequestState
	LoginTicket      = identity.LoginTicket
	VerifiedIdentity = identity.Verified
	Session          = identity.Session
)

const (
	Processing  = engine.RequestProcessing
	Retryable   = engine.RequestRetryable
	Committed   = engine.RequestCommitted
	Rejected    = engine.RequestRejected
	Unavailable = engine.RequestUnavailable
)

var (
	ErrInvalid           = engine.ErrInvalid
	ErrConflict          = engine.ErrConflict
	ErrRequestReuse      = engine.ErrRequestReuse
	ErrUnauthenticated   = identity.ErrUnauthenticated
	ErrForbidden         = identity.ErrForbidden
	ErrTargetUnavailable = engine.ErrTargetUnavailable
)

// Game owns a configured Core and its independent addon processes.
// Close after draining all host requests. Do not open concurrently on the same
// data directory: startup fences earlier request-processing instances.
type Game struct {
	game     *engine.SQLiteStore
	ids      *identity.Store
	addons   []*addonmanager.Manager
	platform *engine.Platform
	once     sync.Once
	closeErr error
}

// AddonConfig binds a trusted manifest to the capabilities explicitly
// granted to that individual addon by the host.
type AddonConfig struct {
	ManifestPath        string
	GrantedCapabilities []string
}

// Open validates the definition and starts one typed addon. For games that
// select several independent addons, use OpenSet.
func Open(ctx context.Context, config Config) (*Game, error) {
	return OpenSet(ctx, config.DataDir, config.Definition, []AddonConfig{{ManifestPath: config.ManifestPath, GrantedCapabilities: config.GrantedCapabilities}})
}

// OpenSet opens one Core with an explicitly selected set of typed addons.
// Dependencies are exact versions, checked before any process starts; no
// dependency is automatically installed or granted permission. This slice
// supports routing separate actions, not nested addon calls or dynamic
// enable/disable orchestration.
func OpenSet(ctx context.Context, dataDir string, source io.Reader, addons []AddonConfig) (_ *Game, err error) {
	if dataDir == "" || source == nil || len(addons) == 0 {
		return nil, ErrInvalid
	}
	definition, err := engine.LoadDefinition(source)
	if err != nil {
		return nil, err
	}
	if definition.Runtime == nil {
		return nil, ErrInvalid
	}
	entries := make([]addonmanager.SetEntry, 0, len(addons))
	for _, a := range addons {
		if a.ManifestPath == "" {
			return nil, ErrInvalid
		}
		entries = append(entries, addonmanager.SetEntry{ManifestPath: a.ManifestPath, Policy: execution.Policy{Enabled: true, Granted: append([]string(nil), a.GrantedCapabilities...)}})
	}
	g := &Game{}
	defer func() {
		if err != nil {
			_ = g.Close()
		}
	}()
	g.addons, err = addonmanager.StartSet(ctx, entries)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	gamePath, opsPath := filepath.Join(dataDir, "game.db"), filepath.Join(dataDir, "operations.db")
	for _, path := range []string{gamePath, opsPath} {
		info, e := os.Lstat(path)
		if e == nil && !info.Mode().IsRegular() {
			return nil, ErrInvalid
		}
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
	}
	gi, ge := os.Stat(gamePath)
	oi, oe := os.Stat(opsPath)
	if ge == nil && oe == nil && os.SameFile(gi, oi) {
		return nil, ErrInvalid
	}
	g.game, err = engine.OpenConfiguredSQLite(ctx, gamePath, definition)
	if err != nil {
		return nil, err
	}
	g.ids, err = identity.Open(ctx, opsPath)
	if err != nil {
		return nil, err
	}
	bindings := make([]engine.RuntimeBinding, 0, len(g.addons))
	for _, m := range g.addons {
		bindings = append(bindings, engine.RuntimeBinding{Runtime: m, Description: m.Description})
	}
	g.platform, err = engine.NewPlatformSet(ctx, g.game, g.ids, bindings)
	if err != nil {
		return nil, err
	}
	return g, nil
}

func (g *Game) Close() error {
	g.once.Do(func() {
		for i := len(g.addons) - 1; i >= 0; i-- {
			g.addons[i].Close()
		}
		if g.ids != nil {
			g.closeErr = errors.Join(g.closeErr, g.ids.Close())
		}
		if g.game != nil {
			g.closeErr = errors.Join(g.closeErr, g.game.Close())
		}
	})
	return g.closeErr
}

// BeginLogin reserves a login challenge for a trusted host's identity provider.
// clientKey is the host's bounded, trusted client-rate-limit key.
func (g *Game) BeginLogin(ctx context.Context, issuer, clientKey string) (LoginTicket, error) {
	return g.ids.BeginLoginForClient(ctx, issuer, clientKey)
}

// CompleteVerifiedLogin is server-only. The embedding host MUST have verified
// the provider's signature, issuer, audience, expiry, nonce and subject before
// calling it. Never decode an untrusted browser payload into VerifiedIdentity.
func (g *Game) CompleteVerifiedLogin(ctx context.Context, state string, proof VerifiedIdentity) (Session, error) {
	return g.ids.CompleteLogin(ctx, state, proof)
}

func (g *Game) Logout(ctx context.Context, token string) error {
	return g.ids.Logout(ctx, token)
}
func (g *Game) State(ctx context.Context, token string) (State, error) {
	return g.platform.State(ctx, token)
}
func (g *Game) CreateActor(ctx context.Context, token, requestID, actorType, revision, recoveryEpoch string) (Actor, error) {
	return g.platform.CreateActor(ctx, token, requestID, actorType, revision, recoveryEpoch)
}
func (g *Game) Get(ctx context.Context, token, actorID string) (Actor, error) {
	return g.platform.Get(ctx, token, actorID)
}
func (g *Game) Targets(ctx context.Context, token, actorType string, limit int) ([]Actor, error) {
	return g.platform.Targets(ctx, token, actorType, limit)
}
func (g *Game) Execute(ctx context.Context, token string, input PlayerInput, revision string) (RequestView, error) {
	return g.platform.Execute(ctx, token, input, revision)
}
func (g *Game) Lookup(ctx context.Context, token string, input PlayerInput) (RequestView, error) {
	return g.platform.Lookup(ctx, token, input)
}
