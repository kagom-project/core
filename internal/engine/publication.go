package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
)

var (
	ErrDefinition             = errors.New("definition is incompatible with current game state")
	ErrRevisionUsed           = errors.New("published revision ID cannot be reused")
	ErrPublicationUnsupported = errors.New("publication requires a configured SQLite store")
)

// Publication uses development definitions with fixed Combat role bindings.
// This host-only API does not implement production Owner authorization.
type Publication struct {
	Active       Definition `json:"active"`
	Draft        Definition `json:"draft"`
	DraftVersion uint64     `json:"draftVersion,string"`
	DraftBase    string     `json:"draftBase"`
}

func migratePublication(t *sqliteTx, initial Definition) error {
	const schema = `
CREATE TABLE game_revisions(revision_id TEXT PRIMARY KEY,definition_json BLOB NOT NULL CHECK(json_valid(definition_json)));
CREATE TRIGGER immutable_revision_update BEFORE UPDATE ON game_revisions BEGIN SELECT RAISE(ABORT,'immutable revision'); END;
CREATE TRIGGER immutable_revision_delete BEFORE DELETE ON game_revisions BEGIN SELECT RAISE(ABORT,'immutable revision'); END;
CREATE TABLE game_publication(singleton INTEGER PRIMARY KEY CHECK(singleton=1),active_revision TEXT NOT NULL REFERENCES game_revisions(revision_id),draft_version TEXT NOT NULL,draft_base TEXT NOT NULL REFERENCES game_revisions(revision_id),draft_json BLOB NOT NULL CHECK(json_valid(draft_json)));
`
	if _, err := t.tx.ExecContext(t.ctx, schema); err != nil {
		return err
	}
	raw, err := json.Marshal(initial)
	if err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(t.ctx, "INSERT INTO game_revisions VALUES(?,?)", initial.Revision, raw); err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(t.ctx, "INSERT INTO game_publication VALUES(1,?,'1',?,?)", initial.Revision, initial.Revision, raw); err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "PRAGMA user_version=4")
	return err
}
func (t *sqliteTx) activeDefinition() (*Definition, error) {
	var raw []byte
	if err := t.tx.QueryRowContext(t.ctx, `SELECT r.definition_json FROM game_publication p JOIN game_revisions r ON r.revision_id=p.active_revision WHERE p.singleton=1`).Scan(&raw); err != nil {
		return nil, err
	}
	d, err := LoadDefinitionBytes(raw)
	if err != nil {
		return nil, err
	}
	return &d, nil
}
func LoadDefinitionBytes(raw []byte) (Definition, error) {
	// Reuse the strict file decoder for persisted and candidate definitions.
	return LoadDefinition(bytes.NewReader(raw))
}
func (e *Engine) currentDefinition(tx stateTx) (*Definition, error) {
	if e.definition == nil {
		return nil, nil
	}
	if t, ok := tx.(*sqliteTx); ok {
		return t.activeDefinition()
	}
	d := cloneDefinition(*e.definition)
	return &d, nil
}

// Inspect reads configuration, actors and diagnostics from the same transaction.
type Inspection struct {
	Definition *Definition
	Actors     map[string]Actor
	Counts     Counts
}

func (e *Engine) Inspect(ctx context.Context) (Inspection, error) {
	var out Inspection
	err := e.store.transact(ctx, func(tx stateTx) error {
		var err error
		if out.Definition, err = e.currentDefinition(tx); err != nil {
			return err
		}
		if out.Actors, err = tx.actors(); err != nil {
			return err
		}
		out.Counts, err = tx.counts()
		return err
	})
	return out, err
}
func (s *SQLiteStore) publication(t *sqliteTx) (Publication, error) {
	var out Publication
	var version string
	var raw []byte
	d, err := t.activeDefinition()
	if err != nil {
		return out, err
	}
	out.Active = *d
	if err = t.tx.QueryRowContext(t.ctx, "SELECT draft_version,draft_base,draft_json FROM game_publication WHERE singleton=1").Scan(&version, &out.DraftBase, &raw); err != nil {
		return out, err
	}
	out.DraftVersion, err = strconv.ParseUint(version, 10, 64)
	if err != nil || out.DraftVersion == 0 || strconv.FormatUint(out.DraftVersion, 10) != version {
		return out, fmt.Errorf("invalid stored draft version")
	}
	out.Draft, err = LoadDefinitionBytes(raw)
	return out, err
}
func (s *SQLiteStore) Publication(ctx context.Context) (Publication, error) {
	var out Publication
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	err := s.transact(ctx, func(tx stateTx) error { var err error; out, err = s.publication(tx.(*sqliteTx)); return err })
	return out, err
}
func (s *SQLiteStore) SaveDraft(ctx context.Context, expectedVersion uint64, expectedActive string, candidate Definition) (Publication, error) {
	var out Publication
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	candidate = cloneDefinition(candidate)
	if err := candidate.Validate(); err != nil {
		return out, fmt.Errorf("%w: %v", ErrDefinition, err)
	}
	err := s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		p, err := s.publication(t)
		if err != nil {
			return err
		}
		if p.DraftVersion != expectedVersion || p.Active.Revision != expectedActive {
			return ErrConflict
		}
		if p.DraftVersion == math.MaxUint64 {
			return ErrDefinition
		}
		raw, err := json.Marshal(candidate)
		if err != nil {
			return err
		}
		if _, err = t.tx.ExecContext(ctx, "UPDATE game_publication SET draft_version=?,draft_base=?,draft_json=? WHERE singleton=1", strconv.FormatUint(p.DraftVersion+1, 10), expectedActive, raw); err != nil {
			return err
		}
		out, err = s.publication(t)
		return err
	})
	return out, err
}
func validatePublishedState(current, candidate Definition, actors map[string]Actor, profiles map[string]actorProfile) error {
	if err := candidate.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrDefinition, err)
	}
	// Item model migrations are explicit; changing an existing catalog or template is not supported in this slice.
	if !reflect.DeepEqual(current.ItemCollections, candidate.ItemCollections) {
		return ErrDefinition
	}
	before, after := current.EffectiveActorModel(), candidate.EffectiveActorModel()
	// Combat role bindings remain fixed for the two development UI actors.
	if current.Energy.ID != candidate.Energy.ID || current.Health.ID != candidate.Health.ID || before.SourceType != after.SourceType || before.TargetType != after.TargetType {
		return ErrDefinition
	}
	if len(actors) != len(profiles) || profiles["actor-001"].TypeID != after.SourceType || profiles["actor-002"].TypeID != after.TargetType {
		return ErrDefinition
	}
	stats := after.statDefinitions()
	oldTypes, newTypes := before.typeDefinitions(), after.typeDefinitions()
	for id, a := range actors {
		profile, ok := profiles[id]
		if !ok || a.Version == 0 {
			return ErrDefinition
		}
		old, oldOK := oldTypes[profile.TypeID]
		next, nextOK := newTypes[profile.TypeID]
		if !oldOK || !nextOK || len(old.Stats) != len(next.Stats) || len(a.Stats) != len(next.Stats) {
			return ErrDefinition
		}
		for _, statID := range old.Stats {
			if _, ok := next.Initial[statID]; !ok {
				return ErrDefinition
			}
		}
		for _, statID := range next.Stats {
			stat, ok := stats[statID]
			value, has := a.Stats[statID]
			if !ok || !has || value < int64(stat.Min) || value > int64(stat.Max) {
				return ErrDefinition
			}
		}
	}
	return nil
}
func (s *SQLiteStore) Publish(ctx context.Context, expectedVersion uint64, expectedActive string) (Definition, error) {
	var out Definition
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	err := s.transact(ctx, func(tx stateTx) error {
		return s.publishInTransaction(tx.(*sqliteTx), expectedVersion, expectedActive, &out)
	})
	return out, err
}

// publishInTransaction runs only while the caller owns the SQLite write transaction.
func (s *SQLiteStore) publishInTransaction(t *sqliteTx, expectedVersion uint64, expectedActive string, out *Definition) error {
	ctx := t.ctx

	p, err := s.publication(t)
	if err != nil {
		return err
	}
	if p.DraftVersion != expectedVersion || p.Active.Revision != expectedActive || p.DraftBase != expectedActive {
		return ErrConflict
	}
	var count int
	if err = t.tx.QueryRowContext(ctx, "SELECT count(*) FROM game_revisions WHERE revision_id=?", p.Draft.Revision).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return ErrRevisionUsed
	}
	actors, err := t.actors()
	if err != nil {
		return err
	}
	profiles, err := t.actorProfiles()
	if err != nil {
		return err
	}
	if err = validatePublishedState(p.Active, p.Draft, actors, profiles); err != nil {
		return err
	}
	raw, err := json.Marshal(p.Draft)
	if err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(ctx, "INSERT INTO game_revisions VALUES(?,?)", p.Draft.Revision, raw); err != nil {
		return err
	}
	if _, err = t.tx.ExecContext(ctx, "UPDATE game_publication SET active_revision=? WHERE singleton=1", p.Draft.Revision); err != nil {
		return err
	}
	if err = t.registerActorTypes(p.Draft); err != nil {
		return err
	}
	*out = p.Draft
	return nil
}

// Revision retrieves a historical immutable definition after an uncertain publish.
func (s *SQLiteStore) Revision(ctx context.Context, id string) (Definition, error) {
	var out Definition
	if s.definition == nil {
		return out, ErrPublicationUnsupported
	}
	err := s.transact(ctx, func(tx stateTx) error {
		t := tx.(*sqliteTx)
		var raw []byte
		if err := t.tx.QueryRowContext(ctx, "SELECT definition_json FROM game_revisions WHERE revision_id=?", id).Scan(&raw); err != nil {
			return err
		}
		var err error
		out, err = LoadDefinitionBytes(raw)
		return err
	})
	return out, err
}
