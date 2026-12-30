package outbox

import (
	"context"
	"errors"
	"time"

	"github.com/kagom-project/core/internal/engine"
)

type Sink interface {
	Send(context.Context, engine.Delivery) error
}
type Worker struct {
	Store                          *engine.SQLiteStore
	Sink                           Sink
	Lease, BaseBackoff, MaxBackoff time.Duration
	Now                            func() time.Time
}
type Outcome struct {
	State, EventID string
	Attempt        int
	Error          string `json:",omitempty"`
}

func NewWorker(store *engine.SQLiteStore, sink Sink) *Worker {
	return &Worker{Store: store, Sink: sink, Lease: 10 * time.Second, BaseBackoff: time.Second, MaxBackoff: time.Minute, Now: time.Now}
}

// Step processes at most one event. Delivery never holds the producer DB lock.
func (w *Worker) Step(ctx context.Context) (Outcome, error) {
	if w.Store == nil || w.Sink == nil || w.Now == nil || w.Lease < 100*time.Millisecond || w.Lease > time.Hour || w.BaseBackoff <= 0 || w.MaxBackoff < w.BaseBackoff || w.MaxBackoff > 24*time.Hour {
		return Outcome{}, errors.New("invalid worker configuration")
	}
	d, err := w.Store.ClaimDelivery(ctx, w.Now(), w.Lease)
	if err != nil {
		return Outcome{}, err
	}
	if d == nil {
		return Outcome{State: "idle"}, nil
	}
	outcome := Outcome{EventID: d.EventID, Attempt: d.Attempt}
	sendCtx, cancel := context.WithTimeout(ctx, w.Lease/2)
	err = w.Sink.Send(sendCtx, *d)
	if err == nil {
		err = sendCtx.Err()
	}
	cancel()
	now := w.Now()
	if err != nil {
		delay := w.BaseBackoff
		for i := 1; i < d.Attempt && delay < w.MaxBackoff; i++ {
			if delay > w.MaxBackoff/2 {
				delay = w.MaxBackoff
			} else {
				delay *= 2
			}
		}
		if delay > w.MaxBackoff {
			delay = w.MaxBackoff
		}
		if saveErr := w.Store.RetryDelivery(ctx, *d, now, now.Add(delay), err.Error()); saveErr != nil {
			return outcome, saveErr
		}
		outcome.State = "retry"
		outcome.Error = err.Error()
		return outcome, nil
	}
	if err := w.Store.AckDelivery(ctx, *d, now); err != nil {
		return outcome, err
	}
	outcome.State = "delivered"
	return outcome, nil
}
