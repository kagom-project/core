// Test-only fault injection executable. Never included in addon distribution ZIPs.
package main

import (
	"context"
	"flag"
	"net"
	"os"

	pb "game-platform-poc/protocol/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

var mode = "crash"

type server struct {
	pb.UnimplementedAddonRuntimeServer
}

func (server) Describe(context.Context, *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	version := "1.0.0"
	if mode == "describe" {
		version = "999"
	}
	return &pb.DescribeResponse{AddonId: "combat", AddonVersion: version, ProtocolVersion: "1", ActionIds: []string{"combat.attack"}}, nil
}
func (server) ExecuteAction(ctx context.Context, _ *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
	if mode == "crash" {
		os.Exit(17)
	}
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}
func main() {
	socket := flag.String("socket", "", "socket")
	flag.Parse()
	if mode == "startup-exit" {
		os.Exit(18)
	}
	listener, err := net.Listen("unix", *socket)
	if err != nil {
		panic(err)
	}
	s := grpc.NewServer()
	pb.RegisterAddonRuntimeServer(s, server{})
	h := health.NewServer()
	h.SetServingStatus(pb.AddonRuntime_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s, h)
	if err := s.Serve(listener); err != nil {
		panic(err)
	}
}
