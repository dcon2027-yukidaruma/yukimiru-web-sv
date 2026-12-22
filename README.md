# ユキミル Web API

屋根雪センサーのデータをRaspberry Piから受け取り、Webフロントエンドに配信するバックエンドです。

## ローカルで起動する

DockerとDocker Compose v2を用意します。

```bash
docker compose up --build --wait
curl http://127.0.0.1:8080/healthz
```

Traefikがローカルのポート8080でリクエストを受け付けます。MariaDBとRedisへはCompose内のサービスが接続します。MariaDBの初期スキーマはAtlasで適用します。

データ収集、再生、Web表示までを一括で起動するには[デモ手順](docs/demo.md)を参照してください。実測とシミュレーションを区別して保存します。

停止するには以下のコマンドを実行します。MariaDBのデータはボリュームに保持されます。

```bash
docker compose down
```

## ドキュメント

- [デモの起動・実機への切り替え](docs/demo.md)
- [API・データ形式・判定ロジック](docs/api.md)
- [Ansible・Traefik・本番運用](docs/production.md)
- [実測データの更新監視と通知への対応](docs/monitoring.md)
- [Atlasによるスキーマ管理](docs/database.md)

## テスト

Go 1.27.5以降を用意します。`make fmt-check lint build test-unit`を実行して、整形・静的解析・ビルド・単体テストを確認できます。

結合テストとE2Eテストは専用のMariaDB、RedisおよびAtlasで適用済みのスキーマを使用します。CIではそれぞれ別のデータベースを用意し、全てのテスト群でステートメントカバレッジ80%以上を必須にしています。

## ライセンス

[LICENSE](LICENSE)を参照してください。
