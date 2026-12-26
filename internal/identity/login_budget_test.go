package identity

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSingleClientCannotExhaustOutstandingLoginBudget(t *testing.T) {
	ctx := context.Background()
	s, e := Open(ctx, filepath.Join(t.TempDir(), "operations.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	now := time.Now()
	s.now = func() time.Time { return now }
	var first LoginTicket
	accepted := 0
	for i := 0; i < 600; i++ {
		ticket, e := s.BeginLoginForClient(ctx, "https://example.test/passkey", "203.0.113.1")
		if e == nil {
			accepted++
			if accepted == 1 {
				first = ticket
			}
		} else if !errors.Is(e, ErrPending) {
			t.Fatal(e)
		}
	}
	if accepted != 8 {
		t.Fatalf("single client accepted %d outstanding", accepted)
	}
	if _, e = s.BeginLoginForClient(ctx, "https://example.test/passkey", "203.0.113.2"); e != nil {
		t.Fatal("first source starved second")
	}
	if e = s.CancelLogin(ctx, first.State); e != nil {
		t.Fatal(e)
	}
	if _, e = s.LoginContext(ctx, first.State); e == nil {
		t.Fatal("cancelled ticket usable")
	}
	if _, e = s.BeginLoginForClient(ctx, "https://example.test/passkey", "203.0.113.1"); e != nil {
		t.Fatal("cancel did not release slot")
	}
	now = now.Add(6 * time.Minute)
	for i := 0; i < 8; i++ {
		if _, e = s.BeginLoginForClient(ctx, "https://example.test/passkey", "203.0.113.1"); e != nil {
			t.Fatal("expired flow did not release slot")
		}
	}
	var rawCount int
	if e = s.db.QueryRow("SELECT count(*) FROM login_attempts WHERE client_key='203.0.113.1'").Scan(&rawCount); e != nil || rawCount != 0 {
		t.Fatal("raw client address persisted")
	}
}
