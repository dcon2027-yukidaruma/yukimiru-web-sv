# 予報アーカイブと実測ログの時刻照合

#61 の実測評価には、同じ受け板・設置条件で取得した校正済み質量と、判定基準時刻までに取得済みだった長岡市周辺の予報が必要です。学校の落雪実験と既存の実機送信ログはそれぞれ用途が異なります。現時点では、2台のロードセルの校正記録、時刻照合に使える予報、および72時間追跡がそろった評価データを確認できていません。試作の合成評価は同梱の学習・推論手順で再現できます。[入力・評価の合意案](https://github.com/dcon2027-yukidaruma/op/issues/61#issuecomment-8086045105)・[実雪データ収集](https://github.com/dcon2027-yukidaruma/op/issues/60)

## 予報の保存

推論APIとは別のプロセスで、Go APIの `/api/v1/weather` を定期取得します。`hours` と `later_hours` を終了時刻で結合し、Open-Meteoの `fetched_at` と、アーカイブが応答を受け取った `captured_at` をSQLiteに保存します。`fresh` の予報だけを受け付け、同じ `fetched_at` で再取得したときは最初の記録を保持します。

開発時は `snowfall-prediction/` で次を実行します。DBの親ディレクトリには書き込み権限が必要です。

```sh
uv run --locked python -m snowfall_prediction.archive capture \
  --weather-url http://127.0.0.1:8080/api/v1/weather \
  --database ./weather.sqlite3
```

`forecast_snapshot_added` が `true` のときに新しい予報を保存しました。同じ取得時刻の予報、または `stale`・`unavailable` の予報を受け取った場合は `false` です。データの出典と利用条件はAPI文書を参照してください。[気象予報API](../../docs/api.md#気象予報)

## 実験ログの用意

JSONLの各行に1実験を置きます。ルートには `experiment_id`、`device_id`、`source: "measured"`、`calibration_id`、`starts_at`、`ends_at`、`interventions`、`observations` を入れます。実験の期間は時刻順で、ラベルの採用に使う最後の観測まで含めます。校正IDは、2台の生カウント、設置後の風袋、既知の質量による校正結果、および設置条件が分かる記録を指します。機器や適用する校正が変わったら実験を分けます。

| 項目 | 形式 |
| --- | --- |
| `starts_at` / `ends_at` | 実験の記録範囲。時刻はすべてUTCオフセット付きRFC 3339 |
| `interventions` | 除雪や装置変更の記録。各要素に `at` を設定し、事象がなければ空配列 |
| `observations` | 同一機器・実験の観測。`observed_at` の昇順で重複なし |
| `available_at` | 観測を利用可能になった収集系の時刻。再送時は受け取り時刻を記録 |
| `mass_calibrated` | 2台とも測定値が有効で、校正の適用条件と測定可能範囲を満たす観測で `true` |
| `distance_cm` / `probe_temperature_c` / `air_temperature_c` / `humidity_percent` / `snow_mass_kg` | 正規化した観測値。欠測項目は `null` |

`roof-01`でAM2302をRaspberry Piの筐体内に置いた期間は、筐体温湿度を外気の入力から除きます。`air_temperature_c`と`humidity_percent`は外気の独立した実測がない限り`null`です。`probe_temperature_c`には正常なDS18B20の値だけを記録し、欠測時は`null`とします。室内試験と屋外設置の記録は分けてください。正規化した値からセンサーの設置場所を復元できないため、出典が確認できない記録は学習・評価から外してください。

1観測の例です。時刻・計測値は形式説明用の値です。

```json
{
  "observed_at": "2027-02-01T05:58:30+09:00",
  "available_at": "2027-02-01T05:58:31+09:00",
  "distance_cm": 88.6,
  "probe_temperature_c": -3.2,
  "air_temperature_c": -4.5,
  "humidity_percent": 78.9,
  "mass_calibrated": true,
  "snow_mass_kg": 0.82
}
```

既存APIに載るロードセル値は生カウントです。フィールドの `snow_mass_kg` と `mass_calibrated` は現場の校正記録を確認して入力します。予測基準時刻を復元するには受信時刻の記録も必要です。センサーの採取時刻だけを保持したログは、予測時点に利用可能だった入力の検証には使えません。[既存の計測データ仕様](../../docs/api.md#ダッシュボード)

## 照合と分割

```sh
uv run --locked python -m snowfall_prediction.pairing \
  --database ./weather.sqlite3 \
  --experiments ./field-experiments.jsonl \
  --validation-start 2027-02-15T00:00:00+09:00 \
  --test-start 2027-03-01T00:00:00+09:00 \
  --threshold-kg 1.35 > measured-pairs.jsonl
```

例の分割日と目安は実際の独立した実験期間と評価計画に合わせて指定します。各実験を学習、検証、テストのいずれか1つに割り当て、境界をまたぐ実験を除外します。正時を基準に、基準時刻までに利用可能だった直近10点と、6時間以内に取得・保存された最新の予報から今後72枠を使います。観測間隔は67.5〜112.5秒、最後の観測は基準時刻から112.5秒以内です。

正解には各正時から±60秒以内で最も近い校正済み質量を採用します。正解に必要な観測が欠ける場合や、選んだ観測履歴から72時間先の追跡終了までに除雪・装置変更がある場合は除外します。予報の空きや欠測は補間しません。

標準出力は `split`、`calibration_id`、`forecast_provenance`、`request`、`labels` を含むJSONLです。推論入力は `request`、将来の質量と観測時刻は `labels` にあります。採用件数と除外理由別件数は標準エラーに出ます。コマンドが正常終了したファイルを評価に使います。実測性能の評価には、データ収集後に別期間のテスト結果と独立した作業者の判断を照合します。
