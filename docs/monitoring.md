# 本番の監視

## 実測データの更新監視

APIは起動時と以降1分ごとに、対象機器の最新の実測（`source=measured`）をストレージから1件取得します。画面の閲覧や計測の送信が途絶えても確認を続けます。ダッシュボードと同じく、採取時刻`observed_at`からの経過時間で判定します。古い計測の再送やシミュレーションでは復旧しません。

| 状態 | 判定 | 最初に確認する項目 |
| --- | --- | --- |
| `missing` | 実測が1件もありません | 送信元の機器ID、送信先、実測モード |
| `stale` | 最後の実測から10分を超えています | Raspberry Piの電源、時計、送信タイマー、回線、再送キュー |
| `read_error` | ストレージの読み出しに失敗しました（10秒でタイムアウト） | APIとストレージの疎通、読み出し権限 |
| `fresh` | 10分以内の実測があります | 復旧時は採取時刻が進むことを確認します |

この監視は機器からの実測の更新を対象とします。各センサーの欠測や読み取り失敗はダッシュボードの`sensor_states`で確認してください。`/healthz`は従来どおりストレージの疎通を確認します。実測が止まっていても疎通できれば200を返します。

### 設定と通知

1. Ansible変数`monitored_devices`に対象機器のIDをカンマ区切りで指定します（例 `"roof-01,roof-02"`）。本番用Composeの既定は`roof-01`です。空文字列で停止します。重複や大文字・小文字だけが違うIDは指定できません。APIを単体で起動するときは環境変数`MONITORED_DEVICES`を設定します。単体起動時にこの変数を省略すると監視は無効です。
2. [本番運用手順](production.md)に沿って`dd_api_key`を設定し、AnsibleでComposeと環境変数を更新します。通知先とモニターはDatadogで別途設定します。Datadogが未設定でも、初回と状態変更時にAPIログへ`measured freshness`、`device_id`、`state`が出力されます。
3. Datadogで全対象機器のゲージ`yukimiru.api.measured.state`の初回受信を確認します。毎回、`device_id`ごとに上表の4種類の`state`を送ります。該当する状態は1、残りは0です。
4. [メトリクスモニター](https://docs.datadoghq.com/monitors/types/metric/)を作り、下記の条件で機器ごとに通知します。評価期間の全データがそろうのを待たずに評価します。直近2分に`fresh`が一度でも0なら警報を出し、評価期間内の値がすべて1に戻ると復旧します。[補間](https://docs.datadoghq.com/dashboards/functions/interpolation/)を無効にして、[欠損時の設定](https://docs.datadoghq.com/monitors/configuration/#no-data)は「Show NO DATA and notify」を選びます。警報・復旧・データ欠損の通知先に運用担当者を指定します。

```text
min(last_2m):min:yukimiru.api.measured.state{env:production,service:yukimiru-api,state:fresh} by {device_id}.fill(null) < 1
```

### 通知を受けたとき

VMで対象機器の実測とAPIログを照合します。例の`roof-01`は対象機器のIDに置き換えてください。`latest`が`null`なら未取得です。取得済みなら`latest.observed_at`と`stale`を確認します。

```bash
curl -fsS 'https://api.yukimiru.iy0306.com/api/v1/dashboard?device_id=roof-01&source=measured&history=0'
sudo docker compose -f /opt/yukimiru/compose.yaml logs --since 30m api | grep 'measured freshness'
```

- `missing`や`stale`なら、Raspberry Piで`systemctl status yukimiru-collector.timer`と`sudo journalctl -u yukimiru-collector.service -n 30 --no-pager`を確認します。送信エラーの原因を解消し、新しい実測が届くまで確認します。
- `read_error`なら、`/healthz`の結果とダッシュボードの応答、R2またはMariaDBの接続設定を確認します。
- 「NO DATA」なら、APIとDatadog Agentの稼働、監視対象の設定、DogStatsDへの送信経路を確認します。

動作確認には検証環境の専用機器を使います。未送信で`missing`、実測を送って`fresh`、送信を止めて10分を超えた後の次の確認で`stale`、実測を再開して`fresh`になることを確認します。通知条件の環境タグは検証環境に合わせてください。

## APIの応答時間とTLS証明書の監視

本番VMのDatadog AgentにHTTP Checkを設定します。ブラウザーと同じ公開ホスト`api.yukimiru.iy0306.com`へ、HTTPSで各1分間隔にGETリクエストを送ります。書き込み用のトークンは使用しません。応答本文も通知に含めません。

| 監視項目 | `probe`タグ | 取得するデータ |
| --- | --- | --- |
| ヘルスチェック | `healthz` | HTTP 200、応答時間、TLS検証、証明書の残り日数 |
| ダッシュボード | `dashboard` | HTTP 200、応答時間、TLS検証 |
| 履歴100件 | `history` | HTTP 200、応答時間、TLS検証 |

設定は`deploy/datadog/http_check.d/conf.yaml`で管理します。運用中のVMへ適用する場合は、他サービスや資格情報の設定を変更せずに次を実行できます。

```bash
ansible-playbook -i ansible/inventory.local.yml ansible/datadog-monitoring.yml
```

Datadog Agentは`network.http.response_time`（秒）、`network.http.can_connect`（正常時1）、`http.ssl.days_left`（日）、`http.ssl.seconds_left`（秒）を送信します。`http.can_connect`と`http.ssl_cert`のサービスチェックも使用します。証明書は発行元・ホスト名を検証し、有効期限まで21日で警告、7日で重大な異常を報告します。Traefikは通常、有効期限の30日前から更新を試みます。

### Datadogのモニター

以下のメトリクスモニターを使用します。応答時間と疎通は`probe`ごとに評価し、定期的な計測が途絶えた場合も通知します。通知先は既存の実測データ更新監視と同じ運用担当者です。

| 名前 | 評価 | 警告 | 重大 | データ欠損 |
| --- | --- | --- | --- | --- |
| [APIの応答時間](https://us5.datadoghq.com/monitors/24919457) | 直近5分の平均（秒） | 0.5秒超 | 1秒超 | 10分 |
| [APIの疎通](https://us5.datadoghq.com/monitors/24919861) | 直近3分の最大値 | — | 1未満 | 6分 |
| [TLS証明書の有効期限](https://us5.datadoghq.com/monitors/24919412) | 直近5分の最小値（日） | 21日未満 | 7日未満 | 10分 |

```text
avg(last_5m):avg:network.http.response_time{env:production,service:yukimiru-api} by {probe}.fill(null) > 1
max(last_3m):max:network.http.can_connect{env:production,service:yukimiru-api} by {probe}.fill(null) < 1
min(last_5m):min:http.ssl.days_left{env:production,service:yukimiru-api,probe:healthz}.fill(null) < 7
```

クエリには`env:production,service:yukimiru-api`を指定します。API応答時間の中央値・P95を調べる場合、[直接公開の比較計測](api-performance-2026-12-22.md)も参考にしてください。Agentの定期測定は本番VMからの通信で、利用者の端末からの計測とはネットワーク条件が異なります。

設定やサービスチェックの確認には次のコマンドを使用します。

```bash
sudo docker exec yukimiru-datadog-1 agent check http_check
sudo docker exec yukimiru-datadog-1 agent status
```

TLS検証は警報が発生した場合にも有効なままにします。証明書の有効期限、TraefikのACMEログ、公開DNSとTCP 80/443の到達性を確認してください。

参考資料 [Datadog HTTP Check](https://docs.datadoghq.com/integrations/http_check/)・[Traefikの証明書更新](https://doc.traefik.io/traefik/v3.6/reference/install-configuration/tls/certificate-resolvers/acme/#automatic-certificate-renewal)
