# Official addon composition (experimental)

Kagom Core owns identity, actor and game state, authorization, request idempotency, read dependencies, atomic effects and outbox. Addons own domain rules and return plans; a game selects versions, configures rules and presentation. No addon writes a database, invokes another addon's executable or imports another addon's Go implementation. The SDK wire contract remains independent.

## Implemented composition

Protocol 2 manifests may declare an optional exact dependency array:
```json
{"requires":[{"addonId":"inventory","version":"1.0.0"}]}
```
This is a fragment, not a complete manifest. The runtime version is the manifest/Describe version, not a Go module's version. The host explicitly lists packages and grants via `player.OpenSet`. Core validates all manifests and binary hashes, rejects duplicate IDs, bad action namespaces, missing/wrong-version/self/duplicate dependencies and cycles, then starts providers before consumers. Any launch error closes already-started processes. Protocol 1 remains confined to legacy Combat. Each action is routed to its own registered runtime and execution context. There is no automatic installation, capability escalation, nested addon invocation, dynamic dependency shutdown/recovery or cross-addon transaction orchestration in this slice. Dependencies mean startup composition, not access to a provider's internal state. Use one dedicated data directory and drain requests before close.

## Candidate official addon boundaries

| Addon | Responsibility | Required foundation (design, not yet runtime manifest) |
|---|---|---|
| Currency | virtual balance, validated transfers; no public arbitrary mint | Core stats (first slice) |
| Inventory | ownership, stack/instance identity, item access and move plans | generic item/collection operations |
| Equipment | compatible slots, equip/unequip, equipped ownership | Inventory |
| Progression | XP, level thresholds, configurable advancement | Core stats |
| Storage | containers and deposit/withdraw | Inventory |
| Shop | buy/sell price rules; atomic debits/credits plus item move | Currency, Inventory |
| Upgrade | upgrade levels, materials/fees, costs from game rules | Equipment; Inventory/Currency when used |
| Crafting | recipe and material validation, output item | Inventory |
| Exploration | encounters, traversal and configurable rewards | game-selected providers (Combat/rewards optional) |
| Guild | membership, roles and shared identity | generic membership operations |
| Guild War | guild competition rules | Guild; game-selected Combat |
| Battle Royale | tournament/elimination rules | game-selected Combat |
| Raid | cooperative encounters/rewards | game-selected Combat |

An item catalog, currencies, recipes, equipment slots and world/theme choices belong to the game's configuration. Split generic inventory operations from storage/equipment UI and game logic. For item state, design typed collection identifiers, instance ownership/version, stack limits, read and mutation scopes, and atomic multi-resource commits before implementing official Inventory. Do not encode arbitrary item stacks as ad hoc stats or grant raw JSON/SQL write access. Shop and Upgrade should emit a single scoped effect plan for debit+item operation rather than calling public actions sequentially. Optional feature capabilities must be explicit, never hard-coded dependency on unrelated Combat. Progression can use existing typed stats, but rewards need reliable Core-authorized triggers before event-driven use. Future no-code UI components and CLI settings use the same versioned game-definition schema.

## Status

The first independent foundation is Currency's transfer action. The legacy definition still requires transitional energy/health metadata even for other addons; the synthetic fixture uses dummy energy/health and does not impose game combat rules on Currency. Removing that compatibility debt and implementing typed Inventory and richer effects are separate work. The personal game and production saves are not part of this change.

The [item collection model](item-collections.md) review slice now includes an in-memory validator and explicit-transaction SQLite adapter; the owner-only player execution path and new opted-in schema version 6 are connected; cross-owner exchange and migrations of existing models remain pending. Progression independently implements bounded level advancement from authoritative lifetime XP; reward triggers are still pending.
