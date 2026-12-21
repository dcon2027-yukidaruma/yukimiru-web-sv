# ローカル実演ガイド

Raspberry Piのセンサー読み取り結果を蓄積し、ブラウザーで表示する手順です。実機の接続状況にかかわらず、同じAPIとデータベースを利用できます。

## 構成

```mermaid
flowchart LR
    Pi["Raspberry Pi / yukimiru-client"] -->|定期送信| Traefik
    Replay["rpi-emulator"] -->|シミュレーション JSON| Pi
    Traefik --> Go["Go API"]
    Go --> MariaDB
    Go --> Redis
    Browser["ブラウザー / Next.js"] -->|参照| Traefik
```

本番ではNext.jsを静的サイトとしてR2へ配置し、`yukimiru.iy0306.com`から配信します。APIは`api.yukimiru.iy0306.com`で公開します。

## 準備

Docker（Compose v2）、Node.js 24、npm、Python 3.13、uv、Rustup、Gitを用意します。4つのリポジトリを同じディレクトリに配置します。3Dの積雪メッシュをビルドするため、Rust 1.91.1とWebAssemblyターゲットをインストールします。

```sh
git clone https://github.com/dcon2027-yukidaruma/yukimiru-web-sv.git
git clone https://github.com/dcon2027-yukidaruma/yukimiru-web-front.git
git clone https://github.com/dcon2027-yukidaruma/yukimiru-client.git
git clone https://github.com/dcon2027-yukidaruma/rpi-emulator.git
cd yukimiru-web-sv
rustup toolchain install 1.91.1 --profile minimal --target wasm32-unknown-unknown
```

## 起動

```sh
./scripts/demo.sh up
```

このコマンドはDocker ComposeでAPI・MariaDB・Redis・Traefikを起動してエミュレーターの正常配線から1件を収集します。続いてフロントエンドを起動します。初回は依存関係の取得とコンテナのビルドに時間がかかります。

- [利用者向けWeb画面](http://127.0.0.1:3000)
- [APIのヘルスチェック](http://127.0.0.1:8080/healthz)

### 状態の変化を実演する

起動中に別のターミナルで以下を実行します。画面上の最新値・履歴・センサー状態に反映されることを確認します。

```sh
cd yukimiru-web-sv
./scripts/demo.sh seed normal
./scripts/demo.sh seed miswired
./scripts/demo.sh seed disconnected
./scripts/demo.sh seed bad-data
./scripts/demo.sh seed empty
./scripts/demo.sh dashboard
```

各コマンドのデータはシミュレーションとして記録します。ロードセルの出力はcounts、距離はmmまたはcmです。校正前の値は積雪重量や積雪深へ換算しません。除雪候補日は試作の判定で、観測・予報の不足や不確実性を確認できます。実際の除雪判断は気象情報や屋根の状況、専門家の助言を踏まえて行ってください。

| 操作 | 確認項目 |
| --- | --- |
| 正常配線 | 温湿度などの計測値、取得時刻、候補日、未校正のセンサーが表示されます |
| UARTの逆接 | 距離センサーの取得エラーが表示され、ほかのセンサーの値は残ります |
| 全センサーを外す | 全センサーが未接続となり、除雪候補日の判定ができない状態になります |
| 同じ保存データを2回再送する | 履歴件数が増えません |
| 実測モードに切り替える | 実測が未収集の場合、シミュレーションの値は表示されません |

実機データは[yukimiru-clientの手順](https://github.com/dcon2027-yukidaruma/yukimiru-client)に沿って定期送信し、画面で実測モードを選択します。実機の測定結果・校正係数を確認できてから、現場で使用する表示や判定を検証します。

### 保存済みデータを再生する

エミュレーターの`capture`コマンドで保存したJSONは、取得時刻を保持したまま再送できます。同じファイルを再送しても重複して記録されません。

```sh
cd ../rpi-emulator
uv run --locked rpi-emulator capture --preset normal --sd .micro-sd
cd ../yukimiru-web-sv
./scripts/demo.sh replay ../rpi-emulator/.micro-sd/<保存されたファイル名>.json
```

## 本番サイトでの実演

- [ユキミル](https://yukimiru.iy0306.com)
- [APIのヘルスチェック](https://api.yukimiru.iy0306.com/healthz)

実機の最新値は画面の実測モードで確認できます。シミュレーションの履歴は実測の履歴と分離して保存されます。シミュレーションの最新計測から10分以上たつと、試作の除雪候補日を判定できなくなる場合があります。

本番のシミュレーションを更新するには、運用担当者が保護されたシークレット管理から本番書き込みトークンを`YUKIMIRU_INGEST_TOKEN`環境変数に設定してから、同じディレクトリに配置した`rpi-emulator`と`yukimiru-client`を使います。

```sh
cd yukimiru-client
mkdir -p .demo
../rpi-emulator/.venv/bin/rpi-emulator simulate --preset normal --json > .demo/readings.json
uv run --locked yukimiru upload \
  --api-url https://api.yukimiru.iy0306.com/api/v1/readings \
  --device-id roof-01 \
  --simulation-file .demo/readings.json \
  --spool .demo/outbox.sqlite3
unset YUKIMIRU_INGEST_TOKEN
```

トークンをターミナルのコマンド履歴、ドキュメント、チャットに貼り付けないでください。上の操作を実演の直前に行い、画面でシミュレーションモードへ切り替えて更新時刻と候補日を確認します。

## 停止と再開

フロントエンドを実行しているターミナルでCtrl+Cを入力し、以下を実行します。

```sh
./scripts/demo.sh stop
```

停止後もMariaDBのDockerボリュームに履歴が残ります。次回は起動手順を再度実行します。

## 今後の推論モデルとの連携

入力は取得時刻・データ種別・各センサーの値と状態です。推論では未校正・欠測を入力として明示し、校正済みの観測値と気象データの出典・対象時刻を管理してください。フロントエンドはAPIの判定結果（候補日、理由、データ出典、不確実性）を表示します。モデル検証と正式な運用条件は、Web MVPの実演とは別途検証する必要があります。
