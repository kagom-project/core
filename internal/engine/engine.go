package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	pb "game-platform-poc/protocol/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

var (
	ErrUnauthorized = errors.New("unauthorized actor")
	ErrInvalid      = errors.New("invalid action request")
	ErrConflict     = errors.New("stale state version")
	ErrRequestReuse = errors.New("requestId reused with different input")
	ErrPlan         = errors.New("invalid effect plan")
)

type Runtime interface {
	ExecuteAction(context.Context, *pb.ExecuteActionRequest, ...grpc.CallOption) (*pb.ExecuteActionResponse, error)
}
type Actor struct {
	ID      string
	Version uint64
	Stats   map[string]int64
}

// Principal is supplied by a trusted caller, never by a browser's claimed actor.
// The PoC CLI supplies actor-001; production authentication is out of scope.
type Request struct {
	RequestID, Principal, ActorID, TargetID string
	ExpectedVersions                        map[string]uint64
}
type Result struct {
	RequestID, Outcome, Rejection string
	Versions                      map[string]uint64
	Events                        []*pb.EventIntent
}
type record struct {
	fingerprint [32]byte
	result      Result
}
type Engine struct {
	mu      sync.Mutex
	actors  map[string]Actor
	history map[string]record
	events  []*pb.EventIntent
	runtime Runtime
}

func New(client Runtime, initial []Actor) *Engine {
	e := &Engine{runtime: client, actors: map[string]Actor{}, history: map[string]record{}}
	for _, a := range initial {
		e.actors[a.ID] = copyActor(a)
	}
	return e
}
func InitialActors() []Actor {
	return []Actor{{"actor-001", 1, map[string]int64{"en": 30}}, {"actor-002", 1, map[string]int64{"hp": 100}}}
}
func copyActor(a Actor) Actor {
	b := Actor{ID: a.ID, Version: a.Version, Stats: map[string]int64{}}
	for k, v := range a.Stats {
		b.Stats[k] = v
	}
	return b
}
func copyResult(r Result) Result {
	b := r
	b.Versions = map[string]uint64{}
	for k, v := range r.Versions {
		b.Versions[k] = v
	}
	b.Events = nil
	for _, ev := range r.Events {
		b.Events = append(b.Events, proto.Clone(ev).(*pb.EventIntent))
	}
	return b
}
func (e *Engine) State() map[string]Actor {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]Actor{}
	for k, a := range e.actors {
		out[k] = copyActor(a)
	}
	return out
}
func (e *Engine) EventCount() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.events) }

func (e *Engine) Execute(ctx context.Context, r Request) (Result, error) {
	if r.Principal == "" || r.Principal != r.ActorID {
		return Result{}, ErrUnauthorized
	}
	if r.RequestID == "" || len(r.RequestID) > 128 || r.ActorID == "" || r.TargetID == "" || r.ActorID == r.TargetID || len(r.ExpectedVersions) != 2 {
		return Result{}, ErrInvalid
	}
	// Copy all caller-owned mutable input before use.
	expected := map[string]uint64{}
	for k, v := range r.ExpectedVersions {
		expected[k] = v
	}
	r.ExpectedVersions = expected
	raw, _ := json.Marshal(r)
	fingerprint := sha256.Sum256(raw)
	e.mu.Lock()
	if cached, ok := e.history[r.RequestID]; ok {
		e.mu.Unlock()
		if cached.fingerprint != fingerprint {
			return Result{}, ErrRequestReuse
		}
		return copyResult(cached.result), nil
	}
	snapshots := []*pb.ActorSnapshot{}
	for _, id := range []string{r.ActorID, r.TargetID} {
		a, ok := e.actors[id]
		v, hasVersion := expected[id]
		if !ok || !hasVersion {
			e.mu.Unlock()
			return Result{}, ErrInvalid
		}
		if a.Version != v {
			e.mu.Unlock()
			return Result{}, ErrConflict
		}
		snap := &pb.ActorSnapshot{ActorId: id, Version: a.Version}
		// Expose only stats required by this action.
		stat := "hp"
		if id == r.ActorID {
			stat = "en"
		}
		value, ok := a.Stats[stat]
		if !ok {
			e.mu.Unlock()
			return Result{}, ErrInvalid
		}
		snap.Stats = []*pb.StatValue{{StatId: stat, Value: value}}
		snapshots = append(snapshots, snap)
	}
	e.mu.Unlock()
	parameters, _ := json.Marshal(map[string]string{"targetId": r.TargetID})
	rpcCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	response, err := e.runtime.ExecuteAction(rpcCtx, &pb.ExecuteActionRequest{RequestId: r.RequestID, ActionId: "combat.attack", ActorId: r.ActorID, ParametersJson: parameters, Actors: snapshots, GameDefinitionVersion: "poc-1", RulesJson: []byte(`{}`)})
	if err != nil {
		return Result{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// A concurrent duplicate may have committed while this RPC was in flight.
	if cached, ok := e.history[r.RequestID]; ok {
		if cached.fingerprint != fingerprint {
			return Result{}, ErrRequestReuse
		}
		return copyResult(cached.result), nil
	}
	if err := rpcCtx.Err(); err != nil {
		return Result{}, err
	}
	// Compare every read dependency, even actors absent from returned mutations.
	for _, snap := range snapshots {
		if e.actors[snap.ActorId].Version != snap.Version {
			return Result{}, ErrConflict
		}
	}
	if response == nil {
		return Result{}, ErrPlan
	}
	result := Result{RequestID: r.RequestID, Versions: map[string]uint64{}}
	next := map[string]Actor{}
	switch response.Result.(type) {
	case *pb.ExecuteActionResponse_Rejected:
		rejection := response.GetRejected()
		if rejection == nil || (rejection.ReasonCode != "INSUFFICIENT_EN" && rejection.ReasonCode != "TARGET_DEFEATED") {
			return Result{}, ErrPlan
		}
		result.Rejection = rejection.ReasonCode
	case *pb.ExecuteActionResponse_Plan:
		plan := response.GetPlan()
		if plan == nil || plan.Outcome != "hit" || len(plan.Mutations) == 0 || len(plan.Mutations) > 2 || len(plan.Events) > 1 {
			return Result{}, ErrPlan
		}
		seen := map[string]bool{}
		for _, mutation := range plan.Mutations {
			adjustment := mutation.GetAdjustStat()
			if adjustment == nil {
				return Result{}, ErrPlan
			}
			a := adjustment
			// Core owns the allowlist; a manifest cannot grant arbitrary writes.
			if !(a.ActorId == r.ActorID && a.StatId == "en" || a.ActorId == r.TargetID && a.StatId == "hp") || a.Delta >= 0 || a.Delta < -100 {
				return Result{}, ErrPlan
			}
			key := a.ActorId + ":" + a.StatId
			if seen[key] {
				return Result{}, ErrPlan
			}
			seen[key] = true
			actor, ok := next[a.ActorId]
			if !ok {
				actor = copyActor(e.actors[a.ActorId])
			}
			current, ok := actor.Stats[a.StatId]
			if !ok || current < 0 || current > 1000000 || current+a.Delta < 0 || actor.Version == math.MaxUint64 {
				return Result{}, ErrPlan
			}
			actor.Stats[a.StatId] = current + a.Delta
			next[a.ActorId] = actor
		}
		for _, event := range plan.Events {
			if event == nil || event.Type != "combat.attack" || len(event.PayloadJson) > 4096 || !json.Valid(event.PayloadJson) {
				return Result{}, ErrPlan
			}
			result.Events = append(result.Events, proto.Clone(event).(*pb.EventIntent))
		}
		result.Outcome = plan.Outcome
	default:
		return Result{}, fmt.Errorf("%w: missing result", ErrPlan)
	}
	// All validation finished. These writes are one in-memory critical section.
	for id, a := range next {
		a.Version++
		e.actors[id] = a
	}
	for _, snap := range snapshots {
		result.Versions[snap.ActorId] = e.actors[snap.ActorId].Version
	}
	for _, event := range result.Events {
		e.events = append(e.events, proto.Clone(event).(*pb.EventIntent))
	}
	e.history[r.RequestID] = record{fingerprint, copyResult(result)}
	return copyResult(result), nil
}
