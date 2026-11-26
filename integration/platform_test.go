package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"game-platform-poc/core/internal/engine"
	"game-platform-poc/core/internal/identity"
)

func platformDefinition(t *testing.T) engine.Definition {
	t.Helper()
	f, err := os.Open(filepath.Join(filepath.Dir(artifacts(t)), "examples", "player-sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := engine.LoadDefinition(f)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPlatformActorCreationResumesBetweenDatabases(t *testing.T) {
	for _, window := range []string{"before-game-insert", "before-grant-activation"} {
		t.Run(window, func(t *testing.T) {
			ctx := context.Background()
			m := typedManager(t)
			d := platformDefinition(t)
			dir := t.TempDir()
			opsPath, gamePath := filepath.Join(dir, "operations.db"), filepath.Join(dir, "game.db")
			ops, err := identity.Open(ctx, opsPath)
			if err != nil {
				t.Fatal(err)
			}
			defer ops.Close()
			game, err := engine.OpenConfiguredSQLite(ctx, gamePath, d)
			if err != nil {
				t.Fatal(err)
			}
			defer game.Close()
			p, err := engine.NewPlatform(ctx, game, ops, m, m.Description)
			if err != nil {
				t.Fatal(err)
			}
			session := platformSession(t, ops, "creation-owner")
			other := platformSession(t, ops, "other")
			principal, err := ops.Resolve(ctx, session.Token)
			if err != nil {
				t.Fatal(err)
			}
			path, trigger := gamePath, `CREATE TRIGGER fail_actor_creation BEFORE INSERT ON actors BEGIN SELECT RAISE(ABORT,'test failed game write'); END`
			if window == "before-grant-activation" {
				path = opsPath
				trigger = `CREATE TRIGGER fail_actor_creation BEFORE UPDATE OF status ON actor_grants WHEN NEW.status='active' BEGIN SELECT RAISE(ABORT,'test failed grant activation'); END`
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.ExecContext(ctx, trigger); err != nil {
				t.Fatal(err)
			}
			if _, err = p.CreateActor(ctx, session.Token, "resumable", "sample.fighter", d.Revision, principal.RecoveryEpoch); err == nil {
				t.Fatal("injected failure did not stop creation")
			}
			grant, err := ops.ReserveActor(ctx, session.Token, "resumable", "sample.fighter", 1)
			if err != nil || grant.Status != "pending" {
				t.Fatal("lost reservation", grant, err)
			}
			if state, err := p.State(ctx, session.Token); err != nil || len(state.Actors) != 0 {
				t.Fatal("pending grant gave ownership", state, err)
			}
			if err = ops.WithActor(ctx, session.Token, grant.ActorID, "", func(identity.Principal, identity.ActorGrant) error { return nil }); !errors.Is(err, identity.ErrForbidden) {
				t.Fatal("pending actor controlled", err)
			}
			called := false
			if err = ops.ActivateActor(ctx, other.Token, grant.ActorID, func(identity.ActorGrant) error { called = true; return nil }); !errors.Is(err, identity.ErrForbidden) || called {
				t.Fatal("other account activated grant", err)
			}
			_, gameErr := game.Actor(ctx, grant.ActorID)
			if (window == "before-game-insert" && gameErr == nil) || (window == "before-grant-activation" && gameErr != nil) {
				t.Fatal("unexpected saga boundary", gameErr)
			}
			if _, err = db.ExecContext(ctx, "DROP TRIGGER fail_actor_creation"); err != nil {
				t.Fatal(err)
			}
			// Reinitialize Core execution management without discarding either DB.
			p, err = engine.NewPlatform(ctx, game, ops, m, m.Description)
			if err != nil {
				t.Fatal(err)
			}
			actor, err := p.CreateActor(ctx, session.Token, "resumable", "sample.fighter", d.Revision, principal.RecoveryEpoch)
			if err != nil || actor.ID != grant.ActorID {
				t.Fatal("creation did not resume original actor", actor, err)
			}
			again, err := p.CreateActor(ctx, session.Token, "resumable", "sample.fighter", d.Revision, principal.RecoveryEpoch)
			if err != nil || again.ID != actor.ID {
				t.Fatal("creation duplicated", again, err)
			}
			if state, err := p.State(ctx, session.Token); err != nil || len(state.Actors) != 1 {
				t.Fatal("not exactly one own actor", state, err)
			}
			if _, err = p.CreateActor(ctx, session.Token, "second", "sample.fighter", d.Revision, principal.RecoveryEpoch); !errors.Is(err, identity.ErrForbidden) {
				t.Fatal("actor limit bypassed", err)
			}
		})
	}
}
func platformSession(t *testing.T, s *identity.Store, subject string) identity.Session {
	t.Helper()
	ctx := context.Background()
	ticket, err := s.BeginLogin(ctx, "https://test-idp.example")
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.CompleteLogin(ctx, ticket.State, identity.Verified{Issuer: "https://test-idp.example", Subject: subject, Nonce: ticket.Nonce})
	if err != nil {
		t.Fatal(err)
	}
	return session
}
func platformInput(id, source, target, epoch string) engine.PlayerInput {
	parameters, _ := json.Marshal(map[string]string{"targetActorId": target})
	return engine.PlayerInput{RequestID: id, ActionID: "combat.attack", ActorID: source, Parameters: parameters, RecoveryEpoch: epoch}
}

func TestPlatformTwoAccountsOwnActorsAndDurableRequests(t *testing.T) {
	ctx := context.Background()
	m := typedManager(t)
	d := platformDefinition(t)
	dir := t.TempDir()
	ops, err := identity.Open(ctx, filepath.Join(dir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	game, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(dir, "game.db"), d)
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	p, err := engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	one, two := platformSession(t, ops, "one"), platformSession(t, ops, "two")
	principal, _ := ops.Resolve(ctx, one.Token)
	a, err := p.CreateActor(ctx, one.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateActor(ctx, two.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID || a.ID == "actor-001" || a.Stats["sample.en"] != 30 {
		t.Fatal("fixed/shared source Actor", a, b)
	}
	if again, err := p.CreateActor(ctx, one.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch); err != nil || again.ID != a.ID {
		t.Fatal("creation replay", again, err)
	}
	public, err := p.Get(ctx, two.Token, a.ID)
	if err != nil || len(public.Stats) != 1 || public.Stats["sample.hp"] != 100 {
		t.Fatal("private EN leaked", public, err)
	}
	inputA, inputB := platformInput("same", a.ID, b.ID, principal.RecoveryEpoch), platformInput("same", b.ID, a.ID, principal.RecoveryEpoch)
	first, err := p.Execute(ctx, one.Token, inputA, d.Revision)
	if err != nil || first.State != engine.RequestCommitted {
		t.Fatal(first, err)
	}
	second, err := p.Execute(ctx, two.Token, inputB, d.Revision)
	if err != nil || second.ExecutionID == first.ExecutionID {
		t.Fatal("account keys collided", second, err)
	}
	if result, err := p.Execute(ctx, one.Token, inputA, "old-revision"); err != nil || result.ExecutionID != first.ExecutionID {
		t.Fatal("saved result needs current revision", result, err)
	}
	if _, err := p.Execute(ctx, one.Token, platformInput("forged", b.ID, a.ID, principal.RecoveryEpoch), d.Revision); !errors.Is(err, identity.ErrForbidden) {
		t.Fatal("operated another account Actor", err)
	}
	if _, err := p.Lookup(ctx, one.Token, inputB); !errors.Is(err, engine.ErrRequestReuse) {
		t.Fatal("other account result escaped", err)
	}
	if state, err := p.State(ctx, one.Token); err != nil || len(state.Actors) != 1 || state.Actors[0].ID != a.ID || state.Actors[0].Stats["sample.en"] != 20 || state.Actors[0].Stats["sample.hp"] != 60 {
		t.Fatal(state, err)
	}
	counts, err := engine.NewWithStore(nil, game).Counts(ctx)
	if err != nil || counts.Results != 2 || counts.Mutations != 4 || counts.Outbox != 2 {
		t.Fatal(counts, err)
	}
	// A new Core instance fences in-flight work, but keeps current sessions and
	// completed results. No automatic re-evaluation happens at startup.
	p, err = engine.NewPlatform(ctx, game, ops, m, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := p.Lookup(ctx, one.Token, inputA); err != nil || result.State != engine.RequestCommitted || result.ExecutionID != first.ExecutionID {
		t.Fatal(result, err)
	}
	if err = ops.Logout(ctx, one.Token); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Lookup(ctx, one.Token, inputA); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal("logged-out result access", err)
	}
	if _, err = p.State(ctx, two.Token); err != nil {
		t.Fatal("other player lost session", err)
	}
}

func TestPlatformRevocationBeforeCommitRejectsPlan(t *testing.T) {
	for _, mode := range []string{"actor-revoked", "session-revoked", "process-stopped"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m := typedManager(t)
			d := platformDefinition(t)
			dir := t.TempDir()
			ops, err := identity.Open(ctx, filepath.Join(dir, "operations.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer ops.Close()
			game, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(dir, "game.db"), d)
			if err != nil {
				t.Fatal(err)
			}
			defer game.Close()
			runtime := &typedHookRuntime{Manager: m}
			p, err := engine.NewPlatform(ctx, game, ops, runtime, m.Description)
			if err != nil {
				t.Fatal(err)
			}
			session := platformSession(t, ops, "one")
			principal, _ := ops.Resolve(ctx, session.Token)
			actor, err := p.CreateActor(ctx, session.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
			if err != nil {
				t.Fatal(err)
			}
			runtime.after = func() {
				var err error
				switch mode {
				case "actor-revoked":
					err = ops.RevokeActor(ctx, actor.ID)
				case "session-revoked":
					err = ops.Logout(ctx, session.Token)
				case "process-stopped":
					err = m.Kill()
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err = p.Execute(ctx, session.Token, platformInput("revoked", actor.ID, "actor-002", principal.RecoveryEpoch), d.Revision)
			if err == nil {
				t.Fatal("revoked Actor plan committed")
			}
			if counts, err := engine.NewWithStore(nil, game).Counts(ctx); err != nil || counts.Results != 0 || counts.Mutations != 0 || counts.Outbox != 0 {
				t.Fatal(counts, err)
			}
		})
	}
}

func TestPlatformConcurrentRetryDoesNotEvaluateTwice(t *testing.T) {
	ctx := context.Background()
	m := typedManager(t)
	d := platformDefinition(t)
	dir := t.TempDir()
	ops, err := identity.Open(ctx, filepath.Join(dir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	game, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(dir, "game.db"), d)
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	runtime := &typedHookRuntime{Manager: m}
	p, err := engine.NewPlatform(ctx, game, ops, runtime, m.Description)
	if err != nil {
		t.Fatal(err)
	}
	session := platformSession(t, ops, "one")
	principal, _ := ops.Resolve(ctx, session.Token)
	actor, err := p.CreateActor(ctx, session.Token, "create", "sample.fighter", d.Revision, principal.RecoveryEpoch)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	runtime.before = func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	input := platformInput("simultaneous", actor.ID, "actor-002", principal.RecoveryEpoch)
	type result struct {
		view engine.RequestView
		err  error
	}
	done := make(chan result, 1)
	go func() { view, err := p.Execute(ctx, session.Token, input, d.Revision); done <- result{view, err} }()
	<-entered
	view, retryErr := p.Execute(ctx, session.Token, input, d.Revision)
	close(release)
	first := <-done
	if retryErr != nil || view.State != engine.RequestProcessing || first.err != nil || first.view.State != engine.RequestCommitted || calls.Load() != 1 {
		t.Fatal("duplicate evaluation", view, retryErr, first, calls.Load())
	}
	if saved, err := p.Lookup(ctx, session.Token, input); err != nil || saved.ExecutionID != first.view.ExecutionID || saved.State != engine.RequestCommitted {
		t.Fatal(saved, err)
	}
	counts, err := engine.NewWithStore(nil, game).Counts(ctx)
	if err != nil || counts.Results != 1 || counts.Mutations != 2 || counts.Outbox != 1 {
		t.Fatal(counts, err)
	}
}
