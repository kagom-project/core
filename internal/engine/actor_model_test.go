package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kagom-project/addons-sdk/configjson"
)

func modeledDefinition(t *testing.T) Definition {
	t.Helper()
	d := persistentDefinition(t)
	m := d.EffectiveActorModel()
	m.Stats = append(m.Stats, StatDefinition{"game.score", "int64", -100, 100})
	m.ActorTypes = append(m.ActorTypes, ActorTypeDefinition{"game.npc", []string{d.Health.ID, "game.score"}, map[string]configjson.Integer{d.Health.ID: d.Health.Initial, "game.score": 0}})
	d.ActorModel = &m
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	return d
}
func TestActorModelRejectsInvalidDefinitions(t *testing.T) {
	for name, mutate := range map[string]func(*Definition){
		"unknown stat":    func(d *Definition) { d.ActorModel.ActorTypes[2].Stats[1] = "missing" },
		"missing initial": func(d *Definition) { delete(d.ActorModel.ActorTypes[2].Initial, "game.score") },
		"extra initial":   func(d *Definition) { d.ActorModel.ActorTypes[2].Initial["other"] = 0 },
		"out of range":    func(d *Definition) { d.ActorModel.ActorTypes[2].Initial["game.score"] = -101 },
		"duplicate stat":  func(d *Definition) { d.ActorModel.Stats = append(d.ActorModel.Stats, d.ActorModel.Stats[0]) },
		"duplicate type": func(d *Definition) {
			d.ActorModel.ActorTypes = append(d.ActorModel.ActorTypes, d.ActorModel.ActorTypes[0])
		},
		"duplicate membership": func(d *Definition) { d.ActorModel.ActorTypes[2].Stats = []string{"game.score", "game.score"} },
		"bad type":             func(d *Definition) { d.ActorModel.Stats[2].Type = "float64" },
		"role mismatch":        func(d *Definition) { d.ActorModel.ActorTypes[0].Initial[d.Energy.ID]++ },
		"nil membership":       func(d *Definition) { d.ActorModel.ActorTypes[2].Stats = nil; d.ActorModel.ActorTypes[2].Initial = nil },
	} {
		t.Run(name, func(t *testing.T) {
			d := modeledDefinition(t)
			mutate(&d)
			if err := d.Validate(); err == nil {
				t.Fatal("invalid model accepted")
			}
		})
	}
	d := modeledDefinition(t)
	raw, _ := json.Marshal(d)
	for name, bad := range map[string]string{
		"missing min":     strings.Replace(string(raw), `"id":"game.score","type":"int64","min":"-100",`, `"id":"game.score","type":"int64",`, 1),
		"null":            strings.Replace(string(raw), `"actorModel":{`, `"actorModel":null,"ignored":{`, 1),
		"numeric initial": strings.Replace(string(raw), `"game.score":"0"`, `"game.score":0`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadDefinition(strings.NewReader(bad)); err == nil {
				t.Fatal("invalid model JSON accepted")
			}
		})
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["actorModel"] = json.RawMessage("null")
	nullModel, _ := json.Marshal(fields)
	if _, err := LoadDefinitionBytes(nullModel); err == nil {
		t.Fatal("null model accepted")
	}
	if _, err := LoadDefinitionBytes(raw); err != nil {
		t.Fatal(err)
	}
}
func TestActorModelCopiesCallerOwnedCollections(t *testing.T) {
	d := modeledDefinition(t)
	e, err := NewConfigured(nil, d)
	if err != nil {
		t.Fatal(err)
	}
	d.ActorModel.ActorTypes[0].Initial[d.Energy.ID] = 99
	d.ActorModel.ActorTypes[0].Stats[0] = "mutated"
	inspected, err := e.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inspected.Definition.ActorModel.ActorTypes[0].Initial[d.Energy.ID] != 30 || inspected.Actors["actor-001"].Stats[d.Energy.ID] != 30 {
		t.Fatal("caller changed engine")
	}
	inspected.Definition.ActorModel.ActorTypes[0].Initial[d.Energy.ID] = 88
	again, _ := e.Inspect(context.Background())
	if again.Definition.ActorModel.ActorTypes[0].Initial[d.Energy.ID] != 30 {
		t.Fatal("inspection changed engine")
	}
}
