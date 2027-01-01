package engine

import (
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/kagom-project/addons-sdk/configjson"
	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"github.com/kagom-project/core/internal/collections"
)

type ItemCollectionModel struct {
	Types            map[string]ItemTypeModel                 `json:"types"`
	ActorCollections map[string]map[string]CollectionTemplate `json:"actorCollections"`
}
type AttributeModel struct {
	Min     configjson.Integer `json:"min"`
	Max     configjson.Integer `json:"max"`
	Initial configjson.Integer `json:"initial"`
}
type ItemTypeModel struct {
	Attributes map[string]AttributeModel `json:"attributes,omitempty"`
	Kind       collections.ItemKind      `json:"kind"`
	MaxStack   configjson.Integer        `json:"maxStack"`
}
type CollectionTemplate struct {
	MaxEntries int                           `json:"maxEntries"`
	Stacks     map[string]configjson.Integer `json:"stacks,omitempty"`
	Instances  []string                      `json:"instances,omitempty"`
}

func (m *ItemCollectionModel) clone() *ItemCollectionModel {
	if m == nil {
		return nil
	}
	out := &ItemCollectionModel{Types: maps.Clone(m.Types), ActorCollections: map[string]map[string]CollectionTemplate{}}
	for id, t := range out.Types {
		t.Attributes = maps.Clone(t.Attributes)
		out.Types[id] = t
	}
	for actor, sets := range m.ActorCollections {
		cloned := map[string]CollectionTemplate{}
		for id, t := range sets {
			t.Stacks = maps.Clone(t.Stacks)
			t.Instances = slices.Clone(t.Instances)
			cloned[id] = t
		}
		out.ActorCollections[actor] = cloned
	}
	return out
}
func (m *ItemCollectionModel) catalog(actor, typ string) collections.Catalog {
	c := collections.Catalog{Types: map[string]collections.ItemType{}, Limits: map[collections.Ref]collections.Limit{}}
	if m == nil {
		return c
	}
	for id, t := range m.Types {
		attrs := map[string]collections.AttributeDefinition{}
		for name, a := range t.Attributes {
			attrs[name] = collections.AttributeDefinition{Min: int64(a.Min), Max: int64(a.Max), Initial: int64(a.Initial)}
		}
		c.Types[id] = collections.ItemType{Kind: t.Kind, MaxStack: int64(t.MaxStack), Attributes: attrs}
	}
	for id, t := range m.ActorCollections[typ] {
		c.Limits[collections.Ref{ActorID: actor, CollectionID: id}] = collections.Limit{MaxEntries: t.MaxEntries}
	}
	return c
}
func (m *ItemCollectionModel) initial(actor, typ string, unique func() string) collections.State {
	s := collections.State{}
	if m == nil {
		return s
	}
	for id, t := range m.ActorCollections[typ] {
		v := collections.Collection{Version: 1, Stacks: map[string]int64{}, Instances: map[string]string{}}
		for key, n := range t.Stacks {
			v.Stacks[key] = int64(n)
		}
		for _, key := range t.Instances {
			iid := unique()
			v.Instances[iid] = key
			attrs := map[string]int64{}
			for name, a := range m.Types[key].Attributes {
				attrs[name] = int64(a.Initial)
			}
			v.SetAttributes(iid, attrs)
		}
		s[collections.Ref{ActorID: actor, CollectionID: id}] = v
	}
	return s
}
func (m *ItemCollectionModel) has(typ, id string) bool {
	if m == nil {
		return false
	}
	_, ok := m.ActorCollections[typ][id]
	return ok
}
func (d Definition) validateItemCollections() error {
	m := d.ItemCollections
	if m != nil {
		if d.Runtime == nil || len(m.Types) == 0 || len(m.Types) > 1024 || len(m.ActorCollections) == 0 || len(m.ActorCollections) > 64 {
			return ErrInvalid
		}
		actors := d.EffectiveActorModel().typeDefinitions()
		for typ, sets := range m.ActorCollections {
			if _, ok := actors[typ]; !ok || len(sets) == 0 || len(sets) > 16 {
				return ErrInvalid
			}
			for key, t := range sets {
				if !identifier.MatchString(key) || t.MaxEntries < 1 || t.MaxEntries > 128 || len(t.Stacks)+len(t.Instances) > t.MaxEntries {
					return ErrInvalid
				}
			}
			n := 0
			makeID := func() string { n++; return fmt.Sprintf("instance-validation-%d", n) }
			if err := m.catalog("actor-validation", typ).Validate(m.initial("actor-validation", typ, makeID)); err != nil {
				return fmt.Errorf("invalid item collection model: %w", err)
			}
		}
	}
	if d.Runtime != nil {
		for typ, policy := range d.Runtime.ActorPolicies {
			names, err := uniqueNames(policy.OwnerCollections, 16)
			if err != nil {
				return err
			}
			for id := range names {
				if !m.has(typ, id) {
					return ErrInvalid
				}
			}
		}
		for _, a := range d.Runtime.Actions {
			names, e := uniqueNames(a.ItemEffectTypes, 64)
			if e != nil {
				return e
			}
			if len(names) > 0 {
				if m == nil || a.MaxItemQuantity < 1 || a.MaxItemQuantity > 9007199254740991 {
					return ErrInvalid
				}
				for id := range names {
					if _, exists := m.Types[id]; !exists {
						return ErrInvalid
					}
				}
			} else if a.MaxItemQuantity != 0 {
				return ErrInvalid
			}

			if len(a.ItemUpdateAttributes) > 0 {
				if m == nil || len(a.ItemUpdateAttributes) > 64 || a.MaxAttributeDelta < 1 || a.MaxAttributeDelta > 9007199254740991 {
					return ErrInvalid
				}
				for typ, attrs := range a.ItemUpdateAttributes {
					td, ok := m.Types[typ]
					if !ok || td.Kind != collections.Unique || len(attrs) == 0 {
						return ErrInvalid
					}
					names, e := uniqueNames(attrs, 16)
					if e != nil {
						return e
					}
					for name := range names {
						if _, ok := td.Attributes[name]; !ok {
							return ErrInvalid
						}
					}
				}
			} else if a.MaxAttributeDelta != 0 {
				return ErrInvalid
			}
			for slot, id := range a.CollectionBindings {
				if !metadataIdentifier.MatchString(slot) || !identifier.MatchString(id) || m == nil {
					return ErrInvalid
				}
			}
		}
	}
	return nil
}

func (t *sqliteTx) createItemCollections(d Definition, actor, typ string) error {
	if d.ItemCollections == nil || len(d.ItemCollections.ActorCollections[typ]) == 0 {
		return nil
	}
	c := d.ItemCollections.catalog(actor, typ)
	s := d.ItemCollections.initial(actor, typ, func() string { return "item-" + strings.ToLower(rand.Text()) })
	return collections.CreateActor(t.ctx, t.tx, c, s, actor)
}
func migrateItemCollections(t *sqliteTx, d Definition) error {
	if d.ItemCollections == nil {
		return nil
	}
	if err := collections.InstallSchema(t.ctx, t.tx); err != nil {
		return err
	}
	profiles, err := t.actorProfiles()
	if err != nil {
		return err
	}
	for actor, profile := range profiles {
		if err = t.createItemCollections(d, actor, profile.TypeID); err != nil {
			return err
		}
	}
	_, err = t.tx.ExecContext(t.ctx, "PRAGMA user_version=8")
	return err
}
func (t *sqliteTx) actorItemState(d Definition, actor, typ string) (collections.Catalog, collections.State, error) {
	c := d.ItemCollections.catalog(actor, typ)
	if d.ItemCollections == nil {
		return c, collections.State{}, nil
	}
	s, e := collections.LoadActor(t.ctx, t.tx, actor)
	if e != nil {
		return c, nil, e
	}
	if e = c.Validate(s); e != nil {
		return c, nil, e
	}
	return c, s, nil
}
func collectionSnapshot(ref collections.Ref, v collections.Collection, c collections.Catalog) *pb.CollectionSnapshot {
	p := &pb.CollectionSnapshot{ActorId: ref.ActorID, CollectionId: ref.CollectionID, Version: v.Version, MaxEntries: uint32(c.Limits[ref].MaxEntries)}
	for id, n := range v.Stacks {
		p.Stacks = append(p.Stacks, &pb.ItemStack{ItemType: id, Quantity: n, MaxQuantity: c.Types[id].MaxStack})
	}
	for id, typ := range v.Instances {
		inst := &pb.ItemInstance{InstanceId: id, ItemType: typ}
		for name, n := range v.Attributes[id] {
			inst.Attributes = append(inst.Attributes, &pb.InstanceAttribute{AttributeId: name, Value: n})
		}
		sort.Slice(inst.Attributes, func(i, j int) bool { return inst.Attributes[i].AttributeId < inst.Attributes[j].AttributeId })
		p.Instances = append(p.Instances, inst)
	}
	sort.Slice(p.Stacks, func(i, j int) bool { return p.Stacks[i].ItemType < p.Stacks[j].ItemType })
	sort.Slice(p.Instances, func(i, j int) bool { return p.Instances[i].InstanceId < p.Instances[j].InstanceId })
	return p
}

// Only owner-visible collection IDs are projected into player JSON.
type CollectionView struct {
	Attributes map[string]map[string]configjson.Integer `json:"attributes,omitempty"`
	Stacks     map[string]configjson.Integer            `json:"stacks"`
	Instances  map[string]string                        `json:"instances"`
}

func (t *sqliteTx) projectCollections(d Definition, a *PublicActor, owned bool) error {
	if !owned || d.ItemCollections == nil {
		return nil
	}
	policy := d.Runtime.ActorPolicies[a.Type]
	if len(policy.OwnerCollections) == 0 {
		return nil
	}
	_, s, e := t.actorItemState(d, a.ID, a.Type)
	if e != nil {
		return e
	}
	a.Collections = map[string]CollectionView{}
	for _, id := range policy.OwnerCollections {
		v, ok := s[collections.Ref{ActorID: a.ID, CollectionID: id}]
		if !ok {
			return ErrInvalid
		}
		out := CollectionView{Stacks: map[string]configjson.Integer{}, Instances: maps.Clone(v.Instances)}
		for item, n := range v.Stacks {
			out.Stacks[item] = configjson.Integer(n)
		}
		if len(v.Attributes) > 0 {
			out.Attributes = map[string]map[string]configjson.Integer{}
			for iid, attrs := range v.Attributes {
				values := map[string]configjson.Integer{}
				for name, n := range attrs {
					values[name] = configjson.Integer(n)
				}
				out.Attributes[iid] = values
			}
		}
		a.Collections[id] = out
	}
	return nil
}
