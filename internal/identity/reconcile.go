package identity

import "context"

// ProviderOutcome is the result of a trusted adapter's durable provider
// lookup. Unknown means that the provider has not established a final result.
type ProviderOutcome struct {
	ID, Issuer, Subject, Kind, Status string
	Sequence                          int64
}

// ReconcileChange compares an independently verified provider outcome with
// Core's existing journal. Network lookup belongs outside this method.
// It cannot prepare an operation or make an unknown outcome final.
func (s *Store) ReconcileChange(ctx context.Context, outcome ProviderOutcome) error {
	change, err := s.LookupChange(ctx, outcome.ID, outcome.Issuer, outcome.Subject)
	if err != nil {
		return err
	}
	if change.Kind != outcome.Kind || change.Sequence != outcome.Sequence {
		return ErrConflict
	}
	switch outcome.Status {
	case "completed":
		return s.FinishChange(ctx, outcome.ID, outcome.Issuer, outcome.Subject, false)
	case "cancelled":
		return s.FinishChange(ctx, outcome.ID, outcome.Issuer, outcome.Subject, true)
	case "unknown", "prepared":
		return ErrPending
	default:
		return ErrConflict
	}
}
