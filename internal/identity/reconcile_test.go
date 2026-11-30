package identity

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestReconcileRequiresMatchingFinalOutcome(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operations.db")
	s := newStore(t, path)
	old := login(t, s, "player")
	if err := s.PrepareChange(ctx, "op", testIssuer, "player", "recovery.use", 1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	outcome := ProviderOutcome{ID: "op", Issuer: testIssuer, Subject: "player", Kind: "recovery.use", Sequence: 1, Status: "unknown"}
	if err := s.ReconcileChange(ctx, outcome); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	outcome.Status = "completed"
	outcome.Sequence = 2
	if err := s.ReconcileChange(ctx, outcome); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	ticket, err := s.BeginLogin(ctx, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteLogin(ctx, ticket.State, Verified{Issuer: testIssuer, Subject: "player", Nonce: ticket.Nonce}); !errors.Is(err, ErrPending) {
		t.Fatal("hold must remain until matching final outcome", err)
	}
	outcome.Sequence = 1
	if err := s.ReconcileChange(ctx, outcome); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	if err := s.ReconcileChange(ctx, outcome); err != nil {
		t.Fatal("reconciliation retry", err)
	}
	if _, err := s.Resolve(ctx, old.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("old session restored", err)
	}
	if fresh := login(t, s, "player"); fresh.AccountID != old.AccountID {
		t.Fatal("account identity changed")
	}
	outcome.Status = "cancelled"
	if err := s.ReconcileChange(ctx, outcome); !errors.Is(err, ErrConflict) {
		t.Fatal("conflicting final outcome", err)
	}
}
