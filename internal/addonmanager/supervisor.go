package addonmanager

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/core/internal/execution"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Supervisor replaces failed instances of one installed protocol-2 package.
// Every replacement gets a fresh Hub, socket, and IPC credentials.
type Supervisor struct {
	mu       sync.Mutex
	current  *Manager
	reason   string
	settings *Settings
	addonID  string
	cancel   context.CancelFunc
	done     chan struct{}
}

type recoveryPolicy struct {
	interval, timeout, delay time.Duration
	probeFailures, restarts  int
}

var defaultRecovery = recoveryPolicy{
	interval: time.Second, timeout: 250 * time.Millisecond, delay: time.Second,
	probeFailures: 3, restarts: 3,
}

var errPackageChanged = errors.New("addon manifest or description changed during recovery")

// Supervise starts an installed addon and monitors it until Close or ctx
// cancellation. An initial failure is returned to the owning Core.
func (s *Settings) Supervise(ctx context.Context, path string, granted []string) (*Supervisor, *pb.DescribeResponse, error) {
	return s.supervise(ctx, path, granted, defaultRecovery)
}

func (s *Settings) supervise(ctx context.Context, path string, granted []string, policy recoveryPolicy) (*Supervisor, *pb.DescribeResponse, error) {
	granted = append([]string(nil), granted...)
	ctx, cancel := context.WithCancel(ctx)
	m, err := s.Start(ctx, path, granted)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	description := proto.CloneOf(m.Description)
	supervisor := &Supervisor{current: m, settings: s, addonID: m.Manifest.AddonID, cancel: cancel, done: make(chan struct{})}
	start := func(ctx context.Context) (*Manager, error) {
		manifest, executable, err := validateManifest(path)
		if err != nil || !reflect.DeepEqual(manifest, m.Manifest) {
			return nil, errPackageChanged
		}
		candidate, err := startValidated(ctx, manifest, executable, execution.Policy{Granted: granted})
		if err == nil && !proto.Equal(description, candidate.Description) {
			candidate.Close()
			return nil, errPackageChanged
		}
		return candidate, err
	}
	go supervisor.run(ctx, m, start, policy)
	return supervisor, proto.CloneOf(description), nil
}

func (s *Supervisor) run(ctx context.Context, m *Manager, start func(context.Context) (*Manager, error), policy recoveryPolicy) {
	defer close(s.done)
	remaining := policy.restarts
	for {
		reason := monitorRuntime(ctx, m, policy)
		m.hub.Stop()
		s.mu.Lock()
		s.current, s.reason = nil, reason
		s.mu.Unlock()
		m.Close()
		if ctx.Err() != nil {
			return
		}
		for {
			if remaining == 0 {
				s.setReason("RESTART_LIMIT")
				return
			}
			timer := time.NewTimer(policy.delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				s.setReason("PROCESS_STOPPED")
				return
			case <-timer.C:
			}
			remaining--
			candidate, err := start(ctx)
			if errors.Is(err, errPackageChanged) {
				s.setReason("PACKAGE_CHANGED")
				return
			}
			if errors.Is(err, errRegistration) {
				s.setReason("REGISTRATION_FAILED")
				return
			}
			if err != nil {
				s.setReason("START_FAILED")
				continue
			}
			s.mu.Lock()
			enabled, err := s.settings.Enabled(ctx, s.addonID)
			if err == nil {
				// No attempts exist before publication; the setting is already durable.
				err = candidate.SetEnabled(enabled, func() error { return nil })
			}
			if err == nil {
				s.current, s.reason = candidate, ""
			}
			s.mu.Unlock()
			if err != nil {
				candidate.Close()
				s.setReason("SETTINGS_UNAVAILABLE")
				return
			}
			m = candidate
			break
		}
	}
}

func monitorRuntime(ctx context.Context, m *Manager, policy recoveryPolicy) string {
	ticker := time.NewTicker(policy.interval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return "PROCESS_STOPPED"
		case <-m.Exited():
			return "PROCESS_EXITED"
		case <-ticker.C:
			probe, cancel := context.WithTimeout(ctx, policy.timeout)
			healthy := m.healthy(probe)
			cancel()
			if healthy {
				failures = 0
			} else if failures++; failures >= policy.probeFailures {
				return "HEALTH_FAILED"
			}
		}
	}
}

func (s *Supervisor) setReason(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reason = reason
}

func (s *Supervisor) manager() *Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *Supervisor) OpenExecution(ctx context.Context, spec execution.Spec) (*execution.Attempt, error) {
	if m := s.manager(); m != nil {
		return m.OpenExecution(ctx, spec)
	}
	return nil, execution.ErrUnavailable
}

func (s *Supervisor) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest, opts ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	m := s.manager()
	if m == nil || !m.hub.OwnsExecution(r) {
		return nil, execution.ErrUnavailable
	}
	return m.ExecuteAction(ctx, r, opts...)
}

func (s *Supervisor) Status(ctx context.Context) (RuntimeStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		return s.settings.Status(ctx, s.addonID, s.current)
	}
	enabled, err := s.settings.Enabled(ctx, s.addonID)
	if err != nil {
		return RuntimeStatus{}, err
	}
	return runtimeStatus(enabled, s.reason), nil
}

// SetEnabled requires prior authorization by the owning Core.
func (s *Supervisor) SetEnabled(ctx context.Context, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		return s.settings.SetEnabled(ctx, s.current, enabled)
	}
	return s.settings.save(ctx, s.addonID, enabled)
}

func (s *Supervisor) Close() {
	s.cancel()
	<-s.done
}
