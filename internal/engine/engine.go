package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	store   Store
	runtime Runtime
}

func New(client Runtime, initial []Actor) *Engine {
	return NewWithStore(client, newMemoryStore(initial))
}
func NewWithStore(client Runtime, store Store) *Engine { return &Engine{runtime: client, store: store} }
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
func (e *Engine) State(ctx context.Context) (map[string]Actor, error) {
	var out map[string]Actor
	err := e.store.transact(ctx, func(tx stateTx) error { var err error; out, err = tx.actors(); return err })
	return out, err
}
func (e *Engine) Counts(ctx context.Context) (Counts, error) {
	var out Counts
	err := e.store.transact(ctx, func(tx stateTx) error { var err error; out, err = tx.counts(); return err })
	return out, err
}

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
	var cached *record
	snapshots := []*pb.ActorSnapshot{}
	err := e.store.transact(ctx, func(tx stateTx) error {
		var err error
		cached, err = tx.lookup(r.RequestID)
		if err != nil {
			return err
		}
		if cached != nil {
			if cached.fingerprint != fingerprint {
				return ErrRequestReuse
			}
			return nil
		}
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		for _, id := range []string{r.ActorID, r.TargetID} {
			a, ok := actors[id]
			v, hasVersion := expected[id]
			if !ok || !hasVersion {
				return ErrInvalid
			}
			if a.Version != v {
				return ErrConflict
			}
			snap := &pb.ActorSnapshot{ActorId: id, Version: a.Version}
			// Expose only stats required by this action.
			stat := "hp"
			if id == r.ActorID {
				stat = "en"
			}
			value, ok := a.Stats[stat]
			if !ok {
				return ErrInvalid
			}
			snap.Stats = []*pb.StatValue{{StatId: stat, Value: value}}
			snapshots = append(snapshots, snap)
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if cached != nil {
		return copyResult(cached.result), nil
	}
	parameters, _ := json.Marshal(map[string]string{"targetId": r.TargetID})
	rpcCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	response, err := e.runtime.ExecuteAction(rpcCtx, &pb.ExecuteActionRequest{RequestId: r.RequestID, ActionId: "combat.attack", ActorId: r.ActorID, ParametersJson: parameters, Actors: snapshots, GameDefinitionVersion: "poc-1", RulesJson: []byte(`{}`)})
	if err != nil {
		return Result{}, err
	}
	var result Result
	err = e.store.transact(rpcCtx, func(tx stateTx) error {
		// A concurrent duplicate may have committed while this RPC was in flight.
		cached, err := tx.lookup(r.RequestID)
		if err != nil {
			return err
		}
		if cached != nil {
			if cached.fingerprint != fingerprint {
				return ErrRequestReuse
			}
			result = copyResult(cached.result)
			return nil
		}
		if err := rpcCtx.Err(); err != nil {
			return err
		}
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		// Compare every read dependency, even actors absent from returned mutations.
		for _, snap := range snapshots {
			if actors[snap.ActorId].Version != snap.Version {
				return ErrConflict
			}
		}
		if response == nil {
			return ErrPlan
		}
		result = Result{RequestID: r.RequestID, Versions: map[string]uint64{}}
		next := map[string]Actor{}
		var mutations []*pb.Mutation
		switch response.Result.(type) {
		case *pb.ExecuteActionResponse_Rejected:
			rejection := response.GetRejected()
			if rejection == nil || (rejection.ReasonCode != "INSUFFICIENT_EN" && rejection.ReasonCode != "TARGET_DEFEATED") {
				return ErrPlan
			}
			result.Rejection = rejection.ReasonCode
		case *pb.ExecuteActionResponse_Plan:
			plan := response.GetPlan()
			if plan == nil || plan.Outcome != "hit" || len(plan.Mutations) == 0 || len(plan.Mutations) > 2 || len(plan.Events) > 1 {
				return ErrPlan
			}
			seen := map[string]bool{}
			for _, mutation := range plan.Mutations {
				adjustment := mutation.GetAdjustStat()
				if adjustment == nil {
					return ErrPlan
				}
				a := adjustment
				// Core owns the allowlist; a manifest cannot grant arbitrary writes.
				if !(a.ActorId == r.ActorID && a.StatId == "en" || a.ActorId == r.TargetID && a.StatId == "hp") || a.Delta >= 0 || a.Delta < -100 {
					return ErrPlan
				}
				key := a.ActorId + ":" + a.StatId
				if seen[key] {
					return ErrPlan
				}
				seen[key] = true
				actor, ok := next[a.ActorId]
				if !ok {
					actor = copyActor(actors[a.ActorId])
				}
				current, ok := actor.Stats[a.StatId]
				if !ok || current < 0 || current > 1000000 || current+a.Delta < 0 || actor.Version == math.MaxUint64 {
					return ErrPlan
				}
				actor.Stats[a.StatId] = current + a.Delta
				next[a.ActorId] = actor
			}
			for _, event := range plan.Events {
				if event == nil || event.Type != "combat.attack" || len(event.PayloadJson) > 4096 || !json.Valid(event.PayloadJson) {
					return ErrPlan
				}
				result.Events = append(result.Events, proto.Clone(event).(*pb.EventIntent))
			}
			result.Outcome = plan.Outcome
			mutations = plan.Mutations
		default:
			return fmt.Errorf("%w: missing result", ErrPlan)
		}
		// All validation finished. The Store commits these writes atomically.
		for id, a := range next {
			a.Version++
			if err := tx.putActor(a); err != nil {
				return err
			}
			actors[id] = a
		}
		for _, snap := range snapshots {
			result.Versions[snap.ActorId] = actors[snap.ActorId].Version
		}
		if err := tx.putRecord(r.RequestID, record{fingerprint, copyResult(result)}); err != nil {
			return err
		}
		for i, mutation := range mutations {
			if err := tx.appendMutation(r.RequestID, i, mutation); err != nil {
				return err
			}
		}
		for i, event := range result.Events {
			if err := tx.appendEvent(r.RequestID, i, event); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return copyResult(result), nil
}
