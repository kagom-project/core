package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kagom-project/core/internal/execution"
	"math"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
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
	ExpectedRevision                        string `json:",omitempty"`
	AttackProfile                           string `json:",omitempty"`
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
	store      Store
	runtime    Runtime
	definition *Definition
}

func New(client Runtime, initial []Actor) *Engine {
	return NewWithStore(client, newMemoryStore(initial))
}
func NewWithStore(client Runtime, store Store) *Engine {
	e := &Engine{runtime: client, store: store}
	if s, ok := store.(*SQLiteStore); ok && s.definition != nil {
		d := cloneDefinition(*s.definition)
		e.definition = &d
	}
	return e
}

// Replay only retrieves a committed result; it never invokes an addon or creates
// a new action. Used for explicit recovery of requests from an older web run.
func (e *Engine) Replay(ctx context.Context, r Request) (Result, error) {
	if r.Principal == "" || r.Principal != r.ActorID {
		return Result{}, ErrUnauthorized
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return Result{}, err
	}
	fingerprint := sha256.Sum256(raw)
	var result Result
	err = e.store.transact(ctx, func(tx stateTx) error {
		cached, err := tx.lookup(r.RequestID)
		if err != nil {
			return err
		}
		if cached == nil {
			return ErrConflict
		}
		if cached.fingerprint != fingerprint {
			return ErrRequestReuse
		}
		result = copyResult(cached.result)
		return nil
	})
	return result, err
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
	var evaluated *Definition
	var energyStat, healthStat, revision string
	var rules []byte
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
		evaluated, err = e.currentDefinition(tx)
		if err != nil {
			return err
		}
		energyStat, healthStat, revision, rules = attackSettings(evaluated)
		rules, err = devProfileRules(evaluated, r.AttackProfile, rules)
		if err != nil {
			return err
		}
		if r.ExpectedRevision != "" && r.ExpectedRevision != revision {
			return ErrConflict
		}
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		if evaluated != nil {
			if err := validateActorBindings(tx, *evaluated, r.ActorID, r.TargetID); err != nil {
				return err
			}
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
			stat := healthStat
			if id == r.ActorID {
				stat = energyStat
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
	rpcRequest := &pb.ExecuteActionRequest{RequestId: r.RequestID, ActionId: "combat.attack", ActorId: r.ActorID, ParametersJson: parameters, Actors: snapshots, GameDefinitionVersion: revision, RulesJson: rules}
	var attempt *execution.Attempt
	if runtime, ok := e.runtime.(execution.Runtime); ok {
		parameters, _ = json.Marshal(map[string]string{"targetActorId": r.TargetID})
		rpcRequest.ParametersJson = parameters
		attempt, err = runtime.OpenExecution(rpcCtx, execution.Spec{Request: rpcRequest, ConfigID: "combat.attackRules", Initial: snapshots, Stats: map[string]string{"costStat": energyStat, "damageStat": healthStat}, Read: func(readCtx context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
			var snapshot *pb.ActorSnapshot
			err := e.store.transact(readCtx, func(tx stateTx) error {
				active, err := e.currentDefinition(tx)
				if err != nil {
					return err
				}
				_, _, currentRevision, _ := attackSettings(active)
				if currentRevision != revision {
					return execution.ErrConflict
				}
				actors, err := tx.actors()
				if err != nil {
					return err
				}
				a, exists := actors[id]
				if !exists {
					return nil
				}
				snapshot = &pb.ActorSnapshot{ActorId: id, Version: a.Version}
				for _, stat := range stats {
					value, exists := a.Stats[stat]
					if !exists {
						return ErrInvalid
					}
					snapshot.Stats = append(snapshot.Stats, &pb.StatValue{StatId: stat, Value: value})
				}
				return nil
			})
			return snapshot, err
		}})
		if err != nil {
			return Result{}, executionError(err)
		}
		defer attempt.Close()
		rpcRequest = attempt.Request()
	}
	response, err := e.runtime.ExecuteAction(rpcCtx, rpcRequest)
	if attempt != nil {
		if err := attempt.CloseReads(); err != nil {
			return Result{}, executionError(err)
		}
	}
	if err != nil {
		return Result{}, err
	}
	var result Result
	commit := func(dependencies map[string]uint64) error {
		return e.store.transact(rpcCtx, func(tx stateTx) error {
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
			active, err := e.currentDefinition(tx)
			if err != nil {
				return err
			}
			_, _, currentRevision, _ := attackSettings(active)
			if currentRevision != revision {
				return ErrConflict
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
			for id, version := range dependencies {
				a, exists := actors[id]
				if (version == 0 && exists) || (version != 0 && (!exists || a.Version != version)) {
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
				if rejection == nil || (rejection.ReasonCode != "INSUFFICIENT_EN" && rejection.ReasonCode != "TARGET_DEFEATED" && !(attempt != nil && rejection.ReasonCode == "TARGET_UNAVAILABLE")) {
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
					if attempt != nil && !attempt.CanMutate(a.ActorId, a.StatId) {
						return ErrPlan
					}
					// Core owns the allowlist; a manifest cannot grant arbitrary writes.
					if !(a.ActorId == r.ActorID && a.StatId == energyStat || a.ActorId == r.TargetID && a.StatId == healthStat) || a.Delta >= 0 || (evaluated == nil && a.Delta < -100) {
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
					minValue, maxValue := int64(0), int64(1000000)
					if evaluated != nil {
						stat := evaluated.Health
						if a.ActorId == r.ActorID {
							stat = evaluated.Energy
						}
						minValue, maxValue = int64(stat.Min), int64(stat.Max)
					}
					// Values are non-negative in this development Combat profile and
					// deltas are strictly negative, so the addition cannot overflow.
					if !ok || current < minValue || current > maxValue || current+a.Delta < minValue || actor.Version == math.MaxUint64 {
						return ErrPlan
					}
					// For opt-in deterministic preview profiles, validate the whole
					// expected adjustment, not merely its sign and bounds. Combat
					// remains the planner and Core rejects a malformed plan.
					if r.AttackProfile != "" {
						profile, exists := evaluated.DevAttackProfiles.Get(r.AttackProfile)
						if !exists {
							return ErrPlan
						}
						expected := int64(profile.Cost)
						if a.ActorId == r.TargetID {
							expected = min(int64(profile.Damage), current-minValue)
						}
						if a.Delta != -expected {
							return ErrPlan
						}
					}
					actor.Stats[a.StatId] = current + a.Delta
					next[a.ActorId] = actor
				}
				// The configured local duel requires both actors to change together.
				if r.AttackProfile != "" && len(next) != 2 {
					return ErrPlan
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
	}
	if attempt != nil {
		err = attempt.Commit(commit)
	} else {
		err = commit(nil)
	}
	if err != nil {
		return Result{}, executionError(err)
	}
	return copyResult(result), nil
}

func executionError(err error) error {
	if errors.Is(err, execution.ErrConflict) {
		return ErrConflict
	}
	return err
}
