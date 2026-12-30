package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kagom-project/addons-sdk/combatconfig"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

const validDefinition = `{"revision":"test-1","energy":{"id":"game.stamina","min":"5","max":"100","initial":"30"},"health":{"id":"game.life","min":"10","max":"100","initial":"100"},"cost":"10","damage":"40"}`

func TestDefinitionRejectsInvalidFiles(t *testing.T) {
	for name, raw := range map[string]string{
		"missing bounds":        strings.Replace(validDefinition, `"min":"5",`, "", 1),
		"unknown field":         strings.Replace(validDefinition, `"cost"`, `"typo"`, 1),
		"numeric value":         strings.Replace(validDefinition, `"cost":"10"`, `"cost":10`, 1),
		"duplicate":             strings.Replace(validDefinition, `"cost":"10"`, `"cost":"10","cost":"20"`, 1),
		"initial out of bounds": strings.Replace(validDefinition, `"initial":"30"`, `"initial":"101"`, 1),
		"negative cost":         strings.Replace(validDefinition, `"cost":"10"`, `"cost":"-1"`, 1),
		"negative floor":        strings.Replace(validDefinition, `"min":"5"`, `"min":"-5"`, 1),
		"oversize":              strings.Repeat(" ", 65537),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadDefinition(strings.NewReader(raw)); err == nil {
				t.Fatal("accepted invalid definition")
			}
		})
	}
}

func TestConfiguredScopeBoundsReplayAndDefinitionCopy(t *testing.T) {
	for _, bad := range []string{"", "wrong stat", "below min"} {
		t.Run(bad, func(t *testing.T) {
			d, err := LoadDefinition(strings.NewReader(validDefinition))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			e, err := NewConfigured(runtimeFunc(func(_ context.Context, r *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
				calls++
				var rules combatconfig.Rules
				if err := combatconfig.Decode(r.RulesJson, &rules); err != nil || r.GameDefinitionVersion != "test-1" || rules.EnergyStat != "game.stamina" || r.Actors[0].Stats[0].StatId != "game.stamina" {
					t.Fatal(r, err)
				}
				stat, delta := "game.life", int64(-40)
				if bad == "wrong stat" {
					stat = "hp"
				}
				if bad == "below min" {
					delta = -91
				}
				return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Plan{Plan: &pb.EffectPlan{Outcome: "hit", Mutations: []*pb.Mutation{adjustment("actor-001", "game.stamina", -10), adjustment("actor-002", stat, delta)}}}}, nil
			}), d)
			if err != nil {
				t.Fatal(err)
			}
			d.Energy.ID = "modified"
			result, err := e.Execute(context.Background(), request("configured"))
			state := readState(t, e)
			if bad != "" {
				if !errors.Is(err, ErrPlan) || state["actor-001"].Stats["game.stamina"] != 30 || readCounts(t, e).Results != 0 {
					t.Fatal(state, err)
				}
				return
			}
			if err != nil || state["actor-001"].Stats["game.stamina"] != 20 || state["actor-002"].Stats["game.life"] != 60 {
				t.Fatal(state, err)
			}
			replay, err := e.Execute(context.Background(), request("configured"))
			if err != nil || replay.Outcome != result.Outcome || calls != 1 {
				t.Fatal(replay, err, calls)
			}
			if _, err := e.Execute(context.Background(), request("stale")); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		})
	}
}
