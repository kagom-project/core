package addonmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"time"

	pb "game-platform-poc/protocol/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

type Manifest struct {
	AddonID         string   `json:"addonId"`
	Version         string   `json:"version"`
	ProtocolVersion string   `json:"protocolVersion"`
	OS              string   `json:"os"`
	Arch            string   `json:"arch"`
	Executable      string   `json:"executable"`
	SHA256          string   `json:"sha256"`
	Actions         []string `json:"actions"`
	Capabilities    []string `json:"capabilities"`
}

type Manager struct {
	Client      pb.AddonRuntimeClient
	Description *pb.DescribeResponse
	Manifest    Manifest
	cmd         *exec.Cmd
	conn        *grpc.ClientConn
	dir         string
	done        chan struct{}
	waitErr     error // published by closing done
}

func Start(ctx context.Context, manifestPath string) (_ *Manager, err error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var manifest Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if manifest.AddonID != "combat" || manifest.Version == "" || manifest.ProtocolVersion != "1" || manifest.OS != runtime.GOOS || manifest.Arch != runtime.GOARCH {
		return nil, errors.New("incompatible manifest identity/protocol/OS/arch")
	}
	if !reflect.DeepEqual(manifest.Actions, []string{"combat.attack"}) || !reflect.DeepEqual(manifest.Capabilities, []string{"stat.adjust:en", "stat.adjust:hp"}) {
		return nil, errors.New("unsupported action/capabilities")
	}
	if filepath.Base(manifest.Executable) != manifest.Executable || manifest.Executable == "." || manifest.Executable == "" {
		return nil, errors.New("executable must be a package-local filename")
	}
	executable, err := filepath.Abs(filepath.Join(filepath.Dir(manifestPath), manifest.Executable))
	if err != nil {
		return nil, err
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(binary)
	if hex.EncodeToString(sum[:]) != manifest.SHA256 {
		return nil, errors.New("binary checksum mismatch")
	}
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
	// No game DB credentials or host environment are passed to the trusted addon.
	m.cmd.Env = []string{"PATH=/usr/bin:/bin"}
	m.cmd.Stdout = os.Stderr
	m.cmd.Stderr = os.Stderr
	if err = m.cmd.Start(); err != nil {
		m.cmd = nil
		return nil, err
	}
	go func() { m.waitErr = m.cmd.Wait(); close(m.done) }()
	m.conn, err = grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64*1024), grpc.MaxCallSendMsgSize(64*1024)))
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
		h, healthErr := healthpb.NewHealthClient(m.conn).Check(probe, &healthpb.HealthCheckRequest{Service: pb.AddonRuntime_ServiceDesc.ServiceName})
		cancelProbe()
		if healthErr == nil && h.Status == healthpb.HealthCheckResponse_SERVING {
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
	m.Description, err = m.Client.Describe(readyCtx, &pb.DescribeRequest{ProtocolVersion: "1"})
	if err != nil {
		return nil, err
	}
	d := m.Description
	if d.AddonId != manifest.AddonID || d.AddonVersion != manifest.Version || d.ProtocolVersion != manifest.ProtocolVersion || !reflect.DeepEqual(d.ActionIds, manifest.Actions) {
		return nil, errors.New("Describe does not match manifest")
	}
	return m, nil
}

func (m *Manager) Kill() error {
	if m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	return m.cmd.Process.Kill()
}

func (m *Manager) Exited() <-chan struct{} { return m.done }

func (m *Manager) Close() {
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
