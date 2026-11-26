package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"

	"game-platform-poc/protocol/combatconfig"
)

type StatConfig struct {
	ID      string               `json:"id"`
	Min     combatconfig.Integer `json:"min"`
	Max     combatconfig.Integer `json:"max"`
	Initial combatconfig.Integer `json:"initial"`
}

// Definition is a deliberately small development configuration, not a
// replacement for the complete Game Definition/Publish/ActorType design.
type Definition struct {
	Revision   string               `json:"revision"`
	Energy     StatConfig           `json:"energy"`
	Health     StatConfig           `json:"health"`
	Cost       combatconfig.Integer `json:"cost"`
	Damage     combatconfig.Integer `json:"damage"`
	ActorModel *ActorModel          `json:"actorModel,omitempty"`
	Runtime    *RuntimeDefinition   `json:"runtime,omitempty"`
}

func LoadDefinition(r io.Reader) (Definition, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 65537))
	if err != nil {
		return Definition{}, err
	}
	if len(raw) > 65536 {
		return Definition{}, fmt.Errorf("definition exceeds 64 KiB")
	}
	var d Definition
	if err := combatconfig.Decode(raw, &d); err != nil {
		return Definition{}, err
	}
	if err := combatconfig.Require(raw, "revision", "energy", "health", "cost", "damage"); err != nil {
		return Definition{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return Definition{}, err
	}
	for _, name := range []string{"energy", "health"} {
		if err := combatconfig.Require(fields[name], "id", "min", "max", "initial"); err != nil {
			return Definition{}, err
		}
	}
	if rawModel, ok := fields["actorModel"]; ok {
		if err := requireActorModel(rawModel); err != nil {
			return Definition{}, err
		}
	}
	return d, d.Validate()
}

func (d Definition) Validate() error {
	id := regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)
	if !id.MatchString(d.Revision) || !id.MatchString(d.Energy.ID) || !id.MatchString(d.Health.ID) || d.Energy.ID == d.Health.ID {
		return fmt.Errorf("invalid definition identifiers")
	}
	for _, s := range []StatConfig{d.Energy, d.Health} {
		// This first Combat slice uses non-negative resource/health stats.
		if s.Min < 0 || s.Max < s.Min || s.Initial < s.Min || s.Initial > s.Max {
			return fmt.Errorf("invalid stat bounds or initial value")
		}
	}
	if err := d.rules().Validate(); err != nil {
		return err
	}
	if int64(d.Cost) > int64(d.Energy.Max)-int64(d.Energy.Min) {
		return fmt.Errorf("cost exceeds resource range")
	}
	if err := d.EffectiveActorModel().validate(d); err != nil {
		return err
	}
	return d.Runtime.validate(d.EffectiveActorModel())
}

func (d Definition) rules() combatconfig.Rules {
	return combatconfig.Rules{Profile: "combat.rules.v1", EnergyStat: d.Energy.ID, HealthStat: d.Health.ID, EnergyFloor: d.Energy.Min, HealthFloor: d.Health.Min, Cost: d.Cost, Damage: d.Damage}
}
func (d Definition) initialActors() []Actor {
	return d.actorsForBootstrap()
}
func NewConfigured(client Runtime, d Definition) (*Engine, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	e := New(client, d.initialActors())
	d = cloneDefinition(d)
	e.definition = &d // no caller-owned maps or slices are retained.
	return e, nil
}
func attackSettings(d *Definition) (string, string, string, []byte) {
	if d == nil {
		return "en", "hp", "poc-1", []byte(`{}`)
	}
	raw, _ := json.Marshal(d.rules())
	return d.Energy.ID, d.Health.ID, d.Revision, raw
}
