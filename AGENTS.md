# データベースのマイグレーション

`migrations/` の変更を含むPRでは、[DB運用手順](docs/database.md)に従い、Atlasによる計画の確認と適用を必須とする。

- マイグレーションを追加したら、`atlas migrate hash` と `atlas migrate validate` を実行する。
- PRに `atlas plan` とコメントし、GitHub Actionsの「Atlas PR plan」が成功して、PRに投稿されたSQLの計画が意図した変更と一致することを確認する。マイグレーションを変更した場合は計画を再確認する。
- マージ前に、一時的なMariaDBへAtlasで実際にマイグレーションを適用（`atlas migrate apply`）し、成功を確認する。計画の確認と適用検証の両方が完了するまでマージしない。
- マージ後は、マージ済みの `main` に対してGitHub Actionsの「Atlas apply (pull deployment)」、またはSSH方式の「Production release and Atlas operation」による本番適用を行う。mainのCIで自動実行された場合も、ワークフローの成功と本番VMでの適用完了を確認する。適用要求の登録だけで完了と判断しない。
