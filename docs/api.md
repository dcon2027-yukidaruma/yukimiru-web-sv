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

成功時は200と`{"status":"ok"}`を返します。400は形式不正（256 KiBを超える場合を含みます）、401は送信トークン不一致、409は再送時の内容不一致、415はContent-Type不正、503はストレージ障害です。

R2設定時は、正規化した計測結果ごとにJSONオブジェクトを保存します。キーは`readings/v1/<source>/<base64url(device_id)>/<逆順UTCマイクロ秒>.json`です。条件付き書き込み（`If-None-Match: *`）により、同一キーの再送による上書きを防ぎます。R2に保存できたときのみ200を返し、その後リアルタイム配信の対象とします。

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

Realtime SFUの設定時は、WebRTC DataChannelで受信した計測結果をブラウザーの表示に反映します。`readings-measured`と`readings-simulation`のチャンネルで種別を分離します。Go APIがSFUへの公開側接続を管理し、ブラウザーはSFUに購読側として接続します。

シグナリングでは以下のPOST APIを順番に使用します。秘密鍵はAPIサーバーに保管します。

| API | リクエスト | レスポンス |
| --- | --- | --- |
| `/api/v1/realtime/session` | `source` | `token`、`sessionDescription`（offer） |
| `/api/v1/realtime/answer` | `token`、`sessionDescription`（answer） | `ok` |
| `/api/v1/realtime/channel` | `token`（WebRTC接続確立後） | `channelId` |

WebRTCのチャンネル確立後、ブラウザーは`ready`を送信します。受信メッセージは最新の計測結果・センサー状態・候補を含むダッシュボード形式のJSONです。`history`は空配列となり、過去の計測結果はダッシュボードAPIから取得します。接続中は10秒間隔の`heartbeat`で配信経路を監視し、再接続時と1分ごとにR2の履歴と同期します。16 KiBを超えるメッセージを受信対象とする場合は`refresh`を送り、ダッシュボードAPIで取得します。

SFUへの接続が確立していない場合、以下のSSEまたは定期取得に切り替わります。

`GET /api/v1/events?device_id=roof-01&source=simulation`はServer-Sent Events（SSE）による更新通知です。ダッシュボードと同様、機器IDとデータ種別を指定します。ブラウザーの`EventSource`で購読できます。

```text
data: refresh

```

最初の接続時、対象機器・データ種別の計測結果が保存されたとき、および1分ごとに上記のメッセージを送ります。画面はこの通知を受けてダッシュボードAPIから最新の情報を取得します。1分ごとの通知により、計測の鮮度や候補日の日付の切り替わりも反映します。接続中は15秒ごとにハートビートのコメントを送ります。切断時は`EventSource`が再接続し、再接続後に送られる最初の通知で最新情報を取得できます。

更新通知はアプリの単一インスタンス内で配信します。前段のプロキシはSSEレスポンスをバッファリングせず、長時間の接続を維持できる構成で運用します。

## 気象予報

`GET /api/v1/weather`は[Open-Meteo Weather Forecast API](https://open-meteo.com/en/docs)から取得した新潟県長岡市周辺（市中心付近、北緯37.45度・東経138.85度）の気象予報を返します。観測機器の正確な位置情報は送信しません。現在の周辺気象（気象モデルの推定値）、進行中の時間帯から24枠の時間別予報、日本時間の当日から7日間の日別予報を取得します。実測・シミュレーションのどちらを表示する場合にも、同じ実際の予報を返します。

| フィールド | 内容 |
| --- | --- |
| `status` | `fresh`（取得済み）、`stale`（前回の予報）、`unavailable`（取得できません） |
| `location` | 予報対象の地域 |
| `provider` / `source_url` | 予報の提供元とURL |
| `fetched_at` | 予報を取得した時刻（RFC 3339）。取得できない場合はnull |
| `current` | 現在の周辺気象の推定値。取得できない場合はnull |
| `hours` | 1時間ごとの予報（最大24件）。取得できない場合は空配列 |
| `later_hours` | `hours` に続く、7日間の予報範囲内の時間別予報（最大144件）。取得できない場合は空配列 |
| `days` | 日別予報の配列。取得できない場合は空配列 |

`current`にはRFC 3339形式のモデル時刻（`time`）、WMO天気コード（`weather_code`）、気温（`temperature_c`、℃）、風速（`wind_speed_m_s`、m/s）、瞬間風速（`wind_gust_m_s`、m/s）が含まれます。

`hours`と`later_hours`の各要素には`time`（日本時間の時間帯の終了時刻、RFC 3339）、`weather_code`、`temperature_c`、`snowfall_cm`（直前1時間の降雪量）、`precipitation_probability_percent`（直前1時間の降水確率）、`wind_gust_m_s`（瞬間風速）が含まれます。気温・天気は終了時点の予測値です。

`days`の各要素には次のフィールドが含まれます。

| フィールド | 内容 |
| --- | --- |
| `date` | 予報の日付（日本時間、`YYYY-MM-DD`） |
| `weather_code` | WMOの天気コード |
| `temperature_min_c` / `temperature_max_c` | 最低・最高気温（℃） |
| `snowfall_cm` | 1日の降雪量の合計（cm） |
| `precipitation_probability_percent` | 時間ごとの降水確率の最大値（%） |
| `wind_gust_max_m_s` | 1日の最大瞬間風速（m/s） |

提供元が欠測とした数値はnullです。降雪量は日ごとに新たに降る雪の予測値であり、屋根の積雪深や積雪荷重は別の計測データです。予報値には不確実性があります。

APIサーバーのメモリに予報を30分間キャッシュします。取得に失敗した場合は、再試行まで1分間待ちます。取得から24時間以内の前回の予報があれば`stale`で返し、過去の日付と終了済みの時間帯を除外します。利用できる予報がない場合は`unavailable`を返します。いずれの状態も200で返します。他のAPIは気象予報の取得が失敗しても利用できます。外部通信のタイムアウトは5秒です。気象予報のデータ形式、日付、単位を検証してから保存します。

予報の出典は[Open-Meteo](https://open-meteo.com/)です。取得したデータを現在・時間別・日別表示用に加工しています。データのライセンスは[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)です。[無料APIの利用条件](https://open-meteo.com/en/terms)に基づき、教育・非商用の試作で利用します。商用で運用する場合は提供元の利用プランを見直してください。

## 除雪候補日の試作ロジック

候補には`date`（日本時間）、`status`、`reason`、`source`、`uncertainty`が含まれます。

最新のシミュレーション計測が10分以内でAM2302の温湿度値が有効な場合、仮定した7日分の気象シナリオに基づく候補を提示します。2日目と5日目を降雪・風が弱い日と仮定し、`candidate`とします。シミュレーション内の判断です。候補の出典は`simulation_forecast`です。

実測データの候補は校正済み屋根雪データが未取得のため`unavailable`（判定できません）となります。取得した実際の予報は気象予報APIに表示用として提供します。シミュレーションもデータが足りない場合は判定できません。この場合の候補の出典は`none`です。気象観測履歴は現段階では連携していません。

将来はこの判断処理を気象予報とDL推論の出力に差し替えます。実際の除雪の安全性や作業可否は保証しません。

Redisにはデータ種別、日本時間の日付、最新値の鮮度、温湿度の有効性に対応する試作候補リストを15分間キャッシュします。計測結果の履歴はR2（未設定の開発環境ではMariaDB）から読み出します。Redisが停止していても候補を計算できます。

## ヘルスチェック

`GET /healthz`は使用している計測ストレージへ疎通できると200を返します。疎通できない場合は503です。R2の疎通確認は成功結果を30秒間キャッシュします。

## テスト

```sh
make fmt-check lint build
make test-unit
make test-integration
make test-e2e
```

結合・E2Eテストには初期マイグレーションを適用したテスト専用MariaDB、Redis、`DATABASE_DSN`、`REDIS_URL`が必要です。E2EテストではHTTPサーバーを起動し、TCPによるリクエストからMariaDBへの保存・Redisの候補キャッシュ・ダッシュボード取得までを確認します。単体テストはメモリ上のデータ層とSQLモックで検証します。各スイートでAPI・モデル・ストレージのパッケージ全体についてGoの文カバレッジ80%以上を検査し、結果は`coverage/`に保存されます。

未取得、部分失敗、全欠測、未校正、範囲の境界、範囲外、古いデータ、再送、内容の競合、不正な入力、ストレージ障害、実測とデモの分離を検証します。気象予報は各スイートでローカルのHTTPサーバーから固定データを取得し、欠測、形式・単位・日付の不正、キャッシュの期限、提供元の障害と回復を検証します。CIから外部予報サービスへ通信しません。

## 監視

`SENTRY_DSN`を設定すると、リクエスト中のストレージ例外、HTTPハンドラーのパニック、および起動・停止時のエラーをSentryに送信します。例外報告にはエラーの型を含め、計測値やリクエスト本文、送信トークンを含めません。Datadog Agentを`DD_AGENT_HOST`で設定すると、DogStatsD経由でHTTPのリクエスト数、応答時間、5xxエラー数を送信します。タグには環境、サービス名、バージョン、ルートなどを含めます。
