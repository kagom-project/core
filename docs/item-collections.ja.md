# アイテムコレクション基盤（実験的alpha）

[English](item-collections.md)

ゲーム側はカタログ型、アクターの条件、コレクションID、初期内容と容量を公開する。永続ID、認可、バージョン、原子的な確定はCoreが担う。Inventory、Equipment、Shop、Crafting、Upgradeは独立Addonとして型付き効果を返し、ゲーム固有ルールはCoreに置かない。

## 所有者内で対応するモデル

itemCollectionsで対応を明示する。typesでスタック/固有型を、actorCollectionsでアクター種別ごとのコレクションを定義する。ownerCollectionsで本人に見せる範囲を明示する。スタックは種類・コレクションごとに正の数量を一つ保持し、固有品は同型でもCoreが発行する不変の個体IDを持つ。容量はエントリー数で、空のコレクションもバージョンを持つ。数量は正規形10進文字列とSDKの安全な整数範囲に従う。

Coreのplayer APIとSDK v0.1.0-alpha.2を使う。操作はcollectionBindingsと独立したcollections.read、collections.move、collections.create、collections.consume、collections.updateの各スコープを宣言する。実際のアクター・コレクションIDは認証済み操作元と公開設定から解決する。core.collection.getはactorBinding、collectionSlotだけを受け付け、本人の許可範囲だけを返す。他人向けGetとTargetsではコレクションを公開せず、本人のGet/StateにはownerCollectionsだけを返す。

- MoveItem：型または個体ID、正の数量、方向の許可が必要。
- CreateItem：カタログ型と数量を指定する。固有品は数量1のみ、IDはCoreだけが発行する。
- ConsumeItem：スタックまたは所有する固有個体を指定する。
- AdjustInstanceAttribute：移動・消費されていない元の固有個体が対象。最大16個の範囲付き整数属性（min、max、initial）を定義できる。ゲームがitemUpdateAttributes（型ごとの許可属性）とmaxAttributeDelta（絶対変化量の合計上限）を公開する。
- itemEffectTypes（登録済み型、最大64件）、maxItemQuantity（生成・消費を個別集計する上限）をゲームが公開する。

Coreは拒否結果でも読取バージョン、アクター、設定リビジョン、本人認証、ランタイムの世代を再検証する。スコープ、数量、許可リスト、最終容量、不変ID、元の残量を確認する。同じ計画内で受け取ったり生成したりした品を移動・消費の原資にはできない。数値・品の効果、リクエスト結果、outboxは同じSQLiteトランザクションで確定し、不正なら全体をロールバックする。同じリクエストの再送は同じ結果を返す。

## 永続化と互換性

新規アイテム対応ゲームはSQLiteスキーマ8を使用する。消費済みIDは履歴に保持し再利用しない。属性は移動時に維持し、消費時は破棄する。以前の実験的スキーマ6/7からは明示したマイグレーションで8へ更新する。数値ステータスのみの既存ゲームは5のまま。公開済みアイテムモデルが不一致ならセーブを初期化せず拒否し、既存モデル変更には別途移行計画が必要。

## 今後の範囲

所有者間交換、動的カタログ移行、報酬トリガー、XP報酬、装備による戦闘補正、ノーコード表示宣言は別課題。CurrencyとProgressionは独立した数値Addonであり、Progressionは既存XPからレベルを計算するだけでXPは付与しない。Combatも独立している。旧CLI/HTTPの数値経路は変更していない。alphaの接続契約であり、本番認証やデータ移行の方針を定めるものではない。
