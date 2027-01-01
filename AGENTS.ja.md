# Kagom Core エージェントガイド

英語版 [AGENTS.md](AGENTS.md) が正本。

- 先に[README.ja.md](README.ja.md)を読む。ブラウザゲームの状態・認証・永続化・独立アドオン実行を担うGoランタイム。操作の効果を検証し確定するのはCoreのみ。
- CoreはSDKに依存し、公式AddonのGoパッケージには依存しない。現在のDefinitionとCLIデモにはCombat互換の移行コードが残る。個人ゲーム、そのブラウザ画面・素材・メンテナンスUIは含めない。実験的なサーバー側Player APIも同じ検証境界を維持する。汎用定義モデル、複数Addonの統合、Studioは後続作業であり、単独で完全なプレイヤーサーバーを提供する段階ではない。
- 変更を必要な範囲に限定しテストを再現可能にする。`GOWORK=off go test ./...`と`go vet ./...`を実行。ローカルgo.work、ビルド出力、認証情報、個人ゲームのデータや個人環境の詳細をコミットしない。
- SDK依存はバージョン指定し、恒久的なローカルreplaceを使わない。ライブラリ開発では個人ゲーム・本番を変更しない。
- 英語文書を先に更新し、日本語訳を同じ変更で更新する。生成Protobufコードは手編集しない。
- 専門ワークフローは[日本語Skill](.agents/skills/verify-core-effects/references/ja.md)を参照。
