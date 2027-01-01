# Item collection foundation (experimental)

[日本語](item-collections.ja.md)

## Ownership boundary

The game publishes item types (stackable or unique), collection identifiers, actor eligibility, initial items and capacities. Core owns durable collection and instance identity, typed values, ownership, versions, authorization and commit. Official Inventory owns move/discard/transfer rules and UI declarations. Equipment (slots), Storage (deposit/withdraw), Shop (price), Upgrade (level/rules) and Crafting (recipes) are independent addons; their game-specific policy does not belong in Core.

Collections are scoped by actor ID and collection ID. A stack stores a positive quantity per catalog type (one aggregate entry per type and collection in the first slice). Unique items have immutable globally unique instance IDs and a catalog type; two items of the same type remain distinct. Empty collections still have versions. Capacity limits distinct entries, not visual bag slots. Amounts are bounded by the SDK safe integer range. Core rejects unknown types, duplicate instances, bad quantities and stale versions. It does not interpret swords, recipes or equipment bonuses.

## Implemented review slice

internal/collections has a pure order-independent move-batch validator, directional read/move scopes, capacity/ownership/identity checks and versions. It conserves counts and instance IDs, does not permit using an incoming item as an outgoing debit in the same plan, and updates each changed collection version once. It does not mint, consume, rename or edit item metadata. Trusted actor/collection binding is supplied by the caller.

The SQLite adapter installs tables only on explicitly supplied transactions, bootstraps only an empty ledger, and applies moves within the caller's transaction with a savepoint. Tests exercise persistence, rollback together with synthetic companion stat state, stale writes, and an injected SQL failure. No migration is hooked up to the active Core schema yet. Its complete-ledger loader is for validation experiments, not the final bounded read path. It is not exposed to addons or players.

## Next wire and execution slice (proposal, not yet supported)

- Add backward-compatible protobuf fields without changing existing wire numbers: collection slots, collection read scopes, directional collection move scopes, resolved collection bindings, collection snapshot and MoveItem operation. Keep stack quantity and existing decimal-string JSON conventions. Unique items use stable instance IDs and quantity one.
- Require separately negotiated collections.read and collections.move (and later separately granted create/consume/update). Existing stats-only addons must continue to work unchanged. Do not use the current collection_dependency boolean as a permission grant; it denotes actor collection query dependency behavior.
- Resolve collection slots against the published game definition and authenticated actor bindings, never against raw request keys. Initially owner-only moves; cross-actor transfers need an explicit host policy. Client inputs may identify a valid item/instance and requested quantity; may not supply versions, scopes, effects or a trusted snapshot.
- Expose a bounded typed read returning only the authorized collection and its version. Missing/empty state and reading the same scope twice must preserve dependency semantics. Recheck relevant collection and actor versions, definition revision, session/ownership and runtime fencing under the existing Core commit transaction.
- Atomically apply a mixed plan of stat adjustments and item mutations with request idempotency and outbox writes. Any invalid operation rolls back the entire plan. Add explicit migrations and publication compatibility checks, a filtered owner view, and real process/restart/replay tests before calling Inventory runnable.
- Use Core-owned instance-ID allocation on future item creation. Metadata updates (upgrade levels or variant state), consumption and grants are separate typed operations with distinct capabilities, bounds, and explicit server-authorized triggers. They cannot be simulated with arbitrary stat names or raw JSON writes.

## Dependency order

1. Inventory: scoped movement, item identity and durable storage.
2. Storage and Equipment: collection rules; Equipment also needs instance/slot constraints and bonuses.
3. Shop, Upgrade, Crafting: mixed item and currency plans; explicit consume/create/update operations.
4. Exploration and event rewards: authorized triggers, then add selected feature dependencies.

Currency and Progression operate on scoped stats independently of item collections. Progression can calculate levels but does not grant XP. Combat remains independent unless a game's explicit composition chooses equipment or progression effects. No production data or private game content is involved.

## Owner-only runtime slice

The Core player embedding API now connects the item model to the additive SDK review revision. A configured game opts into item state with itemCollections (types: kind/maxStack; actorCollections: collection templates by actor type), and declares collectionBindings on a registered action. Owner-visible collections are explicitly listed in ownerCollections. New configured item games create schema version 6 and initialize collections and random Core-generated instance IDs atomically with actors. Existing stat-only configured games stay on schema 5; a mismatch or any published change to an existing item model is rejected instead of migrating or resetting saves.

The collections.read and collections.move grants are separately negotiated. The scoped core.collection.get query accepts actorBinding and collectionSlot only, returns a versioned snapshot with authoritative entry/stack limits, and does not expose other owners. The query uses only the authenticated actor's item rows. Player Get/State return only explicitly owner-visible collections; Targets and public Get omit them. Core commit checks item read dependencies even on rejections, fences process/revision/identity, and commits authorized item moves, stat adjustments, request result and outbox in one SQLite transaction. The mixed plan test rejects foreign, overdraw and unread moves without changing the accompanying stat.

This supersedes the unconnected scope above for the owner-only player path. Cross-owner exchanges, dynamic catalog migrations, item create/consume/update, reward triggers and no-code presentation declarations remain pending. The stat-only legacy CLI/HTTP path is unchanged.

## Scoped creation and consumption

The additive wire contract now supports collections.create and collections.consume as separate capabilities, scoped to resolved owner collections. The game publishes itemEffectTypes (at most 64 known catalog types) and maxItemQuantity (positive canonical decimal string, bounded per plan independently for creation and consumption). Core returns only permitted type descriptors and authoritative limits with the scoped snapshot. CreateItem requests a catalog type and quantity, never a unique ID; for a unique item quantity is one and only Core allocates the ID. ConsumeItem references a stack type or the exact owned instance. A received or created item cannot fund an outgoing effect in the same plan. Core checks original available quantity, type, directional/operation grant, allowlist, versions and final capacity.

Schema 7 reserves every allocated instance identity in an immutable history table, including consumed identities; schema 6 upgrades by recording existing instances (consumption was not available in schema 6). New opted-in games start at 7; legacy stat-only games stay on 5. Creation/consumption, move and stat effects use the same request transaction, with rollback on any invalid effect. Item metadata updates, upgrades, crafting recipe rules and dynamic published model changes remain pending. Shop is an independent addon that maps game prices to these authorized effects; Core has no price or shop-specific rules.
