package outbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/core/internal/engine"
	"google.golang.org/grpc"
)

type runtimeStub struct{}

func (runtimeStub) ExecuteAction(context.Context, *pb.ExecuteActionRequest, ...grpc.CallOption) (*pb.ExecuteActionResponse, error) {
	adjust := func(actor, stat string, delta int64) *pb.Mutation {
		return &pb.Mutation{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: actor, StatId: stat, Delta: delta}}}
	}
	return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjust("actor-001", "en", -10), adjust("actor-002", "hp", -40)}, Events: []*pb.EventIntent{{Type: "combat.attack", PayloadJson: []byte(`{"targetId":"actor-002"}`)}}}}}, nil
}

type sinkFunc func(context.Context, engine.Delivery) error

func (f sinkFunc) Send(ctx context.Context, d engine.Delivery) error { return f(ctx, d) }

func TestIndependentProducerEventIDs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	ids := map[string]bool{}
	for _, name := range []string{"first.db", "second.db"} {
		s := openProducer(t, filepath.Join(dir, name), true)
		r, err := NewWorker(s, inbox).Step(ctx)
		if err != nil || r.State != "delivered" || ids[r.EventID] {
			t.Fatal(r, err)
		}
		ids[r.EventID] = true
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{2, 2}) {
		t.Fatal(n, err)
	}
}
func openProducer(t *testing.T, path string, seed bool) *engine.SQLiteStore {
	t.Helper()
	s, err := engine.OpenSQLite(context.Background(), path, engine.InitialActors())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if seed {
		e := engine.NewWithStore(runtimeStub{}, s)
		if _, err := e.Execute(context.Background(), engine.Request{RequestID: "delivery", Principal: "actor-001", ActorID: "actor-001", TargetID: "actor-002", ExpectedVersions: map[string]uint64{"actor-001": 1, "actor-002": 1}}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
func openReceiver(t *testing.T, path string) *Inbox {
	t.Helper()
	s, err := OpenInbox(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestWorkerDeliveryAndRetryBackoff(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openProducer(t, filepath.Join(dir, "producer.db"), true)
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	now := time.Now()
	calls := 0
	sink := sinkFunc(func(ctx context.Context, d engine.Delivery) error {
		calls++
		if calls <= 3 {
			return errors.New("receiver temporarily unavailable")
		}
		return inbox.Send(ctx, d)
	})
	w := NewWorker(s, sink)
	w.Now = func() time.Time { return now }
	w.BaseBackoff = time.Second
	w.MaxBackoff = 2 * time.Second
	for _, delay := range []time.Duration{time.Second, 2 * time.Second, 2 * time.Second} {
		result, err := w.Step(ctx)
		if err != nil || result.State != "retry" {
			t.Fatal(result, err)
		}
		now = now.Add(delay - time.Millisecond)
		if r, err := w.Step(ctx); err != nil || r.State != "idle" {
			t.Fatal("retried too early", r, err)
		}
		now = now.Add(time.Millisecond)
	}
	result, err := w.Step(ctx)
	if err != nil || result.State != "delivered" || result.Attempt != 4 {
		t.Fatal(result, err)
	}
	n, err := inbox.Counts(ctx)
	if err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
	if result, err := w.Step(ctx); err != nil || result.State != "idle" {
		t.Fatal(result, err)
	}
}

func TestInboxDuplicateAndCollisionAreAtomic(t *testing.T) {
	ctx := context.Background()
	inbox := openReceiver(t, filepath.Join(t.TempDir(), "inbox.db"))
	d := engine.Delivery{EventID: "publisher:1", RequestID: "request", Type: "combat.attack", Payload: []byte(`{}`)}
	if _, err := inbox.db.Exec("CREATE TRIGGER fail_receipt BEFORE INSERT ON receipts BEGIN SELECT RAISE(ABORT,'receipt failure');END"); err != nil {
		t.Fatal(err)
	}
	if err := inbox.Send(ctx, d); err == nil {
		t.Fatal("expected receipt failure")
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{}) {
		t.Fatal("partial receiver effect", n, err)
	}
	if _, err := inbox.db.Exec("DROP TRIGGER fail_receipt"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		d.Attempt++
		if err := inbox.Send(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	d.Payload = []byte(`{"changed":true}`)
	if err := inbox.Send(ctx, d); !errors.Is(err, ErrEventCollision) {
		t.Fatal(err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal(n, err)
	}
}

func TestWorkerCancellationLeavesRecoverableLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	s := openProducer(t, filepath.Join(dir, "producer.db"), true)
	now := time.Now()
	w := NewWorker(s, sinkFunc(func(ctx context.Context, d engine.Delivery) error { cancel(); return ctx.Err() }))
	w.Now = func() time.Time { return now }
	if _, err := w.Step(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	w = NewWorker(s, inbox)
	now = now.Add(time.Minute)
	w.Now = func() time.Time { return now }
	result, err := w.Step(context.Background())
	if err != nil || result.State != "delivered" || result.Attempt != 2 {
		t.Fatal(result, err)
	}
}

func TestProcessDeathAfterReceiveBeforeAck(t *testing.T) {
	if root := os.Getenv("POC_OUTBOX_DEATH_DIR"); root != "" {
		s := openProducer(t, filepath.Join(root, "producer.db"), false)
		inbox := openReceiver(t, filepath.Join(root, "receiver.db"))
		w := NewWorker(s, sinkFunc(func(ctx context.Context, d engine.Delivery) error {
			if err := inbox.Send(ctx, d); err != nil {
				return err
			}
			os.Exit(25)
			return nil
		}))
		w.Lease = 100 * time.Millisecond
		if _, err := w.Step(context.Background()); err != nil {
			panic(err)
		}
		panic("event was not claimed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	s := openProducer(t, filepath.Join(dir, "producer.db"), true)
	s.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestProcessDeathAfterReceiveBeforeAck$")
	cmd.Env = append(os.Environ(), "POC_OUTBOX_DEATH_DIR="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 25 {
		t.Fatal(err, string(output))
	}
	s = openProducer(t, filepath.Join(dir, "producer.db"), false)
	inbox := openReceiver(t, filepath.Join(dir, "receiver.db"))
	now := time.Now().Add(time.Second)
	w := NewWorker(s, inbox)
	w.Now = func() time.Time { return now }
	result, err := w.Step(ctx)
	if err != nil || result.State != "delivered" || result.Attempt != 2 {
		t.Fatal(result, err)
	}
	if n, err := inbox.Counts(ctx); err != nil || n != (InboxCounts{1, 1}) {
		t.Fatal("receiver applied twice", n, err)
	}
	if n, err := s.DeliveryCounts(ctx, now); err != nil || n != (engine.DeliveryCounts{Delivered: 1}) {
		t.Fatal(n, err)
	}
	t.Log("receiver committed before worker exit; redelivery used same EventID, receipt count remained one")
}
