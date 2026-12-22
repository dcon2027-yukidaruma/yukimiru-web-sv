# 本番運用

## アーキテクチャ

```mermaid
flowchart LR
    Pi["Raspberry Pi"] -->|"定期送信・HTTPS"| Traefik["Traefik"]
    Browser["Webブラウザー"] -->|"静的サイトHTTPS"| Worker["Cloudflare Worker"]
    Browser -->|"API HTTPS"| Traefik
    Worker --> R2["R2 / 静的ファイル"]
    Traefik --> API["Go API 青・緑"]
    Traefik -->|"SSE / WebRTC signaling"| Gateway["独立リアルタイム配信"]
    API -->|"計測履歴の保存・取得"| DB[("MariaDB")]
    Gateway -->|"WebRTC DataChannel"| SFU["Cloudflare Realtime SFU"]
    SFU -->|"WebRTC DataChannel"| Browser
    ReadingsR2["R2 / 既存計測データ"] -->|"復元・照合"| DB
    API -->|"履歴・最新値のキャッシュと通知"| Cache[("Redis")]
    Cache -->|"Pub/Sub"| Gateway
    API --> Datadog["Datadog Agent"]
    API --> Sentry["Sentry"]
```

本番APIの公開先は`https://api.yukimiru.iy0306.com`です。リクエストをTraefikで受け付け、計測・照会はGo API、SSEとWebRTCシグナリングは独立した配信サービスへ転送します。MariaDB、Redis、Datadog Agentのポートはホストに公開しません。Raspberry Piからの書き込みにはデータの不正混入を防ぐため、別途共有トークンを設定します。

## 計測履歴のR2移行とリアルタイム配信

Cloudflareで計測専用の非公開R2バケット`yukimiru-readings`と、Realtime SFUアプリ`yukimiru`を作成します。R2のS3 APIトークンには対象バケットのObject Read & Write権限を付与します。SFU App Secretはリアルタイム配信サービスの設定として管理します。

Ansibleの暗号化されたシークレットファイルに以下の設定を追加します。

| 設定 | 値 |
| --- | --- |
| `readings_backend` | `r2`（移行前は`mariadb`） |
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

移行後は通常デプロイでも`readings_backend: r2`とR2の4項目を維持し、R2対応イメージを使います。`r2_migrate_readings`の指定は不要です。以前の手順で移行した環境も、次のAnsible実行前に`readings_backend: r2`を追加してください。

Ansibleは設定の変更前に稼働中の`.env`の`READINGS_BACKEND`とR2設定を確認します。旧形式の`.env`もR2の値が残っていれば移行済みとして扱います。APIは`READINGS_BACKEND=r2`でR2設定が1項目でも欠けると起動を中止します。移行前やローカル開発では、保存先の指定とR2の4項目をすべて省略するとMariaDBを使用します。

### MariaDBへの移行

本番のAPIを`restore-readings`と`GET /api/v1/history`に対応した版に更新し、Atlasで履歴キャッシュ用の世代管理テーブルとトリガーを適用します。フロントのWorkerも`HISTORY_BACKEND=mariadb`に対応する版を配備します。切り替え前はAPIがR2の使用を明示し、Workerは従来のR2履歴を返します。

Tunnel構成では、`deploy/yukimiru-switch-to-mariadb`と`yukimiru-mariadb-backup.service`、`yukimiru-mariadb-backup.timer`を管理用端末から同じディレクトリにコピーし、VMで管理者権限により`bash deploy/yukimiru-switch-to-mariadb`相当を実行します。移行を行うスクリプトは、定期配備と同じロックを取得し、既存MariaDBをバックアップし、公開TunnelとAPIを一時停止します。R2の全観測を`restore-readings`でMariaDBへ取り込みます。主キーが存在する場合は計測内容を照合し、競合があれば停止します。完了時に機器・種別ごとのR2件数とMariaDB件数を確認します。

移行前の`.env`は権限0600で保管します。新しい設定でMariaDBの履歴とヘルスチェックを確認し、設定を確定してから公開Tunnelを再開します。移行が途中で失敗した場合は既存のR2バックエンドを再開し、取り込んだ行は残したまま安全に再実行できます。MariaDBへの移行後に再度R2へ変更する場合は、それ以降のデータをR2へ同期してから配備してください。

今後のAnsible配備では`readings_backend: mariadb`を指定し、R2の4項目を空にしてください。APIは既存の複合主キーを使う期間・カーソル検索と差分同期に対応します。Redisには履歴取得結果を1分間キャッシュします。MariaDBの世代番号を同一トランザクションで更新するため、遅延到着や変更は新しいキャッシュキーに反映されます。Redisが利用できない場合はSQLから読み取ります。

MariaDBへ切り替える際、日次SQLバックアップを有効にします。R2内の既存観測・退避済みスナップショットを保管し、R2向け定期バックアップと監視タイマーは停止します。MariaDBの日次バックアップはVMの`/opt/yukimiru/backups`に保存されます。

SFUの設定がある場合にリアルタイム配信が有効になり、SFUへの接続が失敗しても受信済みデータの永続化は継続します。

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

Ansibleは操作ごとに権限`0600`の一時ファイルを作成し、Composeの`--env-file`で候補設定を渡します。`-e operation=plan`は移行計画を表示し、`-e operation=apply`はデータベースの移行までを実行します。どちらも稼働設定の`/opt/yukimiru/.env`を更新しません。

通常の`deploy`では、Traefik経由の疎通と稼働中のAPIイメージを確認してから、候補設定を`.env`として確定します。失敗した場合は元の`.env`が残るため、実際のコンテナの状態も確認してください。定期配備は記録と稼働中の正常なAPIコンテナの両方が対象イメージに一致した場合に更新を見送ります。

VMにビルド済みのローカルイメージがある場合は、`-e api_image=yukimiru-api:local -e api_local_build=true`を使用できます。イメージのタグを実際のものに置き換えてください。

## 旧Cloudflare Tunnel構成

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

## 直接HTTPS公開

本番では`public_mode: direct`を使用します。DNSのAレコードをVMの公開アドレスに向け、Cloudflareのプロキシを無効にします。Traefikが80番をHTTPSへリダイレクトし、443番でLet's Encryptの証明書を使用します。`acme_email`を設定し、両ポートを外部から到達可能にしてください。APIドメインはWorkerに登録しません。

稼働中のTunnel構成から切り替える場合は、APIやデータベースを再配備せず、`ansible/direct-ingress.yml`でTraefikを準備します。

```bash
ansible-playbook -i ansible/inventory.local.yml ansible/direct-ingress.yml -e acme_email=OPERATOR_EMAIL
```

外部からTCP 80/443へ到達できることを確認し、APIドメインをWorkerから解除してDNSのみのAレコードを登録します。DNSの反映後、必要に応じてTraefikを再起動してACME認証を再試行します。証明書が有効になり`curl -fsS https://api.yukimiru.iy0306.com/healthz`が成功したら、`-e retire_tunnel=true`を付けて同じプレイブックを再実行します。旧Tunnelのコンテナーを停止し、環境ファイルからTunnelプロファイルを外します。通常のAnsible配備では`public_mode: direct`を指定してください。


## デプロイ

GitHub ActionsでPRおよび`main`の整形、lint、ビルド、単体・結合・E2Eテストと構成チェックを実行します。`main`の全チェックが成功すると、GHCRにコミットSHAをタグとしてイメージを保存します。組織メンバーの確認を経て、現在の`main`だけを`production`タグへ昇格します。

組織のメンバーを読み取れる（Members: read）トークンを、リポジトリから利用できるActionsシークレット`ATLAS_MEMBERS_TOKEN`に登録します。CIが昇格と即時デプロイに明示的に渡すシークレットはこの1件だけです。手動実行でも同じシークレットを使うため、`production`環境には同名の値を登録しないでください。GitHub APIとGHCRの操作にはGitHubが自動発行する`GITHUB_TOKEN`を使います。

GitHub Actionsの「Atlas apply (pull deployment)」を`main`から手動実行すると、現在の検証済みイメージへのマイグレーションとデプロイを要求できます。組織メンバーに限定されます。Actionsの成功は要求の登録を表し、実際の適用結果はVMのログで確認します。

VMではAnsibleが`yukimiru-release.timer`を管理し、2分ごとに`production`タグを確認します。未適用のダイジェストが見つかると、イメージからマイグレーションファイルを展開してAtlasで適用し、APIを更新します。APIは青（`api`）と緑（`api-green`）の2スロットを交互に使います。待機側のコンテナーのヘルスチェックとTraefik経由の事前疎通が成功したら、Traefikの動的設定をアトミックに更新します。`/healthz`の応答と`X-Yukimiru-Deployment-Slot`ヘッダーで切り替えを確認してから環境ファイルを確定し、10秒のドレイン時間を経て旧APIを停止します。候補の起動や切り替えに失敗した場合は、旧APIを継続使用し、必要に応じてTraefikの旧設定を復元します。

GHCRのイメージが非公開の場合は、ホストのroot Docker設定にパッケージRead権限のみの資格情報を登録します。Ansibleに`ghcr_read_user`と`ghcr_read_token`を渡すと登録できます。GHCRパッケージの書き込み権限は組織の開発者へ限定してください。

以下のVM上のコマンドで状態を確認できます。

```bash
sudo systemctl status yukimiru-release.timer
sudo journalctl -u yukimiru-release.service -n 100
sudo docker compose -f /opt/yukimiru/compose.yaml --profile green --profile realtime ps
sudo sh -c 'cd /opt/yukimiru && /usr/local/sbin/yukimiru-api-slot active'
```

通常のAPIイメージ更新でTraefikやDBを再起動する必要はありません。前後のAPIが一時的に並行稼働するため、マイグレーションは旧バージョンと互換性がある変更から段階的に適用してください。SSEとWebRTCの接続は独立した配信サービスに維持され、通常のAPI更新では再接続が不要です。ストレージ方式の変更、Traefik自体の更新、インフラの障害は無停止更新の対象外です。

既存VMに本方式を初めて導入するときは、リリースタイマーを止め、実行中リリースが終了したことを確認した上で、新しい`deploy/compose.yaml`、`yukimiru-api-slot`、`yukimiru-release`、`yukimiru-poll-release`をAnsibleと同じ配置先に設置します。現在の`api`とTraefikはそのまま稼働させ、タイマーを再開すると次の更新から切り替えが有効になります。

### リアルタイム配信の独立したライフサイクル

同一のイメージを用途別のサービスとして実行します。通常のAPIは`YUKIMIRU_SERVICE_MODE=api`で計測を保存し、Redisの`yukimiru:readings:v1:<DB番号>`チャンネルへ通知します。`realtime`は`YUKIMIRU_SERVICE_MODE=realtime`で動作し、Redisの通知を受けてSSEとCloudflare Realtime SFUへ配信します。APIと配信サービスを別々に起動しても、ブラウザーのURLは変わりません。Traefikが`/api/v1/events`と`/api/v1/realtime/`を配信サービスへ転送します。

配信サービスはDB接続を必要とせず、Redisへの接続とPub/Sub購読、SFUを使う場合はPublisherの接続が成立するまで正常と判定されません。`REALTIME_IMAGE`に不変のイメージ参照を保持し、定期リリースは`API_IMAGE`だけを変更します。通常のAnsible配備でも既存の配信コンテナーは再作成されません。

既存稼働VMを分離する場合はタイマーを停止し、リリースロックを取得して実行中のリリースがないことを確認します。新しいComposeとスロット管理コマンドを導入します。旧APIを稼働させたまま、分離対応済みの検証済みイメージを`.env`の`REALTIME_IMAGE`に固定し、`API_SERVICE_MODE=api`を設定します。`docker compose --profile realtime up -d --wait --no-deps realtime`で配信サービスを起動し、`yukimiru-api-slot enable-realtime .env`で事前疎通を確認してルートを追加します。タイマーを再開すると次回更新からAPIだけを切り替えます。初回分離では旧APIに残っていた既存接続が終了すると再接続が発生します。

配信サービス自体を意図的に更新する場合は、Ansible実行時に`-e realtime_image=ghcr.io/dcon2027-yukidaruma/yukimiru-web-sv@sha256:IMAGE_DIGEST`を別途指定します。配信サービス自身の再作成中はSSEやWebRTCが再接続する可能性があります。Redis通知には互換性を維持し、通知形式の変更は配信側で新旧形式を受け取れるようにしてからAPIを更新してください。

### 1万人規模のSFU接続受付

SFUの閲覧者への配信はCloudflareに任せ、GoのRealtimeゲートウェイはPublisherとシグナリングを担当します。新規SFUセッション作成は並行128件、毎秒150件（初期バースト128件）を上限とし、回答・DataChannel割り当てには別枠256件を確保します。接続確立中の予約は最大4,096件、45秒で失効します。容量超過時は429と、次回受付時刻を分散した `Retry-After`（2〜60秒）を返します。これらの設定は1台のゲートウェイを対象とし、接続確立済みの閲覧者数の上限ではありません。

`/api/v1/realtime/session?protocol=2` は、旧 `readings-*` チャネルと並行して `readings-v2-*` のコンパクトなDataChannelを提供します。観測値、センサー状態、サーバー時刻、候補メタデータのリビジョンを配信します。20秒毎のハートビートに最新観測時刻が含まれ、更新を取り逃した画面は必要なときに再取得します。旧クライアント向けのチャネルと10秒間隔のハートビートも利用可能です。公開APIで受け付ける `history=0&cache=1` の最新値と `history/view?cache=1` の履歴応答はそれぞれ1秒・2秒キャッシュします。履歴SQLは従来通り同時4件、待機を含む固有クエリは64件までに制限します。SSEフォールバックは最大512接続です。

`realtime.signaling`（result:offered/completed/busy/unavailable）と既存の `realtime.publications` を監視します。ゲートウェイを複数レプリカに拡張する場合は共有シグナリングストアと受付数の全体調整が必要です。SFUの料金は転送量に応じるため、[公式料金](https://developers.cloudflare.com/realtime/sfu/platform/pricing/)の月間無料枠と実使用量を確認してください。

#### QAエミュレーター比較（2026-12-22）

ラズパイエミュレーターの計測値、QA VM（Linux・2 vCPU）、SFU HTTPモック（各呼出し300ms、ICE待ちを1秒＋0.5秒で模擬）で比較しました。旧・新とも実際のGoシグナリングHTTPハンドラーを通した試験です。接続完了状態はSFUモックが保持し、Cloudflareの実際のWebRTC接続および公開回線の容量を測定する試験ではありません。

| 指標（10,000人） | 改善前 | 改善後 |
| --- | ---: | ---: |
| 全員のシグナリング完了 | 171.30秒 | 71.66秒 |
| P95 | 128.08秒 | 65.93秒 |
| 受付容量応答 | 28,886 | 9,223 |
| SFU API要求 | 40,000 | 40,000 |
| SFUに送る計測JSON | 2,754 B | 957 B |

最新ダッシュボードのHTTP試験（2 CPU設定、10,000要求、HTTP接続プール128、150msの偽ストレージ）では10,000回のストレージ取得が1回に減り、完了時間は12.57秒から0.44秒になりました。PionのローカルWebRTC試験では旧・新チャネル、ハートビート、Publisher再接続を検証します。

再現コマンド（テスト環境のみ）

```sh
GOMAXPROCS=2 YUKIMIRU_TEST_VIEWERS=10000 YUKIMIRU_SFU_OPTIMIZED=1 YUKIMIRU_TEST_READINGS=/tmp/readings.json go test ./internal/cloudflare -run '^TestSFUConnectionBurst$' -count=1 -v
GOMAXPROCS=2 YUKIMIRU_API_VIEWERS=10000 go test ./internal/api -run '^TestUnitDashboardHTTPBurst$' -count=1 -v
```

フロントの `NEXT_PUBLIC_SFU_SCALE=1` を配信する前にAPIと固定Realtimeイメージを更新し、旧クライアント・protocol=2双方の疎通を確認します。ゲートウェイ自身の更新時に接続が一度再確立されます。本番負荷試験は行っていません。

### GitHubからの即時デプロイ、Atlasの計画・適用

VMへ直接アクセスできる環境では、GitHub Actionsからも本番操作を実行できます。Ansibleの`deploy_ci_public_key`へCI専用のed25519公開鍵を渡すと、ユーザー`yukimiru-deploy`を作成します。この鍵で接続すると、Tailscaleネットワークからの`plan`、`apply`、`deploy`のいずれかとGHCRイメージのダイジェストだけを指定できます。

リポジトリのGitHub Environment `production`は`main`からのデプロイだけを許可します。以下のシークレットとタグはこの環境に設定します。即時デプロイや手動のAtlas操作では、必要なシークレットが欠けていると接続前に停止します。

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

公開APIの応答時間とTLS証明書の有効期限は[HTTP Check](monitoring.md#apiの応答時間とtls証明書の監視)で監視します。

## R2移行後にMariaDBやRedisを待たずに起動する

R2への移行が完了したVMで、MariaDBやRedisの障害によりAPIを新規起動できないときに使います。配備済みの`.env`とローカルに残っているイメージを使います。リリースの更新、MariaDBからの移行、Atlasの計画・適用には通常の手順を使ってください。移行が中断した場合は、先に移行を再実行して完了を確認します。

1. VM上でタイマーの稼働状態を記録し、`sudo systemctl stop yukimiru-release.timer`を実行します。`sudo systemctl is-active yukimiru-release.service`で実行中のリリースが終了したことを確認します。復旧中はAnsibleとGitHub Actionsからの配備も止めます。
2. `/opt/yukimiru/.env`の保存先がR2で、4項目の設定が移行先と一致することを確認します。元のComposeファイルを読み込むため、DBとRedisのパスワード設定も残してください。
3. 管理端末のリポジトリで、`DEPLOY_HOST`に配備先のSSH接続名を指定して実行します。`direct`構成では`-f -`の直前に`-f /opt/yukimiru/compose.direct.yaml`を追加します。

```bash
slot=$(ssh "$DEPLOY_HOST" "sudo -n sh -c 'cd /opt/yukimiru && /usr/local/sbin/yukimiru-api-slot active'")
ssh -T "$DEPLOY_HOST" "sudo -n flock -n /run/lock/yukimiru-release.lock \
  docker compose --profile green --env-file /opt/yukimiru/.env \
  -f /opt/yukimiru/compose.yaml -f - up -d --wait --pull never $slot traefik" < deploy/compose.r2.yaml
```

追加のCompose設定は標準入力から渡します。R2の設定が欠けていると起動前に停止します。MariaDB、Redis、Atlasを起動せず、APIはキャッシュを使わずに候補を計算します。Redis経由のインスタンス間通知も停止します。復旧用のAPIはcombinedモードでSSEとWebRTCも提供します。起動後、VM上で`sudo sh -c 'cd /opt/yukimiru && flock -n /run/lock/yukimiru-release.lock /usr/local/sbin/yukimiru-api-slot disable-realtime'`を実行して、配信パスを稼働側APIへ戻します。起動対象には稼働側APIスロットとTraefikを指定し、必要な場合は`cloudflared`や`datadog`も追加します。既存のDBとキャッシュを残すため、`down`や`--remove-orphans`は使いません。

VM上で次のコマンドを実行します。`/healthz`が200を返し、機器の次の送信後に`latest.observed_at`が更新されることを確認します。機器IDは実際の値に置き換えてください。

```bash
curl -fsS -H 'Host: api.yukimiru.iy0306.com' http://127.0.0.1:8080/healthz
curl -fsS -H 'Host: api.yukimiru.iy0306.com' 'http://127.0.0.1:8080/api/v1/dashboard?device_id=roof-01&source=measured&history=0'
```

MariaDBとRedisの復旧後は追加設定を外し、通常のAnsible配備でバックアップとAtlasの検査を経て起動します。タイマーは復旧前の状態に合わせて`enable_pull_release`を指定します。

隔離検証には`go test -count=1 -race ./cmd/yukimiru-api ./internal/cloudflare -run '^TestR2Recovery'`を使います。Docker Composeで起動対象と依存関係を検証し、メモリ上の模擬R2で保存、再起動後の読み取り、候補計算を確認します。

## バックアップと復旧

R2移行後の新規計測はSQLダンプに含まれません。移行時に[計測履歴の定期退避と隔離復元](r2-backup.md)に従い、専用プレイブックで毎日2時（日本時間）の退避と監視を設定してください。初回退避と復元照合を行い、以後は正常終了した7世代を保持します。通常のAPI配備からは独立して動作します。

マイグレーション前にMariaDBのSQLダンプを`/opt/yukimiru/backups`へ保存します。バックアップの保管先、世代管理、および復元テストは運用担当者が管理してください。

配備時はバックアップ先の空き容量から1 GiBを引いた値をダンプの上限とします。容量が確認できない場合、空きが1 GiB以下の場合、ダンプが上限に達した場合や出力が空の場合は、移行前に処理を止めます。既存のバックアップは自動削除しません。

同じダイジェストへの自動配備が3回続けて失敗すると、その候補への自動配備を停止します。試行回数は配備開始時に`/opt/yukimiru/.release-attempts`へ記録するため、中断した試行も含みます。上限に達した失敗はサービスのログに記録し、`wall`でVMにログイン中の利用者へ通知します。停止中もタイマーは新候補を確認し、同じ候補の間はサービスが失敗状態になります。

ログと`df -h /opt/yukimiru/backups`で原因を確認し、対処後に新しいダイジェストを公開するか、VMで次のように対象のダイジェストを指定して1回再試行します。配備に成功すると試行回数を消去します。同じイメージに`production`タグを付け直しても再試行は行いません。

```bash
sudo /usr/local/sbin/yukimiru-release deploy sha256:IMAGE_DIGEST
```

以前のイメージを再デプロイするには、新しいスキーマと以前のアプリケーションの互換性を確認してください。自動リリースを一時停止するには`sudo systemctl stop yukimiru-release.timer`を実行できます。Ansibleの`enable_pull_release=false`で無効化した状態も管理できます。

データベースの復元作業には既存データの保全と停止時間の計画が必要です。バックアップを検証した上で作業してください。

## 参考資料

- [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/)
- [Universal SSLの制約](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/)
- [Traefikの設定](https://doc.traefik.io/traefik/reference/dynamic-configuration/file/)
- [Tailscale GitHub Action](https://tailscale.com/docs/integrations/github/github-action)
- [Datadog AgentのDocker Compose設定](https://docs.datadoghq.com/containers/guide/compose-and-the-datadog-agent/)
