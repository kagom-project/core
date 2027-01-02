package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"

	"github.com/kagom-project/addons-sdk/actioninput"
	"github.com/kagom-project/addons-sdk/configjson"
)

// RuntimeDefinition is the common execution/view policy for the Player path.
// The old Energy/Health fields remain a legacy bootstrap compatibility layer.
type RuntimeDefinition struct {
	Actions          map[string]ActionConfig    `json:"actions"`
	ActorPolicies    map[string]ActorViewPolicy `json:"actorPolicies"`
	PlayerActorTypes []string                   `json:"playerActorTypes"`
}

var metadataIdentifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,127}$`)

type ActionConfig struct {
	ItemUpdateAttributes map[string][]string  `json:"itemUpdateAttributes,omitempty"`
	MaxAttributeDelta    configjson.Integer   `json:"maxAttributeDelta,omitempty"`
	ConfigID             string               `json:"configId"`
	ActorTypes           map[string]string    `json:"actorTypes"`
	ItemEffectTypes      []string             `json:"itemEffectTypes,omitempty"`
	MaxItemQuantity      configjson.Integer   `json:"maxItemQuantity,omitempty"`
	CollectionBindings   map[string]string    `json:"collectionBindings,omitempty"`
	StatBindings         map[string]string    `json:"statBindings"`
	Rules                json.RawMessage      `json:"rules"`
	Outcomes             []string             `json:"outcomes"`
	Rejections           []string             `json:"rejections"`
	Events               map[string]EventRule `json:"events"`
}
type EventRule struct {
	Schema      json.RawMessage   `json:"schema"`
	ActorFields map[string]string `json:"actorFields"`
}
type ActorViewPolicy struct {
	Public           bool     `json:"public"`
	PublicStats      []string `json:"publicStats"`
	OwnerCollections []string `json:"ownerCollections,omitempty"`
	OwnerStats       []string `json:"ownerStats"`
}

func cloneRuntime(d *RuntimeDefinition) *RuntimeDefinition {
	if d == nil {
		return nil
	}
	out := &RuntimeDefinition{Actions: map[string]ActionConfig{}, ActorPolicies: map[string]ActorViewPolicy{}, PlayerActorTypes: append([]string(nil), d.PlayerActorTypes...)}
	for id, c := range d.Actions {
		c.ActorTypes = maps.Clone(c.ActorTypes)
		c.StatBindings = maps.Clone(c.StatBindings)
		c.CollectionBindings = maps.Clone(c.CollectionBindings)
		c.ItemUpdateAttributes = maps.Clone(c.ItemUpdateAttributes)
		for typ, attrs := range c.ItemUpdateAttributes {
			c.ItemUpdateAttributes[typ] = append([]string(nil), attrs...)
		}
		c.ItemEffectTypes = append([]string(nil), c.ItemEffectTypes...)
		c.Rules = append([]byte(nil), c.Rules...)
		c.Outcomes = append([]string(nil), c.Outcomes...)
		c.Rejections = append([]string(nil), c.Rejections...)
		events := map[string]EventRule{}
		for name, e := range c.Events {
			e.Schema = append([]byte(nil), e.Schema...)
			e.ActorFields = maps.Clone(e.ActorFields)
			events[name] = e
		}
		c.Events = events
		out.Actions[id] = c
	}
	for id, p := range d.ActorPolicies {
		p.PublicStats = append([]string(nil), p.PublicStats...)
		p.OwnerStats = append([]string(nil), p.OwnerStats...)
		p.OwnerCollections = append([]string(nil), p.OwnerCollections...)
		out.ActorPolicies[id] = p
	}
	return out
}
func uniqueNames(names []string, max int) (map[string]bool, error) {
	if len(names) > max {
		return nil, ErrInvalid
	}
	out := map[string]bool{}
	for _, name := range names {
		if name == "" || len(name) > 128 || out[name] {
			return nil, ErrInvalid
		}
		out[name] = true
	}
	return out, nil
}
func (d *RuntimeDefinition) validate(model ActorModel) error {
	if d == nil {
		return nil
	}
	if len(d.Actions) == 0 || len(d.Actions) > 64 || len(d.ActorPolicies) > 64 {
		return ErrInvalid
	}
	types, stats := map[string]map[string]bool{}, map[string]StatDefinition{}
	for _, s := range model.Stats {
		stats[s.ID] = s
	}
	for _, t := range model.ActorTypes {
		members := map[string]bool{}
		for _, s := range t.Stats {
			members[s] = true
		}
		types[t.ID] = members
	}
	playerTypes, err := uniqueNames(d.PlayerActorTypes, 16)
	if err != nil {
		return err
	}
	for id := range playerTypes {
		if types[id] == nil {
			return ErrInvalid
		}
	}
	for id, p := range d.ActorPolicies {
		members := types[id]
		if members == nil {
			return ErrInvalid
		}
		for _, list := range [][]string{p.PublicStats, p.OwnerStats} {
			set, err := uniqueNames(list, 64)
			if err != nil {
				return err
			}
			for stat := range set {
				if !members[stat] {
					return ErrInvalid
				}
			}
		}
	}
	for id, c := range d.Actions {
		if !identifier.MatchString(id) || !metadataIdentifier.MatchString(c.ConfigID) || len(c.ActorTypes) == 0 || len(c.ActorTypes) > 16 || (len(c.StatBindings) == 0 && len(c.CollectionBindings) == 0) || len(c.CollectionBindings) > 16 || len(c.StatBindings) > 16 || len(c.Rules) > 16384 {
			return ErrInvalid
		}
		var rules map[string]any
		if configjson.Decode(c.Rules, &rules) != nil || rules == nil {
			return ErrInvalid
		}
		for binding, typeID := range c.ActorTypes {
			if binding == "" || types[typeID] == nil {
				return ErrInvalid
			}
		}
		for slot, stat := range c.StatBindings {
			if slot == "" || stats[stat].ID == "" {
				return ErrInvalid
			}
		}
		if _, err := uniqueNames(c.Outcomes, 64); err != nil {
			return err
		}
		if _, err := uniqueNames(c.Rejections, 64); err != nil {
			return err
		}
		if len(c.Events) > 16 {
			return ErrInvalid
		}
		for event, rule := range c.Events {
			if !identifier.MatchString(event) {
				return ErrInvalid
			}
			schema, err := actioninput.Compile(actioninput.Profile, rule.Schema)
			if err != nil {
				return fmt.Errorf("invalid event policy schema")
			}
			for field, binding := range rule.ActorFields {
				if !schema.IsActorField(field) || c.ActorTypes[binding] == "" {
					return ErrInvalid
				}
			}
		}
	}
	return nil
}
