# 公式Addonの構成（実験段階）

Kagom Coreが認証、状態、権限、リクエスト再送、読み取り依存、EffectPlanの検証・原子的確定とOutboxを担当する。Addonはドメインルールと計画を担当し、ゲーム側がバージョン、ルール、表示を選ぶ。AddonはDBへ直接書き込まず、他Addonの実行ファイルやGo実装を直接呼ばない。SDKは独立した通信契約を維持する。

## 実装済みの組み合わせ

プロトコル2マニフェストでは任意の厳密バージョン依存を宣言できる。
```json
{"requires":[{"addonId":"inventory","version":"1.0.0"}]}
```
これは完全なマニフェストではなく断片。バージョンはGo Moduleのタグではなくマニフェスト/Describeの実行時バージョン。ホストが `player.OpenSet` にパッケージと権限を明示する。Coreは起動前に各マニフェスト・実行ファイルハッシュを検証し、ID重複・名前空間不一致・依存欠落・バージョン不一致・自己依存・重複・循環を拒否し、供給側から起動する。途中失敗時は起動済みプロセスを終了。プロトコル1は従来のCombat限定。Actionはその登録元Addonの実行コンテキストへ送る。自動インストール・権限昇格・Addon間の入れ子呼び出し・動的な依存停止/復旧・Addon横断トランザクションの調停は未実装。依存は起動時の構成条件であり、供給Addonの内部状態を読む権限ではない。専用データディレクトリを利用し、終了前に処理中のリクエストを完了させる。

## 公式Addonの分割案

| Addon | 責務 | 前提（設計案、実行時マニフェスト未確定） |
|---|---|---|
| Currency | 仮想通貨・検証付き移転。任意発行なし | Coreの数値Stat（最初の実装） |
| Inventory | 所有権・スタック/個体識別・アイテム操作 | 汎用アイテム/コレクション操作 |
| Equipment | 装備枠・装着解除・装備中の所有権 | Inventory |
| Progression | 経験値・レベル・成長条件 | Coreの数値Stat |
| Storage | 倉庫・入出庫 | Inventory |
| Shop | 売買価格・通貨とアイテムの原子的確定 | Currency、Inventory |
| Upgrade | 強化レベル、素材・費用 | Equipment、必要に応じInventory/Currency |
| Crafting | レシピ、消費素材、生成品 | Inventory |
| Exploration | 探索、遭遇、報酬 | ゲームが選ぶAddon（Combat等は任意） |
| Guild | 所属、役割、共有ID | 汎用メンバーシップ操作 |
| Guild War | ギルド対抗ルール | Guild、選択したCombat |
| Battle Royale | 勝ち抜き・脱落ルール | 選択したCombat |
| Raid | 協力戦・報酬 | 選択したCombat |

アイテム定義、通貨種、レシピ、装備枠、世界観はゲーム設定に置く。Inventoryは倉庫・装備画面や固有ゲームルールと分離する。公式Inventoryの実装前に型付きコレクションID、個体所有・バージョン、スタック上限、Read/Mutation範囲、複数資源の一括確定を設計する。アイテムを場当たり的なStatとして表現したり任意JSON/SQL書き込み権限を渡したりしない。Shop・Upgradeは通貨消費とアイテム操作を一つの権限限定EffectPlanにまとめ、公開Actionを順に呼ぶ形にしない。任意機能は明示的なCapabilityにし、無関係なCombatへの固定依存を避ける。Progressionは既存Statを利用できるがイベント駆動の報酬にはCoreが承認したTriggerが必要。将来のノーコード部品とCLI設定は同じバージョン付きゲーム定義を使う。

## 進捗

最初の独立した前提AddonはCurrencyの移転Action。現状の旧Definitionにはenergy/health互換メタデータが必要なため合成テスト定義にはダミー値を置くがCurrencyに戦闘ルールは入れない。この移行負債の解消、型付きInventoryやEffectの拡張は後続。個人ゲームや本番セーブは変更しない。

[アイテムコレクション基盤](item-collections.ja.md) のレビュー実装に、検証モデルと明示トランザクションのSQLiteアダプターを追加した。所有者内の通信契約・新規ゲームのスキーマ6・Core実行経路に接続済み。他者間の移動と既存モデル移行は未対応。Progressionは累積経験値から上限付きでレベルを算出する独立Addonであり、報酬トリガーは未対応。
