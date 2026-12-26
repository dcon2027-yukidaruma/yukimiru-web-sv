# 除雪候補サービスの本番運用

Python サービスは除雪候補と試作の落雪確率を扱います。本番 VM の Docker ネットワーク `yukimiru_edge` で `http://snowfall-prediction:8080` を提供し、ブラウザーは既存の Go API を使用します。Python コンテナーのポートはホストに公開されません。

PR と `main` の CI で整形、lint、テスト、イメージを検証します。`main` の検証後、GitHub Actions は `ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv:snowfall-prediction-<commit>` を公開し、現在の `main` と有効な組織メンバーを確認してから `snowfall-prediction-production` へ昇格します。既存の `production` タグは Go API の配備に使います。

## 初回配備

1. GitHub Actions の `promote` が成功したことを確認します。
2. マージ済みのコミットの `deploy/snowfall-prediction/` を本番 VM の一時ディレクトリへ転送し、`sudo -n bash install.sh` を実行します。
3. インストーラーは推論イメージを取得し、応答を確認してから推論コンテナーを起動します。API のリリースロック下で `/opt/yukimiru/compose.yaml` の `api` 共通設定に接続先を追加します。次回の通常 Go リリースで新しいスロットに接続先が入ります。既に同じ Go ダイジェストが稼働中の場合は、通常の手順でそのダイジェストを再配備します。
4. 推論サービスと Go API のデプロイログを確認し、Web のデモモードで試作の推論結果、実測モードで利用可否の説明を確認します。

```bash
sudo systemctl status yukimiru-snowfall-{release,archive}.timer
sudo journalctl -u yukimiru-snowfall-release.service -n 30
sudo journalctl -u yukimiru-release.service -n 30
```

## 更新と切り戻し

リリースタイマーが2分ごとに `snowfall-prediction-production` を照合し、イメージの用途・コミット情報と `/healthz` を確認します。候補の起動と Docker ネットワーク内での応答を確認してから、旧コンテナーを停止します。候補の検証に失敗した場合は候補コンテナーを削除し、稼働中のコンテナーとイメージを保持します。

以前のイメージを再配備するときは、リリースタイマーを止めてから既知のダイジェストを指定します。タイマーを再開すると昇格済みのイメージへ更新されます。

```bash
sudo systemctl stop yukimiru-snowfall-release.timer
sudo /usr/local/sbin/yukimiru-snowfall deploy sha256:IMAGE_DIGEST
```

## 気象予報の保管

別のタイマーが5分ごとに、既存 API が返す気象予報のスナップショットを `/var/lib/yukimiru-snowfall-archive/weather.sqlite3` に保管します。推論サービスと別のコンテナーで実行し、直前に確認済みのイメージを使用します。

```bash
sudo systemctl start yukimiru-snowfall-archive.service
sudo journalctl -u yukimiru-snowfall-archive.service -n 30
```
