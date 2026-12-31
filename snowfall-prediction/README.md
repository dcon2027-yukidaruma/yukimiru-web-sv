# 除雪日時推薦サービス

直近10点のセンサー履歴と72時間の気象予報をもとに、日本時間の午前8〜12時と午後12〜16時の枠を評価します。初版の学習・評価・推論例は合成データを使用します。実測モードでは取得済みの計測値と推薦を保留する理由を返します。詳しい評価は[モデルの記録](docs/model.md)を参照してください。

予報の保存と校正済みの計測ログの突き合わせには[実測データ準備手順](docs/field-data.md)を使います。本番での起動・更新は[推論サービスの運用手順](../deploy/snowfall-prediction/README.md)を参照してください。

## ローカル起動

Python 3.13 と `uv` が必要です。`snowfall-prediction` ディレクトリで実行します。

```sh
uv sync --locked
uv run --locked python -m snowfall_prediction
```

既定の待受先は `127.0.0.1:8080` です。コンテナでは Docker の内部ネットワークで API サーバーから接続します。`GET /healthz` はモデルを読み込めたプロセスから `status: ok` と `model_version` を返します。

```sh
curl --fail --silent http://127.0.0.1:8080/v1/demo \
  --header 'Content-Type: application/json' \
  --data '{"device_id":"demo-plate","as_of":"2025-11-29T06:00:00+09:00","threshold_kg":1.35}'
```

このデモは2025年11月30日の08〜12時を返します。同じ入力で `threshold_kg` を `4.0` に変更すると `not_reached` になり、2025年12月1日の08〜12時が天候の参考枠として返ります。`0.1` では `already_reached`、`0.85` では `no_slot` になります。デモ時刻を変えると、その時刻から72時間以内に収まる枠を使います。

## 内部 API

`POST /v1/recommendation` は `application/json` を受け付けます。`device_id` は英数字・`._-` の1〜64文字、`as_of` は日本時間の正時を表すタイムゾーン付き RFC 3339、`threshold_kg` は0.01〜15の数値です。

| フィールド | 内容 |
| --- | --- |
| `source` | `simulation` または `measured` |
| `experiment_id` | 合成推論で使う単一実験の識別子 |
| `mass_calibrated` | 合成値、または検証済みの校正値を使う場合に `true` |
| `readings` | 同一機器と同一実験の古い順の計測。`observed_at`、`distance_cm`、`probe_temperature_c`、`air_temperature_c`、`humidity_percent`、`snow_mass_kg` |
| `forecast.fetched_at` | 予報の取得日時。基準時刻以前で6時間以内 |
| `forecast.hours` | 72件。時刻 `ends_at` は基準時刻の1〜72時間後で、直前1時間の `snowfall_cm`、`temperature_c`、`wind_gust_mps`、`precipitation_probability_percent` を含む |

合成推論には10点が必要です。隣接間隔は67.5〜112.5秒、最新値は基準時刻以前112.5秒以内とします。センサー値の範囲は距離2〜400 cm、プローブ温度−55〜125 ℃、気温−40〜80 ℃、湿度0〜100 %RH、雪の質量0〜15 kgです。予報値の範囲は降雪量0〜1000 cm、気温−100〜100 ℃、瞬間風速0〜150 m/s、降水確率0〜100 %です。気象の範囲は Go API と共通です。実測の表示では推論入力から独立して最新の取得値を返し、`experiment_id` や `forecast` を省略できます。

[仕様コメントの参照ZIP v0.4](https://github.com/dcon2027-yukidaruma/op/issues/61#issuecomment-8086045105) の入力例を送る場合、`history` を `readings`、`weather` を `forecast`、各予報枠の `time` と `wind_gust_m_s` をそれぞれ `ends_at` と `wind_gust_mps` に変換します。`mass_calibration: simulated` を `mass_calibrated: true` として送り、合成実験の識別子を追加します。`fetched_at` は元の取得時刻を引き継ぎます。

レスポンスは `status`、`reason`、`source`、`model_source`、`model_version`、`as_of`、`latest`、`threshold_kg`、`slots`、`candidate`、`weather_reference`、`uncertainty` を含みます。推薦時の `candidate` は該当する枠で、`slots[].score` は0〜1の相対スコアです。`weather_reference` には開始、終了、枠内の最大瞬間風速 `gust` と最大降水確率 `precipitation` が入ります。初版の不確実性表示は `unvalidated_on_real_snow` です。

欠測、未校正、古い観測、無効な観測間隔、予報の不足や取得時刻の不一致では、`status: unavailable` と理由を返します。取得できた最新値を `latest` に残し、値を確認できない項目は `null` にします。未校正の質量は `null` になります。必須のリクエスト項目やJSON形式が不正な場合は HTTP 400 です。

## 検証

各テスト階層でパッケージ全体の分岐を含むカバレッジを計測し、80%以上を必須とします。E2E は配布と同じ起動コマンドでサービスを開始し、HTTPで応答を確認します。

```sh
uv run --locked ruff check .
uv run --locked ruff format --check .
for suite in unit integration e2e; do
  uv run --locked pytest "tests/$suite" --cov=snowfall_prediction --cov-fail-under=80 || exit 1
done
```

合成データを使ってしきい値判定、回帰、DLを同じ条件で比較した結果と再現手順は[比較実験](experiments/README.md)を参照してください。
