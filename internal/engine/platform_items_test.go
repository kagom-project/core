package engine

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kagom-project/addons-sdk/actioninput"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/addons-sdk/runtimeauth"
	"github.com/kagom-project/core/internal/execution"
	"github.com/kagom-project/core/internal/identity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"path/filepath"
	"strings"
	"testing"
)

type mixedRuntime struct {
	hub   *execution.Hub
	token string
}

func (m mixedRuntime) OpenExecution(ctx context.Context, s execution.Spec) (*execution.Attempt, error) {
	return m.hub.Open(ctx, s)
}
func (m mixedRuntime) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest, _ ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	var input map[string]string
	if e := json.Unmarshal(r.ParametersJson, &input); e != nil {
		return nil, e
	}
	if input["mode"] != "no-read" && input["mode"] != "unread-create" {
		for _, slot := range []string{"first", "second"} {
			raw, _ := json.Marshal(map[string]string{"actorBinding": "owner", "collectionSlot": slot})
			if _, e := m.hub.Query(metadata.NewIncomingContext(ctx, metadata.Pairs(runtimeauth.Header, m.token)), &pb.QueryRequest{ContextHandle: r.ContextHandle, QueryId: "core.collection.get", ParametersJson: raw}); e != nil {
				return nil, e
			}
		}
	}
	mode := input["mode"]
	if mode == "create" || mode == "consume" || mode == "unlisted" || mode == "too-large" || mode == "unread-create" || mode == "invalid-stat" {
		delta := int64(-1)
		var item *pb.Mutation
		if mode == "consume" {
			delta = 1
			item = &pb.Mutation{Operation: &pb.Mutation_ConsumeItem{ConsumeItem: &pb.ConsumeItem{Source: &pb.CollectionRef{ActorId: r.ActorId, CollectionId: "bag"}, Item: &pb.ConsumeItem_ItemType{ItemType: "ore"}, Quantity: 2}}}
		} else {
			typ := "ore"
			n := int64(2)
			if mode == "unlisted" {
				typ = "blade"
				n = 1
			}
			if mode == "too-large" {
				n = 11
			}
			if mode == "invalid-stat" {
				delta = -999
			}
			item = &pb.Mutation{Operation: &pb.Mutation_CreateItem{CreateItem: &pb.CreateItem{Target: &pb.CollectionRef{ActorId: r.ActorId, CollectionId: "bag"}, ItemType: typ, Quantity: n}}}
		}
		return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "moved", Mutations: []*pb.Mutation{{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: r.ActorId, StatId: "sample.en", Delta: delta}}}, item}}}}, nil
	}
	n := int64(2)
	if input["mode"] == "overdraw" {
		n = 100
	}
	targetActor := r.ActorId
	if input["mode"] == "foreign" {
		targetActor = "actor-002"
	}
	return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "moved", Mutations: []*pb.Mutation{
		{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: r.ActorId, StatId: "sample.en", Delta: -1}}},
		{Operation: &pb.Mutation_MoveItem{MoveItem: &pb.MoveItem{Source: &pb.CollectionRef{ActorId: r.ActorId, CollectionId: "bag"}, Target: &pb.CollectionRef{ActorId: targetActor, CollectionId: "box"}, Item: &pb.MoveItem_ItemType{ItemType: "ore"}, Quantity: n}}},
	}}}}, nil
}
func TestPlatformMixedItemStatCommitAndReject(t *testing.T) {
	ctx := context.Background()
	d := itemDefinition(t)
	action := &pb.ActionDefinition{ActionId: "inventory.test", AllowedTriggers: []string{"player"}, ConfigId: "inventory.testRules", SchemaProfile: actioninput.Profile,
		InputSchemaJson:       []byte(`{"type":"object","properties":{"mode":{"type":"string","enum":["good","overdraw","foreign","no-read","create","consume","unlisted","too-large","unread-create","invalid-stat"]}},"required":["mode"],"additionalProperties":false}`),
		ActorBindings:         []*pb.ActorBindingDefinition{{Name: "owner", From: pb.ActorBindingDefinition_REQUEST_SOURCE}},
		StatSlots:             []*pb.StatSlotDefinition{{Name: "energy", ValueType: "int64"}},
		ReadScope:             []*pb.StatScope{{ActorBinding: "owner", StatSlot: "energy"}},
		MutationScope:         []*pb.MutationScope{{Operation: "adjust_stat", ActorBinding: "owner", StatSlot: "energy"}},
		CollectionSlots:       []*pb.CollectionSlotDefinition{{Name: "first"}, {Name: "second"}},
		CollectionReadScope:   []*pb.CollectionReadScope{{ActorBinding: "owner", CollectionSlot: "first"}, {ActorBinding: "owner", CollectionSlot: "second"}},
		CollectionMoveScope:   []*pb.CollectionMoveScope{{SourceActorBinding: "owner", SourceCollectionSlot: "first", TargetActorBinding: "owner", TargetCollectionSlot: "second"}},
		CollectionCreateScope: []*pb.CollectionReadScope{{ActorBinding: "owner", CollectionSlot: "first"}}, CollectionConsumeScope: []*pb.CollectionReadScope{{ActorBinding: "owner", CollectionSlot: "first"}}, RequiredCapabilities: []string{"stats.read", "stats.adjust", "collections.read", "collections.move", "collections.create", "collections.consume"}}
	typ := d.Runtime.PlayerActorTypes[0]
	d.Runtime.Actions = map[string]ActionConfig{action.ActionId: {ConfigID: action.ConfigId, ActorTypes: map[string]string{"owner": typ}, StatBindings: map[string]string{"energy": "sample.en"}, CollectionBindings: map[string]string{"first": "bag", "second": "box"}, ItemEffectTypes: []string{"ore"}, MaxItemQuantity: 10, Rules: json.RawMessage("{}"), Outcomes: []string{"moved"}, Rejections: []string{"REJECTED"}, Events: map[string]EventRule{}}}
	desc := &pb.DescribeResponse{AddonId: "inventory", AddonVersion: "1", ProtocolVersion: "2", ActionIds: []string{action.ActionId}, RequestedCapabilities: action.RequiredCapabilities, Actions: []*pb.ActionDefinition{action}}
	registered, e := registration.Compile(desc.AddonId, desc.ActionIds, desc.RequestedCapabilities, desc.Actions)
	if e != nil {
		t.Fatal(e)
	}
	secret := strings.Repeat("q", 32)
	runtime := mixedRuntime{hub: execution.NewHub(secret, registered, execution.Policy{Enabled: true, Granted: action.RequiredCapabilities}), token: secret}
	store, e := OpenConfiguredSQLite(ctx, filepath.Join(t.TempDir(), "game.db"), d)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	ids, e := identity.Open(ctx, filepath.Join(t.TempDir(), "identity.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer ids.Close()
	p, e := NewPlatform(ctx, store, ids, runtime, desc)
	if e != nil {
		t.Fatal(e)
	}
	ticket, e := ids.BeginLoginForClient(ctx, "https://example.invalid", "test")
	if e != nil {
		t.Fatal(e)
	}
	session, e := ids.CompleteLogin(ctx, ticket.State, identity.Verified{Issuer: "https://example.invalid", Subject: "mixed-test", Nonce: ticket.Nonce})
	if e != nil {
		t.Fatal(e)
	}
	state, e := p.State(ctx, session.Token)
	if e != nil {
		t.Fatal(e)
	}
	actor, e := p.CreateActor(ctx, session.Token, "create", typ, state.Revision, state.RecoveryEpoch)
	if e != nil {
		t.Fatal(e)
	}
	check := func(n, energy int64) {
		t.Helper()
		a, e := p.Get(ctx, session.Token, actor.ID)
		if e != nil || int64(a.Stats["sample.en"]) != energy || int64(a.Collections["bag"].Stacks["ore"]) != n {
			t.Fatal(a, e)
		}
	}
	execute := func(id, mode string) (RequestView, error) {
		raw, _ := json.Marshal(map[string]string{"mode": mode})
		return p.Execute(ctx, session.Token, PlayerInput{RecoveryEpoch: state.RecoveryEpoch, RequestID: id, ActionID: action.ActionId, ActorID: actor.ID, Parameters: raw}, state.Revision)
	}
	for _, mode := range []string{"overdraw", "foreign", "no-read", "unlisted", "too-large", "unread-create", "invalid-stat"} {
		if r, e := execute(mode, mode); e == nil || !(errors.Is(e, ErrPlan) || errors.Is(e, ErrConflict)) {
			t.Fatal(r, e)
		}
		check(7, 30)
	}
	result, e := execute("valid", "good")
	if e != nil || result.State != RequestCommitted {
		t.Fatal(result, e)
	}
	check(5, 29)
	replay, e := execute("valid", "good")
	if e != nil || replay.ExecutionID != result.ExecutionID {
		t.Fatal(replay, e)
	}
	check(5, 29)
	buy, e := execute("buy", "create")
	if e != nil || buy.State != RequestCommitted {
		t.Fatal(buy, e)
	}
	check(7, 28)
	sell, e := execute("sell", "consume")
	if e != nil || sell.State != RequestCommitted {
		t.Fatal(sell, e)
	}
	check(5, 29)
	replay, e = execute("buy", "create")
	if e != nil || replay.ExecutionID != buy.ExecutionID {
		t.Fatal(replay, e)
	}
	check(5, 29)
}
