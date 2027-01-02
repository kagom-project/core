// Package execution owns transient, per-attempt internal Query contexts.
package execution

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"

	"github.com/kagom-project/addons-sdk/combatconfig"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/addons-sdk/runtimeauth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var (
	ErrConflict    = errors.New("execution read conflict")
	ErrInvalid     = errors.New("invalid execution context")
	ErrUnavailable = errors.New("runtime not available")
)

// Spec contains only Core-owned bindings and a short-transaction reader.
type Spec struct {
	Request        *pb.ExecuteActionRequest
	ConfigID       string
	Stats          map[string]string
	Collections    map[string]string
	Initial        []*pb.ActorSnapshot
	Read           func(context.Context, string, []string) (*pb.ActorSnapshot, error)
	ReadCollection func(context.Context, registration.CollectionRef) (*pb.CollectionSnapshot, error)
	Authorize      func(context.Context) error
}
type Runtime interface {
	OpenExecution(context.Context, Spec) (*Attempt, error)
}

// Policy is explicit host configuration, separate from requested capabilities.
// Granted is fixed for this development runtime; live Owner Grant APIs follow.
type Policy struct {
	Enabled bool
	Granted []string
}
type Hub struct {
	pb.UnimplementedCoreQueryServer
	mu       sync.Mutex
	token    string
	active   bool
	policy   Policy
	actions  map[string]*registration.Action
	attempts map[string]*Attempt
}
type Attempt struct {
	mu                     sync.Mutex
	hub                    *Hub
	ctx                    context.Context
	handle                 string
	binding                registration.Binding
	request                *pb.ExecuteActionRequest
	read                   func(context.Context, string, []string) (*pb.ActorSnapshot, error)
	readCollection         func(context.Context, registration.CollectionRef) (*pb.CollectionSnapshot, error)
	collectionDependencies map[registration.CollectionRef]uint64
	authorize              func(context.Context) error
	dependencies           map[string]uint64 // zero means a normal absence
	inflight, queries      int
	closed                 bool
	failure                error
}

func NewHub(token string, actions map[string]*registration.Action, policy Policy) *Hub {
	policy.Granted = append([]string(nil), policy.Granted...)
	registered := map[string]*registration.Action{}
	for id, a := range actions {
		registered[id] = a
	}
	return &Hub{token: token, actions: registered, policy: policy, active: true, attempts: map[string]*Attempt{}}
}
func (h *Hub) allowed(action string) bool {
	if !h.active || !h.policy.Enabled || h.actions[action] == nil {
		return false
	}
	granted := map[string]bool{}
	for _, cap := range h.policy.Granted {
		granted[cap] = true
	}
	for _, cap := range h.actions[action].Required() {
		if !granted[cap] {
			return false
		}
	}
	return true
}

// RuntimeStatus reports runtime admission only, not game-wide readiness.
func (h *Hub) RuntimeStatus() (enabled bool, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.active {
		return h.policy.Enabled, "PROCESS_STOPPED"
	}
	if len(h.actions) == 0 {
		return h.policy.Enabled, "NOT_REGISTERED"
	}
	if !h.policy.Enabled {
		return false, "DISABLED"
	}
	for id := range h.actions {
		if !h.allowed(id) {
			return true, "CAPABILITY_MISSING"
		}
	}
	return true, ""
}

// OwnsExecution prevents a request opened on a previous runtime from reaching
// the replacement process. Commit still checks the original hub.
func (h *Hub) OwnsExecution(r *pb.ExecuteActionRequest) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.attempts[r.GetContextHandle()]
	if a == nil || !h.allowed(a.request.ActionId) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.closed && a.failure == nil && a.ctx.Err() == nil && proto.Equal(a.request, r)
}

func (h *Hub) Stop() { h.mu.Lock(); defer h.mu.Unlock(); h.active = false }

// SetEnabled serializes the durable setting change with final commits.
// persist must only perform local persistence and must not call back into Hub.
func (h *Hub) SetEnabled(enabled bool, persist func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if persist == nil {
		return ErrUnavailable
	}
	if h.policy.Enabled == enabled {
		return nil
	}
	if err := persist(); err != nil {
		return err
	}
	h.policy.Enabled = enabled
	for _, attempt := range h.attempts {
		attempt.mu.Lock()
		attempt.failure = ErrUnavailable
		attempt.mu.Unlock()
	}
	return nil
}
func (h *Hub) Register(actions map[string]*registration.Action) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.actions) != 0 || len(h.attempts) != 0 || !h.active {
		return ErrInvalid
	}
	h.actions = map[string]*registration.Action{}
	for id, a := range actions {
		h.actions[id] = a
	}
	return nil
}

func (h *Hub) Open(ctx context.Context, spec Spec) (*Attempt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if spec.Request == nil || spec.Read == nil || !h.allowed(spec.Request.ActionId) || len(h.attempts) >= 64 || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	if _, ok := ctx.Deadline(); !ok || spec.ConfigID == "" || h.actions[spec.Request.ActionId].ConfigID() != spec.ConfigID {
		return nil, ErrInvalid
	}
	bound, err := h.actions[spec.Request.ActionId].BindCollections(spec.Request.ActorId, spec.Request.ParametersJson, spec.Stats, spec.Collections)
	if err != nil {
		return nil, err
	}
	req := proto.Clone(spec.Request).(*pb.ExecuteActionRequest)
	req.ParametersJson = bound.Parameters
	req.Actors = nil
	req.ActorBindings = nil
	req.StatBindings = nil
	req.CollectionBindings = nil
	if len(bound.Collections) > 0 && spec.ReadCollection == nil {
		return nil, ErrInvalid
	}
	if spec.Authorize != nil {
		if err := spec.Authorize(ctx); err != nil {
			return nil, err
		}
	}
	a := &Attempt{hub: h, ctx: ctx, handle: rand.Text(), binding: bound, request: req, read: spec.Read, authorize: spec.Authorize, dependencies: map[string]uint64{}, readCollection: spec.ReadCollection, collectionDependencies: map[registration.CollectionRef]uint64{}}
	req.ContextHandle = a.handle
	for name, id := range bound.Actors {
		req.ActorBindings = append(req.ActorBindings, &pb.ResolvedActorBinding{Name: name, ActorId: id})
	}
	for name, id := range bound.Stats {
		req.StatBindings = append(req.StatBindings, &pb.ResolvedStatBinding{Name: name, StatId: id})
	}
	for name, id := range bound.Collections {
		req.CollectionBindings = append(req.CollectionBindings, &pb.ResolvedCollectionBinding{Name: name, CollectionId: id})
	}
	for _, s := range spec.Initial {
		if s == nil || s.ActorId == "" || s.Version == 0 {
			return nil, ErrInvalid
		}
		if old, exists := a.dependencies[s.ActorId]; exists && old != s.Version {
			return nil, ErrConflict
		}
		for _, stat := range s.Stats {
			if stat == nil || !bound.CanRead(s.ActorId, stat.StatId) {
				return nil, ErrInvalid
			}
		}
		a.dependencies[s.ActorId] = s.Version
	}
	h.attempts[a.handle] = a
	return a, nil
}
func (a *Attempt) Request() *pb.ExecuteActionRequest {
	return proto.Clone(a.request).(*pb.ExecuteActionRequest)
}
func (a *Attempt) CanMutate(actor, stat string) bool { return a.binding.CanMutate(actor, stat) }
func (a *Attempt) Close() {
	a.hub.mu.Lock()
	defer a.hub.mu.Unlock()
	delete(a.hub.attempts, a.handle)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.failure = ErrInvalid
}
func (a *Attempt) CloseReads() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.inflight != 0 {
		a.failure = ErrInvalid
	}
	return a.failure
}

// Commit serializes process invalidation with Core's final DB transaction.
// The callback must not make RPCs or invoke an addon.
func (a *Attempt) Commit(f func(map[string]uint64) error) error {
	return a.CommitWithCollections(func(deps map[string]uint64, collections map[registration.CollectionRef]uint64) error {
		if len(collections) > 0 || len(a.binding.Collections) > 0 {
			return ErrInvalid
		}
		return f(deps)
	})
}
func (a *Attempt) CommitWithCollections(f func(map[string]uint64, map[registration.CollectionRef]uint64) error) error {
	a.hub.mu.Lock()
	defer a.hub.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.closed || a.inflight != 0 || a.failure != nil || a.ctx.Err() != nil || !a.hub.allowed(a.request.ActionId) {
		if a.failure != nil {
			return a.failure
		}
		return ErrInvalid
	}
	deps := map[string]uint64{}
	for id, v := range a.dependencies {
		deps[id] = v
	}
	collections := map[registration.CollectionRef]uint64{}
	for ref, v := range a.collectionDependencies {
		collections[ref] = v
	}
	return f(deps, collections)
}

type getParameters struct {
	ActorBinding *string   `json:"actorBinding,omitempty"`
	ActorID      *string   `json:"actorId,omitempty"`
	StatSlots    *[]string `json:"statSlots,omitempty"`
	StatIDs      *[]string `json:"statIds,omitempty"`
}

func resolve(b registration.Binding, raw []byte) (string, []string, error) {
	var p getParameters
	var fields map[string]json.RawMessage
	if combatconfig.Decode(raw, &fields) != nil {
		return "", nil, ErrInvalid
	}
	for name := range fields {
		if name != "actorBinding" && name != "actorId" && name != "statSlots" && name != "statIds" {
			return "", nil, ErrInvalid
		}
	}
	if len(raw) > 4096 || combatconfig.Decode(raw, &p) != nil || (p.ActorBinding == nil) == (p.ActorID == nil) || (p.StatSlots == nil) == (p.StatIDs == nil) {
		return "", nil, ErrInvalid
	}
	id := ""
	if p.ActorBinding != nil {
		id = b.Actors[*p.ActorBinding]
	} else {
		id = *p.ActorID
	}
	if id == "" {
		return "", nil, ErrInvalid
	}
	var stats []string
	if p.StatSlots != nil {
		for _, name := range *p.StatSlots {
			stats = append(stats, b.Stats[name])
		}
	} else {
		stats = append(stats, (*p.StatIDs)...)
	}
	if len(stats) == 0 || len(stats) > 16 {
		return "", nil, ErrInvalid
	}
	seen := map[string]bool{}
	for _, stat := range stats {
		if stat == "" || seen[stat] || !b.CanRead(id, stat) {
			return "", nil, ErrInvalid
		}
		seen[stat] = true
	}
	return id, stats, nil
}

func (h *Hub) Query(ctx context.Context, r *pb.QueryRequest) (*pb.QueryResponse, error) {
	// Reject an untrusted caller before touching any victim Context.
	if !runtimeauth.Authenticated(ctx, h.token) {
		return nil, status.Error(codes.Unauthenticated, "runtime authentication required")
	}
	h.mu.Lock()
	var a *Attempt
	if r != nil {
		a = h.attempts[r.ContextHandle]
	}
	if a == nil {
		h.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "context unavailable")
	}
	a.mu.Lock()
	if !h.allowed(a.request.ActionId) || a.closed || a.failure != nil || a.ctx.Err() != nil {
		a.mu.Unlock()
		h.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "context unavailable")
	}
	if a.authorize != nil {
		if err := a.authorize(a.ctx); err != nil {
			a.failure = ErrInvalid
			a.mu.Unlock()
			h.mu.Unlock()
			return nil, status.Error(codes.PermissionDenied, "execution no longer authorized")
		}
	}
	if r.QueryId == "core.collection.get" {
		return h.queryCollectionLocked(ctx, a, r)
	}
	id, stats, err := resolve(a.binding, r.ParametersJson)
	if r.QueryId != "core.actor.get" || err != nil || a.queries >= 32 {
		a.failure = ErrInvalid
		a.mu.Unlock()
		h.mu.Unlock()
		return nil, status.Error(codes.PermissionDenied, "query outside execution scope")
	}
	a.queries++
	a.inflight++
	a.mu.Unlock()
	h.mu.Unlock()
	// Tie the DB read to BOTH the RPC and Action cancellation/deadline.
	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.ctx, cancel)
	snapshot, readErr := a.read(readCtx, id, stats)
	stop()
	cancel()
	h.mu.Lock()
	defer h.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inflight--
	if readErr == nil && a.authorize != nil {
		readErr = a.authorize(a.ctx)
	}
	if readErr != nil || ctx.Err() != nil || a.ctx.Err() != nil || a.closed || a.failure != nil || !h.allowed(a.request.ActionId) {
		if errors.Is(readErr, ErrConflict) {
			a.failure = ErrConflict
			return nil, status.Error(codes.Aborted, "read conflict")
		}
		a.failure = ErrInvalid
		return nil, status.Error(codes.FailedPrecondition, "query failed or context closed")
	}
	version := uint64(0)
	if snapshot != nil {
		if snapshot.ActorId != id || snapshot.Version == 0 || len(snapshot.Stats) != len(stats) {
			a.failure = ErrInvalid
			return nil, status.Error(codes.Internal, "invalid internal query result")
		}
		for i, stat := range snapshot.Stats {
			if stat == nil || stat.StatId != stats[i] {
				a.failure = ErrInvalid
				return nil, status.Error(codes.Internal, "invalid internal query result")
			}
		}
		version = snapshot.Version
	}
	if old, exists := a.dependencies[id]; exists && old != version {
		a.failure = ErrConflict
		return nil, status.Error(codes.Aborted, "read conflict")
	}
	if len(a.dependencies) >= 64 {
		if _, exists := a.dependencies[id]; !exists {
			a.failure = ErrInvalid
			return nil, status.Error(codes.ResourceExhausted, "dependency limit")
		}
	}
	a.dependencies[id] = version
	if snapshot == nil {
		return &pb.QueryResponse{Result: &pb.QueryResponse_NotFound{NotFound: &pb.ActorNotFound{ActorId: id}}}, nil
	}
	return &pb.QueryResponse{Result: &pb.QueryResponse_Found{Found: proto.Clone(snapshot).(*pb.ActorSnapshot)}}, nil
}
