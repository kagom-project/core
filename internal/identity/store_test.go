package identity

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const testIssuer = "https://auth.example"

func newStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func login(t *testing.T, s *Store, subject string) Session {
	t.Helper()
	ctx := context.Background()
	ticket, err := s.BeginLogin(ctx, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.CompleteLogin(ctx, ticket.State, Verified{Issuer: testIssuer, Subject: subject, Nonce: ticket.Nonce})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestUniqueAccountsSessionPersistenceAndOneTimeLogin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operations.db")
	a, b := newStore(t, path), newStore(t, path)
	var wg sync.WaitGroup
	results := make(chan Session, 2)
	for _, s := range []*Store{a, b} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			ticket, err := s.BeginLogin(ctx, testIssuer)
			if err != nil {
				t.Error(err)
				return
			}
			session, err := s.CompleteLogin(ctx, ticket.State, Verified{Issuer: testIssuer, Subject: "one", Nonce: ticket.Nonce})
			if err != nil {
				t.Error(err)
				return
			}
			results <- session
		}(s)
	}
	wg.Wait()
	close(results)
	var account string
	var token string
	for session := range results {
		if account != "" && account != session.AccountID {
			t.Fatal("duplicate account")
		}
		account = session.AccountID
		token = session.Token
	}
	if account == "" {
		t.Fatal("no sessions")
	}
	other := login(t, a, "other")
	if other.AccountID == account {
		t.Fatal("subjects merged")
	}
	ticket, _ := a.BeginLogin(ctx, testIssuer)
	proof := Verified{Issuer: testIssuer, Subject: "one", Nonce: ticket.Nonce}
	if _, err := a.CompleteLogin(ctx, ticket.State, proof); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CompleteLogin(ctx, ticket.State, proof); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("login replay", err)
	}
	a.Close()
	b.Close()
	s := newStore(t, path)
	if p, err := s.Resolve(ctx, token); err != nil || p.AccountID != account {
		t.Fatal(p, err)
	}
	if err := s.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ctx, token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ctx, other.Token); err != nil {
		t.Fatal("other session revoked", err)
	}
}

func TestSecurityChangeHoldsSurviveRestartAndLateLogin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operations.db")
	s := newStore(t, path)
	one, two := login(t, s, "one"), login(t, s, "one")
	late, _ := s.BeginLogin(ctx, testIssuer)
	if err := s.PrepareChange(ctx, "operation", testIssuer, "one", "passkey.add", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.PrepareChange(ctx, "operation", testIssuer, "one", "passkey.add", 1); err != nil {
		t.Fatal("duplicate prepare", err)
	}
	if err := s.PrepareChange(ctx, "operation", testIssuer, "one", "recovery.use", 1); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	for _, token := range []string{one.Token, two.Token} {
		if _, err := s.Resolve(ctx, token); err == nil {
			t.Fatal("old session alive")
		}
	}
	during, _ := s.BeginLogin(ctx, testIssuer)
	if _, err := s.CompleteLogin(ctx, during.State, Verified{Issuer: testIssuer, Subject: "one", Nonce: during.Nonce}); !errors.Is(err, ErrPending) {
		t.Fatal("hold ignored", err)
	}
	if err := s.FinishChange(ctx, "operation", testIssuer, "other", false); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, "operation", testIssuer, "one", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteLogin(ctx, late.State, Verified{Issuer: testIssuer, Subject: "one", Nonce: late.Nonce}); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("late login resurrected", err)
	}
	fresh := login(t, s, "one")
	if fresh.AccountID != one.AccountID {
		t.Fatal("account identity changed")
	}
	if err := s.PrepareChange(ctx, "stale-sequence", testIssuer, "one", "logout.all", 1); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.PrepareChange(ctx, "stop", testIssuer, "one", "account.stop", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, "stop", testIssuer, "one", false); err != nil {
		t.Fatal(err)
	}
	blocked, _ := s.BeginLogin(ctx, testIssuer)
	if _, err := s.CompleteLogin(ctx, blocked.State, Verified{Issuer: testIssuer, Subject: "one", Nonce: blocked.Nonce}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}

func TestLookupSecurityChangeSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operations.db")
	s := newStore(t, path)
	login(t, s, "one")
	check := func(want string) {
		t.Helper()
		got, err := s.LookupChange(ctx, "operation", testIssuer, "one")
		if err != nil || got != (SecurityChange{ID: "operation", Kind: "recovery.use", Status: want, Sequence: 1}) {
			t.Fatalf("lookup: %+v, %v", got, err)
		}
	}
	if err := s.PrepareChange(ctx, "operation", testIssuer, "one", "recovery.use", 1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	check("prepared")
	if _, err := s.LookupChange(ctx, "operation", testIssuer, "two"); !errors.Is(err, ErrConflict) {
		t.Fatal("lookup must match subject", err)
	}
	if err := s.FinishChange(ctx, "operation", testIssuer, "one", false); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	check("completed")
	if err := s.PrepareChange(ctx, "next", testIssuer, "one", "logout.all", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, "next", testIssuer, "one", true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	got, err := s.LookupChange(ctx, "next", testIssuer, "one")
	if err != nil || got.Status != "cancelled" || got.Sequence != 2 {
		t.Fatalf("cancelled lookup: %+v, %v", got, err)
	}
	check("completed")
}

func TestCancelledSecurityChangeDoesNotRestoreSessions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "operations.db")
	s := newStore(t, path)
	old := login(t, s, "one")
	other := login(t, s, "two")
	if err := s.PrepareChange(ctx, "first", testIssuer, "one", "recovery.use", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, "first", testIssuer, "one", true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = newStore(t, path)
	if _, err := s.Resolve(ctx, old.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("cancelled change restored old session", err)
	}
	if _, err := s.Resolve(ctx, other.Token); err != nil {
		t.Fatal("unrelated account affected", err)
	}
	fresh := login(t, s, "one")
	if fresh.AccountID != old.AccountID {
		t.Fatal("account identity changed")
	}
	if err := s.FinishChange(ctx, "first", testIssuer, "one", true); err != nil {
		t.Fatal("duplicate cancellation", err)
	}
	if _, err := s.Resolve(ctx, fresh.Token); err != nil {
		t.Fatal("duplicate cancellation affected fresh session", err)
	}
	if err := s.PrepareChange(ctx, "second", testIssuer, "one", "logout.all", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, "first", testIssuer, "one", true); err != nil {
		t.Fatal("late duplicate cancellation", err)
	}
	during, err := s.BeginLogin(ctx, testIssuer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteLogin(ctx, during.State, Verified{Issuer: testIssuer, Subject: "one", Nonce: during.Nonce}); !errors.Is(err, ErrPending) {
		t.Fatal("previous cancellation affected current hold", err)
	}
	if err := s.FinishChange(ctx, "second", testIssuer, "one", false); err != nil {
		t.Fatal(err)
	}
}

func TestSessionDeadlineAndGuardSerializesRevocation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, filepath.Join(t.TempDir(), "ops.db"))
	now := time.Now().Truncate(time.Second)
	s.now = func() time.Time { return now }
	one := login(t, s, "one")
	now = now.Add(119 * time.Minute)
	if _, err := s.Resolve(ctx, one.Token); err != nil {
		t.Fatal(err)
	}
	now = now.Add(119 * time.Minute)
	if _, err := s.Resolve(ctx, one.Token); err != nil {
		t.Fatal(err)
	}
	now = one.Expires
	if _, err := s.Resolve(ctx, one.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("absolute deadline extended", err)
	}
	now = time.Now().Truncate(time.Second)
	one = login(t, s, "one")
	entered, release, committed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		committed <- s.WithSession(ctx, one.Token, "player", func(Principal) error { close(entered); <-release; return nil })
	}()
	<-entered
	revoked := make(chan error, 1)
	go func() { revoked <- s.Logout(ctx, one.Token) }()
	select {
	case err := <-revoked:
		t.Fatal("revocation overtook commit guard", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ctx, one.Token); err == nil {
		t.Fatal("session still usable")
	}
}
