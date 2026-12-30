package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/addons-sdk/runtimeauth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func hubFixture(t *testing.T, read func(context.Context, string, []string) (*pb.ActorSnapshot, error)) (*Hub, *Attempt) {
	t.Helper()
	registry, err := registration.Compile("combat", []string{"combat.attack"}, []string{"stats.read", "stats.adjust"}, []*pb.ActionDefinition{registration.CombatAction()})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHub(strings.Repeat("s", 32), registry, Policy{Enabled: true, Granted: []string{"stats.read", "stats.adjust"}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	a, err := h.Open(ctx, Spec{Request: &pb.ExecuteActionRequest{ActionId: "combat.attack", ActorId: "actor-001", RequestId: "one", ParametersJson: []byte(`{"targetActorId":"actor-002"}`)}, ConfigID: "combat.attackRules", Stats: map[string]string{"costStat": "game.en", "damageStat": "game.hp"}, Read: read})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return h, a
}
func authenticated(token string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(runtimeauth.Header, token))
}
func query(a *Attempt, params string) *pb.QueryRequest {
	return &pb.QueryRequest{ContextHandle: a.request.ContextHandle, QueryId: "core.actor.get", ParametersJson: []byte(params)}
}
func snapshot(id string, version uint64, stats []string) *pb.ActorSnapshot {
	s := &pb.ActorSnapshot{ActorId: id, Version: version}
	for _, stat := range stats {
		s.Stats = append(s.Stats, &pb.StatValue{StatId: stat, Value: 30})
	}
	return s
}

func TestContextAuthenticationScopeAndReadDependencies(t *testing.T) {
	for _, direct := range []bool{false, true} {
		h, a := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
			return snapshot(id, 7, stats), nil
		})
		params := `{"actorBinding":"source","statSlots":["costStat"]}`
		if direct {
			params = `{"actorId":"actor-001","statIds":["game.en"]}`
		}
		r := query(a, params)
		if _, err := h.Query(authenticated("attacker"), r); status.Code(err) != codes.Unauthenticated {
			t.Fatal(err)
		}
		response, err := h.Query(authenticated(h.token), r)
		if err != nil || response.GetFound().GetVersion() != 7 || response.GetFound().Stats[0].StatId != "game.en" {
			t.Fatal(response, err)
		}
		if err := a.CloseReads(); err != nil {
			t.Fatal(err)
		}
		if err := a.Commit(func(deps map[string]uint64) error {
			if deps["actor-001"] != 7 {
				t.Fatal(deps)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Query(authenticated(h.token), r); status.Code(err) != codes.FailedPrecondition {
			t.Fatal("late query accepted", err)
		}
	}
	for name, params := range map[string]string{
		"third actor":         `{"actorId":"actor-003","statIds":["game.hp"]}`,
		"private stat":        `{"actorBinding":"source","statSlots":["damageStat"]}`,
		"both targets":        `{"actorBinding":"source","actorId":"actor-001","statSlots":["costStat"]}`,
		"empty stats":         `{"actorBinding":"source","statSlots":[]}`,
		"duplicate stats":     `{"actorBinding":"source","statSlots":["costStat","costStat"]}`,
		"duplicate key":       `{"actorBinding":"source","actorBinding":"target","statSlots":["costStat"]}`,
		"principal injection": `{"actorBinding":"source","statSlots":["costStat"],"principal":"owner"}`,
	} {
		t.Run(name, func(t *testing.T) {
			called := false
			h, a := hubFixture(t, func(context.Context, string, []string) (*pb.ActorSnapshot, error) { called = true; return nil, nil })
			if _, err := h.Query(authenticated(h.token), query(a, params)); status.Code(err) != codes.PermissionDenied || called {
				t.Fatal(err, called)
			}
			_ = a.CloseReads()
			if err := a.Commit(func(map[string]uint64) error { t.Fatal("failed context committed"); return nil }); err == nil {
				t.Fatal("context revived")
			}
		})
	}
}

func TestDisableAndReenableInvalidatesOldAttempt(t *testing.T) {
	h, a := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
		return snapshot(id, 7, stats), nil
	})
	persistErr := errors.New("configuration write failed")
	if err := h.SetEnabled(false, func() error { return persistErr }); !errors.Is(err, persistErr) {
		t.Fatal(err)
	}
	if _, err := h.Query(authenticated(h.token), query(a, `{"actorBinding":"source","statSlots":["costStat"]}`)); err != nil {
		t.Fatal("failed setting change affected current attempt", err)
	}
	if err := h.SetEnabled(false, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Query(authenticated(h.token), query(a, `{"actorBinding":"source","statSlots":["costStat"]}`)); status.Code(err) != codes.FailedPrecondition {
		t.Fatal("disabled runtime accepted query", err)
	}
	if err := h.SetEnabled(true, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	_ = a.CloseReads()
	if err := a.Commit(func(map[string]uint64) error {
		t.Fatal("invalidated attempt reached commit")
		return nil
	}); err == nil {
		t.Fatal("old attempt accepted")
	}
}

func TestContextAbsenceAndChangedReread(t *testing.T) {
	for _, absence := range []bool{false, true} {
		version := uint64(1)
		if absence {
			version = 0
		}
		h, a := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
			if version == 0 {
				return nil, nil
			}
			return snapshot(id, version, stats), nil
		})
		r := query(a, `{"actorBinding":"target","statSlots":["damageStat"]}`)
		first, err := h.Query(authenticated(h.token), r)
		if err != nil {
			t.Fatal(err)
		}
		if absence && first.GetNotFound().GetActorId() != "actor-002" {
			t.Fatal(first)
		}
		if !absence && first.GetFound() == nil {
			t.Fatal(first)
		}
		version++
		if _, err := h.Query(authenticated(h.token), r); status.Code(err) != codes.Aborted {
			t.Fatal("reread replaced dependency", err)
		}
		if err := a.CloseReads(); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
}

func TestContextCloseWithPendingQueryAndProcessStop(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h, a := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
		close(entered)
		<-release
		return snapshot(id, 1, stats), nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := h.Query(authenticated(h.token), query(a, `{"actorBinding":"source","statSlots":["costStat"]}`))
		done <- err
	}()
	<-entered
	if err := a.CloseReads(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("pending read escaped closed context")
	}
	if err := a.Commit(func(map[string]uint64) error { t.Fatal("incomplete read committed"); return nil }); err == nil {
		t.Fatal("commit succeeded")
	}
	h, b := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
		return snapshot(id, 1, stats), nil
	})
	if err := b.CloseReads(); err != nil {
		t.Fatal(err)
	}
	h.Stop()
	if err := b.Commit(func(map[string]uint64) error { t.Fatal("stopped process committed"); return nil }); err == nil {
		t.Fatal(err)
	}
}

func TestContextFailuresLimitsAndExplicitPolicy(t *testing.T) {
	for _, mode := range []string{"database", "limit", "unknown query", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			h, a := hubFixture(t, func(_ context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
				if mode == "database" {
					return nil, fmt.Errorf("private DB details")
				}
				return snapshot(id, 1, stats), nil
			})
			r := query(a, `{"actorBinding":"source","statSlots":["costStat"]}`)
			if mode == "unknown query" {
				r.QueryId = "core.actor.search"
			}
			if mode == "cancelled" {
				ctx, cancel := context.WithCancel(a.ctx)
				a.ctx = ctx
				cancel()
			}
			if mode == "limit" {
				for range 32 {
					if _, err := h.Query(authenticated(h.token), r); err != nil {
						t.Fatal(err)
					}
				}
			}
			_, err := h.Query(authenticated(h.token), r)
			if err == nil || strings.Contains(err.Error(), "private DB") {
				t.Fatal(err)
			}
			_ = a.CloseReads()
			if err := a.Commit(func(map[string]uint64) error { t.Fatal("error swallowed"); return nil }); err == nil {
				t.Fatal(err)
			}
		})
	}
	h, a := hubFixture(t, func(context.Context, string, []string) (*pb.ActorSnapshot, error) { return nil, nil })
	h.policy = Policy{} // setup only, before concurrent calls
	if _, err := h.Open(a.ctx, Spec{Request: a.request, Read: a.read}); !errors.Is(err, ErrUnavailable) {
		t.Fatal("registration granted permission", err)
	}
}
