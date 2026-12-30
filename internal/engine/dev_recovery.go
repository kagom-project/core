package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"math"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
)

// DevRecover is a trusted development-console operation, not a Player Action.
// It restores only the two fixed scenario stats to the current published maxima.
// Replay-only requests cannot create results after a server restart.
func (e *Engine) DevRecover(ctx context.Context, r Request, replayOnly bool) (Result, error) {
	if r.Principal != "actor-001" {
		return Result{}, ErrUnauthorized
	}
	if r.ActorID != "actor-001" || r.TargetID != "actor-002" || r.RequestID == "" || len(r.RequestID) > 128 || r.ExpectedRevision == "" || r.AttackProfile != "" || len(r.ExpectedVersions) != 2 {
		return Result{}, ErrInvalid
	}
	expected := map[string]uint64{}
	for _, id := range []string{r.ActorID, r.TargetID} {
		v := r.ExpectedVersions[id]
		if v == 0 {
			return Result{}, ErrInvalid
		}
		expected[id] = v
	}
	r.ExpectedVersions = expected
	// Keep the existing attack fingerprint unchanged and isolate recovery IDs.
	raw, err := json.Marshal(struct {
		Operation string
		Request   Request
	}{"dev.recover.v1", r})
	if err != nil {
		return Result{}, err
	}
	fingerprint := sha256.Sum256(raw)
	var result Result
	err = e.store.transact(ctx, func(tx stateTx) error {
		cached, err := tx.lookup(r.RequestID)
		if err != nil {
			return err
		}
		if cached != nil {
			if cached.fingerprint != fingerprint {
				return ErrRequestReuse
			}
			result = copyResult(cached.result)
			return nil
		}
		if replayOnly {
			return ErrConflict
		}
		d, err := e.currentDefinition(tx)
		if err != nil {
			return err
		}
		if d == nil {
			return ErrInvalid
		}
		if d.Revision != r.ExpectedRevision {
			return ErrConflict
		}
		if err := validateActorBindings(tx, *d, r.ActorID, r.TargetID); err != nil {
			return err
		}
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		result = Result{RequestID: r.RequestID, Outcome: "recovered", Versions: map[string]uint64{}}
		var mutations []*pb.Mutation
		for i, id := range []string{r.ActorID, r.TargetID} {
			a, ok := actors[id]
			if !ok {
				return ErrInvalid
			}
			if a.Version != expected[id] {
				return ErrConflict
			}
			stat := d.Energy
			if i == 1 {
				stat = d.Health
			}
			current, ok := a.Stats[stat.ID]
			if !ok || current < int64(stat.Min) || current > int64(stat.Max) {
				return ErrInvalid
			}
			if current != int64(stat.Max) {
				if a.Version == math.MaxUint64 {
					return ErrVersionLimit
				}
				a = copyActor(a)
				a.Stats[stat.ID] = int64(stat.Max)
				a.Version++
				if err := tx.putActor(a); err != nil {
					return err
				}
				// The development Combat profile has non-negative bounds, so
				// max-current is representable as int64 without overflow.
				mutations = append(mutations, &pb.Mutation{Operation: &pb.Mutation_AdjustStat{AdjustStat: &pb.AdjustStat{ActorId: id, StatId: stat.ID, Delta: int64(stat.Max) - current}}})
			}
			result.Versions[id] = a.Version
		}
		if err := tx.putRecord(r.RequestID, record{fingerprint, copyResult(result)}); err != nil {
			return err
		}
		for i, m := range mutations {
			if err := tx.appendMutation(r.RequestID, i, m); err != nil {
				return err
			}
		}
		// Development recovery emits no gameplay Event or reward trigger.
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return copyResult(result), nil
}
