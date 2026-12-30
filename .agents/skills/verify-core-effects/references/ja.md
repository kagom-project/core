# Kagom Core ワークフロー（日本語訳）

英語のSKILL.mdが正本。

1. リクエスト、能力交渉、AddonのEffectPlan、検証、確定を追う。
2. Actorの所有権、requestIdの冪等性、read-setのバージョン、確定とOutboxの原子性、復旧時の古い実行の排除を維持する。クライアントからのMutationは受理しない。
3. 不正・古い・重複Planのテストを追加する。go test ./...、go vet ./...、go build ./cmd/...を実行する。実プロセス試験には新しいLinux成果物とPOC_ARTIFACTSが必要で、スキップを成功扱いしない。
4. 新しいCoreコードにゲームルールやUIを入れない。既存の開発用Combat定義は互換性負債であり、拡張先ではない。
