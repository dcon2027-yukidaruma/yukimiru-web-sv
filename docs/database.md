# スキーマとマイグレーション

バージョン付きSQLをAtlasで管理します。`migrations/`を正として、適用済みのファイルを後から書き換えず、新しいマイグレーションを追加してください。Atlasがチェックサムと適用履歴を検証します。

Atlasの公式イメージを `deploy/atlas/Dockerfile` でダイジェストに固定します。x86_64環境ではQEMUユーザーモード経由で実行し、仮想CPUに不足する命令セットを補います。ARM64では公式バイナリを直接実行します。ComposeとCIは同じDockerfileからビルドし、本番のAnsibleもDB変更前に `atlas version` を確認します。

## スキーマ変更の開発

Atlas CLIまたは公式コンテナを使えます。以下はCLIをインストール済みの場合の手順です。

```bash
atlas migrate new add_example
# migrations/に生成されたSQLファイルを編集します。
atlas migrate hash
atlas migrate validate
```

ローカルComposeを再作成すると、新しいマイグレーションがAPIの起動前に適用されます。

```bash
docker compose up --build --wait
```

データを残したまま手動で適用するには次のコマンドを実行します。

```bash
docker compose build atlas
docker compose run --rm atlas
```

## GitHubで計画を確認する

組織メンバーは対象のプルリクエストに`atlas plan`とコメントすると、GitHub Actionsの「Atlas PR plan」を実行できます。

本番と同じMariaDB 13.1の一時データベースへ、`main`のマイグレーションを適用します。続いてPRのマージ結果に対する`atlas migrate apply --dry-run`を実行し、SQLの計画をPRにコメントします。PRのコードを本番サーバーで実行することはありません。

GitHub Actionsのリポジトリシークレット`ATLAS_MEMBERS_TOKEN`に、対象組織のMembers権限がReadのfine-grained personal access tokenなどを設定します。コメントしたユーザーと再実行を操作したユーザーの組織所属をGitHub APIで検証します。この検証に失敗した場合は処理を止めます。

## 本番への適用

`main`のCIが全て成功し、実行者の組織所属を確認できた場合に、検証済みのイメージをGHCRの`production`タグへ昇格します。本番VMはそのイメージのダイジェストを取得し、Atlasのチェックサム検証・dry-run・DBバックアップの後に適用します。

### GitHubから手動で適用する（pull方式）

組織メンバーはGitHub Actionsの「Atlas apply (pull deployment)」を開き、`Run workflow`で`main`を選択して適用を要求できます。現在の`main`のCIで全ての検証とイメージ公開が成功していることが条件です。実行者の組織所属を確認し、公開済みのダイジェストを`production`タグへ昇格します。SSHの接続経路は不要です。

本番VMのリリースタイマーは2分ごとにタグを確認します。新しいダイジェストを検出すると、Atlasでマイグレーションを適用してからAPIも同じリリースに更新します。適用済みのダイジェストを再指定しても追加の処理は発生しません。

Actionsの成功は適用要求の登録を意味します。実際の適用結果を以下のコマンドでVMにて確認してください。

```bash
sudo journalctl -u yukimiru-release.service -n 100
```

### GitHubから本番DBへ直接接続する（SSH方式）

VMへのCI接続経路を設定している場合は、GitHub Actionsの「Production release and Atlas operation」から、`main`を選択して`plan`または`apply`を手動で実行できます。ここではそのコミットでビルド済みのイメージを対象にして、本番データベースに対する計画と適用結果をログで確認します。接続経路のセットアップについては[本番運用](production.md)を参照してください。

データを保持するため、リリース前にバックアップを取得します。MySQL互換のDDLは完全なトランザクションで巻き戻せない場合があります。アプリケーションの旧バージョンへ戻しても、適用済みのDDLは保持されます。互換性のある段階的なスキーマ変更をレビューしてください。

## MariaDBのエンジン更新

MariaDB 11.4から13.1に更新する場合、永続ボリュームはそのまま新しいバージョンへ移行します。Composeの `MARIADB_AUTO_UPGRADE` が起動時のシステムテーブル更新を実行します。ローカルに保存済みのデータがあるLinuxの開発環境でも、最初の `docker compose up --build --wait` の前に `sudo ./deploy/yukimiru-prepare-mariadb-upgrade mariadb:13.1 deploy` を実行して物理バックアップを取得してください。既存11.4コンテナは削除せずに実行します。

本番のAnsibleによる `operation=deploy` は、イメージが変わる場合に以下を実行します。既存DBの変更はメンテナンス時間内に実施してください。

1. Atlasの互換イメージと新しいMariaDBイメージを準備します。
2. 既存MariaDBのInnoDBを正常終了し、全データディレクトリを読み取り専用でアーカイブします。
3. `backups/mariadb-before-upgrade-*.tar.gz` の読み取り検証に成功した場合のみ、Composeを更新します。元イメージIDとボリューム名は `.source` に、チェックサムは `.sha256` に保持します。
4. 新しいMariaDBの健康状態を確認し、Atlasのdry-runと適用を行います。

プラン・適用のみの操作ではエンジン更新を拒否します。復元時はAPIなどの書き込み元を止め、チェックサムを確認してから、アーカイブを旧MariaDBイメージで新しい空のボリュームに展開します。アップグレード済みの既存ボリュームは直接旧バージョンで開かないでください。新しいボリュームの復元検証後にComposeのボリュームを切り替えます。メジャー更新後に書き込まれたデータは復元時に考慮が必要です。

復元アーカイブを使用する例（本番VMの `/opt/yukimiru` で実行）です。既存のボリューム名と異なる、新しい復元用ボリュームを使用します。

```bash
archive=backups/mariadb-before-upgrade-EXAMPLE.tar.gz
sha256sum -c "$archive.sha256"
source_image=$(sed -n '2p' "$archive.source")
recovery_volume=yukimiru_mariadb_recovery
docker volume create "$recovery_volume"
docker run --rm -i --network none --user 0:0 \
  --mount "type=volume,source=$recovery_volume,target=/data" \
  --entrypoint tar "$source_image" -C /data -xzf - < "$archive"
```

CIの `scripts/test-mariadb-upgrade.sh` では、実際のマイグレーションを適用した11.4のDBから13.1に更新し、既存行の保持と、バックアップから11.4の別ボリュームへの復元を確認します。

## 参考資料

- [Atlasのバージョン付きマイグレーション](https://atlasgo.io/versioned/apply)
- [Atlasのマイグレーションディレクトリの整合性](https://atlasgo.io/concepts/migration-directory-integrity)
- [GitHub APIの組織メンバーの確認](https://docs.github.com/en/rest/orgs/members)

## 履歴検索用のデータモデル

計測レコードの識別子は `(device_id, source, observed_at)` です。実測とシミュレーションの時系列を独立して扱い、同じ計測時刻の再送は既存の一意制約で判定します。センサーの元データは `readings` に保存し、取得理由やエラーを含む従来のAPIとバックアップに利用します。

```mermaid
erDiagram
  readings ||--o{ reading_metrics : projects
  history_metrics ||--o{ reading_metrics : defines
  readings {
    varchar device_id PK
    varchar source PK
    datetime observed_at PK
    json readings
  }
  history_metrics {
    tinyint id PK
    varchar name UK
    varchar sensor
    varchar value_path
    double min_value
    double max_value
    boolean integer_only
    boolean uncalibrated
  }
  reading_metrics {
    varchar device_id PK,FK
    varchar source PK,FK
    tinyint metric_id PK,FK
    datetime observed_at PK,FK
    double value
    enum state
  }
```

- `history_metrics` は項目の定義を管理し、項目名・有効範囲などの変更点を一箇所にまとめます。履歴用の項目IDは固定です。
- `reading_metrics` は1行に1項目の数値と状態を保存します。欠測も1行として残すため、グラフの有効件数と欠測件数を正しく計算できます。
- 主キーの列順は機器・データ種別・項目・時刻です。期間検索と時刻順の取得に使います。状態で絞り込む一覧には同じ接頭列に状態を加えた複合インデックスを使用します。
- 外部キーとチェック制約で元の計測と状態・数値の整合性を保証します。挿入・更新トリガーと削除時のカスケードは元データ変更と同一トランザクションで実行されます。Atlasの追加マイグレーションは既存の全計測を変換します。
- 元のJSONは保存形式として維持します。検索用投影は再構築可能な冗長データであり、1計測あたり10行と追加インデックスに相当する書き込み・容量の増加があります。グラフは数値と状態の狭い時系列を読み取り、エラーメッセージのJSON抽出は一覧の25件に限定します。
- Go APIは履歴リクエストの同時実行を4件までに抑え、同じクエリの同時実行を共有します。SQL接続プールの残りを最新計測・書き込み・ヘルスチェックに利用できます。

設計では、[達人に学ぶDB設計のまとめ（Qiita）](https://qiita.com/Morinikiz/items/e4a0c2b973628c0be9e8) と [技術書の備忘録（Zenn）](https://zenn.dev/yuta0824/articles/61de26ebdc0e6c) の正規化、制約、クエリに合わせた索引設計、性能と冗長性のトレードオフを参考にしました。

### エミュレーターによる履歴性能比較

本番に接続しない独立したMariaDB、Redis、Go APIを用意してください。`rpi-emulator simulate --preset <preset> --json` で `normal`、`miswired`、`disconnected`、`bad-data` のJSONを同じディレクトリへ生成します。

```sh
python3 scripts/benchmark-history.py seed --fixtures /path/to/fixtures --rows 60000 | mariadb -u yukimiru -p yukimiru
python3 scripts/benchmark-history.py run --requests 1 --concurrency 1
python3 scripts/benchmark-history.py run --requests 64 --concurrency 32
python3 scripts/benchmark-history.py run --requests 16 --concurrency 8 --distinct
```

改善前後で同一のデータを使い、各試験前に専用の試験用Redisのキャッシュを空にしてください。スクリプトは応答時間、成功件数と時刻フィールドを除く応答のハッシュを返します。2026年12月22日にMariaDB 13.1（CPU 1コアの上限、メモリ768 MiB）と2 vCPUのQA環境で測定した結果です。

| シナリオ（6万件） | 改善前 p95 | 改善後 p95 |
| --- | ---: | ---: |
| 冷キャッシュ・単独 | 1,447.72 ms | 42.13 ms |
| 同じ履歴64回・32並列 | 14,772.45 ms | 85.03 ms |
| 異なる期間・状態16回・8並列 | 21,115.56 ms | 248.14 ms |

全リクエストが成功し、各シナリオで改善前後のレスポンスのハッシュが一致しました。60,000件の元データを600,000件の投影へ変換するAtlasマイグレーションは同環境で約23秒でした。InnoDBの領域割り当ては元データ約42 MiBに対して検索用テーブルと索引が約100 MiB増加しました。試験数・環境に依存するため、これらの値は本番の処理能力の保証値ではありません。
