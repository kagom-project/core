<img src="brand/icon.jpg" alt="Kagom Core" width="144" align="right" />

# Kagom Core

[English (canonical)](README.md) · [エージェントガイド](AGENTS.ja.md)

ブラウザゲームの状態・認証・永続化・独立アドオン実行を担うGoランタイム。操作の効果を検証し確定するのはCoreのみ。

## 構成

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

## 範囲と互換性

CoreはSDKに依存し、公式AddonのGoパッケージには依存しない。現在のDefinitionとCLIデモにはCombat互換の移行コードが残る。個人ゲーム、そのブラウザ画面・素材・メンテナンスUIは含めない。汎用ゲームAPI、汎用定義モデル、Studioは後続作業であり、単独で完全なプレイヤーサーバーを提供する段階ではない。

プレリリース開発中。ソース公開自体はライセンスの許諾を意味しない。ライセンスは未選定。

## 実プロセス結合試験（Linux amd64）

Go、zip、sha256sumを用意して実行する。

```sh
sh scripts/verify-integration.sh
```

固定した公式Combatモジュール（v0.1.0-alpha.1）を独立して取得し、一時ディレクトリに合成テスト用配布物をビルドして、実UDS/gRPC操作、永続化、導入、更新、復旧を検証する。ローカル開発版を明示的に検証する場合のみKAGOM_COMBAT_SOURCEを指定する。個人ゲームのファイルや本番DBは不要。
