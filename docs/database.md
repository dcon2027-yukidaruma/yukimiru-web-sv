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
