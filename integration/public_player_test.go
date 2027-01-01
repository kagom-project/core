package integration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kagom-project/core/player"
)

func TestPublicPlayerModule(t *testing.T) {
	ctx := context.Background()
	manifest := typedManifest(t)
	dir := t.TempDir()
	open := func() *player.Game {
		t.Helper()
		f, err := os.Open(filepath.Join("..", "testdata", "player-sample.json"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		g, err := player.Open(ctx, player.Config{DataDir: dir, Definition: f, ManifestPath: manifest, GrantedCapabilities: []string{"stats.read", "stats.adjust"}})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := open()
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	// Synthetic trusted identity provider, not a browser login endpoint.
	session := func(subject string) player.Session {
		t.Helper()
		ticket, err := g.BeginLogin(ctx, "https://test-idp.example", "test-client")
		if err != nil {
			t.Fatal(err)
		}
		s, err := g.CompleteVerifiedLogin(ctx, ticket.State, player.VerifiedIdentity{Issuer: "https://test-idp.example", Subject: subject, Nonce: ticket.Nonce})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := session("a"), session("b")
	actor := func(s player.Session) (player.Actor, player.State) {
		t.Helper()
		state, err := g.State(ctx, s.Token)
		if err != nil {
			t.Fatal(err)
		}
		x, err := g.CreateActor(ctx, s.Token, "create", state.ActorTypes[0], state.Revision, state.RecoveryEpoch)
		if err != nil {
			t.Fatal(err)
		}
		return x, state
	}
	x, state := actor(a)
	y, _ := actor(b)
	input := player.PlayerInput{RecoveryEpoch: state.RecoveryEpoch, RequestID: "attack", ActionID: "combat.attack", ActorID: x.ID, Parameters: []byte(`{"targetActorId":"` + y.ID + `"}`)}
	result, err := g.Execute(ctx, a.Token, input, state.Revision)
	if err != nil || result.State != player.Committed {
		t.Fatal(result, err)
	}
	target, err := g.Get(ctx, b.Token, y.ID)
	if err != nil || target.Stats["sample.hp"] != 60 {
		t.Fatal(target, err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	g = open()
	replay, err := g.Execute(ctx, a.Token, input, state.Revision)
	if err != nil || replay.ExecutionID != result.ExecutionID || replay.State != player.Committed {
		t.Fatal(replay, err)
	}
	target, err = g.Get(ctx, b.Token, y.ID)
	if err != nil || target.Stats["sample.hp"] != 60 {
		t.Fatal("duplicate mutation", target, err)
	}
	input.RequestID = "forged"
	if _, err = g.Execute(ctx, b.Token, input, state.Revision); !errors.Is(err, player.ErrForbidden) {
		t.Fatal("ownership bypass", err)
	}
	visible, err := g.Get(ctx, a.Token, y.ID)
	if err != nil || len(visible.Stats) != 1 {
		t.Fatal("private stat leaked", visible, err)
	}
}
