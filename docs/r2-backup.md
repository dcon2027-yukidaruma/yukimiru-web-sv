# R2の計測履歴を退避して復元する

## 退避範囲と保存先

`yukimiru-r2-backup.timer`は毎日2時（日本時間）に、計測用バケットの`readings/v1/`以下を全ページ列挙します。実測とシミュレーションの全機器を対象にします。静的サイトとMariaDBは対象外です。停止中に予定時刻を過ぎた場合は次回起動時に実行します。

初回は全件を取得します。以後はAPIが上書きしない仕様を利用し、キーとETagが前回の記録に一致する計測を再利用します。追加分は取得対象のETagを指定して読み込みます。空の一覧、既存キーの消失・変更、形式や内容の不整合を検出した場合は退避を中止します。列挙中の追加分が次回に回ることがあります。復元できる範囲は最後に成功した退避に含まれる計測までです。

保存先は退避用ホストの`/var/lib/yukimiru-r2-backup/`です。各世代は開始時刻（UTC）を名前に持つ独立したSQLiteファイルです。全件を読み直して照合してから保存を確定し、成功した直近7世代を残します。手動実行も1世代に数えます。作業領域を含めて8世代分以上の空き容量を確保してください。

## 初回設定

1. APIとは別のUbuntuホストに、アクセス制限と暗号化を施した保存領域を用意します。API配備用とは別の`~/.config/yukimiru/backup-inventory.yml`に退避用ホスト`yukimiru-backup`だけを登録します。
2. 計測バケット専用のObject Read Onlyトークンを発行します。Ansible Vaultで管理する`~/.config/yukimiru/backup-secrets.yml`に`r2_endpoint`、`r2_bucket`、`r2_backup_access_key_id`、`r2_backup_secret_access_key`を設定します。API用の書き込み鍵は渡しません。
3. 成功時にHTTPSのGETを受け取る外部監視先を`r2_backup_heartbeat_url`に設定し、30時間届かない場合に運用担当者へ通知します。送信するリクエストに計測データは含みません。この設定を省略する場合は監視側から毎時`check`を実行し、非ゼロ終了と監視不能を通知してください。
4. [本番運用](production.md#vmを準備する)と同じAnsible環境でタイマーを設定します。APIの配備や更新だけではタイマーは設定されません。

```bash
.venv/bin/ansible-playbook -i ~/.config/yukimiru/backup-inventory.yml ansible/r2-backup.yml \
  --limit yukimiru-backup -e "@$HOME/.config/yukimiru/backup-secrets.yml" --ask-vault-pass
```

移行後、退避用ホストで初回処理とタイマーの次回実行時刻を確認します。

```bash
sudo systemctl start yukimiru-r2-backup.service
sudo systemctl list-timers yukimiru-r2-backup.timer
sudo /usr/local/sbin/yukimiru-r2-backup check
```

`check`は最新世代のファイル名を含むパスを表示します。未作成、開始から30時間超、検証失敗の場合は非ゼロで終了します。サービスの異常終了も監視してください。通知を受けたら`sudo journalctl -u yukimiru-r2-backup.service -n 50`で失敗箇所を確認し、空き容量、読取権限、接続、時刻と監視先を点検します。キーの消失・変更時は過去の正常世代を保全し、削除や誤った接続先の有無を調べてください。破損世代は別の保護領域に隔離します。監視先への送信だけが失敗した場合は、退避済みの世代を`check`で確認できます。原因を解消後、初回と同じコマンドで再実行し、監視の回復を確認します。

## 復元訓練

CIと同じ模擬履歴を使い、R2に接続せずに再現できます。

```bash
python3 -B -m unittest discover -s deploy -p test_r2_backup.py -v
```

テストでは初回退避後に実測を1件追加します。次の退避だけを残し、新規ディレクトリに復元します。`roof-01`の実測1,002件とシミュレーション1件、`roof-02`の実測1件について件数、最新観測時刻、全JSONのバイト列と集計ハッシュを元の履歴と照合します。

初回設定後と毎月、実際の正常世代でも訓練します。対象のSQLiteファイルを暗号化した経路で隔離ホストにコピーします。書き込み鍵や本番の接続設定は不要です。ホストにはPython 3.10以上とこのリポジトリの`deploy/r2_backup.py`を用意します。例のファイル名は対象世代に置き換えてください。

```bash
umask 077
python3 -I deploy/r2_backup.py restore 20261221T170000Z.sqlite3 ./recovery-20261221
```

`restore`はアーカイブを検証後、新規ディレクトリだけに元のオブジェクトキーと同じ階層でJSONを復元します。既存の出力先は拒否します。復元ファイルを再読込し、機器・種別ごとの件数、最新時刻と内容を退避時の記録と照合します。`sha256`はキー昇順に各JSONのSHA-256の生バイト列を連結して再度SHA-256を計算した値です。

終了コード0と出力された`device_id`、`source`、`count`、`latest`、`sha256`を世代名とともに記録します。照合失敗時の出力先は使用せず、別の正常世代で新しい復元先を指定してください。訓練後はコピーと復元データを保管規程に従って処理します。本番障害時も、まず隔離復元で回収できた範囲と未回収期間を特定します。本番バケットへの書き戻しや切り替えはこのコマンドでは行いません。

## 本番で暗号化し別ホストにも保存する構成

専用トークンで別ホストから直接取得する構成の代わりに、次の構成を選べます。両方で同じバックアップタイマーを使うため、同一ホストに両方のプレイブックを適用しないでください。

- 本番の root が API の設定から有効期限1時間の [R2一時認証情報](https://developers.cloudflare.com/r2/api/s3/temporary-credentials/)を生成します。専用ユーザーには対象バケットの `readings/v1/` 読み取り権限だけを渡します。作業領域は `/run` の tmpfs です。復元試験も含めて最新世代の3倍以上の空きを確保します。
- 本番では毎日2時に前回分を復号して差分を取得し、age で暗号化後に復号結果を照合します。`/var/lib/yukimiru-r2-archives` に7世代を保存します。復号には本番の `/etc/yukimiru-r2/keys/identity` または別保管の復旧用秘密鍵のどちらかを使えます。
- 受信先は `/var/lib/yukimiru-r2-copy` に暗号化済みの7世代を保存します。送信元とコマンドを制限した専用 SSH 鍵を使い、転送先の既存ファイルは上書きしません。1件の上限は512 MiBです。転送失敗時は本番の正常世代を残します。
- 毎時30分に最新世代の30時間以内の鮮度・復号・全件照合と副本の SHA-256 を検証します。Agent に `yukimiru.backup.r2.health`（成功1、失敗0、タグ `env:production,service:yukimiru-backup`）を送ります。Datadogで失敗と監視データの欠落を通知します。

### 設定と確認

インベントリは Git の外で管理し、既存の管理用 SSH 接続先を `yukimiru-production` と `yukimiru-backup` に指定します。両ホストで Ubuntu と OpenSSH 10.6p2（本番クライアントは `/opt/openssh-10.6p2/bin/`、受信先は ML-DSA-44 + Ed25519 ホスト鍵）を使う構成です。`all.vars` に送信元の Tailscale IPv4 `backup_source`、受信先の Tailscale IPv4 `backup_peer`、別保管の age または SSH Ed25519 **公開鍵**（コメントなし）`backup_recipient` を設定します。受信先のアカウント `yukimiru-copy` は本用途専用です。

```bash
ansible-playbook -i ~/.config/yukimiru/backup-inventory.yml ansible/r2-encrypted.yml
# 本番ホストで初回と障害復旧時に実行
sudo systemctl start yukimiru-r2-backup.service
sudo systemctl start yukimiru-r2-check.service
sudo systemctl start yukimiru-r2-drill.service
sudo journalctl -u yukimiru-r2-drill.service -n 10
systemctl list-timers 'yukimiru-r2*'
```

転送エラー時は両ホストの時刻、空き容量、SSH接続と鍵を確認し、解消後に上記3サービスを順番に実行します。復元試験では一時ディレクトリへの書き出しと再照合を行い、自動で片付けます。月次と復旧鍵変更後にも実施してください。

本番を失った場合は一般環境の暗号化済み副本を管理用接続で隔離ホストへ転送します。空の保護領域で `umask 077` を設定し、`age -d -i 復旧用秘密鍵 -o snapshot.sqlite3 対象世代.sqlite3.age` で復号後、`python3 -I deploy/r2_backup.py restore snapshot.sqlite3 復元先` を実行します。復元先は未作成のディレクトリを指定します。照合を終えてから上記の復旧手順に進みます。
