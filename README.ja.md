<img src="brand/icon.jpg" alt="Kagom Core" width="144" align="right" />

# Kagom Core

[English (canonical)](README.md) · [エージェントガイド](AGENTS.ja.md)

ブラウザゲームの状態・認証・永続化・独立アドオン実行を担うGoランタイム。操作の効果を検証し確定するのはCoreのみ。

## 構成

- `player`：実験的なサーバー側Go組み込みAPI（型付きAddon構成）。
- `internal/engine`：Actor状態、冪等性、効果検証、SQLite、公開処理。
- `internal/addonmanager`、`internal/execution`：独立アドオン導入、実行、古い実行結果の拒否。
- `internal/identity`、`internal/passkey`、`internal/outbox`：認証と配信。
- `cmd/core`、`cmd/addon-install`、`cmd/outbox-worker`、`cmd/http-receiver`：既存開発ツール。
- `testdata`：合成した通信検証用設定のみ。

## 開発

Go 1.26以上。単体のビルドは`GOWORK=off`で確認する。複数リポジトリの開発時はローカルのgo.workを利用できる。

```sh
export GOWORK=off
go test ./...
go vet ./...
go build ./cmd/...
```

## ゲームへのCoreの組み込み

別のGoモジュールから `github.com/kagom-project/core/player` をインポートし、確認済みのバージョンに固定する。Linuxで `player.Open` に専用データディレクトリ、ゲーム定義Reader、検証済みプロトコルv2のAddonマニフェスト、ホストが明示的に許可する権限を渡す。HTTP/UIはゲーム側の責務で、`CompleteVerifiedLogin` の前にホストがIdPの証明を検証すること（ブラウザへ直接公開しない）。Actor作成・公開範囲・リクエスト再送・Action検証・確定はCoreが担当する。`State` で有効リビジョンと復旧epochを取得し、認証済みセッショントークンで `CreateActor`、`Targets`、`Execute`、`Lookup` を呼ぶ。リクエストが完了してから `Close` する。同じデータディレクトリで複数Coreを稼働させない。バックアップ復元時も運用DBとゲームDBを分離する。このα APIは型付きAddon構成と既存の移行期定義に対応し、任意の信頼できないプラグインや本番HTTP認証を提供するものではない。

ゲーム側の明示的なAddon構成は `OpenSet` を利用する。[公式Addonの構成](docs/addon-composition.ja.md)を参照。

## 範囲と互換性

CoreはSDKに依存し、公式AddonのGoパッケージには依存しない。現在のDefinitionとCLIデモにはCombat互換の移行コードが残る。個人ゲーム、そのブラウザ画面・素材・メンテナンスUIは含めない。実験的なPlayer組み込みAPIを提供する。汎用定義モデル、動的Addon調停、Studioは後続作業であり、単独で完全なプレイヤーサーバーを提供する段階ではない。

プレリリース開発中。ソース公開自体はライセンスの許諾を意味しない。ライセンスは未選定。

## 実プロセス結合試験（Linux amd64）

Go、zip、sha256sumを用意して実行する。

```sh
sh scripts/verify-integration.sh
```

固定した公式Combatモジュール（v0.1.0-alpha.1）を独立して取得し、一時ディレクトリに合成テスト用配布物をビルドして、実UDS/gRPC操作、永続化、導入、更新、復旧を検証する。ローカル開発版を明示的に検証する場合のみKAGOM_COMBAT_SOURCEを指定する。個人ゲームのファイルや本番DBは不要。

固有アイテム型に最大16個の整数属性（min、max、initial）を定義できる。DBスキーマ8では個体IDに属性を保持し、移動時に維持、消費時に破棄する。collections.update権限、itemUpdateAttributes（型ごとの許可属性）、maxAttributeDelta（計画内の絶対変化量合計）で制限する。通貨・素材を含む確定はCoreのみが行う。既存ゲームの型定義変更には別途移行が必要。
