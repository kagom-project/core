package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func seedDelivery(t *testing.T, s *SQLiteStore) {
	t.Helper()
	if _, err := NewWithStore(goodRuntime(), s).Execute(context.Background(), request("delivery")); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryLeasesAndFencing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "leases.db")
	s1 := openStore(t, path)
	s2 := openStore(t, path)
	seedDelivery(t, s1)
	now := time.Now()
	lease := time.Second
	first, err := s1.ClaimDelivery(ctx, now, lease)
	if err != nil || first == nil {
		t.Fatal(first, err)
	}
	if second, err := s2.ClaimDelivery(ctx, now, lease); err != nil || second != nil {
		t.Fatal(second, err)
	}
	if err := s1.AckDelivery(ctx, *first, now.Add(lease)); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("expired ACK", err)
	}
	later := now.Add(2 * lease)
	second, err := s2.ClaimDelivery(ctx, later, lease)
	if err != nil || second == nil || first.EventID != second.EventID || first.Token == second.Token || second.Attempt != 2 {
		t.Fatal(second, err)
	}
	if err := s1.AckDelivery(ctx, *first, later); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("old ACK", err)
	}
	if err := s1.RetryDelivery(ctx, *first, later, later.Add(time.Second), "old error"); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("old retry", err)
	}
	if err := s2.AckDelivery(ctx, *second, later); err != nil {
		t.Fatal(err)
	}
	if d, err := s1.ClaimDelivery(ctx, later.Add(time.Hour), lease); err != nil || d != nil {
		t.Fatal("delivered event reclaimed", d, err)
	}
	n, err := s1.DeliveryCounts(ctx, later)
	if err != nil || n != (DeliveryCounts{Delivered: 1}) {
		t.Fatal(n, err)
	}
	if readCounts(t, NewWithStore(nil, s1)) != (Counts{1, 2, 1}) {
		t.Fatal("delivery changed game audit counts")
	}
}

func TestConcurrentDeliveryClaims(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "claims.db")
	stores := []*SQLiteStore{openStore(t, path), openStore(t, path)}
	seedDelivery(t, stores[0])
	start := make(chan struct{})
	claims := make(chan *Delivery, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, s := range stores {
		wg.Add(1)
		go func(s *SQLiteStore) {
			defer wg.Done()
			<-start
			d, err := s.ClaimDelivery(ctx, time.Now(), time.Second)
			claims <- d
			errs <- err
		}(s)
	}
	close(start)
	wg.Wait()
	close(claims)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	for d := range claims {
		if d != nil {
			count++
		}
	}
	if count != 1 {
		t.Fatal("concurrent claims", count)
	}
}

func TestDeliveryRetryScheduleSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "retry.db")
	s := openStore(t, path)
	seedDelivery(t, s)
	now := time.Now()
	d, err := s.ClaimDelivery(ctx, now, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RetryDelivery(ctx, *d, now, now.Add(time.Minute), "temporary failure"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openStore(t, path)
	if premature, err := s.ClaimDelivery(ctx, now.Add(30*time.Second), time.Second); err != nil || premature != nil {
		t.Fatal(premature, err)
	}
	next, err := s.ClaimDelivery(ctx, now.Add(time.Minute), time.Second)
	if err != nil || next == nil || next.EventID != d.EventID || next.Attempt != 2 {
		t.Fatal(next, err)
	}
	var message string
	if err := s.db.QueryRow("SELECT last_error FROM outbox").Scan(&message); err != nil || message != "temporary failure" {
		t.Fatal(message, err)
	}
}

func TestMigrateV1OutboxPreservesStateAndPendingEvent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The exact schema used by the previous persistence phase.
	const legacy = `CREATE TABLE actors(actor_id TEXT PRIMARY KEY,version TEXT NOT NULL,stats_json BLOB NOT NULL CHECK(json_valid(stats_json)));
CREATE TABLE action_results(request_id TEXT PRIMARY KEY,fingerprint BLOB NOT NULL CHECK(length(fingerprint)=32),result_json BLOB NOT NULL CHECK(json_valid(result_json)));
CREATE TABLE mutations(request_id TEXT NOT NULL REFERENCES action_results(request_id),ordinal INTEGER NOT NULL,operation BLOB NOT NULL,PRIMARY KEY(request_id,ordinal));
CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,request_id TEXT NOT NULL REFERENCES action_results(request_id),ordinal INTEGER NOT NULL,type TEXT NOT NULL,payload_json BLOB NOT NULL CHECK(json_valid(payload_json)),UNIQUE(request_id,ordinal));PRAGMA user_version=1;`
	if _, err := db.Exec(legacy); err != nil {
		t.Fatal(err)
	}
	old := &SQLiteStore{db: db}
	if err := old.transact(ctx, func(tx stateTx) error {
		for _, a := range InitialActors() {
			if err := tx.putActor(a); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seedDelivery(t, old)
	before := readState(t, NewWithStore(nil, old))
	old.Close()
	migrated := openStore(t, path)
	e := NewWithStore(nil, migrated)
	if !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e) != (Counts{1, 2, 1}) {
		t.Fatal("migration changed persisted game")
	}
	result, err := e.Execute(ctx, request("delivery"))
	if err != nil || result.Outcome != "hit" {
		t.Fatal(result, err)
	}
	d, err := migrated.ClaimDelivery(ctx, time.Now(), time.Second)
	if err != nil || d == nil || d.RequestID != "delivery" || d.Attempt != 1 {
		t.Fatal(d, err)
	}
	var version int
	if err := migrated.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatal(version, err)
	}
}
