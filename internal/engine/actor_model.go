package engine

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/kagom-project/addons-sdk/configjson"
)

type StatDefinition struct {
	ID   string             `json:"id"`
	Type string             `json:"type"`
	Min  configjson.Integer `json:"min"`
	Max  configjson.Integer `json:"max"`
}
type ActorTypeDefinition struct {
	ID      string                        `json:"id"`
	Stats   []string                      `json:"stats"`
	Initial map[string]configjson.Integer `json:"initial"`
}

// ActorModel is a development representation, not the final registration schema.
// No Player query is exposed; types and stats are implicitly private.
type ActorModel struct {
	SourceType string                `json:"sourceType"`
	TargetType string                `json:"targetType"`
	Stats      []StatDefinition      `json:"stats"`
	ActorTypes []ActorTypeDefinition `json:"actorTypes"`
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)

func cloneDefinition(d Definition) Definition {
	d.Runtime = cloneRuntime(d.Runtime)
	d.ItemCollections = d.ItemCollections.clone()
	if d.DevAttackProfiles != nil {
		profiles := *d.DevAttackProfiles
		d.DevAttackProfiles = &profiles
	}
	if d.ActorModel == nil {
		return d
	}
	m := *d.ActorModel
	m.Stats = append([]StatDefinition{}, m.Stats...)
	m.ActorTypes = append([]ActorTypeDefinition{}, m.ActorTypes...)
	for i, t := range m.ActorTypes {
		if t.Stats != nil {
			values := make([]string, len(t.Stats))
			copy(values, t.Stats)
			t.Stats = values
		}
		if t.Initial != nil {
			t.Initial = map[string]configjson.Integer{}
			for id, value := range m.ActorTypes[i].Initial {
				t.Initial[id] = value
			}
		}
		m.ActorTypes[i] = t
	}
	d.ActorModel = &m
	return d
}

// EffectiveActorModel also resolves the original flat examples without rewriting
// their bootstrap JSON or historical revisions.
func (d Definition) EffectiveActorModel() ActorModel {
	if d.ActorModel != nil {
		return *cloneDefinition(d).ActorModel
	}
	return ActorModel{SourceType: "dev.source", TargetType: "dev.target", Stats: []StatDefinition{
		{d.Energy.ID, "int64", d.Energy.Min, d.Energy.Max}, {d.Health.ID, "int64", d.Health.Min, d.Health.Max},
	}, ActorTypes: []ActorTypeDefinition{
		{"dev.source", []string{d.Energy.ID}, map[string]configjson.Integer{d.Energy.ID: d.Energy.Initial}},
		{"dev.target", []string{d.Health.ID}, map[string]configjson.Integer{d.Health.ID: d.Health.Initial}},
	}}
}
func (m ActorModel) statDefinitions() map[string]StatDefinition {
	out := map[string]StatDefinition{}
	for _, s := range m.Stats {
		out[s.ID] = s
	}
	return out
}
func (m ActorModel) typeDefinitions() map[string]ActorTypeDefinition {
	out := map[string]ActorTypeDefinition{}
	for _, t := range m.ActorTypes {
		out[t.ID] = t
	}
	return out
}
func (m ActorModel) validate(d Definition) error {
	if !identifier.MatchString(m.SourceType) || !identifier.MatchString(m.TargetType) || len(m.Stats) == 0 || len(m.Stats) > 64 || len(m.ActorTypes) == 0 || len(m.ActorTypes) > 64 {
		return fmt.Errorf("invalid actor model size or binding")
	}
	stats := map[string]StatDefinition{}
	for _, s := range m.Stats {
		if !identifier.MatchString(s.ID) || s.Type != "int64" || s.Min > s.Max {
			return fmt.Errorf("invalid StatDefinition")
		}
		if _, exists := stats[s.ID]; exists {
			return fmt.Errorf("duplicate StatDefinition")
		}
		stats[s.ID] = s
	}
	types := map[string]ActorTypeDefinition{}
	for _, t := range m.ActorTypes {
		if !identifier.MatchString(t.ID) || t.Stats == nil || t.Initial == nil || len(t.Stats) > 64 || len(t.Initial) != len(t.Stats) {
			return fmt.Errorf("invalid ActorType fields")
		}
		if _, exists := types[t.ID]; exists {
			return fmt.Errorf("duplicate ActorType")
		}
		seen := map[string]bool{}
		for _, id := range t.Stats {
			s, ok := stats[id]
			value, has := t.Initial[id]
			if !ok || !has || seen[id] || value < s.Min || value > s.Max {
				return fmt.Errorf("invalid ActorType stat or initial value")
			}
			seen[id] = true
		}
		types[t.ID] = t
	}
	source, ok := types[m.SourceType]
	if !ok {
		return fmt.Errorf("source ActorType missing")
	}
	target, ok := types[m.TargetType]
	if !ok {
		return fmt.Errorf("target ActorType missing")
	}
	for _, role := range []struct {
		stat      StatConfig
		actorType ActorTypeDefinition
	}{{d.Energy, source}, {d.Health, target}} {
		s, ok := stats[role.stat.ID]
		v, has := role.actorType.Initial[role.stat.ID]
		if !ok || !has || s.Min != role.stat.Min || s.Max != role.stat.Max || v != role.stat.Initial {
			return fmt.Errorf("combat role and actor model disagree")
		}
	}
	return nil
}
func requireActorModel(raw json.RawMessage) error {
	if err := configjson.Require(raw, "sourceType", "targetType", "stats", "actorTypes"); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for name, required := range map[string][]string{"stats": {"id", "type", "min", "max"}, "actorTypes": {"id", "stats", "initial"}} {
		var entries []json.RawMessage
		if err := json.Unmarshal(fields[name], &entries); err != nil {
			return err
		}
		for _, entry := range entries {
			if err := configjson.Require(entry, required...); err != nil {
				return err
			}
		}
	}
	return nil
}
func (d Definition) actorsForBootstrap() []Actor {
	m := d.EffectiveActorModel()
	types := m.typeDefinitions()
	makeActor := func(id, typeID string) Actor {
		values := map[string]int64{}
		for stat, v := range types[typeID].Initial {
			values[stat] = int64(v)
		}
		return Actor{ID: id, Version: 1, Stats: values}
	}
	return []Actor{makeActor("actor-001", m.SourceType), makeActor("actor-002", m.TargetType)}
}
