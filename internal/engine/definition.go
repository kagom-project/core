package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"

	"github.com/kagom-project/addons-sdk/combatconfig"
)

type StatConfig struct {
	ID      string               `json:"id"`
	Min     combatconfig.Integer `json:"min"`
	Max     combatconfig.Integer `json:"max"`
	Initial combatconfig.Integer `json:"initial"`
}

// Definition is a deliberately small development configuration, not a
// replacement for the complete Game Definition/Publish/ActorType design.
// DevAttackProfile selects trusted cost/damage values for the local duel preview.
// It is not a public Player action or a replacement for RuntimeDefinition.
type DevAttackProfile struct {
	Cost   combatconfig.Integer `json:"cost"`
	Damage combatconfig.Integer `json:"damage"`
}

type DevAttackProfiles struct {
	Quick      DevAttackProfile `json:"quick"`
	Heavy      DevAttackProfile `json:"heavy"`
	EnemyQuick DevAttackProfile `json:"enemyQuick,omitempty"`
	EnemyHeavy DevAttackProfile `json:"enemyHeavy,omitempty"`
}

// Get selects one of the two local duel attack profiles.
func (p *DevAttackProfiles) Get(name string) (DevAttackProfile, bool) {
	if p == nil {
		return DevAttackProfile{}, false
	}
	switch name {
	case "quick":
		return p.Quick, true
	case "heavy":
		return p.Heavy, true
	case "enemy-quick":
		return p.EnemyQuick, p.EnemyQuick.Cost > 0
	case "enemy-heavy":
		return p.EnemyHeavy, p.EnemyHeavy.Cost > 0
	}
	return DevAttackProfile{}, false
}

type Definition struct {
	Revision          string               `json:"revision"`
	Energy            StatConfig           `json:"energy"`
	Health            StatConfig           `json:"health"`
	Cost              combatconfig.Integer `json:"cost"`
	Damage            combatconfig.Integer `json:"damage"`
	ActorModel        *ActorModel          `json:"actorModel,omitempty"`
	ItemCollections   *ItemCollectionModel `json:"itemCollections,omitempty"`
	Runtime           *RuntimeDefinition   `json:"runtime,omitempty"`
	DevAttackProfiles *DevAttackProfiles   `json:"devAttackProfiles,omitempty"`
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
	if d.DevAttackProfiles != nil {
		if d.Runtime != nil {
			return fmt.Errorf("invalid development action profiles")
		}
		profiles := []DevAttackProfile{d.DevAttackProfiles.Quick, d.DevAttackProfiles.Heavy}
		if d.DevAttackProfiles.EnemyQuick != (DevAttackProfile{}) || d.DevAttackProfiles.EnemyHeavy != (DevAttackProfile{}) {
			profiles = append(profiles, d.DevAttackProfiles.EnemyQuick, d.DevAttackProfiles.EnemyHeavy)
		}
		for _, profile := range profiles {
			if profile.Cost <= 0 || profile.Damage <= 0 || int64(profile.Cost) > int64(d.Energy.Max)-int64(d.Energy.Min) {
				return fmt.Errorf("invalid development action profile")
			}
		}
	}
	if err := d.EffectiveActorModel().validate(d); err != nil {
		return err
	}
	if err := d.Runtime.validate(d.EffectiveActorModel()); err != nil {
		return err
	}
	return d.validateItemCollections()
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

// NewDevEncounter initializes a local memory-only encounter with HP carried
// from a previous authoritative Core result. It is deliberately not a player
// action, persistent store operation, or RuntimeDefinition bootstrap path.
func NewDevEncounter(client Runtime, d Definition, playerHP, enemyHP combatconfig.Integer) (*Engine, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	m := d.EffectiveActorModel()
	if d.DevAttackProfiles == nil || m.SourceType != m.TargetType || playerHP <= d.Health.Min || playerHP > d.Health.Max || enemyHP <= d.Health.Min || enemyHP > d.Health.Max {
		return nil, ErrInvalid
	}
	actors := d.initialActors()
	actors[0].Stats[d.Health.ID] = int64(playerHP)
	actors[1].Stats[d.Health.ID] = int64(enemyHP)
	e := New(client, actors)
	d = cloneDefinition(d)
	e.definition = &d
	return e, nil
}
func attackSettings(d *Definition) (string, string, string, []byte) {
	if d == nil {
		return "en", "hp", "poc-1", []byte(`{}`)
	}
	raw, _ := json.Marshal(d.rules())
	return d.Energy.ID, d.Health.ID, d.Revision, raw
}

// devProfileRules selects a rule defined by the trusted local game definition.
// No browser-supplied cost, damage, bindings, or EffectPlan is accepted.
func devProfileRules(d *Definition, profile string, fallback []byte) ([]byte, error) {
	if profile == "" {
		return fallback, nil
	}
	if d == nil {
		return nil, ErrInvalid
	}
	p, ok := d.DevAttackProfiles.Get(profile)
	if !ok {
		return nil, ErrInvalid
	}
	rules := d.rules()
	rules.Cost, rules.Damage = p.Cost, p.Damage
	return json.Marshal(rules)
}
