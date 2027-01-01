<img src="brand/icon.jpg" alt="Kagom Core" width="144" align="right" />

# Kagom Core

[日本語](README.ja.md) · [Agent guide](AGENTS.md)

Authoritative Go runtime for browser-game state, identity, persistence, and independent addon execution. Core alone validates and commits the effects of an action.

## Repository layout

- `player`: experimental server-side Go embedding API (typed addon set).
- `internal/engine`: actor state, request idempotency, effect validation, SQLite and publication.
- `internal/addonmanager`, `internal/execution`: isolated addon admission, runtime and fencing.
- `internal/identity`, `internal/passkey`, `internal/outbox`: identity and delivery components.
- `cmd/core`, `cmd/addon-install`, `cmd/outbox-worker`, `cmd/http-receiver`: existing development tools.
- `testdata`: synthetic protocol test fixtures only.

## Development

Use Go 1.26 or later. Build independently with `GOWORK=off`; a local go.work may be used for editing multiple checkouts.

```sh
export GOWORK=off
go test ./...
go vet ./...
go build ./cmd/...
```

## Embed Core in a game

Import `github.com/kagom-project/core/player` from a separate Go module and pin a reviewed version. On Linux, use `player.Open` with a dedicated data directory, a game definition reader, a verified protocol-v2 addon manifest and explicit host-granted capabilities. The host owns HTTP/UI and must verify identity-provider proofs before calling `CompleteVerifiedLogin`; do not expose that method directly to clients. The engine owns actor creation, visibility, request replay, action validation and commits. Use `State` to obtain the active revision and recovery epoch, then `CreateActor`, `Targets`, `Execute` and `Lookup` with authenticated session tokens. Drain requests before calling `Close`. Run only one Core instance per data directory; keep operational and game databases separate when restoring backups. This alpha API supports explicitly selected typed addons through `OpenSet` and the existing transitional definition, not arbitrary untrusted plugins or a production HTTP authentication implementation. See [addon composition](docs/addon-composition.md).

## Scope and compatibility

Core depends on the SDK, not on official addon Go packages. The current Definition and command-line demonstration still contain transitional combat compatibility. The private game, its browser views, artwork and maintenance UI are deliberately excluded. The experimental player embedding API is available; a clean generic definition model, dynamic addon orchestration and Studio are subsequent work; this is not a complete standalone player server.

Pre-release development; the public source does not imply a license grant. A project license has not yet been selected.

## Real-process integration (Linux amd64)

With Go, zip and sha256sum available, run:

```sh
sh scripts/verify-integration.sh
```

The script independently resolves the pinned official Combat module (v0.1.0-alpha.1), builds synthetic test packages in a temporary directory, and verifies real UDS/gRPC action handling, persistence, installation, upgrades and recovery. Use KAGOM_COMBAT_SOURCE only to test an explicit local checkout. No private game files or live database are needed.

Unique item types can declare up to 16 bounded integer attributes (min, max, initial). Schema 8 stores them with immutable item identities, preserves values on movement and removes them on consumption. An explicit collections.update grant plus itemUpdateAttributes (type to allowed attribute IDs) and maxAttributeDelta bound the total absolute adjustment per plan. Only Core commits, including associated stat and item effects. Catalog changes on an existing game still require a separate migration.
