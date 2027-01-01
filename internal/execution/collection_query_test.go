package execution

import (
	"context"
	"errors"
	"github.com/kagom-project/addons-sdk/actioninput"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"strings"
	"testing"
	"time"
)

func itemHub(t *testing.T, read func(context.Context, registration.CollectionRef) (*pb.CollectionSnapshot, error)) (*Hub, *Attempt) {
	t.Helper()
	def := &pb.ActionDefinition{
		ActionId: "inventory.move", AllowedTriggers: []string{"player"}, ConfigId: "inventory.moveRules", SchemaProfile: actioninput.Profile,
		InputSchemaJson:      []byte(`{"type":"object","properties":{},"additionalProperties":false}`),
		ActorBindings:        []*pb.ActorBindingDefinition{{Name: "owner", From: pb.ActorBindingDefinition_REQUEST_SOURCE}},
		CollectionSlots:      []*pb.CollectionSlotDefinition{{Name: "first"}, {Name: "second"}},
		CollectionReadScope:  []*pb.CollectionReadScope{{ActorBinding: "owner", CollectionSlot: "first"}, {ActorBinding: "owner", CollectionSlot: "second"}},
		CollectionMoveScope:  []*pb.CollectionMoveScope{{SourceActorBinding: "owner", SourceCollectionSlot: "first", TargetActorBinding: "owner", TargetCollectionSlot: "second"}},
		RequiredCapabilities: []string{"collections.read", "collections.move"}}
	reg, e := registration.Compile("inventory", []string{def.ActionId}, def.RequiredCapabilities, []*pb.ActionDefinition{def})
	if e != nil {
		t.Fatal(e)
	}
	h := NewHub(strings.Repeat("i", 32), reg, Policy{Enabled: true, Granted: def.RequiredCapabilities})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	a, e := h.Open(ctx, Spec{Request: &pb.ExecuteActionRequest{ActionId: def.ActionId, ActorId: "actor-a", ParametersJson: []byte("{}")}, ConfigID: def.ConfigId, Collections: map[string]string{"first": "bag", "second": "store"}, Read: func(context.Context, string, []string) (*pb.ActorSnapshot, error) {
		t.Fatal("unexpected stat read")
		return nil, nil
	}, ReadCollection: read})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(a.Close)
	return h, a
}
func itemQuery(a *Attempt, params string) *pb.QueryRequest {
	return &pb.QueryRequest{ContextHandle: a.request.ContextHandle, QueryId: "core.collection.get", ParametersJson: []byte(params)}
}

const bagQuery = `{"actorBinding":"owner","collectionSlot":"first"}`

func TestItemQueryScopeAndVersion(t *testing.T) {
	version := uint64(2)
	h, a := itemHub(t, func(_ context.Context, ref registration.CollectionRef) (*pb.CollectionSnapshot, error) {
		return &pb.CollectionSnapshot{ActorId: ref.ActorID, CollectionId: ref.CollectionID, Version: version, MaxEntries: 4}, nil
	})
	req := itemQuery(a, bagQuery)
	if _, e := h.Query(authenticated("forged"), req); status.Code(e) != codes.Unauthenticated {
		t.Fatal(e)
	}
	if q, e := h.Query(authenticated(h.token), req); e != nil || q.GetCollection().Version != 2 {
		t.Fatal(q, e)
	}
	version++
	if _, e := h.Query(authenticated(h.token), req); status.Code(e) != codes.Aborted {
		t.Fatal(e)
	}
	if e := a.CloseReads(); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	if e := a.CommitWithCollections(func(map[string]uint64, map[registration.CollectionRef]uint64) error {
		t.Fatal("conflicted attempt committed")
		return nil
	}); e == nil {
		t.Fatal("conflict ignored")
	}
}
func TestItemQueryRequiresExactScope(t *testing.T) {
	for _, raw := range []string{`{"actorBinding":"other","collectionSlot":"first"}`, `{"actorBinding":"owner","collectionSlot":"secret"}`, `{"actorBinding":"owner","collectionSlot":"first","actorId":"foreign"}`, `{"actorBinding":"owner","collectionSlot":"first","collectionSlot":"second"}`} {
		h, a := itemHub(t, func(context.Context, registration.CollectionRef) (*pb.CollectionSnapshot, error) {
			t.Fatal("unscoped read reached store")
			return nil, nil
		})
		if _, e := h.Query(authenticated(h.token), itemQuery(a, raw)); status.Code(e) != codes.PermissionDenied {
			t.Fatal(e)
		}
		if e := a.CloseReads(); e == nil {
			t.Fatal("failed context reopened")
		}
	}
	h, a := itemHub(t, func(_ context.Context, ref registration.CollectionRef) (*pb.CollectionSnapshot, error) {
		return &pb.CollectionSnapshot{ActorId: ref.ActorID, CollectionId: ref.CollectionID, Version: 5, MaxEntries: 4}, nil
	})
	if _, e := h.Query(authenticated(h.token), itemQuery(a, bagQuery)); e != nil {
		t.Fatal(e)
	}
	if e := a.CloseReads(); e != nil {
		t.Fatal(e)
	}
	if e := a.Commit(func(map[string]uint64) error { t.Fatal("legacy commit accepted item context"); return nil }); e == nil {
		t.Fatal("legacy commit allowed")
	}
	if e := a.CommitWithCollections(func(stats map[string]uint64, items map[registration.CollectionRef]uint64) error {
		if len(stats) != 0 || len(items) != 1 || items[registration.CollectionRef{ActorID: "actor-a", CollectionID: "bag"}] != 5 {
			t.Fatal(stats, items)
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
}
