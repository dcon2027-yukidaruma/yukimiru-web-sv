# 本番運用

## アーキテクチャ

```mermaid
flowchart LR
    Pi["Raspberry Pi"] -->|"定期送信・HTTPS"| Worker["Cloudflare Worker"]
    Browser["Webブラウザー"] -->|"HTTPS"| Worker
    Worker --> R2["R2 / 静的ファイル"]
    Worker -->|"HTTPS API"| Tunnel["Cloudflare Tunnel"]
    Tunnel --> Traefik["Traefik"]
    Traefik --> API["Go API"]
    API -->|"計測履歴の保存・取得"| ReadingsR2["R2 / 計測データ"]
    API -->|"WebRTC DataChannel"| SFU["Cloudflare Realtime SFU"]
    SFU -->|"WebRTC DataChannel"| Browser
    DB[("既存MariaDB")] -->|"初回移行"| ReadingsR2
    API --> Cache[("Redis")]
    API --> Datadog["Datadog Agent"]
    API --> Sentry["Sentry"]
```

本番APIの公開先は`https://api.yukimiru.iy0306.com`です。リクエストをTraefikで受け付け、Go APIに転送します。MariaDB、Redis、Datadog Agentのポートはホストに公開しません。Raspberry Piからの書き込みにはデータの不正混入を防ぐため、別途共有トークンを設定します。

## 計測履歴のR2移行とリアルタイム配信

Cloudflareで計測専用の非公開R2バケット`yukimiru-readings`と、Realtime SFUアプリ`yukimiru`を作成します。R2のS3 APIトークンには対象バケットのObject Read & Write権限を付与します。SFU App SecretはAPIサーバーで管理します。

Ansibleの暗号化されたシークレットファイルに以下の設定を追加します。

| 設定 | 値 |
| --- | --- |
| `r2_endpoint` | `https://<ACCOUNT_ID>.r2.cloudflarestorage.com` |
| `r2_bucket` | `yukimiru-readings` |
| `r2_access_key_id` | R2のアクセスキーID |
| `r2_secret_access_key` | R2のシークレットアクセスキー |
| `realtime_app_id` | Realtime SFUのApp ID |
| `realtime_app_secret` | Realtime SFUのApp Secret |

最初に、この機能を含むAPIイメージをMariaDBの設定で配備しておきます。その後、通常のリリース操作を一時停止し、R2とSFUの設定を追加したシークレットファイルを使って次のAnsibleコマンドを実行します。

```bash
.venv/bin/ansible-playbook -i ansible/inventory.local.yml ansible/deploy.yml \
  -e @ansible/secrets.local.yml \
  -e api_image=ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv@sha256:IMAGE_DIGEST \
  -e r2_migrate_readings=true
```

プレイブックはリリースタイマーを停止し、MariaDBをバックアップした上で計測APIを停止します。新しいイメージの`migrate-readings`コマンドがMariaDBの全行をR2へコピーし、成功後にAPIを起動します。移行中にRaspberry Piが送れなかった観測結果は端末の送信キューから再送されます。コピーは冪等であり、中断後も同じコマンドで再実行できます。内容が異なる既存オブジェクトがある場合は409相当の競合として移行を停止します。

移行成功後は履歴と最新データのどちらもR2から取得します。以後の通常デプロイでは`r2_migrate_readings`の指定は不要です。配備イメージは必ずR2対応版を使用します。R2に新しいデータが入った後にMariaDBへ切り戻す場合は、先にR2の新規データを同期する必要があります。

R2の4項目がすべて未設定の場合は既存のMariaDBストアを使用します。ローカル開発・既存テストに利用できます。SFUの設定がある場合にリアルタイム配信が有効になり、SFUへの接続が失敗しても受信済みデータの永続化は継続します。

参考資料 [R2のS3互換API](https://developers.cloudflare.com/r2/api/s3/api/)・[Realtime SFUのDataChannels](https://developers.cloudflare.com/realtime/sfu/features/datachannels/)

## VMを準備する

UbuntuとSSHを利用します。Ansibleの管理用端末から対象VMに接続できるようにして、ホスト鍵を確認しておいてください。Ansible Core 2.22をインストールします。

```bash
python3.13 -m venv .venv
.venv/bin/pip install -r ansible/requirements.txt
cp ansible/inventory.example.yml ansible/inventory.local.yml
cp ansible/secrets.example.yml ansible/secrets.local.yml
chmod 600 ansible/secrets.local.yml
```

インベントリのホスト、SSHポート、SSHユーザーを設定し、シークレットファイルに対象環境の値を記入してください。シークレットはAnsible Vaultやチームのシークレット管理を活用できます。

DatabaseおよびRedisのパスワードはURLに安全に埋め込める16文字以上の英数字と`_~-`で設定します。書き込みトークンは32文字以上とします。各値は独立したランダム値を用意してください。

VMでDockerが起動済みで、テスト済みのイメージを取得できる場合は次のように配備します。

```bash
.venv/bin/ansible-playbook -i ansible/inventory.local.yml ansible/deploy.yml \
  -e @ansible/secrets.local.yml \
  -e api_image=ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv@sha256:IMAGE_DIGEST
```

`IMAGE_DIGEST`を対象リリースのダイジェストに置き換えます。初回はUbuntuのAPTでDockerとComposeをインストールし、以降もAnsibleで構成を更新します。

VMにビルド済みのローカルイメージがある場合は、`-e api_image=yukimiru-api:local -e api_local_build=true`を使用できます。イメージのタグを実際のものに置き換えてください。

## Cloudflare Tunnel

`public_mode: tunnel`を使います。CloudflareのZero Trustダッシュボードでリモート管理のトンネル`yukimiru-api`を作成します。公開ホスト名とオリジンサービスを次のとおり設定します。

| 項目 | 設定 |
| --- | --- |
| トンネルの公開ホスト名 | `api-yukimiru.iy0306.com` |
| オリジンサービス | `http://traefik:8080` |
| HTTP Host Header | `api.yukimiru.iy0306.com` |
| APIの利用者向けホスト名 | `api.yukimiru.iy0306.com` |

CloudflareのUniversal SSLは、通常のDNS設定ではゾーンの直下までを対象とします。二階層の`api.yukimiru.iy0306.com`を直接トンネルへ割り当てると、TLS接続が成立しませんでした。一次サブドメインのトンネルをオリジンに使い、フロントエンドのCloudflare Workerのカスタムドメインで`api.yukimiru.iy0306.com`を公開します。WorkerはAPIへのリクエストをキャッシュせず、HTTPメソッド、パス、クエリ、認可ヘッダー、リクエスト本文を転送します。APIのCORSでは`https://yukimiru.iy0306.com`を許可します。

APIのクライアントは利用者向けのホスト名を使用してください。トンネルのオリジンへ直接アクセスした場合も、Go APIの書き込みトークン検証が適用されます。

トンネルの資格情報を`cloudflare_tunnel_token`に設定してAnsibleを実行します。Traefikはホストのループバックアドレスでも待ち受け、VM内から疎通を確認できます。

```bash
curl -f -H 'Host: api.yukimiru.iy0306.com' http://127.0.0.1:8080/healthz
curl -f https://api-yukimiru.iy0306.com/healthz
curl -f https://api.yukimiru.iy0306.com/healthz
```

公開準備中は`public_mode: private`でローカルループバックのみを利用できます。

VMの80番および443番ポートが外部から到達できる場合には、`public_mode: direct`を選べます。DNSのAまたはAAAAレコードをVMの公開アドレスに設定し、`acme_email`を指定します。TraefikはLet's Encryptの証明書を取得してHTTPSリクエストを処理します。Cloudflareのプロキシを使う場合は証明書の発行が可能なことを確認し、SSL/TLSモードをFull (strict)に設定します。

## デプロイ

GitHub ActionsでPRおよび`main`の整形、lint、ビルド、単体・結合・E2Eテストと構成チェックを実行します。`main`の全チェックが成功すると、GHCRにコミットSHAをタグとしてイメージを保存します。組織メンバーの確認を経て、現在の`main`だけを`production`タグへ昇格します。

GitHub Actionsの「Atlas apply (pull deployment)」を`main`から手動実行すると、現在の検証済みイメージへのマイグレーションとデプロイを要求できます。組織メンバーに限定されます。Actionsの成功は要求の登録を表し、実際の適用結果はVMのログで確認します。

VMではAnsibleが`yukimiru-release.timer`を管理し、2分ごとに`production`タグを確認します。未適用のダイジェストが見つかると、イメージからマイグレーションファイルを展開してAtlasで適用し、APIを更新します。起動またはTraefikの疎通に失敗した場合は以前のアプリケーションイメージへの復帰を試みます。データベースの変更は別途互換性を考慮してください。

GHCRのイメージが非公開の場合は、ホストのroot Docker設定にパッケージRead権限のみの資格情報を登録します。Ansibleに`ghcr_read_user`と`ghcr_read_token`を渡すと登録できます。GHCRパッケージの書き込み権限は組織の開発者へ限定してください。

以下のVM上のコマンドで状態を確認できます。

```bash
sudo systemctl status yukimiru-release.timer
sudo journalctl -u yukimiru-release.service -n 100
sudo docker compose -f /opt/yukimiru/compose.yaml ps
```

### GitHubからの即時デプロイ、Atlasの計画・適用

VMへ直接アクセスできる環境では、GitHub Actionsからも本番操作を実行できます。Ansibleの`deploy_ci_public_key`へCI専用のed25519公開鍵を渡すと、ユーザー`yukimiru-deploy`を作成します。この鍵で接続すると、Tailscaleネットワークからの`plan`、`apply`、`deploy`のいずれかとGHCRイメージのダイジェストだけを指定できます。

リポジトリのGitHub Environment `production`は`main`からのデプロイだけを許可します。以下のシークレットとタグ設定が必要です。

| 設定 | 内容 |
| --- | --- |
| `TS_OAUTH_CLIENT_ID`、`TS_OAUTH_SECRET` | CIが接続するTailnetのOAuthクライアント |
| `TS_DEPLOY_TAG` | CIのノードタグ（Environment変数、既定は`tag:ci`） |
| `PROD_SSH_HOST`、`PROD_SSH_PORT` | VMのTailscaleアドレスとSSHポート |
| `PROD_SSH_USER` | `yukimiru-deploy` |
| `PROD_SSH_PRIVATE_KEY` | CI専用の接続鍵 |
| `PROD_SSH_KNOWN_HOSTS` | 事前に確認済みのVMのホスト公開鍵 |

CI用のノードタグからVMのSSHポートに接続できるTailnetのアクセスポリシーが必要です。異なる組織の共有VMが接続先の場合は、その管理者にCI用の接続経路を準備してもらってください。環境変数`PROD_DEPLOY_TRANSPORT`に`ssh`を設定すると、リリース昇格後にGitHub Actionsから即時更新します。通常はpull方式のタイマーを利用できます。

### SentryとDatadog

Ansible変数`sentry_dsn`にバックエンドのSentry DSN、`dd_api_key`にDatadogのAPIキーを設定してください。Datadogのサイトは`dd_site`で指定し、既定は`us5.datadoghq.com`です。

Datadog AgentをAPIと同じネットワークで起動し、アプリケーションのDogStatsDメトリクスとVMのシステム情報を収集します。SentryのエラーはDSNの設定先へ転送します。

## バックアップと復旧

マイグレーション前にMariaDBのSQLダンプを`/opt/yukimiru/backups`へ保存します。バックアップの保管先、世代管理、および復元テストは運用担当者が管理してください。

以前のイメージを再デプロイするには、新しいスキーマと以前のアプリケーションの互換性を確認してください。自動リリースを一時停止するには`sudo systemctl stop yukimiru-release.timer`を実行できます。Ansibleの`enable_pull_release=false`で無効化した状態も管理できます。

データベースの復元作業には既存データの保全と停止時間の計画が必要です。バックアップを検証した上で作業してください。

## 参考資料

- [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/)
- [Universal SSLの制約](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/)
- [Traefikの設定](https://doc.traefik.io/traefik/reference/dynamic-configuration/file/)
- [Tailscale GitHub Action](https://tailscale.com/docs/integrations/github/github-action)
- [Datadog AgentのDocker Compose設定](https://docs.datadoghq.com/containers/guide/compose-and-the-datadog-agent/)
