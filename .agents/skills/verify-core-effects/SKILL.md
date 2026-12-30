---
name: verify-core-effects
description: Change and verify Core authoritative action processing, persistence, addon admission and execution fencing.
---

# Kagom Core workflow

1. Trace request, negotiated capabilities, addon EffectPlan, validation and commit.
2. Maintain actor ownership, request-ID idempotency, read-set versions, commit/outbox atomicity and recovery fencing. Never accept client-supplied mutations.
3. Add tests for invalid/stale/duplicate plans as applicable. Run go test ./...; go vet ./...; go build ./cmd/.... Real-process tests require fresh Linux artifacts and POC_ARTIFACTS; do not mistake skipped tests for integration success.
4. Keep game rules/UI out of new Core code. Existing development combat definitions are compatibility debt, not a new extension point.

Japanese translation: [references/ja.md](references/ja.md).
