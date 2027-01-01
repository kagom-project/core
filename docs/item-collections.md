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
