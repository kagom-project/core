# Kagom Core agent instructions

English is canonical; [Japanese translation](AGENTS.ja.md).

- Read [README.md](README.md) first. Authoritative Go runtime for browser-game state, identity, persistence, and independent addon execution. Core alone validates and commits the effects of an action.
- Core depends on the SDK, not on official addon Go packages. The current Definition and command-line demonstration still contain transitional combat compatibility. The private game, its browser views, artwork and maintenance UI are deliberately excluded. The experimental server-side player API must preserve the same validation boundary. A clean generic definition model, dynamic addon orchestration and Studio are subsequent work; this is not a complete standalone player server.
- Keep typed addon namespaces isolated, dependency versions exact, host grants explicit; do not add cross-addon calls or game-specific state to Core. See [composition guide](docs/addon-composition.md).
- Keep changes scoped and tests reproducible. Run `GOWORK=off go test ./...` and `go vet ./...`. Do not commit local go.work, build outputs, deployment credentials, private game data, or personal environment details.
- Use versioned SDK dependencies, not permanent local replace directives. Do not alter the private game or live deployment as part of library development.
- Update English docs first and the Japanese translation in the same change. Never hand-edit generated protobuf code.
- For the domain workflow, read [.agents/skills/verify-core-effects/SKILL.md](.agents/skills/verify-core-effects/SKILL.md).
