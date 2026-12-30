package passkey

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	wa "github.com/go-webauthn/webauthn/webauthn"
	"github.com/kagom-project/core/internal/identity"
)

// Benchmark only anchor/journal work on synthetic records; WebAuthn crypto/edge
// and actual traffic are excluded. Setup is not timed and no real users exist.
func BenchmarkCredentialAnchorReconcile(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("users=%d", n), func(b *testing.B) {
			ctx := context.Background()
			d := b.TempDir()
			ids, e := identity.Open(ctx, filepath.Join(d, "core.db"))
			if e != nil {
				b.Fatal(e)
			}
			defer ids.Close()
			a, e := Open(ctx, filepath.Join(d, "auth.db"), filepath.Join(d, "anchor", "live.json"), origin, ids, false)
			if e != nil {
				b.Fatal(e)
			}
			defer a.Close()
			b.StopTimer()
			for i := 0; i < n; i++ {
				sub := secret(32)
				id, e := ids.ReserveVerifiedAccount(ctx, a.Issuer(), sub)
				if e != nil {
					b.Fatal(e)
				}
				credential := wa.Credential{ID: []byte(secret(32)), PublicKey: []byte("synthetic-public-key")}
				blob, _ := json.Marshal(credential)
				backup := hash(secret(32))
				if _, e = a.db.ExecContext(ctx, "INSERT INTO users(subject,account_id,name,credential,credential_id,recovery_hash) VALUES(?,?,?,?,?,?)", sub, id, "fixture", blob, credential.ID, backup); e != nil {
					b.Fatal(e)
				}
				if i%10 == 0 {
					op := secret(32)
					seq := time.Now().UnixNano()
					if e = ids.PrepareChange(ctx, op, a.Issuer(), sub, "recovery.use", seq); e != nil {
						b.Fatal(e)
					}
					if e = ids.FinishChange(ctx, op, a.Issuer(), sub, false); e != nil {
						b.Fatal(e)
					}
					if _, e = a.db.ExecContext(ctx, "INSERT INTO recovery_history VALUES(?,?,?,'completed','recovery.use')", op, sub, seq); e != nil {
						b.Fatal(e)
					}
				}
			}
			digest, e := a.digest(ctx)
			if e != nil {
				b.Fatal(e)
			}
			if e = a.writeAnchor(anchorState{Current: digest}); e != nil {
				b.Fatal(e)
			}
			b.StartTimer()
			for i := 0; i < b.N; i++ {
				// Measure one real anchored record mutation + full reconciliation, holding
				// the number of accounts/history constant. Synthetic name changed only to
				// exercise the same state digest write, not a production name-change feature.
				r, e := a.records(ctx)
				if e != nil {
					b.Fatal(e)
				}
				record := r[0]
				record.Name = secret(8)
				// The known fixture uses the same journal protocol kind to measure a single
				// terminal recovery and adds one history row.
				u, e := a.get(ctx, "subject", record.Subject)
				if e != nil {
					b.Fatal(e)
				}
				op := secret(32)
				seq := time.Now().UnixNano()
				if e = a.claimRecovery(ctx, u.Subject, u.RecoveryHash, op, seq); e != nil {
					b.Fatal(e)
				}
				if e = ids.PrepareChange(ctx, op, a.Issuer(), u.Subject, "recovery.use", seq); e != nil {
					b.Fatal(e)
				}
				record.Name = u.Name
				record.RecoveryHash = hash(secret(32))
				if e = a.beginAnchor(ctx, op, "recover", record); e != nil {
					b.Fatal(e)
				}
				if e = a.mutateRecovery(ctx, u, op, seq, "recovery.use", u.Credential, u.Stored, record.RecoveryHash); e != nil {
					b.Fatal(e)
				}
				if e = a.reconcile(ctx); e != nil {
					b.Fatal(e)
				}
			}
		})
	}
}
