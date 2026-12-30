// Test-only fault injection executable. Never included in addon distribution ZIPs.
package main

import (
	"context"
	"flag"
	"github.com/kagom-project/addons-sdk/combatconfig"
	"github.com/kagom-project/addons-sdk/registration"
	"github.com/kagom-project/addons-sdk/runtimeauth"
	"net"
	"os"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

var mode = "crash"

type server struct {
	pb.UnimplementedAddonRuntimeServer
	queries pb.CoreQueryClient
}

func (s server) Describe(context.Context, *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	version := "1.0.0"
	if mode == "describe" {
		version = "999"
	}
	if s.queries != nil {
		a := registration.CombatAction()
		if mode == "typed-describe" {
			a.ReadScope[0].StatSlot = "undeclared"
		}
		return &pb.DescribeResponse{AddonId: "combat", AddonVersion: version, ProtocolVersion: "2", ActionIds: []string{"combat.attack"}, RequestedCapabilities: []string{"stats.read", "stats.adjust"}, Actions: []*pb.ActionDefinition{a}}, nil
	}
	return &pb.DescribeResponse{AddonId: "combat", AddonVersion: version, ProtocolVersion: "1", ActionIds: []string{"combat.attack"}}, nil
}
func (s server) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
	if mode == "query-ignore-error" {
		// Deliberately swallow a Scope error and return a plausible plan.
		_, _ = s.queries.Query(ctx, &pb.QueryRequest{ContextHandle: r.ContextHandle, QueryId: "core.actor.get", ParametersJson: []byte(`{"actorId":"third-actor","statIds":["game.hp"]}`)})
		var rules combatconfig.Rules
		if err := combatconfig.Decode(r.RulesJson, &rules); err != nil {
			return nil, err
		}
		adjust := func(actor, stat string, delta int64) *pb.Mutation {
			return &pb.Mutation{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: actor, StatId: stat, Delta: delta}}}
		}
		return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjust("actor-001", rules.EnergyStat, -10), adjust("actor-002", rules.HealthStat, -40)}}}}, nil
	}
	if mode == "crash" {
		os.Exit(17)
	}
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}
func main() {
	socket := flag.String("socket", "", "socket")
	bootstrapFD := flag.Int("bootstrap-fd", 0, "runtime bootstrap")
	flag.Parse()
	if mode == "startup-exit" {
		os.Exit(18)
	}
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		panic(err)
	}
	service := server{}
	var options []grpc.ServerOption
	if *bootstrapFD != 0 {
		pipe := os.NewFile(uintptr(*bootstrapFD), "bootstrap")
		bootstrap, err := runtimeauth.Read(pipe)
		_ = pipe.Close()
		if err != nil {
			panic("invalid test bootstrap")
		}
		conn, err := grpc.NewClient("unix://"+bootstrap.CoreSocket, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(runtimeauth.Client(bootstrap.AddonToCore)))
		if err != nil {
			panic(err)
		}
		defer conn.Close()
		service.queries = pb.NewCoreQueryClient(conn)
		options = append(options, grpc.UnaryInterceptor(runtimeauth.Server(bootstrap.CoreToAddon)))
	}
	s := grpc.NewServer(options...)
	pb.RegisterAddonRuntimeServer(s, service)
	h := health.NewServer()
	h.SetServingStatus(pb.AddonRuntime_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s, h)
	if err := s.Serve(listener); err != nil {
		panic(err)
	}
}
