package addonmanager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kagom-project/addons-sdk/configjson"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/addons-sdk/runtimeauth"
	"github.com/kagom-project/core/internal/execution"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

var errRegistration = errors.New("addon registration failed")
var addonIDPattern = regexp.MustCompile("^[a-z][a-z0-9-]{0,63}$")
var actionIDPattern = regexp.MustCompile("^[a-z][a-z0-9_.-]{0,127}$")

type Dependency struct {
	AddonID string `json:"addonId"`
	Version string `json:"version"`
}

type Manifest struct {
	AddonID         string       `json:"addonId"`
	Version         string       `json:"version"`
	ProtocolVersion string       `json:"protocolVersion"`
	OS              string       `json:"os"`
	Arch            string       `json:"arch"`
	Executable      string       `json:"executable"`
	SHA256          string       `json:"sha256"`
	Actions         []string     `json:"actions"`
	Capabilities    []string     `json:"capabilities"`
	Requires        []Dependency `json:"requires,omitempty"`
}

type Manager struct {
	Client        pb.AddonRuntimeClient
	Description   *pb.DescribeResponse
	Manifest      Manifest
	cmd           *exec.Cmd
	conn          *grpc.ClientConn
	dir           string
	done          chan struct{}
	waitErr       error // published by closing done
	hub           *execution.Hub
	queryServer   *grpc.Server
	queryListener net.Listener
}

func Start(ctx context.Context, manifestPath string) (_ *Manager, err error) {
	return StartWithPolicy(ctx, manifestPath, execution.Policy{})
}

// StartWithPolicy separates host permission from Manifest requests. The policy
// is fixed for this development process, not a persisted Owner Grant API.
func StartWithPolicy(ctx context.Context, manifestPath string, policy execution.Policy) (_ *Manager, err error) {
	manifest, executable, err := validateManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	if len(manifest.Requires) != 0 {
		return nil, errors.New("addon dependencies require set activation")
	}
	return startValidated(ctx, manifest, executable, policy)
}

func startValidated(ctx context.Context, manifest Manifest, executable string, policy execution.Policy) (_ *Manager, err error) {
	dir, err := os.MkdirTemp("", "gp-")
	if err != nil {
		return nil, err
	}
	m := &Manager{Manifest: manifest, dir: dir, done: make(chan struct{})}
	defer func() {
		if err != nil {
			m.Close()
		}
	}()
	socket := filepath.Join(dir, "addon.sock")
	m.cmd = exec.Command(executable, "--socket", socket)
	var pipeRead, pipeWrite *os.File
	var bootstrap runtimeauth.Bootstrap
	if manifest.ProtocolVersion == registration.RuntimeVersion {
		bootstrap = runtimeauth.Bootstrap{CoreSocket: filepath.Join(dir, "core.sock"), CoreToAddon: rand.Text() + rand.Text(), AddonToCore: rand.Text() + rand.Text(), Instance: rand.Text() + rand.Text()}
		m.hub = execution.NewHub(bootstrap.AddonToCore, nil, policy)
		m.queryListener, err = net.Listen("unix", bootstrap.CoreSocket)
		if err != nil {
			return nil, err
		}
		if err = os.Chmod(bootstrap.CoreSocket, 0600); err != nil {
			return nil, err
		}
		m.queryServer = grpc.NewServer(grpc.MaxRecvMsgSize(64*1024), grpc.MaxSendMsgSize(64*1024))
		pb.RegisterCoreQueryServer(m.queryServer, m.hub)
		go func() { _ = m.queryServer.Serve(m.queryListener) }()
		pipeRead, pipeWrite, err = os.Pipe()
		if err != nil {
			return nil, err
		}
		defer pipeRead.Close()
		defer pipeWrite.Close()
		m.cmd = exec.Command(executable, "--socket", socket, "--bootstrap-fd", "3")
		m.cmd.ExtraFiles = []*os.File{pipeRead}
	}
	// No game DB credentials or host environment are passed to the trusted addon.
	m.cmd.Env = []string{"PATH=/usr/bin:/bin"}
	m.cmd.Stdout = os.Stderr
	m.cmd.Stderr = os.Stderr
	configureChildLifecycle(m.cmd)
	started := make(chan error, 1)
	cmd := m.cmd
	go func() {
		// Pdeathsig follows the creating OS thread, so keep that thread alive
		// for the entire child lifetime instead of starting on a transient one.
		if runtime.GOOS == "linux" {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		startErr := cmd.Start()
		started <- startErr
		if startErr != nil {
			return
		}
		m.waitErr = cmd.Wait()
		if m.hub != nil {
			m.hub.Stop()
		}
		close(m.done)
	}()
	if err = <-started; err != nil {
		m.cmd = nil
		return nil, err
	}
	if pipeWrite != nil {
		_ = pipeRead.Close()
		if err = json.NewEncoder(pipeWrite).Encode(bootstrap); err != nil {
			return nil, errors.New("runtime bootstrap failed")
		}
		_ = pipeWrite.Close()
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64*1024), grpc.MaxCallSendMsgSize(64*1024))}
	if m.hub != nil {
		opts = append(opts, grpc.WithUnaryInterceptor(runtimeauth.Client(bootstrap.CoreToAddon)))
	}
	m.conn, err = grpc.NewClient("unix://"+socket, opts...)
	if err != nil {
		return nil, err
	}
	m.Client = pb.NewAddonRuntimeClient(m.conn)
	readyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		probe, cancelProbe := context.WithTimeout(readyCtx, 100*time.Millisecond)
		healthy := m.healthy(probe)
		cancelProbe()
		if healthy {
			break
		}
		select {
		case <-m.done:
			return nil, fmt.Errorf("addon exited before readiness: %v", m.waitErr)
		case <-readyCtx.Done():
			return nil, fmt.Errorf("addon readiness: %w", readyCtx.Err())
		case <-ticker.C:
		}
	}
	m.Description, err = m.Client.Describe(readyCtx, &pb.DescribeRequest{ProtocolVersion: manifest.ProtocolVersion})
	if err != nil {
		return nil, err
	}
	d := m.Description
	if d.AddonId != manifest.AddonID || d.AddonVersion != manifest.Version || d.ProtocolVersion != manifest.ProtocolVersion || !reflect.DeepEqual(d.ActionIds, manifest.Actions) {
		return nil, fmt.Errorf("%w: Describe does not match manifest", errRegistration)
	}
	if m.hub != nil {
		if !reflect.DeepEqual(d.RequestedCapabilities, manifest.Capabilities) {
			return nil, fmt.Errorf("%w: Describe requested capabilities mismatch", errRegistration)
		}
		actions, err := registration.Compile(manifest.AddonID, manifest.Actions, manifest.Capabilities, d.Actions)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errRegistration, err)
		}
		if err = m.hub.Register(actions); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *Manager) healthy(ctx context.Context) bool {
	h, err := healthpb.NewHealthClient(m.conn).Check(ctx, &healthpb.HealthCheckRequest{Service: pb.AddonRuntime_ServiceDesc.ServiceName})
	return err == nil && h.GetStatus() == healthpb.HealthCheckResponse_SERVING
}

func (m *Manager) OpenExecution(ctx context.Context, spec execution.Spec) (*execution.Attempt, error) {
	if m.hub == nil {
		return nil, execution.ErrUnavailable
	}
	return m.hub.Open(ctx, spec)
}

// SetEnabled changes admission and invalidates in-flight work together with
// the operator's local durable configuration update.
func (m *Manager) SetEnabled(enabled bool, persist func() error) error {
	if m.hub == nil {
		return execution.ErrUnavailable
	}
	return m.hub.SetEnabled(enabled, persist)
}
func (m *Manager) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest, opts ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	return m.Client.ExecuteAction(ctx, r, opts...)
}

func (m *Manager) Kill() error {
	if m.hub != nil {
		m.hub.Stop()
	}
	if m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	return m.cmd.Process.Kill()
}

func (m *Manager) Exited() <-chan struct{} { return m.done }

func (m *Manager) Close() {
	if m.hub != nil {
		m.hub.Stop()
	}
	if m.queryServer != nil {
		m.queryServer.Stop()
	}
	if m.queryListener != nil {
		_ = m.queryListener.Close()
	}
	if m.conn != nil {
		_ = m.conn.Close()
	}
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.Kill()
		<-m.done
	}
	if m.dir != "" {
		_ = os.RemoveAll(m.dir)
	}
}

func validateManifest(manifestPath string) (Manifest, string, error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return Manifest{}, "", err
	}
	var manifest Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		return Manifest{}, "", err
	}
	if !addonIDPattern.MatchString(manifest.AddonID) || manifest.Version == "" || len(manifest.Version) > 128 || (manifest.ProtocolVersion != "1" && manifest.ProtocolVersion != registration.RuntimeVersion) || manifest.OS != runtime.GOOS || manifest.Arch != runtime.GOARCH {
		return Manifest{}, "", errors.New("incompatible manifest identity/protocol/OS/arch")
	}
	legacyCapabilities := reflect.DeepEqual(manifest.Capabilities, []string{"stat.adjust:en", "stat.adjust:hp"})
	configuredCapabilities := reflect.DeepEqual(manifest.Capabilities, []string{"stats.read", "stats.adjust"})
	if manifest.ProtocolVersion == registration.RuntimeVersion {
		if configjson.Decode(data, &manifest) != nil || configjson.Require(data, "addonId", "version", "protocolVersion", "os", "arch", "executable", "sha256", "actions", "capabilities") != nil || !validTypedCapabilities(manifest.Capabilities) || len(manifest.Actions) == 0 || len(manifest.Actions) > 64 {
			return Manifest{}, "", errors.New("invalid typed manifest")
		}
		if err := validateDependencies(manifest); err != nil {
			return Manifest{}, "", err
		}
		seen := map[string]bool{}
		prefix := manifest.AddonID + "."
		for _, action := range manifest.Actions {
			if !actionIDPattern.MatchString(action) || !strings.HasPrefix(action, prefix) || len(action) == len(prefix) || seen[action] {
				return Manifest{}, "", errors.New("invalid typed action namespace")
			}
			seen[action] = true
		}
	} else if len(manifest.Requires) != 0 || manifest.AddonID != "combat" || !reflect.DeepEqual(manifest.Actions, []string{"combat.attack"}) || !(legacyCapabilities || configuredCapabilities) {
		return Manifest{}, "", errors.New("unsupported legacy action/capabilities")
	}
	if filepath.Base(manifest.Executable) != manifest.Executable || manifest.Executable == "." || manifest.Executable == ".." || manifest.Executable == "" || strings.ContainsAny(manifest.Executable, "/\\:") {
		return Manifest{}, "", errors.New("executable must be a package-local filename")
	}
	executable, err := filepath.Abs(filepath.Join(filepath.Dir(manifestPath), manifest.Executable))
	if err != nil {
		return Manifest{}, "", err
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		return Manifest{}, "", err
	}
	sum := sha256.Sum256(binary)
	if hex.EncodeToString(sum[:]) != manifest.SHA256 {
		return Manifest{}, "", errors.New("binary checksum mismatch")
	}
	return manifest, executable, nil
}

// A package may request only known, distinct capability names. The host still
// has to grant them, and registration verifies the action-level uses.
func validTypedCapabilities(caps []string) bool {
	if len(caps) == 0 || len(caps) > 6 {
		return false
	}
	seen := map[string]bool{}
	for _, cap := range caps {
		switch cap {
		case "stats.read", "stats.adjust", "collections.read", "collections.move", "collections.create", "collections.consume", "collections.update":
		default:
			return false
		}
		if seen[cap] {
			return false
		}
		seen[cap] = true
	}
	return (!seen["stats.adjust"] || seen["stats.read"]) && (!(seen["collections.move"] || seen["collections.create"] || seen["collections.consume"] || seen["collections.update"]) || seen["collections.read"])
}
