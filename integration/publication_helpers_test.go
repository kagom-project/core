package integration

import (
	"context"
	"testing"

	"github.com/kagom-project/core/internal/engine"
)

func publishDefinition(t *testing.T, s *engine.SQLiteStore, d engine.Definition) {
	t.Helper()
	ctx := context.Background()
	p, err := s.Publication(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err = s.SaveDraft(ctx, p.DraftVersion, p.Active.Revision, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Publish(ctx, p.DraftVersion, p.Active.Revision); err != nil {
		t.Fatal(err)
	}
}
