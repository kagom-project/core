package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
)

var (
	ErrActorExists  = errors.New("actor ID already exists")
	ErrActorType    = errors.New("ActorType not available")
	ErrVersionLimit = errors.New("collection version exhausted")
)

type actorProfile struct{ TypeID, CreatedRevision string }
type ActorInfo struct {
	Actor                      Actor
	ActorType, CreatedRevision string
	CollectionVersion          uint64
}
type ActorCatalog struct {
	Model              ActorModel        `json:"actorModel"`
	CollectionVersions map[string]string `json:"collectionVersions"`
}

func (t *sqliteTx) actorProfiles() (map[string]actorProfile, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT actor_id,type_id,created_revision FROM actor_profiles")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]actorProfile{}
	for rows.Next() {
		var id string
		var p actorProfile
		if err = rows.Scan(&id, &p.TypeID, &p.CreatedRevision); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}
func (t *sqliteTx) collectionVersion(typeID string) (uint64, error) {
	var raw string
	if err := t.tx.QueryRowContext(t.ctx, "SELECT version FROM actor_type_versions WHERE type_id=?", typeID).Scan(&raw); err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != raw {
		return 0, fmt.Errorf("invalid collection version")
	}
	return n, nil
}
func (t *sqliteTx) bumpCollection(typeID string) error {
	n, err := t.collectionVersion(typeID)
	if err != nil {
		return err
	}
	if n == math.MaxUint64 {
		return ErrVersionLimit
	}
	_, err = t.tx.ExecContext(t.ctx, "UPDATE actor_type_versions SET version=? WHERE type_id=?", strconv.FormatUint(n+1, 10), typeID)
	return err
}
func (t *sqliteTx) registerActorTypes(d Definition) error {
	for _, typ := range d.EffectiveActorModel().ActorTypes {
		if _, err := t.tx.ExecContext(t.ctx, "INSERT INTO actor_type_versions(type_id,version) VALUES(?,'1') ON CONFLICT(type_id) DO NOTHING", typ.ID); err != nil {
			return err
		}
	}
	return nil
}
func migrateActorProfiles(t *sqliteTx, bootstrap Definition) error {
	active, err := t.activeDefinition()
	if err != nil {
		return err
	}
	actors, err := t.actors()
	if err != nil {
		return err
	}
	initial := bootstrap.EffectiveActorModel()
	profiles := map[string]actorProfile{
		"actor-001": {initial.SourceType, bootstrap.Revision}, "actor-002": {initial.TargetType, bootstrap.Revision},
	}
	// Before this migration, only the two bootstrap actors could be created.
	// Reject ambiguous data rather than guessing a type or resetting its values.
	if len(actors) != 2 {
		return ErrDefinition
	}
	if err = validatePublishedState(*active, *active, actors, profiles); err != nil {
		return err
	}
	const schema = `
CREATE TABLE actor_profiles(actor_id TEXT PRIMARY KEY REFERENCES actors(actor_id),type_id TEXT NOT NULL,created_revision TEXT NOT NULL REFERENCES game_revisions(revision_id));
CREATE TRIGGER immutable_actor_profile_update BEFORE UPDATE ON actor_profiles BEGIN SELECT RAISE(ABORT,'immutable actor profile'); END;
CREATE TRIGGER immutable_actor_profile_delete BEFORE DELETE ON actor_profiles BEGIN SELECT RAISE(ABORT,'actor IDs cannot be forgotten'); END;
CREATE TABLE actor_type_versions(type_id TEXT PRIMARY KEY,version TEXT NOT NULL);
`
	if _, err = t.tx.ExecContext(t.ctx, schema); err != nil {
		return err
	}
	if err = t.registerActorTypes(*active); err != nil {
		return err
	}
	for id, p := range profiles {
		if _, err = t.tx.ExecContext(t.ctx, "INSERT INTO actor_profiles VALUES(?,?,?)", id, p.TypeID, p.CreatedRevision); err != nil {
			return err
		}
	}
	t.typed = true
	_, err = t.tx.ExecContext(t.ctx, "PRAGMA user_version=5")
	return err
}
func validateActorBindings(tx stateTx, d Definition, source, target string) error {
	m := d.EffectiveActorModel()
	if t, ok := tx.(*sqliteTx); ok {
		profiles, err := t.actorProfiles()
		if err != nil {
			return err
		}
		if profiles[source].TypeID != m.SourceType || profiles[target].TypeID != m.TargetType {
			return ErrInvalid
		}
		return nil
	}
	// The memory demonstration has only its two bootstrap actors. Resolve
	// their declared types rather than assuming one permanently attacks.
	bootstrapTypes := map[string]string{"actor-001": m.SourceType, "actor-002": m.TargetType}
	if bootstrapTypes[source] != m.SourceType || bootstrapTypes[target] != m.TargetType {
		return ErrInvalid
	}
	return nil
}
func (s *SQLiteStore) ActorTypes(ctx context.Context) (ActorCatalog, error) {
	var out ActorCatalog
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	err := s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		d, err := t.activeDefinition()
		if err != nil {
			return err
		}
		out.Model = d.EffectiveActorModel()
		out.CollectionVersions = map[string]string{}
		for _, typ := range out.Model.ActorTypes {
			n, err := t.collectionVersion(typ.ID)
			if err != nil {
				return err
			}
			out.CollectionVersions[typ.ID] = strconv.FormatUint(n, 10)
		}
		return nil
	})
	return out, err
}
func (s *SQLiteStore) CreateActor(ctx context.Context, id, typeID, expectedRevision string) (ActorInfo, error) {
	var out ActorInfo
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	if !identifier.MatchString(id) || !identifier.MatchString(typeID) {
		return out, ErrInvalid
	}
	err := s.transact(ctx, func(tx stateTx) error {
		return s.createActorInTransaction(tx.(*sqliteTx), id, typeID, expectedRevision, &out)
	})
	return out, err
}

// createActorInTransaction runs only while the caller owns the SQLite write transaction.
func (s *SQLiteStore) createActorInTransaction(t *sqliteTx, id, typeID, expectedRevision string, out *ActorInfo) error {
	ctx := t.ctx

	d, err := t.activeDefinition()
	if err != nil {
		return err
	}
	if expectedRevision != "" && expectedRevision != d.Revision {
		return ErrConflict
	}
	if err = d.Validate(); err != nil {
		return err
	}
	typ, ok := d.EffectiveActorModel().typeDefinitions()[typeID]
	if !ok {
		return ErrActorType
	}
	var count int
	if err = t.tx.QueryRowContext(ctx, "SELECT count(*) FROM actors WHERE actor_id=?", id).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return ErrActorExists
	}
	values := map[string]int64{}
	for stat, value := range typ.Initial {
		values[stat] = int64(value)
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(ctx, "INSERT INTO actors(actor_id,version,stats_json) VALUES(?,'1',?)", id, raw); err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(ctx, "INSERT INTO actor_profiles VALUES(?,?,?)", id, typeID, d.Revision); err != nil {
		return err
	}
	if err = t.createItemCollections(*d, id, typeID); err != nil {
		return err
	}
	if err = t.bumpCollection(typeID); err != nil {
		return err
	}
	n, err := t.collectionVersion(typeID)
	if err != nil {
		return err
	}
	*out = ActorInfo{Actor: Actor{ID: id, Version: 1, Stats: values}, ActorType: typeID, CreatedRevision: d.Revision, CollectionVersion: n}
	return nil
}
func (s *SQLiteStore) Actor(ctx context.Context, id string) (ActorInfo, error) {
	var out ActorInfo
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	err := s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		profiles, err := t.actorProfiles()
		if err != nil {
			return err
		}
		p, ok := profiles[id]
		if !ok {
			return sql.ErrNoRows
		}
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		a, ok := actors[id]
		if !ok {
			return ErrDefinition
		}
		n, err := t.collectionVersion(p.TypeID)
		if err != nil {
			return err
		}
		out = ActorInfo{a, p.TypeID, p.CreatedRevision, n}
		return nil
	})
	return out, err
}
