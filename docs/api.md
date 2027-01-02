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

トップ画面では`GET /api/v1/dashboard?device_id=roof-01&source=simulation&history=0`を使います。`history=0`を指定すると、採取時刻が最も新しい計測を最大1件だけ読み出し、`history`には空配列を返します。最新値・鮮度・センサー状態・候補の判定は履歴を取得する場合と同じです。

| フィールド | 内容 |
| --- | --- |
| `device_id` | 機器ID |
| `source` | 計測のデータ種別 |
| `latest` | 最新計測結果。未取得の場合はJSONのnull |
| `server_time` | 鮮度判定に使ったサーバー時刻（UTC）。配信時も同じ基準を使用します。 |
| `history` | 履歴。未取得の場合や`history=0`の指定時は空配列 |
| `stale` | 未取得、または最後の計測から10分を超えた状態 |
| `sensor_states` | 7種類のセンサーごとの現在の状態 |
| `candidates` | 日本時間の当日から7日分の除雪候補 |

`sensor_states`は`ok`、`uncalibrated`、`not_connected`、`read_error`、`missing`のいずれかです。HX711のcounts、ADS1115の電圧・counts、超音波の距離は未校正です。積雪荷重や積雪深への変換には校正が必要です。欠測時に過去の値を最新値に差し替える処理はありません。

## ダッシュボードの自動更新

Realtime SFUの設定時は、WebRTC DataChannelで受信した計測結果をブラウザーの表示に反映します。機器IDと種別の組ごとにチャンネルを分け、通常のJSONと再取得を促す`refresh`を同じ宛先に送ります。Go APIがSFUへの公開側接続を管理し、ブラウザーはSFUに購読側として接続します。

シグナリングでは以下のPOST APIを順番に使用します。秘密鍵はAPIサーバーに保管します。

| API | リクエスト | レスポンス |
| --- | --- | --- |
| `/api/v1/realtime/session` | `source`、`device_id`（省略時は`roof-01`） | `token`、`sessionDescription`（offer） |
| `/api/v1/realtime/answer` | `token`、`sessionDescription`（answer） | `ok` |
| `/api/v1/realtime/channel` | `token`（WebRTC接続確立後） | `channelId`、`channelName` |
| `/api/v1/realtime/cancel` | `token`（接続中止時） | `ok` |

シグナリングの有効期間は`session`の受付から45秒間です。`answer`と`channel`は順番に1回ずつ実行します。順序違い、期限切れ、重複使用は400を返します。処理中に接続先が停止した場合は、新しい`session`から再接続できます。

独立したリアルタイム配信サービス1台では既定の`REALTIME_SIGNALING_STORE=memory`を使用します。配信サービス自体を複数台へ振り分けるときは全配信サービスで`REALTIME_SIGNALING_STORE=redis`（Ansibleの`realtime_signaling_store`）、同じSFUアプリと同じRedisデータベース（`REDIS_URL`）を指定します。Redisには購読側セッションID、購読対象、進行状態を保存し、アプリ当たり最大1,024件の接続待ちを受け付けます。メモリ方式でも配信サービス1台当たりの上限は1,024件です。`channel`を処理するAPIの公開側接続に紐づくため、接続先を固定する必要はありません。共有状態を読み書きできない場合は503を返し、ブラウザーはSSEや定期取得を利用しながら再接続します。

SFUへの新規セッション確立は各配信サービスで64件まで並行実行します。接続待ちや確立処理の上限を超えた場合は `429 Too Many Requests` と `Retry-After: 2` を返し、受付済みの接続は確立処理を継続できます。画面は最初の接続を最大5秒分散し、混雑・障害時は指数バックオフにランダムな待ち時間を加えて再試行します。待機中もSSEまたは定期取得により計測値を更新します。接続確立前に画面を閉じたりICE接続に失敗したりした場合、`cancel`で発行済みの予約を解放できます。キャンセル済み・期限切れのトークンの再キャンセルは200を返します。模擬SFUでは同時に未確立の1,000件を保持する試験で旧実装の256件から1,000件へ改善しました。

移行時はAPIを先に更新します。従来の画面が`{"source":"measured"}`だけを送る場合も、`roof-01`の実測を引き続き`readings-measured`で受信できます。デモの`readings-simulation`も同様です。別の機器を表示する画面は接続・再接続のたびに、例えば`{"source":"measured","device_id":"roof-02"}`を`session`に送り、`channel`が返す`channelName`と`channelId`でDataChannelを作成します。機器IDの形式は計測送信時と同じです。

同じ組の購読者は公開側のチャンネルを共有します。公開側の接続ごとに既定の2本を含む最大64本を保持します。上限に達すると、新しい組の`channel`は503を返し、画面はSSEまたは定期取得を継続します。公開側の再接続時にチャンネルを作り直します。

WebRTCのチャンネル確立後、ブラウザーは`ready`を送信します。受信メッセージは最新の計測結果・センサー状態・候補を含むダッシュボード形式のJSONです。`history`は空配列となり、過去の計測結果はダッシュボードAPIから取得します。接続中は10秒間隔の`heartbeat`で配信経路を監視し、トップ画面では再接続時と1分ごとにダッシュボードAPIの最新値と同期します。16 KiBを超えるメッセージを受信対象とする場合は`refresh`を送り、ダッシュボードAPIで取得します。

SFUへの接続が確立していない場合、以下のSSEまたは定期取得に切り替わります。

`GET /api/v1/events?device_id=roof-01&source=simulation`はServer-Sent Events（SSE）による更新通知です。ダッシュボードと同様、機器IDとデータ種別を指定します。ブラウザーの`EventSource`で購読できます。

```text
data: refresh

```

最初の接続時、対象機器・データ種別の計測結果が保存されたとき、および1分ごとに上記のメッセージを送ります。画面はこの通知を受けてダッシュボードAPIから最新の情報を取得します。1分ごとの通知により、計測の鮮度や候補日の日付の切り替わりも反映します。接続中は15秒ごとにハートビートのコメントを送ります。切断時は`EventSource`が再接続し、再接続後に送られる最初の通知で最新情報を取得できます。

前段のプロキシはSSEレスポンスをバッファリングせず、長時間の接続を維持できる構成で運用します。

### 複数のAPIインスタンス間での配信

すべてのAPIで同じ計測ストレージと同じ`REDIS_URL`を設定します。各APIはブラウザーの接続数にかかわらず、1本の接続でRedis Pub/Subの`yukimiru:readings:v1:<RedisのDB番号>`を購読します。チャンネルには保存済みの計測値を送るため、環境ごとにRedisを分離し、チャンネルの読み書きは信頼できるAPIに限定してください。

保存したAPIは自分の購読者へ通知し、ほかのAPIへ非同期に計測結果を送ります。受信側は再保存や再送をせず、機器IDと種別が一致するSSE購読者に更新を通知します。WebRTCでは機器IDを含む更新を各APIの該当種別のチャンネルへ送ります。各APIは自分が送った通知を無視します。直近1,024件のいずれかと機器ID・種別・観測時刻が一致する計測は重複して配信しません。

`REDIS_URL`未設定時は各API内だけで配信します。Redisへの接続や配信完了を待たずにAPIを起動し、保存結果を返します。Redis切断中や送信キューが満杯の場合も保存と同じAPI内の配信は継続します。Redis復旧後は自動で再購読します。Pub/Subに再生機能はないため、受信できなかった更新は画面の再接続時または1分ごとの照合で反映します。

## カメラによる暫定積雪深

`GET /api/v1/camera-snow-estimate`は、`roof-01`のカメラが見ている奥の縁の中央（`source=camera_estimate`、`target=far_edge_center`）の暫定推定を返します。屋根中央付近の実測を基準に換算した値で、単位はcmです。Piの実測、シミュレーション、荷重や除雪の判定とは独立しています。

撮影時刻`observed_at`から`valid_until`の直前まで、最大3分間だけ`status=provisional`と数値の`depth_cm`を返します。時刻はUTCのRFC 3339形式です。`reason=extrapolated`は校正点を超えた参考値です。暗さ、白飛び、期限切れ、ファイルの欠損や読み取り失敗などでは`status=unavailable`と`depth_cm: null`、両時刻`null`を返します。レスポンスはキャッシュされません。

直接APIを起動するときは、`CAMERA_SNOW_ESTIMATE_FILE`に集計用JSONのパスを指定します。未設定の場合は`unavailable`を返します。[本番での接続方法](production.md#カメラ推定の接続)を参照してください。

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

この一覧はデモ用の気象シナリオです。DLによる72時間の除雪候補は、次のAPIから取得します。

Redisにはデータ種別、日本時間の日付、最新値の鮮度、温湿度の有効性に対応する試作候補リストを15分間キャッシュします。計測結果の履歴はR2（未設定の開発環境ではMariaDB）から読み出します。Redisが停止していても候補を計算できます。

## 除雪候補のDL試作

`GET /api/v1/snow-removal/recommendation?device_id=roof-01&source=simulation&threshold_kg=1.35` は、72時間の除雪候補を返します。既定値は機器 `roof-01`、種別 `simulation`、受け板上の質量の目安 1.35 kg です。目安には 0.01〜15 kg を指定できます。

デモは直近の日本時間06:00を `as_of` として、合成のセンサー履歴と気象予報を使います。実測モードでは、選択された機器の最新の距離、プローブ温度、気温、湿度のうち受信できた値を `latest` で返します。両荷重センサーの校正が確認できるまでは `snow_mass_kg` は `null` です。公開されているモデルの実雪精度は未検証で、`source=measured` の推薦は常に保留します。

| フィールド | 内容 |
| --- | --- |
| `status` | `candidate`（候補あり）、`not_reached`（72時間内に目安未到達の見込み）、`already_reached`（既に目安以上）、`no_slot`（目安到達前に終了できる候補なし）、`unavailable`（推論保留） |
| `candidate` / `weather_reference` | 推薦枠または天候のみの参考枠。該当しない場合は `null` |
| `slots` | 基準から72時間内に収まる日本時間08:00〜12:00・12:00〜16:00の枠と推奨度。推論保留時は空配列 |
| `source` / `model_source` / `model_version` | 入力データ種別、学習データ種別、モデルのバージョン |
| `uncertainty` / `reason` | 実雪精度未検証を示す `unvalidated_on_real_snow` と、欠測・未校正などの理由コード |

時刻はRFC 3339です。スコアは候補枠間の相対評価です。無効なクエリには400、Pythonサービスの停止やタイムアウトには503を返します。データの欠測や未校正は200の `unavailable` で区別します。

ローカルでは `docker compose --profile snowfall-prediction up -d --build --wait` で別コンテナーの推論サービスも起動します。学習、評価、Python側の入出力の詳細は[除雪候補モデル](../snowfall-prediction/README.md)に記載しています。

## ヘルスチェック

`GET /healthz`は使用している計測ストレージへ疎通できると200を返します。独立した配信サービスの内部ヘルスチェックはRedis購読と、SFU設定時のPublisher接続を確認します。疎通できない場合は503です。R2の疎通確認は成功結果を5分間キャッシュします。失敗結果はキャッシュしません。

## テスト

```sh
make fmt-check lint build
make test-unit
make test-integration
make test-e2e
```

結合・E2Eテストには初期マイグレーションを適用したテスト専用MariaDB、Redis、`DATABASE_DSN`、`REDIS_URL`が必要です。E2EテストではHTTPサーバーを起動し、TCPによるリクエストからMariaDBへの保存・Redisの候補キャッシュ・ダッシュボード取得までを確認します。単体テストはメモリ上のデータ層とSQLモックで検証します。

`internal/api`の文カバレッジは各スイートで80%以上を必須とします。`make test-unit`では`internal/cloudflare`も独立して80%以上を検査します。R2の異常応答はローカルHTTPサーバーで再現し、Realtimeの配信・再接続・終了処理は模擬SFUとループバック上のWebRTC接続で検証します。実バケットや外部SFUは不要です。結果は`coverage/`に保存し、CIの単体テストでは`unit.out`と`cloudflare.out`を成果物`unit-coverage`にまとめます。

未取得、部分失敗、全欠測、未校正、範囲の境界、範囲外、古いデータ、再送、内容の競合、不正な入力、ストレージ障害、実測とデモの分離を検証します。気象予報は各スイートでローカルのHTTPサーバーから固定データを取得し、欠測、形式・単位・日付の不正、キャッシュの期限、提供元の障害と回復を検証します。CIから外部予報サービスへ通信しません。

## 監視

`SENTRY_DSN`を設定すると、リクエスト中のストレージ例外、HTTPハンドラーのパニック、および起動・停止時のエラーをSentryに送信します。例外報告には計測値やリクエスト本文、送信トークンを含めません。

ストレージ障害時はHTTP 503を返し、ログとSentryに操作名（`operation`）、保存先（`backend`）、原因（`cause`）を記録します。元のエラー文や接続情報は記録しません。

- `operation` は疎通確認を `ping`、保存を `save`、履歴取得を `history` とします。
- `backend` は `mariadb`、`r2`、判別できない場合は `unknown` です。
- `cause` は処理中断を `canceled`、時間切れを `timeout`、接続障害を `connection`、JSONの形式不正を `invalid_data`、保存先からのエラー応答を `backend`、その他を `unknown` とします。

Datadog Agentを`DD_AGENT_HOST`で設定すると、DogStatsD経由でHTTPのリクエスト数、応答時間、5xxエラー数を送信します。タグには環境、サービス名、バージョン、ルートなどを含めます。

Realtimeの計測通知は、DogStatsDの`yukimiru.api.realtime.publications`で10秒ごとに件数を送信します。`result:sent`はDataChannelへの送信成功で、ブラウザーの受信は保証しません。送信エラーは`result:failed`、`reason:send_error`で確認できます。ハートビートは集計せず、機器IDや計測内容はタグに含めません。

即時配信の見送りは`result:skipped`に絞り、`reason`別に集計します。`not_connected`は公開側の未接続、`no_channel`は配信先チャンネルなし、`queue_full`はキュー満杯、`stale_queue`は再接続時の古い通知の破棄、`backpressure`は送信バッファが1MiBを超えた場合です。

### 履歴画面用 API

`GET /api/v1/history/view` は MariaDB の履歴から、指定した計測項目のグラフと25件単位の一覧を返します。`device_id`、`source`、`metric`（例 `am2302:temperature_c`）、`start`・`end`（JSTの日付）、`state`（省略時 `all`）、0始まりの `page` を指定できます。

初回は `revision`、`step`（秒）、`anchor`、`latest_at`、`records`、`buckets`、`reset: true` が返ります。最大256個の時間区間に集約し、各区間の全件数・有効件数・状態別件数、先頭・末尾・最小・最大の計測値を返します。欠測を含む区間は接続を切ります。集計値は全件に基づきます。

- `since=<revision>&step=<step>` で同期できます。変更がなければ `unchanged: true`、変更があれば変更区間の置換・削除情報と最新25件を返します。クライアントが取得済みの一覧の日付を `known` にカンマ区切りで送ると、`record_dates` に新しい順序と、`records` に追加・変更された記録だけを返します。区間幅変更時や変更区間が多いときは `reset: true` で集約結果を置き換えます。
- `mode=page&page=N&anchor=<anchor>&snapshot=<revision>` では一覧だけを取得します。閲覧開始後に追加された計測（遅延到着を含む）を除外できます。
- `mode=check` はページ移動中の新着判定用で、リビジョンと最新の計測日時を返します。

既存の `GET /api/v1/history` は引き続き利用できます。
