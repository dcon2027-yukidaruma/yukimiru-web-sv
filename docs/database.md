# スキーマとマイグレーション

バージョン付きSQLをAtlasで管理します。`migrations/`を正として、適用済みのファイルを後から書き換えず、新しいマイグレーションを追加してください。Atlasがチェックサムと適用履歴を検証します。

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
docker compose run --rm atlas
```

## GitHubで計画を確認する

組織メンバーは対象のプルリクエストに`atlas plan`とコメントすると、GitHub Actionsの「Atlas PR plan」を実行できます。

本番と同じMariaDB 11.4の一時データベースへ、`main`のマイグレーションを適用します。続いてPRのマージ結果に対する`atlas migrate apply --dry-run`を実行し、SQLの計画をPRにコメントします。PRのコードを本番サーバーで実行することはありません。

GitHub Actionsのリポジトリシークレット`ATLAS_MEMBERS_TOKEN`に、対象組織のMembers権限がReadのfine-grained personal access tokenなどを設定します。コメントしたユーザーと再実行を操作したユーザーの組織所属をGitHub APIで検証します。この検証に失敗した場合は処理を止めます。

## 本番への適用

`main`のCIが全て成功し、実行者の組織所属を確認できた場合に、検証済みのイメージをGHCRの`production`タグへ昇格します。本番VMはそのイメージのダイジェストを取得し、Atlasのチェックサム検証・dry-run・DBバックアップの後に適用します。

GitHub Actionsの「Production release and Atlas operation」から、`main`を選択して`plan`または`apply`を手動で実行できます。ここではそのコミットでビルド済みのイメージを対象にして、本番データベースに対する計画と適用結果をログで確認します。実行権限は組織メンバーに限られ、VMへのSSHに必要な環境シークレットも必要です。接続経路のセットアップについては[本番運用](production.md)を参照してください。

データを保持するため、リリース前にバックアップを取得します。MySQL互換のDDLは完全なトランザクションで巻き戻せない場合があります。アプリケーションの旧バージョンへ戻しても、適用済みのDDLは保持されます。互換性のある段階的なスキーマ変更をレビューしてください。

## 参考資料

- [Atlasのバージョン付きマイグレーション](https://atlasgo.io/versioned/apply)
- [Atlasのマイグレーションディレクトリの整合性](https://atlasgo.io/concepts/migration-directory-integrity)
- [GitHub APIの組織メンバーの確認](https://docs.github.com/en/rest/orgs/members)
