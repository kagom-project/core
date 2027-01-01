// Package collections implements Core-owned, game-neutral item state rules.
// It is a pure commit validator; the execution transport and durable adapter
// must use the same transaction and trusted owner/capability bindings.
package collections

import (
	"errors"
	"maps"
	"math"
	"regexp"
)

var (
	ErrInvalid      = errors.New("invalid collection definition or operation")
	ErrConflict     = errors.New("stale collection version")
	ErrForbidden    = errors.New("collection operation outside granted scope")
	ErrCapacity     = errors.New("collection capacity exceeded")
	ErrInsufficient = errors.New("item unavailable")
)
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)

func validID(s string) bool { return idPattern.MatchString(s) }

// Stackable types are divisible counts. Unique types have a stable instance
// identity and always move as one; they are never implicitly merged or split.
type ItemKind string

const (
	Stackable ItemKind = "stack"
	Unique    ItemKind = "instance"
)

type AttributeDefinition struct{ Min, Max, Initial int64 }
type ItemType struct {
	Attributes map[string]AttributeDefinition
	Kind       ItemKind
	MaxStack   int64 // one count per item type per collection; unique requires zero
}
type Ref struct{ ActorID, CollectionID string }
type Limit struct{ MaxEntries int }
type Collection struct {
	Attributes map[string]map[string]int64
	Version    uint64
	Stacks     map[string]int64  // item type -> quantity
	Instances  map[string]string // immutable instance ID -> item type
}
type Catalog struct {
	Types  map[string]ItemType
	Limits map[Ref]Limit // Core-resolved collection membership, not client input
}
type State map[Ref]Collection
type Move struct {
	From, To             Ref
	ItemType, InstanceID string // exactly one; instance simply moves by identity
	Quantity             int64  // instance requires 1
}
type Route struct{ From, To Ref }
type Create struct {
	To       Ref
	ItemType string
	Quantity int64
}
type Consume struct {
	From                 Ref
	ItemType, InstanceID string
	Quantity             int64
}
type ItemAccess struct {
	Ref      Ref
	ItemType string
}

// Scope is constructed by Core from trusted action registration and resolved
// actor/collection slots. Its route set is directional and cannot be expanded
// by an addon response.
type AttributeAccess struct {
	Ref                   Ref
	ItemType, AttributeID string
}
type AdjustAttribute struct {
	Target                  Ref
	InstanceID, AttributeID string
	Delta                   int64
}
type Scope struct {
	Update            map[AttributeAccess]bool
	MaxAttributeDelta int64
	Read              map[Ref]bool
	Move              map[Route]bool
	Create            map[ItemAccess]bool
	Consume           map[ItemAccess]bool
	MaxQuantity       int64
}

func validRef(r Ref) bool { return validID(r.ActorID) && validID(r.CollectionID) }
func (c Catalog) validate() error {
	if len(c.Types) == 0 || len(c.Types) > 4096 {
		return ErrInvalid
	}
	for id, t := range c.Types {
		if !validID(id) {
			return ErrInvalid
		}
		if len(t.Attributes) > 16 || (t.Kind != Unique && len(t.Attributes) > 0) {
			return ErrInvalid
		}
		for name, a := range t.Attributes {
			if !validID(name) || a.Min < -9007199254740991 || a.Max > 9007199254740991 || a.Min > a.Initial || a.Initial > a.Max {
				return ErrInvalid
			}
		}
		switch t.Kind {
		case Stackable:
			if t.MaxStack < 1 || t.MaxStack > 9007199254740991 {
				return ErrInvalid
			}
		case Unique:
			if t.MaxStack != 0 {
				return ErrInvalid
			}
		default:
			return ErrInvalid
		}
	}
	for r, l := range c.Limits {
		if !validRef(r) || l.MaxEntries < 1 || l.MaxEntries > 256 {
			return ErrInvalid
		}
	}
	return nil
}
func copyCollection(c Collection) Collection {
	out := Collection{Version: c.Version, Stacks: maps.Clone(c.Stacks), Instances: maps.Clone(c.Instances)}
	if out.Stacks == nil {
		out.Stacks = map[string]int64{}
	}
	if out.Instances == nil {
		out.Instances = map[string]string{}
	}
	if len(c.Attributes) > 0 {
		out.Attributes = map[string]map[string]int64{}
		for id, attrs := range c.Attributes {
			out.Attributes[id] = maps.Clone(attrs)
		}
	}
	return out
}
func (t ItemType) InitialAttributes() map[string]int64 {
	if len(t.Attributes) == 0 {
		return nil
	}
	a := map[string]int64{}
	for id, v := range t.Attributes {
		a[id] = v.Initial
	}
	return a
}
func (c *Collection) SetAttributes(id string, attrs map[string]int64) {
	if len(attrs) == 0 {
		delete(c.Attributes, id)
		if len(c.Attributes) == 0 {
			c.Attributes = nil
		}
		return
	}
	if c.Attributes == nil {
		c.Attributes = map[string]map[string]int64{}
	}
	c.Attributes[id] = attrs
}

func (c Catalog) Validate(s State) error {
	if err := c.validate(); err != nil {
		return err
	}
	if len(s) != len(c.Limits) {
		return ErrInvalid
	}
	instances := map[string]bool{}
	for r, v := range s {
		limit, ok := c.Limits[r]
		if !ok || v.Version == 0 {
			return ErrInvalid
		}
		if len(v.Stacks)+len(v.Instances) > limit.MaxEntries {
			return ErrCapacity
		}
		for id, n := range v.Stacks {
			t, ok := c.Types[id]
			if !ok || t.Kind != Stackable || n <= 0 || n > t.MaxStack {
				return ErrInvalid
			}
		}
		for id := range v.Attributes {
			if _, ok := v.Instances[id]; !ok {
				return ErrInvalid
			}
		}
		for id, typ := range v.Instances {
			t, ok := c.Types[typ]
			if !validID(id) || instances[id] || !ok || t.Kind != Unique {
				return ErrInvalid
			}
			attrs := v.Attributes[id]
			if len(attrs) != len(t.Attributes) {
				return ErrInvalid
			}
			for name, def := range t.Attributes {
				n, ok := attrs[name]
				if !ok || n < def.Min || n > def.Max {
					return ErrInvalid
				}
			}
			instances[id] = true
		}
	}
	return nil
}

// ApplyMoves evaluates an order-independent bounded batch against trusted
// catalog and snapshot. Each affected collection requires an authorized read,
// exact version, and directional route. No input is changed on failure.
// Received items cannot fund outgoing moves until a later committed action.
func (c Catalog) ApplyMoves(s State, scope Scope, expected map[Ref]uint64, moves []Move) (State, error) {
	return c.ApplyEffects(s, scope, expected, moves, nil, nil, nil)
}

// ApplyEffects validates a mixed batch against one original snapshot. Newly
// created or received items cannot fund consumes/moves in the same plan.
// Unique IDs are allocated by trusted Core, never the addon.
func (c Catalog) ApplyEffects(s State, scope Scope, expected map[Ref]uint64, moves []Move, creates []Create, consumes []Consume, allocate func() string, updates ...AdjustAttribute) (State, error) {
	if len(moves)+len(creates)+len(consumes)+len(updates) == 0 || len(moves)+len(creates)+len(consumes)+len(updates) > 64 || len(expected) > 128 {
		return nil, ErrInvalid
	}
	if e := c.Validate(s); e != nil {
		return nil, e
	}
	for ref, version := range expected {
		if !scope.Read[ref] {
			return nil, ErrForbidden
		}
		old, ok := s[ref]
		if !ok || version == 0 || version != old.Version {
			return nil, ErrConflict
		}
	}
	next := State{}
	for r, v := range s {
		next[r] = copyCollection(v)
	}
	changed := map[Ref]bool{}
	type stackKey struct {
		ref Ref
		typ string
	}
	outgoing, incoming := map[stackKey]int64{}, map[stackKey]int64{}
	movedInstances := map[string]bool{}
	for _, m := range moves {
		if !validRef(m.From) || !validRef(m.To) || m.From == m.To || (m.ItemType == "") == (m.InstanceID == "") || m.Quantity <= 0 {
			return nil, ErrInvalid
		}
		if !scope.Move[Route{m.From, m.To}] || !scope.Read[m.From] || !scope.Read[m.To] {
			return nil, ErrForbidden
		}
		if expected[m.From] == 0 || expected[m.To] == 0 {
			return nil, ErrConflict
		}
		if m.InstanceID != "" {
			if !validID(m.InstanceID) || m.Quantity != 1 || movedInstances[m.InstanceID] {
				return nil, ErrInvalid
			}
			typ, ok := s[m.From].Instances[m.InstanceID]
			if !ok {
				return nil, ErrInsufficient
			}
			movedInstances[m.InstanceID] = true
			from, to := next[m.From], next[m.To]
			delete(from.Instances, m.InstanceID)
			to.Instances[m.InstanceID] = typ
			attrs := from.Attributes[m.InstanceID]
			from.SetAttributes(m.InstanceID, nil)
			to.SetAttributes(m.InstanceID, attrs)
			next[m.From], next[m.To] = from, to
		} else {
			t, ok := c.Types[m.ItemType]
			if !ok || t.Kind != Stackable {
				return nil, ErrInvalid
			}
			from, to := stackKey{m.From, m.ItemType}, stackKey{m.To, m.ItemType}
			// Compare before adding, avoiding overflow even for an invalid large input.
			if s[m.From].Stacks[m.ItemType]-outgoing[from] < m.Quantity {
				return nil, ErrInsufficient
			}
			outgoing[from] += m.Quantity
			// At most 64 bounded transfers, so this sum fits int64 (the per-stack
			// bound is 2^53-1). Capacity is checked against the final state.
			incoming[to] += m.Quantity
		}
		changed[m.From], changed[m.To] = true, true
	}
	var createdTotal, consumedTotal int64
	knownIDs := map[string]bool{}
	for _, v := range s {
		for id := range v.Instances {
			knownIDs[id] = true
		}
	}
	// Debit only original state; all creation/consumption is per-type scoped.
	for _, m := range consumes {
		if !validRef(m.From) || (m.ItemType == "") == (m.InstanceID == "") || m.Quantity <= 0 {
			return nil, ErrInvalid
		}
		if !scope.Read[m.From] {
			return nil, ErrForbidden
		}
		if expected[m.From] == 0 {
			return nil, ErrConflict
		}
		if scope.MaxQuantity < 1 || scope.MaxQuantity > 9007199254740991 || scope.MaxQuantity-consumedTotal < m.Quantity {
			return nil, ErrInvalid
		}
		consumedTotal += m.Quantity
		typ := m.ItemType
		if m.InstanceID != "" {
			if !validID(m.InstanceID) || m.Quantity != 1 || movedInstances[m.InstanceID] {
				return nil, ErrInvalid
			}
			typ = s[m.From].Instances[m.InstanceID]
			if typ == "" {
				return nil, ErrInsufficient
			}
			if !scope.Consume[ItemAccess{m.From, typ}] {
				return nil, ErrForbidden
			}
			movedInstances[m.InstanceID] = true
			v := next[m.From]
			delete(v.Instances, m.InstanceID)
			v.SetAttributes(m.InstanceID, nil)
			next[m.From] = v
		} else {
			if !scope.Consume[ItemAccess{m.From, typ}] {
				return nil, ErrForbidden
			}
			t, ok := c.Types[typ]
			if !ok || t.Kind != Stackable {
				return nil, ErrInvalid
			}
			k := stackKey{m.From, typ}
			if s[m.From].Stacks[typ]-outgoing[k] < m.Quantity {
				return nil, ErrInsufficient
			}
			outgoing[k] += m.Quantity
		}
		changed[m.From] = true
	}
	for _, m := range creates {
		if !validRef(m.To) || !validID(m.ItemType) || m.Quantity <= 0 {
			return nil, ErrInvalid
		}
		if !scope.Read[m.To] || !scope.Create[ItemAccess{m.To, m.ItemType}] {
			return nil, ErrForbidden
		}
		if expected[m.To] == 0 {
			return nil, ErrConflict
		}
		if scope.MaxQuantity < 1 || scope.MaxQuantity > 9007199254740991 || scope.MaxQuantity-createdTotal < m.Quantity {
			return nil, ErrInvalid
		}
		createdTotal += m.Quantity
		t, ok := c.Types[m.ItemType]
		if !ok {
			return nil, ErrInvalid
		}
		if t.Kind == Unique {
			if m.Quantity != 1 || allocate == nil {
				return nil, ErrInvalid
			}
			id := allocate()
			if !validID(id) || knownIDs[id] {
				return nil, ErrInvalid
			}
			knownIDs[id] = true
			v := next[m.To]
			v.Instances[id] = m.ItemType
			v.SetAttributes(id, t.InitialAttributes())
			next[m.To] = v
		} else {
			if m.Quantity > t.MaxStack {
				return nil, ErrCapacity
			}
			incoming[stackKey{m.To, m.ItemType}] += m.Quantity
		}
		changed[m.To] = true
	}
	// Updates can only target original, unmoved, unconsumed instances.
	type updateKey struct{ id, attr string }
	seenUpdates := map[updateKey]bool{}
	var totalDelta int64
	for _, u := range updates {
		if !validRef(u.Target) || !validID(u.InstanceID) || !validID(u.AttributeID) || u.Delta == 0 || movedInstances[u.InstanceID] || scope.MaxAttributeDelta < 1 || scope.MaxAttributeDelta > 9007199254740991 || u.Delta > scope.MaxAttributeDelta || u.Delta < -scope.MaxAttributeDelta {
			return nil, ErrInvalid
		}
		abs := u.Delta
		if abs < 0 {
			abs = -abs
		}
		if scope.MaxAttributeDelta-totalDelta < abs {
			return nil, ErrInvalid
		}
		totalDelta += abs
		key := updateKey{u.InstanceID, u.AttributeID}
		if seenUpdates[key] {
			return nil, ErrInvalid
		}
		seenUpdates[key] = true
		if !scope.Read[u.Target] {
			return nil, ErrForbidden
		}
		if expected[u.Target] == 0 {
			return nil, ErrConflict
		}
		typ, ok := s[u.Target].Instances[u.InstanceID]
		if !ok {
			return nil, ErrInsufficient
		}
		if !scope.Update[AttributeAccess{u.Target, typ, u.AttributeID}] {
			return nil, ErrForbidden
		}
		def, ok := c.Types[typ].Attributes[u.AttributeID]
		if !ok {
			return nil, ErrInvalid
		}
		old := s[u.Target].Attributes[u.InstanceID][u.AttributeID]
		n := old + u.Delta
		if n < def.Min || n > def.Max {
			return nil, ErrInvalid
		}
		next[u.Target].Attributes[u.InstanceID][u.AttributeID] = n
		changed[u.Target] = true
	}
	stackChanges := map[stackKey]bool{}
	for k := range outgoing {
		stackChanges[k] = true
	}
	for k := range incoming {
		stackChanges[k] = true
	}
	for k := range stackChanges {
		n := s[k.ref].Stacks[k.typ] - outgoing[k] + incoming[k]
		if n > c.Types[k.typ].MaxStack {
			return nil, ErrCapacity
		}
		if n == 0 {
			delete(next[k.ref].Stacks, k.typ)
		} else {
			next[k.ref].Stacks[k.typ] = n
		}
	}
	for r := range changed {
		v := next[r]
		if v.Version == math.MaxUint64 {
			return nil, ErrConflict
		}
		v.Version++
		next[r] = v
	}
	if e := c.Validate(next); e != nil {
		return nil, e
	}
	return next, nil
}
