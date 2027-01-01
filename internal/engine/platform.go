package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/kagom-project/addons-sdk/actioninput"
	"github.com/kagom-project/addons-sdk/configjson"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/core/internal/collections"
	"github.com/kagom-project/core/internal/execution"
	"github.com/kagom-project/core/internal/identity"
)

type ManagedRuntime interface {
	Runtime
	execution.Runtime
}
type Platform struct {
	store    *SQLiteStore
	identity *identity.Store
	requests *Requests
	runtimes map[string]ManagedRuntime
	actions  map[string]*registration.Action
}
type PublicResult struct {
	Outcome   string `json:"outcome,omitempty"`
	Rejection string `json:"rejection,omitempty"`
}
type PublicActor struct {
	ID          string                        `json:"actorId"`
	Type        string                        `json:"actorType"`
	Stats       map[string]configjson.Integer `json:"stats"`
	Collections map[string]CollectionView     `json:"collections,omitempty"`
}

var ErrTargetUnavailable = errors.New("target unavailable")

// RuntimeBinding pairs a registered addon with its own execution context.
type RuntimeBinding struct {
	Runtime     ManagedRuntime
	Description *pb.DescribeResponse
}

func NewPlatform(ctx context.Context, store *SQLiteStore, ids *identity.Store, runtime ManagedRuntime, description *pb.DescribeResponse) (*Platform, error) {
	return NewPlatformSet(ctx, store, ids, []RuntimeBinding{{Runtime: runtime, Description: description}})
}
func NewPlatformSet(ctx context.Context, store *SQLiteStore, ids *identity.Store, bindings []RuntimeBinding) (*Platform, error) {
	if store == nil || ids == nil || len(bindings) == 0 || len(bindings) > 64 {
		return nil, ErrInvalid
	}
	actions := map[string]*registration.Action{}
	runtimes := map[string]ManagedRuntime{}
	addons := map[string]bool{}
	for _, binding := range bindings {
		d := binding.Description
		if binding.Runtime == nil || d == nil || addons[d.AddonId] {
			return nil, ErrInvalid
		}
		addons[d.AddonId] = true
		registered, err := registration.Compile(d.AddonId, d.ActionIds, d.RequestedCapabilities, d.Actions)
		if err != nil {
			return nil, err
		}
		for id, a := range registered {
			if actions[id] != nil {
				return nil, ErrInvalid
			}
			actions[id] = a
			runtimes[id] = binding.Runtime
		}
	}
	if err := store.transact(ctx, func(state stateTx) error {
		d, err := state.(*sqliteTx).activeDefinition()
		if err != nil {
			return err
		}
		if d.Runtime == nil {
			return ErrInvalid
		}
		return validateRuntimeActions(*d, actions)
	}); err != nil {
		return nil, err
	}
	requests, err := StartRequests(ctx, store)
	if err != nil {
		return nil, err
	}
	return &Platform{store: store, identity: ids, requests: requests, runtimes: runtimes, actions: actions}, nil
}
func validateRuntimeActions(d Definition, actions map[string]*registration.Action) error {
	if d.Runtime == nil {
		return ErrInvalid
	}
	types := map[string]map[string]bool{}
	for _, t := range d.EffectiveActorModel().ActorTypes {
		types[t.ID] = map[string]bool{}
		for _, stat := range t.Stats {
			types[t.ID][stat] = true
		}
	}
	for id, c := range d.Runtime.Actions {
		a := actions[id]
		if a == nil || a.ConfigID() != c.ConfigID {
			return ErrInvalid
		}
		definition := a.Definition()
		if len(c.ActorTypes) != len(definition.ActorBindings) || len(c.StatBindings) != len(definition.StatSlots) || len(c.CollectionBindings) != len(definition.CollectionSlots) {
			return ErrInvalid
		}
		for _, b := range definition.ActorBindings {
			if types[c.ActorTypes[b.Name]] == nil {
				return ErrInvalid
			}
		}
		for _, s := range definition.StatSlots {
			if c.StatBindings[s.Name] == "" {
				return ErrInvalid
			}
		}
		// First slice: collection scopes may only reference the authenticated
		// request source. Other actors require a separately designed policy.
		owners := map[string]bool{}
		for _, b := range definition.ActorBindings {
			owners[b.Name] = b.From == pb.ActorBindingDefinition_REQUEST_SOURCE
		}
		for _, slot := range definition.CollectionSlots {
			if c.CollectionBindings[slot.Name] == "" {
				return ErrInvalid
			}
		}
		for _, scope := range definition.CollectionReadScope {
			if !owners[scope.ActorBinding] || !d.ItemCollections.has(c.ActorTypes[scope.ActorBinding], c.CollectionBindings[scope.CollectionSlot]) {
				return ErrInvalid
			}
		}
		itemEffects := len(definition.CollectionCreateScope) > 0 || len(definition.CollectionConsumeScope) > 0
		if itemEffects != (len(c.ItemEffectTypes) > 0) || (!itemEffects && c.MaxItemQuantity != 0) {
			return ErrInvalid
		}
		if (len(definition.CollectionUpdateScope) > 0) != (len(c.ItemUpdateAttributes) > 0) {
			return ErrInvalid
		}
		for _, m := range definition.CollectionMoveScope {
			if c.CollectionBindings[m.SourceCollectionSlot] == c.CollectionBindings[m.TargetCollectionSlot] {
				return ErrInvalid
			}
		}
		for _, scope := range definition.ReadScope {
			if !types[c.ActorTypes[scope.ActorBinding]][c.StatBindings[scope.StatSlot]] {
				return ErrInvalid
			}
		}
		for _, scope := range definition.MutationScope {
			if !types[c.ActorTypes[scope.ActorBinding]][c.StatBindings[scope.StatSlot]] {
				return ErrInvalid
			}
		}
	}
	return nil
}

func (p *Platform) CreateActor(ctx context.Context, token, requestID, typeID, revision, recovery string) (PublicActor, error) {
	if revision == "" || recovery == "" {
		return PublicActor{}, ErrInvalid
	}
	err := p.identity.WithSession(ctx, token, "player", func(principal identity.Principal) error {
		if principal.RecoveryEpoch != recovery {
			return ErrConflict
		}
		return p.store.transact(ctx, func(state stateTx) error {
			d, err := state.(*sqliteTx).activeDefinition()
			if err != nil {
				return err
			}
			if d.Revision != revision {
				return ErrConflict
			}
			if d.Runtime == nil {
				return ErrInvalid
			}
			for _, allowed := range d.Runtime.PlayerActorTypes {
				if typeID == allowed {
					return nil
				}
			}
			return identity.ErrForbidden
		})
	})
	if err != nil {
		return PublicActor{}, err
	}
	grant, err := p.identity.ReserveActor(ctx, token, requestID, typeID, 1)
	if err != nil {
		return PublicActor{}, err
	}
	if grant.Status == "pending" {
		err = p.identity.WithSession(ctx, token, "player", func(principal identity.Principal) error {
			if principal.RecoveryEpoch != recovery {
				return ErrConflict
			}
			_, err := p.store.CreateActor(ctx, grant.ActorID, typeID, revision)
			if errors.Is(err, ErrActorExists) {
				return nil
			}
			return err
		})
		if err != nil {
			return PublicActor{}, err
		}
	}
	if err = p.identity.ActivateActor(ctx, token, grant.ActorID, func(g identity.ActorGrant) error {
		actor, err := p.store.Actor(ctx, g.ActorID)
		if err != nil {
			return err
		}
		if actor.ActorType != g.ActorType {
			return identity.ErrForbidden
		}
		return nil
	}); err != nil {
		return PublicActor{}, err
	}
	return p.Get(ctx, token, grant.ActorID)
}

func (p *Platform) Get(ctx context.Context, token, actorID string) (PublicActor, error) {
	var result PublicActor
	err := p.identity.WithActors(ctx, token, func(_ identity.Principal, grants []identity.ActorGrant) error {
		owned := map[string]bool{}
		for _, g := range grants {
			owned[g.ActorID] = true
		}
		return p.store.transact(ctx, func(state stateTx) error {
			t := state.(*sqliteTx)
			d, err := t.activeDefinition()
			if err != nil {
				return err
			}
			actors, err := t.actors()
			if err != nil {
				return err
			}
			profiles, err := t.actorProfiles()
			if err != nil {
				return err
			}
			a, exists := actors[actorID]
			if !exists || d.Runtime == nil {
				return ErrTargetUnavailable
			}
			policy := d.Runtime.ActorPolicies[profiles[actorID].TypeID]
			if !owned[actorID] && !policy.Public {
				return ErrTargetUnavailable
			}
			result = projectActor(a, profiles[actorID].TypeID, policy, owned[actorID])
			return t.projectCollections(*d, &result, owned[actorID])
		})
	})
	return result, err
}
func projectActor(a Actor, typeID string, policy ActorViewPolicy, owned bool) PublicActor {
	result := PublicActor{ID: a.ID, Type: typeID, Stats: map[string]configjson.Integer{}}
	fields := append([]string(nil), policy.PublicStats...)
	if owned {
		fields = append(fields, policy.OwnerStats...)
	}
	for _, stat := range fields {
		if value, exists := a.Stats[stat]; exists {
			result.Stats[stat] = configjson.Integer(value)
		}
	}
	return result
}

type PlayerState struct {
	RecoveryEpoch string        `json:"recoveryEpoch"`
	AccountID     string        `json:"accountId"`
	Revision      string        `json:"revision"`
	ActorTypes    []string      `json:"actorTypes"`
	Actors        []PublicActor `json:"actors"`
	Actions       []string      `json:"actions"`
	Forms         []ActionForm  `json:"forms"`
}
type ActionForm struct {
	ActionID string            `json:"actionId"`
	Schema   json.RawMessage   `json:"schema"`
	Targets  map[string]string `json:"targets"`
}

func (p *Platform) State(ctx context.Context, token string) (PlayerState, error) {
	var result PlayerState
	err := p.identity.WithActors(ctx, token, func(principal identity.Principal, grants []identity.ActorGrant) error {
		return p.store.transact(ctx, func(state stateTx) error {
			t := state.(*sqliteTx)
			d, err := t.activeDefinition()
			if err != nil {
				return err
			}
			if d.Runtime == nil {
				return ErrInvalid
			}
			actors, err := t.actors()
			if err != nil {
				return err
			}
			profiles, err := t.actorProfiles()
			if err != nil {
				return err
			}
			result = PlayerState{AccountID: principal.AccountID, RecoveryEpoch: principal.RecoveryEpoch, Revision: d.Revision, ActorTypes: append([]string(nil), d.Runtime.PlayerActorTypes...), Actors: []PublicActor{}, Actions: []string{}}
			for _, g := range grants {
				a, exists := actors[g.ActorID]
				if !exists || profiles[g.ActorID].TypeID != g.ActorType {
					continue
				}
				projected := projectActor(a, g.ActorType, d.Runtime.ActorPolicies[g.ActorType], true)
				if err = t.projectCollections(*d, &projected, true); err != nil {
					return err
				}
				result.Actors = append(result.Actors, projected)
			}
			for id := range d.Runtime.Actions {
				result.Actions = append(result.Actions, id)
				registered := p.actions[id]
				if registered == nil {
					continue
				}
				definition := registered.Definition()
				form := ActionForm{ActionID: id, Schema: append([]byte(nil), definition.InputSchemaJson...), Targets: map[string]string{}}
				for _, b := range definition.ActorBindings {
					if b.From == pb.ActorBindingDefinition_INPUT_FIELD {
						form.Targets[b.Field] = d.Runtime.Actions[id].ActorTypes[b.Name]
					}
				}
				result.Forms = append(result.Forms, form)
			}
			sort.Strings(result.Actions)
			sort.Slice(result.Forms, func(i, j int) bool { return result.Forms[i].ActionID < result.Forms[j].ActionID })
			return nil
		})
	})
	return result, err
}

// Targets is an initially bounded display search, not an Action dependency.
// Only explicitly public actor types/fields may influence this listing.
func (p *Platform) Targets(ctx context.Context, token, typeID string, limit int) ([]PublicActor, error) {
	if limit < 1 || limit > 50 {
		return nil, ErrInvalid
	}
	var result = []PublicActor{}
	err := p.identity.WithSession(ctx, token, "player", func(identity.Principal) error {
		return p.store.transact(ctx, func(state stateTx) error {
			t := state.(*sqliteTx)
			d, err := t.activeDefinition()
			if err != nil {
				return err
			}
			if d.Runtime == nil || !d.Runtime.ActorPolicies[typeID].Public {
				return ErrTargetUnavailable
			}
			actors, err := t.actors()
			if err != nil {
				return err
			}
			profiles, err := t.actorProfiles()
			if err != nil {
				return err
			}
			var ids []string
			for id := range actors {
				if profiles[id].TypeID == typeID {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			for _, id := range ids {
				if len(result) >= limit {
					break
				}
				result = append(result, projectActor(actors[id], typeID, d.Runtime.ActorPolicies[typeID], false))
			}
			return nil
		})
	})
	return result, err
}

func (p *Platform) Lookup(ctx context.Context, token string, input PlayerInput) (RequestView, error) {
	var view RequestView
	err := p.identity.WithSession(ctx, token, "player", func(principal identity.Principal) error {
		var err error
		view, err = p.requests.Lookup(ctx, principal.AccountID, input)
		return err
	})
	return view, err
}

func (p *Platform) Execute(ctx context.Context, token string, input PlayerInput, expectedRevision string) (view RequestView, err error) {
	principal, err := p.identity.Resolve(ctx, token)
	if err != nil {
		return RequestView{}, err
	}
	if input.RecoveryEpoch == "" || input.RecoveryEpoch != principal.RecoveryEpoch {
		return RequestView{}, ErrConflict
	}
	var schema *InputSchema
	if action := p.actions[input.ActionID]; action != nil {
		profile, raw := action.InputSchema()
		schema = &InputSchema{Profile: profile, JSON: raw}
	}
	var claim *Claim
	err = p.identity.WithSession(ctx, token, "player", func(current identity.Principal) error {
		if current.AccountID != principal.AccountID || current.RecoveryEpoch != input.RecoveryEpoch {
			return ErrConflict
		}
		var acquireErr error
		claim, view, acquireErr = p.requests.Acquire(ctx, current.AccountID, input, schema)
		return acquireErr
	})
	if err != nil || claim == nil {
		return view, err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = p.requests.Retryable(cleanup, claim)
		}
	}()
	var definition Definition
	var config ActionConfig
	var bound registration.Binding
	var snapshots []*pb.ActorSnapshot
	var actorEpoch, actorType string
	err = p.identity.WithActor(ctx, token, input.ActorID, "", func(_ identity.Principal, grant identity.ActorGrant) error {
		actorEpoch = grant.Epoch
		actorType = grant.ActorType
		return p.store.transact(ctx, func(state stateTx) error {
			t := state.(*sqliteTx)
			d, err := t.activeDefinition()
			if err != nil {
				return err
			}
			if d.Runtime == nil {
				return ErrInvalid
			}
			if expectedRevision == "" || d.Revision != expectedRevision {
				return ErrConflict
			}
			definition = *d
			if err = validateRuntimeActions(*d, p.actions); err != nil {
				return err
			}
			var exists bool
			config, exists = d.Runtime.Actions[input.ActionID]
			if !exists {
				return ErrInvalid
			}
			bound, err = p.actions[input.ActionID].BindCollections(input.ActorID, claim.Parameters, config.StatBindings, config.CollectionBindings)
			if err != nil {
				return ErrInvalid
			}
			actors, err := t.actors()
			if err != nil {
				return err
			}
			profiles, err := t.actorProfiles()
			if err != nil {
				return err
			}
			for name, id := range bound.Actors {
				if _, exists := actors[id]; !exists || profiles[id].TypeID != config.ActorTypes[name] {
					return ErrTargetUnavailable
				}
				if id != input.ActorID && !d.Runtime.ActorPolicies[profiles[id].TypeID].Public {
					return ErrTargetUnavailable
				}
			}
			for id, a := range actors {
				snapshot := &pb.ActorSnapshot{ActorId: id, Version: a.Version}
				for stat, value := range a.Stats {
					if bound.CanRead(id, stat) {
						snapshot.Stats = append(snapshot.Stats, &pb.StatValue{StatId: stat, Value: value})
					}
				}
				if len(snapshot.Stats) > 0 {
					snapshots = append(snapshots, snapshot)
				}
			}
			return nil
		})
	})
	if err != nil {
		return RequestView{}, err
	}
	rpcCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	authorize := func(ctx context.Context) error {
		return p.identity.WithActor(ctx, token, input.ActorID, actorEpoch, func(identity.Principal, identity.ActorGrant) error { return nil })
	}
	read := func(ctx context.Context, id string, stats []string) (*pb.ActorSnapshot, error) {
		var result *pb.ActorSnapshot
		err := p.identity.WithActor(ctx, token, input.ActorID, actorEpoch, func(identity.Principal, identity.ActorGrant) error {
			return p.store.transact(ctx, func(state stateTx) error {
				t := state.(*sqliteTx)
				d, err := t.activeDefinition()
				if err != nil {
					return err
				}
				if d.Revision != definition.Revision {
					return execution.ErrConflict
				}
				actors, err := t.actors()
				if err != nil {
					return err
				}
				a, exists := actors[id]
				if !exists {
					return nil
				}
				result = &pb.ActorSnapshot{ActorId: id, Version: a.Version}
				for _, stat := range stats {
					value, exists := a.Stats[stat]
					if !exists {
						return ErrInvalid
					}
					result.Stats = append(result.Stats, &pb.StatValue{StatId: stat, Value: value})
				}
				return nil
			})
		})
		return result, err
	}
	readCollection := func(ctx context.Context, ref registration.CollectionRef) (*pb.CollectionSnapshot, error) {
		if ref.ActorID != input.ActorID || !bound.CanReadCollection(ref) {
			return nil, ErrUnauthorized
		}
		var snapshot *pb.CollectionSnapshot
		err := p.identity.WithActor(ctx, token, input.ActorID, actorEpoch, func(identity.Principal, identity.ActorGrant) error {
			return p.store.transact(ctx, func(state stateTx) error {
				t := state.(*sqliteTx)
				active, e := t.activeDefinition()
				if e != nil {
					return e
				}
				if active.Revision != definition.Revision {
					return execution.ErrConflict
				}
				c, s, e := t.actorItemState(*active, ref.ActorID, actorType)
				if e != nil {
					return e
				}
				k := collections.Ref{ActorID: ref.ActorID, CollectionID: ref.CollectionID}
				v, exists := s[k]
				if !exists {
					return ErrInvalid
				}
				snapshot = collectionSnapshot(k, v, c)
				if bound.CanCreateCollection(ref) || bound.CanConsumeCollection(ref) {
					for _, id := range config.ItemEffectTypes {
						typ, ok := c.Types[id]
						if !ok {
							return ErrInvalid
						}
						snapshot.AllowedItemTypes = append(snapshot.AllowedItemTypes, &pb.ItemTypeDescriptor{ItemType: id, Unique: typ.Kind == collections.Unique, MaxQuantity: typ.MaxStack})
					}
				}

				return nil
			})
		})
		return snapshot, err
	}
	request := &pb.ExecuteActionRequest{RequestId: claim.ExecutionID, ActionId: input.ActionID, ActorId: input.ActorID, ParametersJson: claim.Parameters, GameDefinitionVersion: definition.Revision, RulesJson: append([]byte(nil), config.Rules...)}
	runtime := p.runtimes[input.ActionID]
	if runtime == nil {
		return RequestView{}, ErrInvalid
	}
	attempt, err := runtime.OpenExecution(rpcCtx, execution.Spec{Request: request, ConfigID: config.ConfigID, Stats: config.StatBindings, Collections: config.CollectionBindings, Initial: snapshots, Read: read, ReadCollection: readCollection, Authorize: authorize})
	if err != nil {
		return RequestView{}, executionError(err)
	}
	defer attempt.Close()
	response, rpcErr := runtime.ExecuteAction(rpcCtx, attempt.Request())
	if closeErr := attempt.CloseReads(); closeErr != nil {
		return RequestView{}, executionError(closeErr)
	}
	if rpcErr != nil {
		return RequestView{}, rpcErr
	}
	var public PublicResult
	var status RequestState
	err = attempt.CommitWithCollections(func(deps map[string]uint64, collectionDeps map[registration.CollectionRef]uint64) error {
		return p.identity.WithActor(rpcCtx, token, input.ActorID, actorEpoch, func(identity.Principal, identity.ActorGrant) error {
			return p.store.transact(rpcCtx, func(state stateTx) error {
				t := state.(*sqliteTx)
				if err := p.requests.checkClaim(t, claim); err != nil {
					return err
				}
				active, err := t.activeDefinition()
				if err != nil {
					return err
				}
				if active.Revision != definition.Revision {
					return ErrConflict
				}
				actors, err := t.actors()
				if err != nil {
					return err
				}
				for id, v := range deps {
					a, exists := actors[id]
					if (v == 0 && exists) || (v != 0 && (!exists || a.Version != v)) {
						return ErrConflict
					}
				}
				// Item read dependencies also fence rejected outcomes.
				var itemCatalog collections.Catalog
				expectedItems := map[collections.Ref]uint64{}
				if len(collectionDeps) > 0 || len(bound.Collections) > 0 {
					c, itemState, e := t.actorItemState(*active, input.ActorID, actorType)
					if e != nil {
						return e
					}
					itemCatalog = c
					for ref, v := range collectionDeps {
						if ref.ActorID != input.ActorID || !bound.CanReadCollection(ref) {
							return ErrPlan
						}
						k := collections.Ref{ActorID: ref.ActorID, CollectionID: ref.CollectionID}
						current, exists := itemState[k]
						if !exists || current.Version != v {
							return ErrConflict
						}
						expectedItems[k] = v
					}
				}
				if response == nil {
					return ErrPlan
				}
				var mutations []*pb.Mutation
				var events []*pb.EventIntent
				switch result := response.Result.(type) {
				case *pb.ExecuteActionResponse_Rejected:
					if result.Rejected == nil || !contains(config.Rejections, result.Rejected.ReasonCode) {
						return ErrPlan
					}
					public.Rejection = result.Rejected.ReasonCode
					status = RequestRejected
				case *pb.ExecuteActionResponse_Plan:
					plan := result.Plan
					if plan == nil || !contains(config.Outcomes, plan.Outcome) || len(plan.Mutations) > 64 || len(plan.Events) > 16 {
						return ErrPlan
					}
					mutations, events = plan.Mutations, plan.Events
					public.Outcome = plan.Outcome
					status = RequestCommitted
				default:
					return ErrPlan
				}
				bounds := map[string]StatDefinition{}
				for _, stat := range definition.EffectiveActorModel().Stats {
					bounds[stat.ID] = stat
				}
				seen, next := map[string]bool{}, map[string]Actor{}
				var itemMoves []collections.Move
				var itemCreates []collections.Create
				var itemConsumes []collections.Consume
				var itemUpdates []collections.AdjustAttribute
				for _, mutation := range mutations {
					if update := mutation.GetAdjustInstanceAttribute(); update != nil {
						if update.Target == nil || update.Target.ActorId != input.ActorID || !bound.CanUpdateCollection(registration.CollectionRef{ActorID: update.Target.ActorId, CollectionID: update.Target.CollectionId}) {
							return ErrPlan
						}
						itemUpdates = append(itemUpdates, collections.AdjustAttribute{Target: collections.Ref{ActorID: update.Target.ActorId, CollectionID: update.Target.CollectionId}, InstanceID: update.InstanceId, AttributeID: update.AttributeId, Delta: update.Delta})
						continue
					}
					if create := mutation.GetCreateItem(); create != nil {
						if create.Target == nil || create.Target.ActorId != input.ActorID || !bound.CanCreateCollection(registration.CollectionRef{ActorID: create.Target.ActorId, CollectionID: create.Target.CollectionId}) || !contains(config.ItemEffectTypes, create.ItemType) {
							return ErrPlan
						}
						itemCreates = append(itemCreates, collections.Create{To: collections.Ref{ActorID: create.Target.ActorId, CollectionID: create.Target.CollectionId}, ItemType: create.ItemType, Quantity: create.Quantity})
						continue
					}
					if consume := mutation.GetConsumeItem(); consume != nil {
						if consume.Source == nil || consume.Source.ActorId != input.ActorID || !bound.CanConsumeCollection(registration.CollectionRef{ActorID: consume.Source.ActorId, CollectionID: consume.Source.CollectionId}) {
							return ErrPlan
						}
						op := collections.Consume{From: collections.Ref{ActorID: consume.Source.ActorId, CollectionID: consume.Source.CollectionId}, Quantity: consume.Quantity}
						switch v := consume.Item.(type) {
						case *pb.ConsumeItem_ItemType:
							op.ItemType = v.ItemType
						case *pb.ConsumeItem_InstanceId:
							op.InstanceID = v.InstanceId
						default:
							return ErrPlan
						}
						itemConsumes = append(itemConsumes, op)
						continue
					}
					if move := mutation.GetMoveItem(); move != nil {
						if move.Source == nil || move.Target == nil || move.Quantity <= 0 {
							return ErrPlan
						}
						from, to := registration.CollectionRef{ActorID: move.Source.ActorId, CollectionID: move.Source.CollectionId}, registration.CollectionRef{ActorID: move.Target.ActorId, CollectionID: move.Target.CollectionId}
						if from.ActorID != input.ActorID || to.ActorID != input.ActorID || !bound.CanMoveCollection(from, to) {
							return ErrPlan
						}
						operation := collections.Move{From: collections.Ref{ActorID: from.ActorID, CollectionID: from.CollectionID}, To: collections.Ref{ActorID: to.ActorID, CollectionID: to.CollectionID}, Quantity: move.Quantity}
						switch v := move.Item.(type) {
						case *pb.MoveItem_ItemType:
							operation.ItemType = v.ItemType
						case *pb.MoveItem_InstanceId:
							operation.InstanceID = v.InstanceId
						default:
							return ErrPlan
						}
						itemMoves = append(itemMoves, operation)
						continue
					}
					adjust := mutation.GetAdjustStat()
					if adjust == nil || adjust.Delta == 0 || !bound.CanMutate(adjust.ActorId, adjust.StatId) {
						return ErrPlan
					}
					key := adjust.ActorId + "\x00" + adjust.StatId
					if seen[key] {
						return ErrPlan
					}
					seen[key] = true
					a, exists := next[adjust.ActorId]
					if !exists {
						original, exists := actors[adjust.ActorId]
						if !exists {
							return ErrPlan
						}
						a = copyActor(original)
					}
					current, exists := a.Stats[adjust.StatId]
					rangeDef, defined := bounds[adjust.StatId]
					if !exists || !defined || a.Version == math.MaxUint64 || current < int64(rangeDef.Min) || current > int64(rangeDef.Max) || (adjust.Delta > 0 && current > math.MaxInt64-adjust.Delta) || (adjust.Delta < 0 && current < math.MinInt64-adjust.Delta) {
						return ErrPlan
					}
					value := current + adjust.Delta
					if value < int64(rangeDef.Min) || value > int64(rangeDef.Max) {
						return ErrPlan
					}
					a.Stats[adjust.StatId] = value
					next[a.ID] = a
				}
				for _, event := range events {
					if err := validateEvent(event, config, bound); err != nil {
						return err
					}
				}
				if len(itemMoves)+len(itemCreates)+len(itemConsumes)+len(itemUpdates) > 0 {
					scope := collections.Scope{Read: map[collections.Ref]bool{}, Move: map[collections.Route]bool{}, Create: map[collections.ItemAccess]bool{}, Consume: map[collections.ItemAccess]bool{}, MaxQuantity: int64(config.MaxItemQuantity), Update: map[collections.AttributeAccess]bool{}, MaxAttributeDelta: int64(config.MaxAttributeDelta)}
					for _, m := range itemMoves {
						scope.Read[m.From] = bound.CanReadCollection(registration.CollectionRef{ActorID: m.From.ActorID, CollectionID: m.From.CollectionID})
						scope.Read[m.To] = bound.CanReadCollection(registration.CollectionRef{ActorID: m.To.ActorID, CollectionID: m.To.CollectionID})
						scope.Move[collections.Route{From: m.From, To: m.To}] = true
					}
					// Include all scoped read dependencies, not only changed collections.
					for r := range expectedItems {
						scope.Read[r] = true
					}
					for r := range expectedItems {
						ref := registration.CollectionRef{ActorID: r.ActorID, CollectionID: r.CollectionID}
						for typ, attrs := range config.ItemUpdateAttributes {
							for _, name := range attrs {
								scope.Update[collections.AttributeAccess{Ref: r, ItemType: typ, AttributeID: name}] = bound.CanUpdateCollection(ref)
							}
						}
						for _, typ := range config.ItemEffectTypes {
							scope.Create[collections.ItemAccess{Ref: r, ItemType: typ}] = bound.CanCreateCollection(ref)
							scope.Consume[collections.ItemAccess{Ref: r, ItemType: typ}] = bound.CanConsumeCollection(ref)
						}
					}
					if _, e := collections.CommitActorEffects(rpcCtx, t.tx, itemCatalog, scope, expectedItems, itemMoves, itemCreates, itemConsumes, func() string { return "item-" + strings.ToLower(rand.Text()) }, input.ActorID, itemUpdates...); e != nil {
						if errors.Is(e, collections.ErrConflict) {
							return ErrConflict
						}
						return ErrPlan
					}
				}
				result := Result{RequestID: claim.ExecutionID, Outcome: public.Outcome, Rejection: public.Rejection, Versions: map[string]uint64{}}
				for id, a := range next {
					a.Version++
					if err = t.putActor(a); err != nil {
						return err
					}
					result.Versions[id] = a.Version
				}
				fingerprint := sha256.Sum256(claim.Parameters)
				if err = t.putRecord(claim.ExecutionID, record{fingerprint: fingerprint, result: result}); err != nil {
					return err
				}
				for i, m := range mutations {
					if err = t.appendMutation(claim.ExecutionID, i, m); err != nil {
						return err
					}
				}
				for i, event := range events {
					if err = t.appendEvent(claim.ExecutionID, i, event); err != nil {
						return err
					}
				}
				publicJSON, err := json.Marshal(public)
				if err != nil {
					return err
				}
				return p.requests.commitClaim(t, claim, status, publicJSON)
			})
		})
	})
	if err != nil {
		return RequestView{}, executionError(err)
	}
	publicJSON, _ := json.Marshal(public)
	return RequestView{State: status, ExecutionID: claim.ExecutionID, Result: publicJSON}, nil
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
func validateEvent(event *pb.EventIntent, config ActionConfig, bound registration.Binding) error {
	if event == nil || len(event.PayloadJson) > 4096 {
		return ErrPlan
	}
	rule, exists := config.Events[event.Type]
	if !exists {
		return ErrPlan
	}
	schema, err := actioninput.Compile(actioninput.Profile, rule.Schema)
	if err != nil {
		return ErrPlan
	}
	normalized, err := schema.Normalize(event.PayloadJson)
	if err != nil {
		return ErrPlan
	}
	var payload map[string]any
	if json.Unmarshal(normalized, &payload) != nil {
		return ErrPlan
	}
	for field, binding := range rule.ActorFields {
		if payload[field] != bound.Actors[binding] {
			return ErrPlan
		}
	}
	return nil
}
