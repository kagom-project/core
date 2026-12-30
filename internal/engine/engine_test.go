package engine

import (
	"context"
	"errors"
	"math"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type runtimeFunc func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error)

func (f runtimeFunc) ExecuteAction(ctx context.Context, r *pb.ExecuteActionRequest, _ ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	return f(ctx, r)
}
func request(id string) Request {
	return Request{RequestID: id, Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": 1, "actor-002": 1}}
}
func adjustment(actor, stat string, delta int64) *pb.Mutation {
	return &pb.Mutation{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: actor, StatId: stat, Delta: delta}}}
}
func success() *pb.ExecuteActionResponse {
	return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjustment("actor-001", "en", -10), adjustment("actor-002", "hp", -40)}, Events: []*pb.EventIntent{{Type: "combat.attack", PayloadJson: []byte(`{}`)}}}}}
}

func TestCommitReplayAndInputBinding(t *testing.T) {
	calls := 0
	e := New(runtimeFunc(func(_ context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		calls++
		if len(r.Actors) != 2 || len(r.Actors[0].Stats) != 1 {
			t.Fatal("wrong snapshot scope")
		}
		return success(), nil
	}), InitialActors())
	r := request("one")
	result, err := e.Execute(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	result.Versions["actor-001"] = 999
	result.Events[0].Type = "corrupted"
	replay, err := e.Execute(context.Background(), r)
	if err != nil || replay.Versions["actor-001"] != 2 || replay.Events[0].Type != "combat.attack" {
		t.Fatalf("replay changed: %+v %v", replay, err)
	}
	state := readState(t, e)
	if state["actor-001"].Stats["en"] != 20 || state["actor-002"].Stats["hp"] != 60 || readCounts(t, e).Outbox != 1 || calls != 1 {
		t.Fatal(state, calls)
	}
	changed := request("one")
	changed.ExpectedVersions["actor-001"] = 2
	if _, err := e.Execute(context.Background(), changed); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), request("stale")); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestConcurrentDuplicateCommitsOnce(t *testing.T) {
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	e := New(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		arrived <- struct{}{}
		<-release
		return success(), nil
	}), InitialActors())
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := e.Execute(context.Background(), request("same")); errs <- err }()
	}
	<-arrived
	<-arrived
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if readState(t, e)["actor-001"].Stats["en"] != 20 || readCounts(t, e).Outbox != 1 {
		t.Fatal(readState(t, e))
	}
}

func TestReadOnlyDependencyConflict(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	e := New(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		close(entered)
		<-release
		r := success()
		r.GetPlan().Mutations = r.GetPlan().Mutations[:1]
		return r, nil
	}), InitialActors())
	done := make(chan error, 1)
	go func() { _, err := e.Execute(context.Background(), request("conflict")); done <- err }()
	<-entered
	if err := e.store.transact(context.Background(), func(tx stateTx) error {
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		target := actors["actor-002"]
		target.Version++
		target.Stats["hp"] = 99
		return tx.putActor(target)
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if readState(t, e)["actor-001"].Stats["en"] != 30 || readCounts(t, e).Outbox != 0 || readCounts(t, e).Results != 0 {
		t.Fatal("partial commit")
	}
}

func TestInvalidPlansAreAtomic(t *testing.T) {
	cases := map[string]func(*pb.ExecuteActionResponse){
		"missing result":    func(r *pb.ExecuteActionResponse) { r.Result = nil },
		"nil plan":          func(r *pb.ExecuteActionResponse) { r.Result = &pb.ExecuteActionResponse_Plan{} },
		"nil mutation":      func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1] = nil },
		"unknown operation": func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1] = &pb.Mutation{} },
		"foreign actor":     func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1].GetAdjustStat().ActorId = "other" },
		"wrong capability":  func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1].GetAdjustStat().StatId = "en" },
		"underflow":         func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[0].GetAdjustStat().Delta = -31 },
		"extreme delta":     func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1].GetAdjustStat().Delta = math.MinInt64 },
		"positive delta":    func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1].GetAdjustStat().Delta = 1 },
		"duplicate write":   func(r *pb.ExecuteActionResponse) { r.GetPlan().Mutations[1] = r.GetPlan().Mutations[0] },
		"too many writes": func(r *pb.ExecuteActionResponse) {
			r.GetPlan().Mutations = append(r.GetPlan().Mutations, r.GetPlan().Mutations[0])
		},
		"bad event":     func(r *pb.ExecuteActionResponse) { r.GetPlan().Events[0].PayloadJson = []byte(`broken`) },
		"foreign event": func(r *pb.ExecuteActionResponse) { r.GetPlan().Events[0].Type = "admin" },
		"nil event":     func(r *pb.ExecuteActionResponse) { r.GetPlan().Events[0] = nil },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := New(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
				r := success()
				change(r)
				return r, nil
			}), InitialActors())
			before := readState(t, e)
			if _, err := e.Execute(context.Background(), request("invalid")); !errors.Is(err, ErrPlan) {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e).Outbox != 0 || readCounts(t, e).Results != 0 {
				t.Fatal("partial commit")
			}
		})
	}
}

func TestTechnicalErrorCanRetryAndLateSuccessCannotCommit(t *testing.T) {
	calls := 0
	e := New(runtimeFunc(func(ctx context.Context, _ *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		calls++
		if calls == 1 {
			return nil, status.Error(codes.Unavailable, "crashed")
		}
		return success(), nil
	}), InitialActors())
	if _, err := e.Execute(context.Background(), request("retry")); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), request("retry")); err != nil {
		t.Fatal(err)
	}
	e = New(runtimeFunc(func(ctx context.Context, _ *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		<-ctx.Done()
		return success(), nil
	}), InitialActors())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := e.Execute(ctx, request("late")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if readState(t, e)["actor-001"].Stats["en"] != 30 || readCounts(t, e).Outbox != 0 {
		t.Fatal("late commit")
	}
}

func TestAuthorizationAndRejectionReplay(t *testing.T) {
	calls := 0
	e := New(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		calls++
		return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Rejected{Rejected: &pb.ActionRejection{ReasonCode: "INSUFFICIENT_EN"}}}, nil
	}), InitialActors())
	r := request("denied")
	r.Principal = "attacker"
	if _, err := e.Execute(context.Background(), r); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("unauthorized RPC")
	}
	r = request("rejected")
	for i := 0; i < 2; i++ {
		result, err := e.Execute(context.Background(), r)
		if err != nil || result.Rejection != "INSUFFICIENT_EN" {
			t.Fatal(result, err)
		}
	}
	if calls != 1 || readCounts(t, e).Outbox != 0 || readState(t, e)["actor-001"].Version != 1 {
		t.Fatal("rejection mutated")
	}
}

func readState(t *testing.T, e *Engine) map[string]Actor {
	t.Helper()
	state, err := e.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return state
}
func readCounts(t *testing.T, e *Engine) Counts {
	t.Helper()
	counts, err := e.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

func TestDevAttackProfileRejectsWrongCostAndDamage(t *testing.T) {
	file, err := os.Open("../../testdata/duel.json")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	d, err := LoadDefinition(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]int64{{-2, -6}, {-3, -5}, {-3, -7}} {
		e, err := NewConfigured(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
			return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjustment("actor-001", d.Energy.ID, pair[0]), adjustment("actor-002", d.Health.ID, pair[1])}}}}, nil
		}), d)
		if err != nil {
			t.Fatal(err)
		}
		r := request("attack")
		r.AttackProfile = "heavy"
		if _, err = e.Execute(context.Background(), r); !errors.Is(err, ErrPlan) {
			t.Fatal(pair, err)
		}
		state := readState(t, e)
		if state["actor-001"].Version != 1 || state["actor-002"].Stats[d.Health.ID] != 9 || state["actor-001"].Stats[d.Energy.ID] != 5 {
			t.Fatal(state)
		}
	}
}
