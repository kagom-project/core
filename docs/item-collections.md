# Item collection foundation (experimental alpha)

[日本語](item-collections.ja.md)

The game publishes catalog types, actor eligibility, collection identifiers, initial contents and capacities. Core alone owns durable identity, authorization, versions and atomic commits. Independent Inventory, Equipment, Shop, Crafting and Upgrade addons return typed effects; their domain rules do not belong in Core.

## Supported owner-only model

A game opts in through itemCollections: types describe stackable or unique items and actorCollections describes named collection templates per actor type. Public actor policies explicitly list ownerCollections. A stack is one positive quantity per type/collection; unique items have immutable globally unique Core-generated IDs, even when several share a type. Collection capacities count entries. Empty collections still have versions. Amounts use canonical decimal strings and the SDK's safe integer bound.

Use the Core player API with SDK v0.1.0-alpha.2. An action declares resolved collectionBindings and separate collections.read, collections.move, collections.create, collections.consume and collections.update scopes. The authenticated source and published definition determine actual actor/collection IDs. Only the owner's scoped collection can be read through core.collection.get (actorBinding and collectionSlot). Other owners' collection data is never projected by public Get or Targets; owner Get/State includes only ownerCollections.

- MoveItem uses type or exact instance ID, positive quantity and directional scope.
- CreateItem uses catalog type and quantity; unique quantity is one and only Core allocates IDs.
- ConsumeItem references a stack or an exact owned instance.
- AdjustInstanceAttribute targets an original, unmoved, unconsumed instance. A unique type can define up to 16 bounded integer attributes (min, max, initial). The game publishes itemUpdateAttributes (type to attribute IDs) and maxAttributeDelta (total absolute change bound).
- The game publishes itemEffectTypes (at most 64 known types) and maxItemQuantity (separate plan bounds for creation and consumption).

Core rechecks item and actor versions, revision, identity and runtime fencing, even for rejected results. It validates scope, quantities, allowlists, final capacities, immutable identities and original balances. Incoming/created items cannot fund outgoing moves or consumes in the same plan. All stat/item effects, request result and outbox commit in one SQLite transaction; invalid plans roll back. Request replay returns the same committed result, not another mutation.

## Persistence and compatibility

New opted-in games use SQLite schema 8. Instance history prevents reuse of consumed identities; attributes stay with instances through movement and are removed on consumption. Earlier experimental schema 6/7 is upgraded to 8 using explicitly versioned migration; stat-only configured games remain on schema 5. A mismatched published item model is rejected rather than resetting saves. Changing a game's existing item model requires a separate data migration plan.

## Remaining boundaries

Cross-owner exchange, dynamic catalog migration, reward triggers, automatic XP awards, equipment combat modifiers and no-code presentation declarations remain separate future work. Currency and Progression are independent typed stat addons, and Progression calculates level from existing XP, not XP rewards. Combat remains independent. The legacy CLI/HTTP stat path is unchanged. This is an alpha integration boundary, not a production authentication or migration policy.
