# bambuctl serve 設計書

GitHub のリポジトリを見張り、新しいコミットで増えたり変わったりしたモデルを、自動で Bambu Lab のプリンタ(A1 mini)で印刷するサービスです。ArgoCD がリポジトリの内容をクラスタへ反映するのと同じように、リポジトリにあるモデルを「印刷されているべきもの」とみなし、まだ印刷していないものを印刷します。

今の bambuctl のサブコマンド `bambuctl serve` として作り、k8s の上で動かします。スライス、FTPS での送信、MQTT での印刷開始と進捗の取得は、今のコードをそのまま使います。

## 1. 目的と範囲

### やること

- 登録したリポジトリのブランチを見張り、新しいコミットで変わったモデルを待ち行列に入れて、順に印刷する。
- 印刷するファイルと印刷の条件は、リポジトリに置く `bambu.yaml` で決める。
- Web 画面で状態を見て、操作する。GitHub でログインし、同じ画面からリポジトリを登録する。
- 出来事を Discord の Bot で知らせる。`confirm` モードでは、Discord のメッセージのボタンで次の印刷に進める。
- k8s の上で動かす。Bambu Studio はイメージに入れず、init container で公式のリリースから取ってくる。

### やらないこと(少なくとも MVP では)

- 非公開リポジトリの見張り。公開リポジトリだけを対象にする。
- 複数のプリンタ。設定とデータの形は複数台を見込んでおくが、MVP は 1 台。
- インターネットへの公開。画面は LAN の中だけで使う。
- プレートが空いたことの自動検出。A1 mini にはそのためのセンサーがない。

## 2. 決めたこと

| 項目 | 決定 |
|---|---|
| プレートを空ける運用 | 既定は完全自動(`auto`)。push の前に人がプレートを空ける。「プレートを空けた」を押すまで待つ `confirm` モードも選べる。押すのは画面か Discord のボタン |
| 新しいコミット | 承認なしで待ち行列に入れる |
| 動かす場所 | 常に動いている k8s クラスタ(amd64)。プリンタと同じ LAN |
| リポジトリ | 公開リポジトリ |
| 画面 | LAN の中だけ。GitHub でログインし、同じ画面でリポジトリを登録する |
| 通知 | Discord。Webhook は使わず、Bot に一本化する(ボタンを使うため) |
| `bambu.yaml` の印刷条件だけの変更 | 印刷し直さない |
| 置き場所 | sat0ken/bambuctl に `bambuctl serve` として足す |
| Bambu Studio | イメージに入れない。init container で取ってきて展開する |

## 3. 全体の構成

```mermaid
flowchart LR
  gh[(GitHub<br>公開リポジトリ)]
  ghapi[GitHub<br>OAuth / API]
  rel[(Bambu Studio の<br>公式リリース)]
  user([ブラウザ<br>LAN 内])
  discord[Discord<br>Bot / Gateway]
  printer[A1 mini]

  subgraph pod[Pod: bambuctl serve]
    init[init container<br>fetch-slicer]
    watcher[見張り]
    queue[待ち行列]
    worker[印刷係]
    web[画面と API]
    notify[通知]
    db[(SQLite)]
  end
  pvc[(PVC)]

  rel -- 1 回だけ取得 --> init
  init -- 展開 --> pvc
  gh -- git ls-remote / fetch --> watcher
  watcher --> queue
  queue --> worker
  worker -- FTPS 990 / MQTT 8883 --> printer
  printer -- 状態の報告 --> worker
  user <--> web
  web <--> ghapi
  worker --> notify <--> discord
  db --- pvc
```

1 つのプロセスの中で、次の部品が goroutine として動きます。

| 部品 | 役割 |
|---|---|
| 見張り(watcher) | アプリごとに、一定の間隔で新しいコミットを確かめ、印刷するファイルを待ち行列に入れる |
| 待ち行列(queue) | ジョブの順番と状態を持つ。SQLite に保存する |
| 印刷係(worker) | プリンタ 1 台に 1 つ。プリンタが空いていれば次のジョブを取り出し、スライス、送信、印刷開始、進捗の見張りまで行う |
| プリンタ接続 | MQTT の接続を張りっぱなしにし、状態を保つ。切れたらつなぎ直す |
| 画面と API | HTML の画面、操作の API、変化を送る SSE |
| 通知 | Discord の Bot としてメッセージを送り、ボタンが押されたことを受け取る |

## 4. 言葉

| 言葉 | 意味 | ArgoCD で近いもの |
|---|---|---|
| アプリ | 見張る対象。リポジトリ、ブランチ、`bambu.yaml` のあるフォルダ、使うプリンタの組 | Application |
| 印刷対象 | `bambu.yaml` に合うファイルの、あるプレート | リソース |
| 印刷記録 | 印刷対象を、中身のハッシュ(git の blob ID)とプレート番号で記録したもの。これがあれば印刷済み | Synced |
| ジョブ | 1 回の印刷。待ち行列の 1 件 | Sync の 1 回 |

## 5. リポジトリ側の設定: `bambu.yaml`

アプリに登録したフォルダの `bambu.yaml` を読みます。ファイルの場所は、このファイルのあるフォルダからの相対パスで書きます。

```yaml
version: 1

# すべての項目に効く既定値(省略可)
defaults:
  process: 0.20mm Standard @BBL A1M
  filaments: [Bambu PLA Basic @BBL A1M]

prints:
  - file: case/top.3mf          # Bambu Studio のプロジェクト
    plates: [1, 2]              # プレートごとに 1 件ずつ印刷する(既定 [1])
    ams: [0, 2]                 # AMS lite の割り当て(既定は外部スプール)

  - file: case/*.gcode.3mf      # スライス済みのファイル。そのまま送る
    timelapse: true

  - file: parts/*.stl           # 形状だけのファイル。プロファイルでスライスする
    process: 0.12mm Fine @BBL A1M
```

### 項目

| 項目 | 意味 | 既定値 |
|---|---|---|
| `version` | 書式の版。今は 1 | 必須 |
| `defaults` | 下の `prints` の各項目の既定値 | なし |
| `prints[].file` | ファイルの場所。`*` と `?` が使える(`path.Match`)。`**` は使えない | 必須 |
| `prints[].plates` | 印刷するプレート | `[1]` |
| `prints[].ams` | AMS の割り当て(`print.ams` と同じ書き方) | 外部スプール |
| `prints[].bed_level` / `flow_cali` / `vibration_cali` / `timelapse` | 印刷時の設定(`print` の同名の項目と同じ) | サーバーの設定ファイルの値 |
| `prints[].machine` / `process` / `filaments` / `bed_type` | 形状だけのファイルをスライスするプロファイルと造形プレート(`slicer` の同名の項目と同じ) | サーバーの設定ファイルの値 |

値は、項目に書いた値、`defaults`、サーバーの設定ファイル(`config.yaml`)の順に選びます。

- `bambu.yaml` に知らないキーがあれば、そのコミットは取り込まず、アプリにエラーを表示して Discord で知らせます。設定ファイルと同じく、書き間違いを見逃さないためです。
- 1 つのファイルが複数の項目に合うときは、先に書いた項目を使います。
- 機種の確認(`printer_model`)、使用中のプリンタには送らない確認など、今の bambuctl の確認はすべてそのまま効きます。

## 6. 新しいコミットの見つけ方

### 6.1 流れ

アプリごとに、`poll_interval`(既定 5 分)ごとに次を行います。画面の「今すぐ確かめる」でも同じことをします。

1. `git ls-remote <repo> refs/heads/<branch>` で最新のコミットを調べる。前回と同じなら終わり。
2. リポジトリごとのクローン(PVC の上、`--filter=blob:none` の部分クローン)に `git fetch` する。ファイルの中身は、印刷するときに必要なものだけを取ってくる。
3. 新しいコミットの `bambu.yaml` を読み、`git ls-tree -r` のファイル一覧と突き合わせて、印刷対象(パス、blob ID、プレート)を並べる。
4. 印刷記録にない印刷対象を、印刷する候補にする。
5. 候補ごとに、前回のコミットからの間にそのファイルを変えたコミットを調べる。すべてのメッセージに `[skip print]` があれば、印刷せずに記録だけする(状態 `skipped`)。
6. 候補の数が `max_jobs_per_sync`(既定 5)を超えたら、すべて保留(`held`)で待ち行列に入れ、Discord で知らせる。誤ったコミットで大量に印刷しないための歯止めです。
7. 残りを待ち行列に入れ、印刷記録を `queued` にする。前回のコミットを新しいものに更新する。

### 6.2 印刷済みの判断

印刷記録の鍵は「アプリ、パス、blob ID、プレート」です。

| 変更 | 印刷するか | 理由 |
|---|---|---|
| ファイルの中身を変えた | する | blob ID が変わる |
| 新しいファイルを足した | する | 記録がない |
| `bambu.yaml` に項目を足し、既にあったファイルが新しく対象になった | する | そのファイルの記録がない |
| ファイル名を変えた、フォルダを移した | しない | 同じパスでなくても、同じ中身の記録があれば印刷済みとみなす |
| 差し戻して前の中身に戻した | しない | 前の中身の記録がある |
| `bambu.yaml` の印刷条件(AMS など)だけを変えた | しない | 中身が変わっていない(決めたこと) |
| ファイルを消した | しない | 何もしない |

印刷し直したいときは、画面の履歴の「もう一度印刷」を押します。

### 6.3 アプリを登録したとき

登録した時点のコミットにある印刷対象は、すべて `baseline` として記録し、印刷しません。登録しただけで全部が印刷されるのを防ぐためです。以後の新しいコミットから印刷します。

### 6.4 強制 push

前回のコミットが新しいコミットの祖先でない(強制 push された)ときは、5 の `[skip print]` の判断には新しいコミットのメッセージだけを使います。印刷記録は中身で判断するので、それ以外は変わりません。

## 7. 待ち行列とジョブ

### 7.1 ジョブの状態

```mermaid
stateDiagram-v2
  [*] --> queued
  [*] --> held: 大量の変更
  held --> queued: 解除
  queued --> slicing: 印刷係が取り出す
  slicing --> uploading
  uploading --> starting
  starting --> printing
  printing --> finished
  printing --> failed
  slicing --> failed
  uploading --> queued: プリンタが使用中になった
  uploading --> failed
  starting --> failed
  queued --> canceled
  held --> canceled
  finished --> [*]
  failed --> [*]
  canceled --> [*]
```

ジョブには、取り込んだ時点の情報を保存します。リポジトリ、コミット(SHA、メッセージ、作者)、パス、blob ID、プレート、`bambu.yaml` から決めた印刷条件です。あとで `bambu.yaml` が変わっても、そのジョブの条件は変わりません。

### 7.2 印刷係の動き

プリンタ 1 台につき 1 つの印刷係が、次を繰り返します。

1. 待ち行列が一時停止中、プリンタにつながっていない、プリンタが使用中(PREPARE / SLICING / RUNNING / PAUSE)、のどれかなら待つ。Bambu Studio やスマートフォンのアプリから始めた印刷も「使用中」として待つ。
2. `confirm` モードで、前の印刷のあとにまだ「プレートを空けた」が押されていなければ待つ(画面か Discord のボタン、7.4)。
3. `queued` のジョブのうち、順番が一番前のものを取り出す。
4. **スライス(`slicing`):** 必要なファイルを git から取り出し、今の `prepare` でスライス済みのファイルにする。失敗したら `failed` にする(試し直さない)。
5. **送信(`uploading`):** 今の `upload` で SD カードへ送る。失敗したら 30 秒、2 分、5 分の間隔で 3 回まで試し直し、それでもだめなら `failed`。
6. **印刷開始(`starting`):** 今の `startPrint` で印刷を始める。プリンタが拒否したら `failed`。
7. **印刷中(`printing`):** 報告を見て進捗を更新する。FINISH なら `finished`、FAILED なら `failed`。

SD カード上のファイル名は `<アプリ名>_<元の名前>.gcode.3mf` にし、ほかのアプリや手で送ったファイルとぶつからないようにします。

### 7.3 失敗したとき

- 印刷が失敗した、またはプリンタの画面で中止されたときは、`auto` モードでも待ち行列を一時停止します。プレートに失敗した造形物が残っている可能性が高いので、次を重ねて印刷しないためです。画面の「再開」か、失敗を知らせる Discord のメッセージの「片付けた・再開」ボタンで続けます。
- スライスの失敗と送信の失敗では、一時停止しません。プリンタは何もしていないからです。
- 一時停止しても、待ち行列にジョブを入れること(見張り)は続けます。

### 7.4 プレートを空けるモード

プリンタごとに設定し、画面から切り替えられます。

| モード | 動き |
|---|---|
| `auto`(既定) | 前の印刷が終わったら、すぐ次を始める。push の前にプレートを空ける運用 |
| `confirm` | 印刷が終わると「プレート待ち」になり、「プレートを空けた」が押されるまで次を始めない。押すのは画面のボタンか、Discord のメッセージのボタン(12.2) |

`confirm` モードの「プレート待ち」は、次のように扱います。

- 印刷が終わったら、プリンタを「プレート待ち」にし、待ちの番号(`plate_seq`)を 1 つ進める。
- そのとき次のジョブがあれば、完了を知らせる Discord のメッセージに「プレートを空けた・次を印刷」ボタンを付ける。
- 次のジョブがなければボタンは付けない。あとで新しいジョブが入ったときに、「次の印刷を待っています」というボタン付きのメッセージをその時点で送る。
- 画面か Discord のどちらかで押されたら、「プレート待ち」を解き、印刷係が次のジョブを始める。どちらか先に押したほうが効き、あとから押したほうには「既に始まっています」と返す。
- Pod を作り直したあと、最初に印刷するときも、モードが `confirm` なら「プレート待ち」から始める(前の造形物が残っているかわからないため)。

### 7.5 再起動したとき

Pod が再起動したら、処理中だったジョブを次のように扱います。

| 再起動前の状態 | 再起動後 |
|---|---|
| `slicing` / `uploading` | `queued` に戻して、最初からやり直す |
| `starting` / `printing` | プリンタの状態を見る。そのジョブの印刷が続いていれば `printing` のまま見張りを続ける。FINISH なら `finished`、FAILED なら `failed` にする。どちらかわからなければ `failed`(理由: 再起動で状態がわからなくなった)にして、待ち行列を一時停止する |

印刷中のジョブが自分のものかどうかは、印刷開始のときに送った `task_id` と、プリンタの報告の `subtask_name` で判断します。報告に `task_id` が出てくるかは、実機で確かめます(13 章)。

## 8. プリンタとの接続

- 今は 1 回の操作ごとに接続していますが、`serve` では MQTT の接続を張りっぱなしにします。
- 切れたら、5 秒から 1 分まで間隔を延ばしながらつなぎ直します。つながったら `pushall` で状態をすべて取り直します。
- 報告から、状態、進捗、レイヤー、残り時間、温度、エラーコード、AMS のスロットを取り、画面に送ります。
- 送信(FTPS)は今と同じく、ジョブごとに接続します。うまくいったデータ通路の方式(TLS か平文か)の記憶は、PVC 上のキャッシュに置きます。

## 9. 記録(SQLite)

PVC 上の `/data/bambuctl.db` に保存します。CGO を使わない `modernc.org/sqlite` を使い、イメージを単純に保ちます。

| 表 | 中身 |
|---|---|
| `apps` | アプリ。名前、リポジトリの URL、ブランチ、フォルダ、プリンタ、有効かどうか、前回のコミット、最後に確かめた時刻、最後のエラー、登録した人と時刻 |
| `print_records` | 印刷記録。鍵は(アプリ、パス、blob ID、プレート)。状態(`baseline` / `skipped` / `queued` / `printed` / `failed` / `canceled`)、ジョブ、記録した時刻 |
| `jobs` | ジョブ。7.1 の情報、状態、順番、エラー、作成・開始・終了の時刻 |
| `job_events` | ジョブの出来事の記録(状態の変化、エラーの内容)。画面の詳細と履歴に使う |
| `printer_state` | プリンタごとの、待ち行列の一時停止、プレートのモード、「プレート待ち」かどうかと待ちの番号(`plate_seq`) |
| `discord_messages` | ボタンを付けて送ったメッセージ。チャンネル、メッセージ ID、種類、プリンタ、ジョブ、待ちの番号、ボタンが使われたかどうか。押されたあとにメッセージを書き換えるのと、古いボタンを見分けるのに使う |
| `sessions` | ログインの状態。GitHub のユーザー名、GitHub のトークン、期限 |

- 表の形の変更は、起動時に順番に当てる移行スクリプトで行います。
- 書き込みは 1 つのプロセスからだけです(Deployment のレプリカは 1)。

## 10. 画面

Go の `html/template` で作った HTML をバイナリに埋め込み、少しの JavaScript で操作します。Node.js などの別のビルドは使いません。変化はサーバーからの通知(SSE)で画面に反映します。スマートフォンでも使える作りにします。

### 10.1 ページ

| ページ | 中身 |
|---|---|
| ダッシュボード(`/`) | プリンタ(状態、進捗バー、残り時間、温度、印刷中のジョブ、AMS のスロット、待ち行列の一時停止とモード)、待ち行列、最近の履歴 |
| アプリ一覧(`/apps`) | アプリごとの状態(最新のコミット、最後に確かめた時刻、待ち行列の件数、エラー)。「今すぐ確かめる」「一時停止」 |
| アプリの追加(`/apps/new`) | 10.3 の流れ |
| アプリの詳細(`/apps/{id}`) | 設定、印刷記録、そのアプリのジョブ。一時停止・再開と削除(リポジトリやフォルダを変えるときは、削除して追加し直す) |
| ジョブの詳細(`/jobs/{id}`) | コミット(GitHub へのリンク)、印刷条件、出来事の記録、エラー |
| 履歴(`/history`) | 終わったジョブの一覧。「もう一度印刷」 |

### 10.2 操作

| 操作 | 対象 |
|---|---|
| 一時停止 / 再開 | プリンタの待ち行列 |
| モードの切り替え(`auto` / `confirm`) | プリンタ |
| プレートを空けた | プリンタ(Discord のボタンでもできる) |
| 取り消し / 保留 / 保留の解除 | ジョブ |
| 順番の変更 | ジョブ(2 段階目) |
| もう一度印刷 | 終わったジョブ(同じコミットの同じファイルで新しいジョブを作る) |
| 今すぐ確かめる / 一時停止・再開 / 保留の解除 / 削除(確認のため名前を入れる) | アプリ |

操作はすべて POST のフォームで受け、終わったら元のページへ戻して結果を一度だけ表示します。画面と同じ操作を、あとで `bambuctl` のコマンドからも使えるようにします。

- JavaScript は `/static/app.js` だけで、ページの中には書きません(Content-Security-Policy で `script-src 'self'` に限る)。JavaScript がなくてもフォームは動きます。
- 変化の通知(`/events`)を受けたら、今のページを取り直して `<main>` を差し替えます。プリンタの報告が速くても、差し替えは 1 秒に 1 回までです。

### 10.3 アプリの追加

1. ログインしているユーザーの公開リポジトリを一覧にする(`GET /user/repos?type=owner`)。検索でき、URL を入れればほかの人の公開リポジトリも選べる。
2. ブランチを選ぶ(`GET /repos/{owner}/{repo}/branches`)。
3. `bambu.yaml` のあるフォルダを選ぶ。その場で `bambu.yaml` を読み、書式の誤りと、合うファイルの一覧(印刷対象)を表示する。
4. アプリの名前(SD カード上のファイル名に使う)を決めて保存する。保存した時点の印刷対象は `baseline` として記録する(6.3)。プリンタは今は 1 台なので選ばない。

- クローンに使う URL は、フォームの値ではなく GitHub API の `clone_url` を使い、非公開リポジトリは断ります。

## 11. ログイン(GitHub OAuth)

GitHub の OAuth App の Web の流れを使います。

1. 利用者が GitHub の Developer settings で OAuth App を作る。Homepage URL は画面の URL(例: `http://bambuctl.lan`)、Authorization callback URL は `http://bambuctl.lan/auth/callback`。リダイレクトはブラウザが行うので、GitHub から LAN の中へ届く必要はない。
2. 未ログインで画面を開くと `/auth/login` から GitHub の認可画面へ移る。`state` に推測できない値を入れ、Cookie と照合する。
3. コールバックで code をトークンに換え、`GET /user` でユーザー名を得る。
4. ユーザー名が設定の `allowed_users` になければ 403 にする。`allowed_users` が空なら `serve` を起動しない(誰でもプリンタを動かせる状態を作らない)。
5. セッション ID を Cookie(HttpOnly、SameSite=Lax、30 日。`base_url` が https なら Secure)に入れ、トークンは `sessions` 表に保存する。表には Cookie の値の SHA-256 と、`BAMBUCTL_SESSION_KEY` から作った鍵で暗号化(AES-GCM)したトークンだけを置く。
6. `allowed_users` はリクエストのたびに照らし合わせる。設定から外せば、その人のセッションはすぐ使えなくなる。

- スコープは要求しません。公開リポジトリの一覧と中身を読むだけなので、ログインしたアカウントの非公開の情報には触れません。
- POST の操作には、セッションごとの CSRF トークン(Cookie の値の HMAC)を付けます。
- GitHub API は、ログインしたユーザーのトークンで呼びます(1 時間に 5,000 回まで)。見張りは `git` コマンドで行い、API を使いません。

## 12. Discord(Bot)

Discord の Bot としてメッセージを送り、メッセージのボタンが押されたことを受け取ります。Webhook は使いません。ふつうの Webhook のメッセージには、押して何かが起きるボタンを付けられないためです。

### 12.1 つなぎ方

- `serve` は Bot のトークンで Discord の Gateway(WebSocket)につなぎっぱなしにし、ボタンが押されたこと(Interaction)をそこで受け取ります。通信は中から外への向きだけなので、LAN の中の Pod でも動きます。Discord から HTTPS で受け取る方式(Interactions Endpoint URL)は、インターネットから届く URL が要るので使いません。
- メッセージの送信と書き換えは、Discord の REST API で行います。
- Go のライブラリ `github.com/bwmarrin/discordgo` を使います。Gateway のつなぎ直しは、このライブラリが行います。
- 特権 Intent(メッセージの中身を読む権限など)は使いません。ボタンの Interaction は、Intent なしで届きます。

### 12.2 ボタン

| ボタン | 付けるメッセージ | 押したとき |
|---|---|---|
| プレートを空けた・次を印刷 | `confirm` モードで、印刷が終わって次のジョブがあるとき。「次の印刷を待っています」のメッセージ | 「プレート待ち」を解き、次のジョブを始める |
| 片付けた・再開 | 印刷が失敗して待ち行列を一時停止したとき | 待ち行列の一時停止を解く。`confirm` モードでも、これを押せば「プレート待ち」も解く |
| 待ち行列を一時停止 | 印刷を始めた、完了した、のメッセージ | 待ち行列を一時停止する(今の印刷は止めない) |
| 保留を解除 | 大量の変更で保留にしたとき | 保留にしたジョブをすべて待ち行列に戻す |

- **押せる人:** 設定の `discord.allowed_user_ids` に書いた Discord のユーザー ID の人だけです。ほかの人が押したら、本人にだけ見える返事(ephemeral)で「この操作はできません」と返し、何もしません。
- **古いボタン:** ボタンの ID(`custom_id`)に、操作の種類、プリンタ、待ちの番号(`plate_seq`)かジョブ ID を入れます。押されたときに今の状態と照らし、合わなければ(既に画面で押した、別の印刷が始まった、など)「既に処理されています」と返して、メッセージのボタンを消します。
- **押したあと:** 3 秒以内に、メッセージを書き換えて応答します(Interaction の UPDATE_MESSAGE)。ボタンを消し、「sat0ken が確認 → parts/clip.stl の印刷を始めます」のように誰が押したかを書き足します。印刷の開始は、そのあと印刷係が行います。始まったら、または失敗したら、改めてメッセージを送ります。
- **再起動しても使える:** ボタンの状態は SQLite(`discord_messages`、`printer_state`)にあるので、Pod が再起動しても、前に送ったメッセージのボタンをそのまま押せます。

### 12.3 知らせる出来事

すべて埋め込み(embed)で送ります。

| 出来事 | 内容 | ボタン |
|---|---|---|
| 待ち行列に入った | アプリ、ファイル、プレート、コミット(リンク、メッセージ、作者)、何件目か | なし |
| 保留にした | 大量の変更を見つけたこと、件数、画面へのリンク | 保留を解除 |
| 印刷を始めた | ファイル、予想時間、フィラメント。サムネイル画像(2 段階目) | 待ち行列を一時停止 |
| 完了した | かかった時間。`confirm` モードなら「プレートを空けてください」と、次のジョブ(ファイル、コミット、残りの件数) | `confirm` モードで次があれば「プレートを空けた・次を印刷」。`auto` モードなら「待ち行列を一時停止」 |
| 次の印刷を待っている | `confirm` モードで、プレート待ちの間に新しいジョブが入ったとき | プレートを空けた・次を印刷 |
| 失敗した | 理由(スライスの失敗、送信の失敗、プリンタのエラーコード)、待ち行列を一時停止したかどうか | 一時停止したなら「片付けた・再開」 |
| アプリのエラー | `bambu.yaml` の誤り、リポジトリを読めないなど(同じエラーは 1 回だけ) | なし |

- 例(`confirm` モードで、印刷が終わったとき):

  ```
  ✅ 印刷完了: case/top.3mf(1時間12分)
  プレートを空けてください。
  次: parts/clip.stl(コミット a1b2c3d「クリップを追加」)ほか 2 件
  [プレートを空けた・次を印刷]  [待ち行列を一時停止]
  ```

- 失敗のときだけ、決めた人にメンションできるようにします(`discord.mention`)。
- Discord が 429 を返したら、`retry_after` だけ待って送り直します。Discord に届かなくても、印刷は止めません。Gateway が切れている間に押されたボタンは届かないので、そのときは画面から操作します。

### 12.4 Bot の用意(利用者が行うこと)

1. Discord Developer Portal(https://discord.com/developers/applications)で New Application を作る。
2. Bot のページで Reset Token を押してトークンを得る。これを Secret の `DISCORD_BOT_TOKEN` に入れる。Privileged Gateway Intents はすべてオフのままでよい。
3. OAuth2 の URL Generator で、スコープ `bot` と、権限「View Channels」「Send Messages」「Embed Links」(サムネイルを付けるなら「Attach Files」も)を選び、できた URL を開いて Bot を自分のサーバーに招待する。
4. Discord の設定で開発者モードをオンにし、通知を送るチャンネルの ID(`discord.channel_id`)と、ボタンを押せる人のユーザー ID(`discord.allowed_user_ids`)をコピーする。

## 13. 設定

今の `config.yaml` に `serve` を足します。プリンタの接続先(`host`、`serial`、`access_code`)、`print`、`slicer` は今の項目をそのまま使います。

```yaml
host: 192.168.1.50
printer_model: Bambu Lab A1 mini
print: { ... }                 # 今と同じ。bambu.yaml に書かれていない値の既定値
slicer:
  path: /slicer/current/AppRun
  machine: Bambu Lab A1 mini 0.4 nozzle
  process: 0.20mm Standard @BBL A1M
  filaments: [Bambu PLA Basic @BBL A1M]

serve:
  listen: ":8080"
  base_url: http://bambuctl.lan        # OAuth のコールバックと Discord のリンクに使う
  data_dir: /data
  poll_interval: 5m
  max_jobs_per_sync: 5
  bed_mode: auto                       # auto / confirm。画面から変えた値が優先
  auth:
    allowed_users: [sat0ken]
  discord:
    channel_id: "123456789012345678"   # 通知を送るチャンネル
    allowed_user_ids:                  # ボタンを押せる人
      - "234567890123456789"
    mention: ""                        # 失敗のときにメンションする(例: <@234567890123456789>)
```

秘密の値は、設定ファイルに書かず環境変数で渡します(k8s では Secret から)。

| 環境変数 | 中身 |
|---|---|
| `BAMBU_ACCESS_CODE` | プリンタの LAN アクセスコード(今と同じ) |
| `DISCORD_BOT_TOKEN` | Discord の Bot のトークン(12.4) |
| `GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET` | GitHub の OAuth App |
| `BAMBUCTL_SESSION_KEY` | Cookie と CSRF トークンの署名鍵(32 バイト以上) |

## 14. k8s での動かし方

### 14.1 Bambu Studio の取得(init container)

Bambu Studio はイメージに入れず、Pod の起動時に init container で公式のリリースから取ってきて、PVC に展開します。

```mermaid
flowchart TB
  start(["Pod の起動"]) --> check{"/slicer/版/ に<br>展開済みの印がある?"}
  check -- ある --> link["/slicer/current を<br>その版に向ける"]
  check -- ない --> dl["AppImage をダウンロード"]
  dl --> sum{"SHA-256 が<br>設定と一致?"}
  sum -- しない --> fail(["失敗。Pod は起動しない"])
  sum -- する --> ext["--appimage-extract で<br>一時フォルダに展開"]
  ext --> mv["/slicer/版/ へ移し、<br>展開済みの印を書く"]
  mv --> link
  link --> main(["main container: bambuctl serve"])
```

- 処理は `bambuctl slicer fetch -version 版 -url URL -sha256 値 -dir /slicer` として Go で書き、init container は本体と同じイメージでこのコマンドを実行します。このコマンドはふつうのバイナリにも入っています。
- 展開した版のフォルダには、`AppRun` と `resources/profiles/BBL.json` があることを確かめ、ファイルをすべての利用者が読めるようにして(AppImage はフォルダを 0700 で展開する)、最後に展開済みの印(中身は SHA-256)を書きます。
- Bambu Studio は `AppRun` から起動します。`AppRun` は、AppImage が `bin/` に同梱している FFmpeg 7 などのライブラリを `LD_LIBRARY_PATH` で読ませ、`LC_ALL=C` にしてから `bin/bambu-studio` を実行します。Ubuntu 24.04 の FFmpeg は 6 なので、`bin/bambu-studio` を直接起動するとライブラリが見つかりません。同じ版の名前で別の AppImage を指したときは、上書きせずに止まります。
- 版、URL、SHA-256 は Helm の値(`slicer.version`・`slicer.url`・`slicer.sha256`)で決め打ちします。チャートの既定値は、CI で本物のスライスを確かめた版です。版を上げるときは `scripts/slicer-release.sh` の出力で値を書き換えます。値が変われば Pod の定義が変わるので、Pod が作り直されます。
- 展開した版は PVC に残るので、ダウンロードは版ごとに 1 回だけです。古い版は、新しい版の展開に成功したら消します。
- AppImage の展開には FUSE は要りません(`--appimage-extract` は AppImage 自身が行う)。
- Bambu Studio の配布物(AGPL)はイメージに入らず、各クラスタが公式のリリースから直接取ってきます。そのため、イメージは GitHub Container Registry で公開できます。

### 14.2 イメージ

- Ubuntu 24.04 をもとに、Bambu Studio の Ubuntu 24.04 版が動くのに必要なライブラリ(OSMesa、GTK、WebKitGTK など)と、`git`、`ca-certificates` を入れます。
- バイナリは `-tags serve` でビルドしたもの(リリースの `bambuctl-serve` と同じ)を入れます。ふつうのリリースのバイナリは、コマンドだけで `serve` を含みません。
- `ghcr.io/sat0ken/bambuctl:<版>` として、`v*` のタグで GitHub Actions から作ります。
- root ではない利用者で動かします。Bambu Studio のデータ置き場(`HOME`)は emptyDir にします。

### 14.3 マニフェスト(Helm のチャート `charts/bambuctl`)

Helm のチャートで書き、リリースのたびに OCI のレジストリ(`oci://ghcr.io/sat0ken/charts/bambuctl`)に置きます。ArgoCD からもそのまま入れられます。プリンタの IP、`base_url`、`allowed_users`、Bambu Studio の版などは値で渡し、serve が起動できない値の欠けはインストールの時点で止めます。

| もの | 内容 |
|---|---|
| Deployment | レプリカ 1、`strategy: Recreate`(プリンタを操作する Pod を 1 つに限る)、`nodeSelector: kubernetes.io/arch: amd64`。init container の `fetch-slicer` と main の `serve`。requests は CPU 500m / メモリ 1Gi、limits は CPU 2 / メモリ 3Gi(スライスの最中に使う) |
| PVC | 5Gi。`/data`(SQLite、git のクローン、FTP 方式のキャッシュ)と `/slicer`(展開した Bambu Studio)。アンインストールしても残す(`helm.sh/resource-policy: keep`) |
| ConfigMap | 値の `config` から作る `config.yaml`。`serve.listen`・`serve.data_dir`・`slicer.path` はチャートが決める。中身が変われば Pod を作り直す |
| Secret | 13 章の環境変数。利用者が作った Secret の名前を `secret.existingSecret` で渡すか、値の `secret.values` からチャートが作る |
| Service / Ingress | 画面。Ingress は値で有効にし、ホスト名は利用者が決める(例: `bambuctl.lan`) |
| プローブ | `/healthz`(プロセスが動いている)と `/readyz`(SQLite が開けた) |

securityContext は `runAsNonRoot`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、capabilities はすべて落とします。Service Account のトークンはマウントしません。

### 14.4 ネットワーク

- Pod からプリンタへは、外向きの通信(FTPS の 990 とデータ用のポート、MQTT の 8883)だけです。ノードがプリンタと同じ LAN にあるので、ふつうの Pod のネットワーク(ノードでの SNAT)で届きます。`hostNetwork` は使いません。
- プリンタの IP アドレスは、ルーターの DHCP の予約で固定してください。
- GitHub(`github.com`、`api.github.com`)と Discord(`discord.com` の REST API、`gateway.discord.gg` の WebSocket)へ、外向きの HTTPS が必要です。

## 15. 安全について

- **push できる人はプリンタを動かせる:** 見張るのは自分が管理するリポジトリだけにしてください。公開リポジトリでも、ほかの人のプルリクエストはマージされるまでブランチに入らないので印刷されません。
- **スライス済みのファイルの G-code はそのまま実行される:** 確かめるのは機種(`printer_model`)だけです。信頼できない人が書いた `.gcode.3mf` は置かないでください。
- **リポジトリのファイルは信頼できない入力:** Bambu Studio はそれを読み込んでスライスします。そのため、Pod は 14.3 の権限を絞った状態で動かします。
- **画面は HTTP:** LAN の中で Cookie が暗号化されずに流れます。cert-manager などがあれば、Ingress で TLS を使ってください。
- **大量の印刷の歯止め:** `max_jobs_per_sync`(6.1)と、失敗したら一時停止(7.3)で、誤ったコミットや失敗の連鎖で印刷が続かないようにします。
- **Discord のボタンを押せる人:** チャンネルにいる人なら誰でもボタンを押せてしまうので、`allowed_user_ids` で押せる人を限ります。空なら、ボタンを付けずに通知だけを送ります。
- **Bot のトークン:** 漏れると、その Bot として発言やボタンの操作ができてしまいます。Secret に入れ、漏れたら Developer Portal で作り直してください。

## 16. テスト

今のテストと同じく、実機も外部のサービスも使わずに、テストの中で偽物を立てて確かめます。

| 相手 | 偽物 |
|---|---|
| プリンタ | 今の偽のプリンタ(FTPS サーバーと MQTT ブローカー)。接続を切る、印刷を失敗させる、などを足す |
| GitHub のリポジトリ | テストの中で作る git リポジトリ(`file://`)。コミット、強制 push、`[skip print]` を再現する |
| Bambu Studio | 今の偽のスライサー |
| GitHub の OAuth と API | `httptest` のサーバー |
| Discord | 通知の部品を interface で切り離し、テストでは送られたメッセージを記録する偽物を使う。ボタンの処理は、Interaction の値を直接渡して確かめる(押せる人、古いボタン、画面と Discord の両方で押したとき)。REST API への送信と書き換えは `httptest` のサーバーで確かめる |

GitHub Actions では、これに加えて次を確かめます。

- イメージを作り、init container の処理(`bambuctl slicer fetch`)で本物の Bambu Studio を展開し、見本の STL(`testdata/image/cube.stl`)を実際にスライスする。どちらもクラスタと同じく、イメージの利用者と読み取り専用のルートで動かす。必要なライブラリに漏れがないかは、`ldd` と実際のスライスで確かめる。
- チャートを `helm lint` し、組み立てたものを kubeconform で Kubernetes のスキーマに照らす。必須の値がないと組み立てが止まることも確かめる。
- `v*` のタグでは、イメージを `ghcr.io/sat0ken/bambuctl:<タグ>`、チャートを `oci://ghcr.io/sat0ken/charts/bambuctl` に置く。

## 17. 段階と PR

| 段階 | 中身 |
|---|---|
| PR 1 | この設計書 |
| PR 2 | `serve` の本体: 見張り、`bambu.yaml`、待ち行列(`auto` / `confirm` モード、失敗したら一時停止、再起動からの復帰)、MQTT のつなぎ直し、SQLite、Discord の Bot(通知とボタン) |
| PR 3 | 画面: GitHub ログイン、アプリの登録と一覧、ダッシュボード、ジョブ、履歴、操作の API、SSE |
| PR 4 | 配備: `bambuctl slicer fetch`、イメージ、Helm のチャート(OCI のレジストリに置く)、CI(イメージの作成と、本物の Bambu Studio でのスライスの確認) |
| 2 段階目 | 順番の変更、サムネイル(画面と Discord)、AMS のフィラメントの確認(スライス結果の材質・色と、プリンタの報告のスロットを比べる)、夜は始めない設定 |
| あとで考えるもの | 複数のプリンタ、GitHub の Webhook での即時起動、印刷中に次のジョブを先にスライスする、非公開リポジトリ |

## 18. まだ確かめていないこと

| 項目 | 確かめ方 |
|---|---|
| A1 mini の報告に、印刷開始で送った `task_id` が出てくるか(7.5 の判断に使う) | 実機で `bambuctl status -v` の報告を見る。出てこなければ `subtask_name` とファイル名で判断する |
| Bambu Studio の Ubuntu 24.04 版の AppImage を、コンテナの中で画面なしで動かすのに必要なライブラリ | CI(`image` のジョブ)で、本物を展開してスライスして確かめる |
| ~~AppImage の中のフォルダ構成(実行ファイルと `resources/profiles` の場所)~~ | CI で確かめた(02.09.02.65)。`AppRun`、`bin/bambu-studio` と同梱のライブラリ、`resources/profiles` |
| ~~部分クローン(`--filter=blob:none`)で、印刷のたびに必要なファイルだけを取れるか~~ | PR 2 のテスト(`internal/gitrepo`)で確かめた。取ってくるのは、読んだファイルの中身だけ |
