package execution

import (
	"context"
	"errors"

	"github.com/kagom-project/addons-sdk/configjson"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type collectionParameters struct {
	ActorBinding   string `json:"actorBinding"`
	CollectionSlot string `json:"collectionSlot"`
}

// Entered with hub and attempt locks held after authentication and authority
// guards. Like actor reads, releases them during the bounded database read.
func (h *Hub) queryCollectionLocked(ctx context.Context, a *Attempt, r *pb.QueryRequest) (*pb.QueryResponse, error) {
	var p collectionParameters
	invalid := func() (*pb.QueryResponse, error) {
		a.failure = ErrInvalid
		a.mu.Unlock()
		h.mu.Unlock()
		return nil, status.Error(codes.PermissionDenied, "collection outside execution scope")
	}
	if len(r.ParametersJson) > 4096 || configjson.Decode(r.ParametersJson, &p) != nil || configjson.Require(r.ParametersJson, "actorBinding", "collectionSlot") != nil || a.readCollection == nil || a.queries >= 32 {
		return invalid()
	}
	ref := registration.CollectionRef{ActorID: a.binding.Actors[p.ActorBinding], CollectionID: a.binding.Collections[p.CollectionSlot]}
	if ref.ActorID == "" || ref.CollectionID == "" || ref.ActorID != a.request.ActorId || !a.binding.CanReadCollection(ref) {
		return invalid()
	}
	a.queries++
	a.inflight++
	a.mu.Unlock()
	h.mu.Unlock()
	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.ctx, cancel)
	snapshot, readErr := a.readCollection(readCtx, ref)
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
			return nil, status.Error(codes.Aborted, "collection read conflict")
		}
		a.failure = ErrInvalid
		return nil, status.Error(codes.FailedPrecondition, "collection query failed or closed")
	}
	if snapshot == nil || snapshot.ActorId != ref.ActorID || snapshot.CollectionId != ref.CollectionID || snapshot.Version == 0 || snapshot.MaxEntries == 0 || snapshot.MaxEntries > 128 || len(snapshot.Stacks)+len(snapshot.Instances) > int(snapshot.MaxEntries) || proto.Size(snapshot) > 60*1024 {
		a.failure = ErrInvalid
		return nil, status.Error(codes.Internal, "invalid collection snapshot")
	}
	if before, ok := a.collectionDependencies[ref]; ok && before != snapshot.Version {
		a.failure = ErrConflict
		return nil, status.Error(codes.Aborted, "collection read conflict")
	}
	a.collectionDependencies[ref] = snapshot.Version
	return &pb.QueryResponse{Result: &pb.QueryResponse_Collection{Collection: proto.Clone(snapshot).(*pb.CollectionSnapshot)}}, nil
}
