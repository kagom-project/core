//go:build linux && amd64

package addonmanager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/core/internal/engine"
	"github.com/kagom-project/core/internal/execution"
	"github.com/kagom-project/core/internal/identity"
	"google.golang.org/grpc"
)

type pauseAfterResponse struct {
	*Supervisor
	received chan *pb.ExecuteActionRequest
	armed    atomic.Bool
	specs    chan execution.Spec
	resume   chan struct{}
}

func (p *pauseAfterResponse) OpenExecution(ctx context.Context, spec execution.Spec) (*execution.Attempt, error) {
	if p.armed.Load() {
		p.specs <- spec
	}
	return p.Supervisor.OpenExecution(ctx, spec)
}

func (p *pauseAfterResponse) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest, opts ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	response, err := p.Supervisor.ExecuteAction(ctx, r, opts...)
	if err == nil && p.armed.Swap(false) {
		p.received <- r
		<-p.resume
	}
	return response, err
}

func TestSupervisorRecoversCombatAndFencesOldAction(t *testing.T) {
	artifacts := os.Getenv("POC_ARTIFACTS")
	if artifacts == "" {
		t.Skip("set POC_ARTIFACTS after scripts/build.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := filepath.Dir(artifacts)
	dir := t.TempDir()
	path, err := InstallZIP(filepath.Join(dir, "packages"), filepath.Join(root, "dist", "combat-query.zip"))
	if err != nil {
		t.Fatal(err)
	}
	settings, err := OpenSettings(ctx, filepath.Join(dir, "addon.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer settings.Close()
	s, desc, err := settings.supervise(ctx, path, []string{"stats.read", "stats.adjust"}, recoveryPolicy{
		interval: 20 * time.Millisecond, timeout: 30 * time.Millisecond, delay: 120 * time.Millisecond, probeFailures: 2, restarts: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(filepath.Join("..", "..", "testdata", "player-sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	def, err := engine.LoadDefinition(f)
	if err != nil {
		t.Fatal(err)
	}
	ops, err := identity.Open(ctx, filepath.Join(dir, "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	game, err := engine.OpenConfiguredSQLite(ctx, filepath.Join(dir, "game.db"), def)
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	session := func(subject string) (string, string) {
		t.Helper()
		const issuer = "https://test-idp.example"
		login, err := ops.BeginLogin(ctx, issuer)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := ops.CompleteLogin(ctx, login.State, identity.Verified{Issuer: issuer, Nonce: login.Nonce, Subject: subject})
		if err != nil {
			t.Fatal(err)
		}
		principal, err := ops.Resolve(ctx, sess.Token)
		if err != nil {
			t.Fatal(err)
		}
		return sess.Token, principal.RecoveryEpoch
	}
	runtime := &pauseAfterResponse{specs: make(chan execution.Spec, 1), Supervisor: s, received: make(chan *pb.ExecuteActionRequest, 1), resume: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(runtime.resume)
		}
	}()
	p, err := engine.NewPlatform(ctx, game, ops, runtime, desc)
	if err != nil {
		t.Fatal(err)
	}
	token, epoch := session("attacker")
	targetToken, targetEpoch := session("target")
	a, err := p.CreateActor(ctx, token, "create", "sample.fighter", def.Revision, epoch)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateActor(ctx, targetToken, "create", "sample.fighter", def.Revision, targetEpoch)
	if err != nil {
		t.Fatal(err)
	}
	input := func(id string) engine.PlayerInput {
		return engine.PlayerInput{RequestID: id, ActionID: "combat.attack", ActorID: a.ID,
			Parameters: []byte(`{"targetActorId":"` + b.ID + `"}`), RecoveryEpoch: epoch}
	}
	first, err := p.Execute(ctx, token, input("first"), def.Revision)
	if err != nil || first.State != engine.RequestCommitted {
		t.Fatal(first, err)
	}
	runtime.armed.Store(true)
	failed := make(chan error, 1)
	go func() {
		_, err := p.Execute(ctx, token, input("interrupted"), def.Revision)
		failed <- err
	}()
	var stale *pb.ExecuteActionRequest
	select {
	case stale = <-runtime.received:
	case err := <-failed:
		t.Fatal("addon did not return a plan", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	longAttempt, err := s.OpenExecution(ctx, <-runtime.specs)
	if err != nil {
		t.Fatal(err)
	}
	defer longAttempt.Close()
	if err := longAttempt.CloseReads(); err != nil {
		t.Fatal(err)
	}
	old := s.manager()
	// SIGSTOP keeps the process alive while making its Health RPC unresponsive.
	if err := old.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	waitSupervisor(t, ctx, s, func(m *Manager, st RuntimeStatus) bool {
		return m == nil && st.Enabled && st.State == "BLOCKED" && st.Reason == "HEALTH_FAILED"
	})
	next := waitSupervisor(t, ctx, s, func(m *Manager, st RuntimeStatus) bool {
		return m != nil && m != old && st.State == "READY"
	})
	if _, err := s.ExecuteAction(ctx, stale); !errors.Is(err, execution.ErrUnavailable) {
		t.Fatal("old handle accepted by replacement", err)
	}
	if err := longAttempt.Commit(func(map[string]uint64) error {
		t.Fatal("live-deadline old attempt reached commit")
		return nil
	}); err == nil {
		t.Fatal("old attempt accepted")
	}
	close(runtime.resume)
	released = true
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("old plan committed")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := next.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitSupervisor(t, ctx, s, func(m *Manager, st RuntimeStatus) bool {
		return m == nil && st.Reason == "PROCESS_EXITED"
	})
	third := waitSupervisor(t, ctx, s, func(m *Manager, st RuntimeStatus) bool {
		return m != nil && m != next && st.State == "READY"
	})
	target, err := p.Get(ctx, token, b.ID)
	if err != nil || target.Stats["sample.hp"] != 60 {
		t.Fatal(target, err)
	}
	again, err := p.Lookup(ctx, token, input("first"))
	if err != nil || again.ExecutionID != first.ExecutionID {
		t.Fatal(again, err)
	}
	interrupted, err := p.Lookup(ctx, token, input("interrupted"))
	if err != nil || interrupted.State != engine.RequestRetryable {
		t.Fatal(interrupted, err)
	}
	nextResult, err := p.Execute(ctx, token, input("after-recovery"), def.Revision)
	if err != nil || nextResult.State != engine.RequestCommitted {
		t.Fatal(nextResult, err)
	}
	target, err = p.Get(ctx, token, b.ID)
	if err != nil || target.Stats["sample.hp"] != 20 {
		t.Fatal(target, err)
	}
	if err := third.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitSupervisor(t, ctx, s, func(m *Manager, st RuntimeStatus) bool {
		return m == nil && st.Enabled && st.State == "BLOCKED" && st.Reason == "RESTART_LIMIT"
	})
	if _, err := p.Execute(ctx, token, input("after-limit"), def.Revision); err == nil {
		t.Fatal("admitted after restart limit")
	}
}

func waitSupervisor(t *testing.T, ctx context.Context, s *Supervisor, ready func(*Manager, RuntimeStatus) bool) *Manager {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		m := s.manager()
		status, err := s.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ready(m, status) {
			return m
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for runtime: last status %+v", status)
		case <-tick.C:
		}
	}
}
