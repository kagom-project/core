package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
)

type ActorGrant struct{ ActorID, ActorType, Epoch, Status string }

// ReserveActor makes creation resumable across the operational/game DB boundary.
// A pending grant grants NO control. The same account/request returns its ID.
func (s *Store) ReserveActor(ctx context.Context, token, requestID, actorType string, limit int) (ActorGrant, error) {
	if requestID == "" || len(requestID) > 128 || actorType == "" || len(actorType) > 128 || limit < 1 || limit > 16 {
		return ActorGrant{}, ErrConflict
	}
	var grant ActorGrant
	err := s.transact(ctx, func(tx *sql.Tx) error {
		p, err := s.principal(ctx, tx, token, "player")
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT actor_id,actor_type,epoch,status FROM actor_grants WHERE account_id=? AND create_request=?", p.AccountID, requestID).Scan(&grant.ActorID, &grant.ActorType, &grant.Epoch, &grant.Status)
		if err == nil {
			if grant.ActorType != actorType || grant.Status == "revoked" {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM actor_grants WHERE account_id=? AND status IN ('pending','active')", p.AccountID).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return ErrForbidden
		}
		grant = ActorGrant{ActorID: "actor-" + strings.ToLower(rand.Text()), ActorType: actorType, Epoch: "1", Status: "pending"}
		_, err = tx.ExecContext(ctx, "INSERT INTO actor_grants VALUES(?,?,?,'pending',?,?)", grant.ActorID, p.AccountID, grant.Epoch, requestID, actorType)
		return err
	})
	return grant, err
}

// ActivateActor validates the already-committed game Actor using Core's short
// DB reader. This callback must not call an addon or this identity Store again.
func (s *Store) ActivateActor(ctx context.Context, token, actorID string, exists func(ActorGrant) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		p, err := s.principal(ctx, tx, token, "player")
		if err != nil {
			return err
		}
		var grant ActorGrant
		grant.ActorID = actorID
		if err = tx.QueryRowContext(ctx, "SELECT actor_type,epoch,status FROM actor_grants WHERE actor_id=? AND account_id=?", actorID, p.AccountID).Scan(&grant.ActorType, &grant.Epoch, &grant.Status); err != nil || grant.Status == "revoked" {
			return ErrForbidden
		}
		if err = exists(grant); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE actor_grants SET status='active' WHERE actor_id=? AND account_id=?", actorID, p.AccountID)
		return err
	})
}

func (s *Store) WithActor(ctx context.Context, token, actorID, epoch string, f func(Principal, ActorGrant) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		p, err := s.principal(ctx, tx, token, "player")
		if err != nil {
			return err
		}
		grant := ActorGrant{ActorID: actorID}
		if err = tx.QueryRowContext(ctx, "SELECT actor_type,epoch,status FROM actor_grants WHERE actor_id=? AND account_id=?", actorID, p.AccountID).Scan(&grant.ActorType, &grant.Epoch, &grant.Status); err != nil || grant.Status != "active" || (epoch != "" && epoch != grant.Epoch) {
			return ErrForbidden
		}
		if err = f(p, grant); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET last_seen=? WHERE token_hash=?", s.now().Unix(), p.SessionID)
		return err
	})
}

func (s *Store) WithActors(ctx context.Context, token string, f func(Principal, []ActorGrant) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		p, err := s.principal(ctx, tx, token, "player")
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT actor_id,actor_type,epoch,status FROM actor_grants WHERE account_id=? AND status='active' ORDER BY actor_id", p.AccountID)
		if err != nil {
			return err
		}
		var grants []ActorGrant
		for rows.Next() {
			var g ActorGrant
			if err = rows.Scan(&g.ActorID, &g.ActorType, &g.Epoch, &g.Status); err != nil {
				rows.Close()
				return err
			}
			grants = append(grants, g)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		return f(p, grants)
	})
}

// RevokeActor is host/Owner-adapter authority only, never a Player endpoint.
func (s *Store) RevokeActor(ctx context.Context, actorID string) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		var epoch string
		if err := tx.QueryRowContext(ctx, "SELECT epoch FROM actor_grants WHERE actor_id=?", actorID).Scan(&epoch); err != nil {
			return err
		}
		next, err := bump(epoch)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE actor_grants SET status='revoked',epoch=? WHERE actor_id=?", next, actorID)
		return err
	})
}
