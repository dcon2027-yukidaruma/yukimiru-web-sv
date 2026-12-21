# データAPI

ベースURLは本番では`https://api.yukimiru.iy0306.com`です。ローカル開発では起動時に指定したURLを使います。JSONのフィールド名は`snake_case`を使います。

## 計測結果の送信

`POST /api/v1/readings`に計測結果を送信します。リクエストのContent-Typeは`application/json`です。利用者向け画面はログイン不要です。サーバーに`INGEST_TOKEN`を設定した場合、データ送信元は`Authorization: Bearer <token>`を指定します。

```json
{
  "device_id": "roof-01",
  "source": "simulation",
  "observed_at": "2026-12-21T01:00:00Z",
  "readings": {
    "am2302": {
      "status": "ok",
      "values": {"temperature_c": -2.0, "humidity_percent": 80}
    },
    "hx711_10kg": {
      "status": "ok",
      "values": {"counts": -50}
    },
    "ds18b20": {
      "status": "disconnected",
      "error": "1-Wire device unavailable"
    }
  }
}
```

- `device_id`はASCII英数字と`._-`からなる1～64文字です。
- `source`は実測の`measured`または実機エミュレーター・再生用の`simulation`です。
- `observed_at`はRFC 3339形式の採取時刻です。UTCのマイクロ秒精度で保存します。2000年以前と現在より5分を超えて未来の値を拒否します。
- `readings`は既存の`yukimiru read --json`のセンサー別計測結果です。全欠測は空オブジェクトで表せます。
- センサー状態は`ok`、`read_error`、`disconnected`、`not_connected`、`miswired`、`wiring_error`、`uncalibrated`、`missing`を受け付けます。失敗時の`values`は破棄します。既知のセンサーの`ok`の値に範囲外・欠測があれば`read_error`として記録します。
- 送信時刻・機器ID・データ種別が同じデータの再送は冪等です。同じ識別子で異なる値を送ると409を返します。

成功時は200と`{"status":"ok"}`を返します。400は形式不正（256 KiBを超える場合を含みます）、401は送信トークン不一致、409は再送時の内容不一致、415はContent-Type不正、503はデータベース障害です。

## ダッシュボード

`GET /api/v1/dashboard?device_id=roof-01&source=simulation`は、機器・データ種別ごとに最大1,000件の履歴（古い順）と最新計測結果を返します。クエリを省略すると`roof-01`の`simulation`を取得します。

| フィールド | 内容 |
| --- | --- |
| `device_id` | 機器ID |
| `source` | 計測のデータ種別 |
| `latest` | 最新計測結果。未取得の場合はJSONのnull |
| `history` | 履歴。未取得の場合は空配列 |
| `stale` | 未取得、または最後の計測から10分を超えた状態 |
| `sensor_states` | 7種類のセンサーごとの現在の状態 |
| `candidates` | 日本時間の当日から7日分の除雪候補 |

`sensor_states`は`ok`、`uncalibrated`、`not_connected`、`read_error`、`missing`のいずれかです。HX711のcounts、ADS1115の電圧・counts、超音波の距離は未校正です。積雪荷重や積雪深への変換には校正が必要です。欠測時に過去の値を最新値に差し替える処理はありません。

## ダッシュボードの自動更新

`GET /api/v1/events?device_id=roof-01&source=simulation`はServer-Sent Events（SSE）による更新通知です。ダッシュボードと同様、機器IDとデータ種別を指定します。ブラウザーの`EventSource`で購読できます。

```text
data: refresh

```

最初の接続時、対象機器・データ種別の計測結果が保存されたとき、および1分ごとに上記のメッセージを送ります。画面はこの通知を受けてダッシュボードAPIから最新の情報を取得します。1分ごとの通知により、計測の鮮度や候補日の日付の切り替わりも反映します。接続中は15秒ごとにハートビートのコメントを送ります。切断時は`EventSource`が再接続し、再接続後に送られる最初の通知で最新情報を取得できます。

更新通知はアプリの単一インスタンス内で配信します。前段のプロキシはSSEレスポンスをバッファリングせず、長時間の接続を維持できる構成で運用します。

## 除雪候補日の試作ロジック

候補には`date`（日本時間）、`status`、`reason`、`source`、`uncertainty`が含まれます。

最新のシミュレーション計測が10分以内でAM2302の温湿度値が有効な場合、仮定した7日分の気象シナリオに基づく候補を提示します。2日目と5日目を降雪・風が弱い日と仮定し、`candidate`とします。シミュレーション内の判断です。候補の出典は`simulation_forecast`です。

実測データの候補は、校正済み屋根雪データと実際の気象予報が未連携のため`unavailable`（判定できません）となります。シミュレーションもデータが足りない場合は同様です。この場合の出典は`none`です。気象庁などの過去観測や将来予報は、現段階では連携していません。

将来はこの判断処理を気象予報とDL推論の出力に差し替えます。実際の除雪の安全性や作業可否は保証しません。

Redisにはデータ種別、日本時間の日付、最新値の鮮度、温湿度の有効性に対応する試作候補リストを15分間キャッシュします。計測結果自体は毎回MariaDBから読み出します。Redisが停止していても候補を計算できます。

## ヘルスチェック

`GET /healthz`はMariaDBへ疎通できると200を返します。疎通できない場合は503です。

## テスト

```sh
make fmt-check lint build
make test-unit
make test-integration
make test-e2e
```

結合・E2Eテストには初期マイグレーションを適用したテスト専用MariaDB、Redis、`DATABASE_DSN`、`REDIS_URL`が必要です。E2EテストではHTTPサーバーを起動し、TCPによるリクエストからMariaDBへの保存・Redisの候補キャッシュ・ダッシュボード取得までを確認します。単体テストはメモリ上のデータ層とSQLモックで検証します。各スイートでAPI・モデル・ストレージのパッケージ全体についてGoの文カバレッジ80%以上を検査し、結果は`coverage/`に保存されます。

未取得、部分失敗、全欠測、未校正、範囲の境界、範囲外、古いデータ、再送、内容の競合、不正な入力、ストレージ障害、実測とデモの分離を検証します。

## 監視

`SENTRY_DSN`を設定すると、リクエスト中のストレージ例外、HTTPハンドラーのパニック、および起動・停止時のエラーをSentryに送信します。例外報告にはエラーの型を含め、計測値やリクエスト本文、送信トークンを含めません。Datadog Agentを`DD_AGENT_HOST`で設定すると、DogStatsD経由でHTTPのリクエスト数、応答時間、5xxエラー数を送信します。タグには環境、サービス名、バージョン、ルートなどを含めます。
