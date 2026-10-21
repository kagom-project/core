package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

var ErrLeaseLost = errors.New("outbox lease expired or replaced")

// Delivery's EventID is stable across retries/restarts; Token fences each claim.
type Delivery struct {
	ID        int64           `json:"-"`
	EventID   string          `json:"eventId"`
	RequestID string          `json:"requestId"`
	Ordinal   int             `json:"ordinal"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Attempt   int             `json:"attempt"`
	Token     string          `json:"-"`
}
type DeliveryCounts struct{ Pending, Leased, Delivered int }

func (s *SQLiteStore) ClaimDelivery(ctx context.Context, now time.Time, lease time.Duration) (*Delivery, error) {
	if lease < 100*time.Millisecond || lease > time.Hour {
		return nil, errors.New("lease must be between 100ms and 1h")
	}
	var claimed *Delivery
	err := s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		var d Delivery
		var publisher string
		err := t.tx.QueryRowContext(ctx, `SELECT o.id,m.publisher_id,o.request_id,o.ordinal,o.type,o.payload_json,o.attempts FROM outbox o CROSS JOIN outbox_metadata m WHERE o.delivered_at IS NULL AND o.next_attempt_at<=? AND (o.lease_token='' OR o.lease_until<=?) ORDER BY o.id LIMIT 1`, now.UnixMilli(), now.UnixMilli()).Scan(&d.ID, &publisher, &d.RequestID, &d.Ordinal, &d.Type, &d.Payload, &d.Attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		d.EventID = publisher + ":" + strconv.FormatInt(d.ID, 10)
		d.Token = rand.Text()
		d.Attempt++
		if _, err := t.tx.ExecContext(ctx, "UPDATE outbox SET attempts=?,lease_token=?,lease_until=? WHERE id=?", d.Attempt, d.Token, now.Add(lease).UnixMilli(), d.ID); err != nil {
			return err
		}
		claimed = &d
		return nil
	})
	return claimed, err
}

func (s *SQLiteStore) AckDelivery(ctx context.Context, d Delivery, now time.Time) error {
	return s.finishDelivery(ctx, d, now, true, time.Time{}, "")
}
func (s *SQLiteStore) RetryDelivery(ctx context.Context, d Delivery, now, next time.Time, message string) error {
	if next.Before(now) {
		return errors.New("retry time precedes current time")
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	return s.finishDelivery(ctx, d, now, false, next, message)
}
func (s *SQLiteStore) finishDelivery(ctx context.Context, d Delivery, now time.Time, delivered bool, next time.Time, message string) error {
	if d.Token == "" {
		return ErrLeaseLost
	}
	return s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		var result sql.Result
		var err error
		if delivered {
			result, err = t.tx.ExecContext(ctx, `UPDATE outbox SET delivered_at=?,lease_token='',lease_until=0,last_error='' WHERE id=? AND delivered_at IS NULL AND lease_token=? AND lease_until>?`, now.UnixMilli(), d.ID, d.Token, now.UnixMilli())
		} else {
			result, err = t.tx.ExecContext(ctx, `UPDATE outbox SET next_attempt_at=?,last_error=?,lease_token='',lease_until=0 WHERE id=? AND delivered_at IS NULL AND lease_token=? AND lease_until>?`, next.UnixMilli(), message, d.ID, d.Token, now.UnixMilli())
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}
func (s *SQLiteStore) DeliveryCounts(ctx context.Context, now time.Time) (DeliveryCounts, error) {
	var n DeliveryCounts
	err := s.transact(ctx, func(tx stateTx) error {
		return tx.(*sqliteTx).tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE delivered_at IS NULL AND (lease_token='' OR lease_until<=?)),count(*) FILTER(WHERE delivered_at IS NULL AND lease_token<>'' AND lease_until>?),count(*) FILTER(WHERE delivered_at IS NOT NULL) FROM outbox`, now.UnixMilli(), now.UnixMilli()).Scan(&n.Pending, &n.Leased, &n.Delivered)
	})
	return n, err
}
