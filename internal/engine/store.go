package engine

import (
	"context"
	"sync"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

type Counts struct{ Results, Mutations, Outbox int }

// Store implementations are owned by Core. A transaction never spans an addon RPC.
type Store interface {
	transact(context.Context, func(stateTx) error) error
	Close() error
}
type stateTx interface {
	actors() (map[string]Actor, error)
	lookup(string) (*record, error)
	putActor(Actor) error
	putRecord(string, record) error
	appendMutation(string, int, *pb.Mutation) error
	appendEvent(string, int, *pb.EventIntent) error
	counts() (Counts, error)
}

type memoryStore struct {
	mu    sync.Mutex
	state memoryTx
}
type memoryTx struct {
	values                    map[string]Actor
	history                   map[string]record
	mutationCount, eventCount int
}

func newMemoryStore(initial []Actor) *memoryStore {
	s := &memoryStore{state: memoryTx{values: map[string]Actor{}, history: map[string]record{}}}
	for _, a := range initial {
		s.state.values[a.ID] = copyActor(a)
	}
	return s
}
func (s *memoryStore) Close() error { return nil }
func (s *memoryStore) transact(ctx context.Context, f func(stateTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	next := memoryTx{values: map[string]Actor{}, history: map[string]record{}, mutationCount: s.state.mutationCount, eventCount: s.state.eventCount}
	for id, a := range s.state.values {
		next.values[id] = copyActor(a)
	}
	for id, r := range s.state.history {
		next.history[id] = record{r.fingerprint, copyResult(r.result)}
	}
	if err := f(&next); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.state = next
	return nil
}
func (t *memoryTx) actors() (map[string]Actor, error) {
	out := map[string]Actor{}
	for id, a := range t.values {
		out[id] = copyActor(a)
	}
	return out, nil
}
func (t *memoryTx) lookup(id string) (*record, error) {
	r, ok := t.history[id]
	if !ok {
		return nil, nil
	}
	r.result = copyResult(r.result)
	return &r, nil
}
func (t *memoryTx) putActor(a Actor) error { t.values[a.ID] = copyActor(a); return nil }
func (t *memoryTx) putRecord(id string, r record) error {
	t.history[id] = record{r.fingerprint, copyResult(r.result)}
	return nil
}
func (t *memoryTx) appendMutation(string, int, *pb.Mutation) error { t.mutationCount++; return nil }
func (t *memoryTx) appendEvent(string, int, *pb.EventIntent) error { t.eventCount++; return nil }
func (t *memoryTx) counts() (Counts, error) {
	return Counts{len(t.history), t.mutationCount, t.eventCount}, nil
}
