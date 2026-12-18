# bambuctl

Bambu Lab のプリンタ(A1 mini を想定)へ、Bambu Studio を開かずにコマンドでファイルを送って印刷するツールです。同じ LAN 内のプリンタに直接つなぎ、クラウドは使いません。

通信の手順は [bambuddy](https://github.com/maziggy/bambuddy) の実装を参考にしました(コードは流用せず、Go で書き直しています)。

1. MQTT(8883番、TLS)でプリンタの状態を確認する。印刷中なら何も送らずに止める
2. FTPS(990番)で SD カードの直下にファイルを送る
3. MQTT で `project_file` コマンドを送り、印刷を始める

## 準備

### プリンタ側

1. 設定 → ネットワーク → **LAN Only Mode** をオン
2. **Developer Mode(開発者モード)** をオン(LAN Only Mode をオンにすると出てきます)
3. 同じ画面の **アクセスコード**(8桁)と **IPアドレス** を控える
4. SD カードを入れておく

開発者モードがオフだと、状態は読めても印刷の指示が通りません。オンにするとクラウド経由の機能(Bambu Handy など)は使えなくなります。

### 印刷するファイル

渡せるファイルは次の 3 種類です。

- **スライス済みの `.gcode.3mf`**(「スライス済みプレートファイルをエクスポート」で保存したもの): そのまま送ります。
- **スライスしていないプロジェクトの `.3mf`**(Bambu Studio で「プロジェクトを保存」したもの): 手元の Bambu Studio をコマンドラインで呼び出して自動でスライスしてから送ります。詳しくは「[自動スライス](#自動スライス)」を見てください。
- **形状だけのファイル**(STL / OBJ / STEP と、ほかのアプリが書き出したプリンタ設定のない 3MF): 設定ファイルに書いたプロファイル(プリンタ・プロセス・フィラメント)でスライスしてから送ります。詳しくは「[形状だけのファイル](#形状だけのファイル)」を見てください。

### インストール

**ビルド済みのバイナリを使う場合**: [Releases](https://github.com/sat0ken/bambuctl/releases) から OS に合ったファイルをダウンロードして展開し、`bambuctl`(Windows は `bambuctl.exe`)を PATH の通った場所に置いてください。

| OS | ファイル |
|---|---|
| macOS(Apple シリコン) | `bambuctl_<版>_darwin_arm64.tar.gz` |
| macOS(Intel) | `bambuctl_<版>_darwin_amd64.tar.gz` |
| Windows | `bambuctl_<版>_windows_amd64.zip` |
| Linux | `bambuctl_<版>_linux_amd64.tar.gz` / `linux_arm64` |

これらはコマンド(print、status など)だけのバイナリです。自動印刷サーバー(`bambuctl serve`)入りのものは `bambuctl-serve_<版>_linux_amd64.tar.gz` / `linux_arm64` で、コマンドもすべて使えます。

macOS では署名していないため、ブラウザでダウンロードしたものは初回に「開発元を確認できない」と止められます。展開したあとに次を実行してください。

```sh
xattr -d com.apple.quarantine bambuctl
```

**Go で入れる場合**: Go 1.24 以上で次を実行します。

```sh
go install github.com/sat0ken/bambuctl@latest
```

`bambuctl version` で版を確認できます。

### 設定ファイル(YAML)

接続先と、`print` のオプションの既定値を YAML で書いておけます。置き場所は OS によって変わり、`bambuctl` を引数なしで実行すると表示されます(Linux: `~/.config/bambuctl/config.yaml`、macOS: `~/Library/Application Support/bambuctl/config.yaml`、Windows: `%AppData%\bambuctl\config.yaml`)。全項目の説明付きの例が [config.example.yaml](config.example.yaml) にあります。

`bambuctl config` で、すべての項目を既定値で埋めたひな形(コメントなし)をその場所に作れます。IP アドレスとアクセスコードも一緒に書き込めます。

```sh
bambuctl config -host 192.168.1.50 -code 12345678
```

- Bambu Studio が見つかれば、その場所を `slicer.path` に書き込みます。
- 形状だけのファイルをスライスするときのプロファイルとして、A1 mini の標準(0.4 mm ノズル、0.20mm Standard、Bambu PLA Basic)を書き込みます。
- 既にファイルがあれば上書きしません。上書きするときは `-force` を付けます。
- `-config FILE` で別の場所に作れます。`-stdout` を付けると、ファイルに書かずに内容を表示します。
- アクセスコードを含むので、自分だけが読めるファイル(パーミッション 600)として作ります。

```yaml
host: 192.168.1.50
access_code: "12345678"
serial: ""

print:
  plate: 1
  ams: [0, 2]        # AMS lite のスロット。外部スプールなら書かないか []
  bed_level: auto
  timelapse: false
  wait: true
```

- `serial` は空のままでかまいません。プリンタが TLS で示す証明書から読み取ります。読み取れない場合は、プリンタの画面(設定 → デバイス)に出るシリアル番号を書いてください。
- `print:` の値はコマンドラインのオプションの既定値になります。**コマンドラインで指定した値が優先**です(例: 設定ファイルが `ams: [0, 2]` でも `-ams none` で外部スプール、`-plate 2` で2枚目)。
- `ams` は `[0, 2]` のほかに `0,2` や `none` とも書けます。
- 書き間違えたキー(`palte` など)や不正な値はエラーで知らせます。
- `-config FILE` で別の設定ファイルを使えます。フィラメントの割り当てが決まっている作品ごとに用意しておく、といった使い方もできます。

```bash
bambuctl print -config ~/bambu/two-color.yaml keychain.gcode.3mf
```

接続先は環境変数 `BAMBU_HOST` / `BAMBU_ACCESS_CODE` / `BAMBU_SERIAL` や、`-host` / `-code` / `-serial` でも指定できます(フラグ → 環境変数 → 設定ファイルの順に優先)。アクセスコードを `-code` で渡すとシェルの履歴に残るので注意してください。`access_code` は引用符で囲んでおくと確実です。

## 使い方

```sh
bambuctl print benchy.gcode.3mf            # 送って印刷開始
bambuctl print benchy.gcode.3mf -wait      # 終わるまで進捗を表示(Ctrl+C で表示だけ終了)
bambuctl print box.gcode.3mf -plate 2      # 2枚目のプレートを印刷
bambuctl print box.3mf                     # スライスしていないプロジェクトも、スライスして印刷
bambuctl print box.3mf -save-sliced        # スライス結果を box.gcode.3mf として隣に残す
bambuctl slice box.3mf                     # スライスだけ(box.gcode.3mf ができる)
bambuctl print bracket.stl                 # STL も、設定ファイルのプロファイルでスライスして印刷
bambuctl print 'https://makerworld.com/ja/models/12703-bambu-bed-scraper'   # MakerWorld のモデルを取ってきて印刷
bambuctl upload benchy.gcode.3mf           # SD カードへ送るだけ
bambuctl status                            # 状態を表示
bambuctl config -host IP -code CODE        # 設定ファイルのひな形を作る
bambuctl status -wait                      # 印刷中なら終わるまで進捗を表示
bambuctl pause / resume / stop             # 一時停止・再開・中止
```

`-wait` を付けると、curl のダウンロードのように 1 行のプログレスバーをその場で書き換えて進捗を表示します。端末の幅に合わせてバーの長さを変え、終わる時刻の目安も出します。

```
印刷中 RUNNING [=====================>                    ]  52%  レイヤー 38/73  残り 1時間15分(15:42頃)
```

出力を端末でない場所(ファイルやパイプ)に送ったときは書き換えず、数秒おきに 1 行ずつ書きます。

### print のオプション

| オプション | 既定値 | 内容 |
|---|---|---|
| `-plate N` | 1 | 印刷するプレート番号 |
| `-ams 0,2` | なし | AMS lite を使う。3MF のフィラメント順に、使うスロット(0〜3)をカンマ区切りで。`-1` は使わない、`254` は外部スプール。なし(`none`)なら外部スプールで印刷 |
| `-bed-level` | auto | ベッドレベリング `auto` / `on` / `off` |
| `-flow-cali` | auto | 流量キャリブレーション `auto` / `on` / `off` |
| `-vibration-cali` | true | 振動補正。省くときは `-vibration-cali=false` |
| `-timelapse` | false | タイムラプスを撮る |
| `-name` | 元の名前 | SD カード上のファイル名 |
| `-ftp-data` | auto | FTP のデータ通路。下を参照 |
| `-wait` | false | 終わるまで進捗を表示 |
| `-timeout` | 30s | 通信のタイムアウト |
| `-save-sliced` | false | スライスした場合、結果を元のファイルの隣に `.gcode.3mf` で残す(設定ファイルでは `slicer.save`) |
| `-bed-type` | プリンタの標準 | 形状だけのファイルをスライスするときの造形プレート(設定ファイルでは `slicer.bed_type`)。下の「造形プレート」を参照 |
| `-config` | 上記の場所 | 設定ファイル |

「既定値」は設定ファイルに書かなかったときの値です。`-name`、`-timeout`、`-config`、`-save-sliced`、`-bed-type` 以外は設定ファイルの `print:` に書けます(キー名は `bed_level` のようにハイフンをアンダースコアにしたもの)。

オプションはファイル名の前でも後ろでもかまいません。

## 自動スライス

スライスしていない 3MF を `print` / `upload` / `slice` に渡すと、Bambu Studio を画面なしで呼び出してスライスします(bambuddy と同じ方法です)。

```
bambu-studio --slice <プレート番号> --outputdir <一時ディレクトリ> --export-3mf box.gcode.3mf box.3mf
```

- **プロジェクトに保存された設定のまま**スライスします(プリンタ、ノズル、プロセス、フィラメント、サポートなど)。Bambu Studio の画面で「プレートをスライス」したのと同じ結果になるはずです。設定を変えたいときは Bambu Studio で変えてプロジェクトを保存し直してください。
- スライスするのは `-plate` で指定したプレートだけです。
- Bambu Studio はふつうの場所にインストールされていれば自動で見つけます(macOS: `/Applications/BambuStudio.app`、Windows: `C:\Program Files\Bambu Studio`、Linux: `bambu-studio` コマンド)。見つからない場合は設定ファイルに場所を書きます。

```yaml
slicer:
  path: /Applications/BambuStudio.app/Contents/MacOS/BambuStudio
  timeout: 10m    # 1回のスライスにかけてよい時間
  save: false     # true でスライス結果を元のファイルの隣に残す
```

- スライスに失敗したときは、Bambu Studio が出した理由(「プレートに何も載っていない」など)とログの末尾を表示し、何も送りません。

### 形状だけのファイル

STL / OBJ / STEP と、Bambu Studio 以外のアプリが書き出した 3MF(中に `Metadata/project_settings.config` がないもの)には、プリンタやフィラメントの設定が入っていません。これらは、設定ファイルの `slicer` に書いたプロファイルでスライスします。

```yaml
slicer:
  machine: Bambu Lab A1 mini 0.4 nozzle   # プリンタ
  process: 0.20mm Standard @BBL A1M       # プロセス(積層ピッチ、壁、インフィルなど)
  filaments:                              # フィラメント。色ごとに1つずつ、順に
    - Bambu PLA Basic @BBL A1M
```

```sh
bambuctl print bracket.stl -wait
bambuctl slice cover.3mf                  # cover.gcode.3mf ができる
```

- 名前は Bambu Studio の画面に出るプリセット名そのままです。名前の代わりに、Bambu Studio で保存したユーザープリセットのファイル(`.json`)の場所も書けます(Linux の例: `~/.config/BambuStudio/user/<ID>/filament/My PLA.json`)。
- Bambu Studio のプロファイルは、親のプロファイルを引き継ぐ形(`inherits`)で何段にも分かれています。Bambu Studio のコマンドラインは渡されたファイルをそのまま読むので、bambuctl が親をたどって 1 つにまとめてから渡します(`--load-settings` / `--load-filaments`)。
- プロファイルは、Bambu Studio が手元に持っているもの(Linux: `~/.config/BambuStudio/system`、macOS: `~/Library/Application Support/BambuStudio/system`、Windows: `%AppData%\BambuStudio\system`)か、Bambu Studio 本体の `resources/profiles` から探します。見つからない場合は、`BBL.json` のあるディレクトリを `slicer.profiles_dir` に書いてください。
- `slicer` にプロファイルが書かれていなければ、スライスせずにエラーにします。`bambuctl config` で作った設定ファイルには、A1 mini の標準のプロファイルが書いてあります。
- プリンタのプロファイルの機種が `printer_model` と違うとき、プロセスやフィラメントがそのプリンタ用でないときは、スライスしません。
- 部品はプレート 1 枚に自動で並べます(`-plate` は 1 だけです)。向きは変えません。
- プロファイルのファイルの場所は、`~/` で始めて書けます。

#### 造形プレート

形状だけのファイルには、どの造形プレートに印刷するかも入っていません。bambuctl は、次の順でプレートを決めてスライスします。プレートによって、ベッドの温度と、そのフィラメントを使えるかどうかが変わります。

1. `-bed-type`、または設定ファイルの `slicer.bed_type`
2. `slicer.process` に書いたユーザープリセットが指定しているプレート(`curr_bed_type`)
3. プリンタの標準のプレート(A1 mini は Textured PEI Plate)
4. 3 のプレートに対応していないフィラメントがあれば、プリンタとフィラメントの両方で使える最初のプレート

```yaml
slicer:
  bed_type: smooth    # textured / smooth / supertack / cool / engineering / 3d-effect。"" ならプリンタの標準
```

| 書き方 | Bambu Studio での名前 |
|---|---|
| `textured` | Textured PEI Plate |
| `smooth` | Smooth PEI Plate / High Temp Plate |
| `supertack` | Bambu Cool Plate SuperTack |
| `cool` | Cool Plate |
| `engineering` | Engineering Plate |
| `3d-effect` | 3D Effect Plate |

- Bambu Studio での名前(`High Temp Plate` など)も、そのまま書けます。
- プリンタに付けているプレートと合わせてください。違うプレートを選ぶと、ベッドの温度がそのプレート用になります。
- プリンタが対応していないプレート(A1 mini の Cool Plate など)や、フィラメントが対応していないプレート(PETG の Cool Plate など)を指定すると、使えるプレートを表示して止まります。どちらも、Bambu Studio のプロファイル(フィラメントのプレートごとの温度が 0 のもの、プリンタの機種のファイルの `not_support_bed_type`)で判断します。
- プロジェクト(Bambu Studio で保存した 3MF)は、プロジェクトに保存されたプレートでスライスします。`bed_type` は使いません。
- v0.1.2 までは、形状だけのファイルを Bambu Studio のコマンドラインの既定の Cool Plate 用にスライスしていました。そのため、A1 mini で PLA を印刷するとベッドが 35℃ になり、PETG はスライスできませんでした。

### Linux で Bambu Studio がクラッシュするとき

Linux の Bambu Studio は、プレートのサムネイル画像を OSMesa(画面を使わずに描くライブラリ)で描きます。形状だけのファイルにはサムネイルがないので、毎回描くことになります。OSMesa が入っていないと、次のように出てクラッシュします。

```
[error]   error_code 65542, description: OSMesa: Library not found
[error]   Failed to create GLFW window
エラー: スライスに失敗しました: signal: segmentation fault (core dumped)
```

OSMesa を入れてから、もう一度実行してください。

```sh
sudo apt install libosmesa6          # Debian / Ubuntu
```

```sh
sudo dnf install mesa-libOSMesa      # Fedora
```

### プリンタ機種の確認

3MF にはどのプリンタ用に設定したかが記録されています。ほかの機種(X1C など)用のファイルを A1 mini で印刷すると、造形範囲の外へヘッドを動かすおそれがあります。そのため、機種が合わないファイルは、スライス済みかどうかにかかわらず送りません。

```yaml
printer_model: "Bambu Lab A1 mini"   # 既定値。"" にすると確認しない
```

## MakerWorld のモデルを印刷する

`print`、`upload`、`slice` には、ファイルのかわりに MakerWorld(makerworld.com)のモデルの URL を渡せます。URL には `?` や `#` が入るので、`'...'` で囲んでください。

```sh
bambuctl login                                                     # 初回だけ。Bambu Lab のアカウントでログイン
bambuctl print 'https://makerworld.com/ja/models/12703-bambu-bed-scraper'
bambuctl print 'https://makerworld.com/ja/models/12703-bambu-bed-scraper#profileId-12705'
```

```
MakerWorld: "Bambu Bed Scraper"(作者 Bambu Lab、ライセンス BY-NC)
プロファイル: "0.2mm layer,  slow down speed"(A1 mini、0.4 mm ノズル) #profileId-12705(このプリンタ用で印刷数が多いもの)
ダウンロードしました: ~/.cache/bambuctl/makerworld/12705-27669721-381443/Bambu_Bed_Scraper.3mf
```

- **プロファイルの選び方**: モデルのページで印刷プロファイルを選ぶと、URL の末尾に `#profileId-番号` が付きます。付いていればそのプロファイルを使います。付いていなければ、`printer_model` の機種と `slicer.machine` のノズル径(書いていなければ 0.4 mm)に合うものから、作者のおすすめ(既定のプロファイル)、次に印刷数とダウンロード数の多いものを選びます。ほかの機種用のプロファイルを指定したときは止まります。
- **スライス**: ダウンロードするのは Bambu Studio のプロジェクト(スライス前の 3MF)なので、[自動スライス](#自動スライス)の `slicer.path` が要ります。プロファイルの設定(レイヤー高さや速度など)はそのまま使います。
- **AMS**: AMS を使うプロファイルなら、そう表示します。`-ams` でスロットを割り当ててください。
- **キャッシュ**: ダウンロードした 3MF は `~/.cache/bambuctl/makerworld/` に残し、同じプロファイルは 2 回目からダウンロードしません。プロファイルのファイルが差し替えられれば取り直します。`-save-sliced` の結果もこの下にできます。
- **ライセンス**: モデルにはそれぞれライセンスがあります(表示します)。BY-NC などは商用に使えません。

### bambuctl login

MakerWorld のモデルを調べるのにログインは要りませんが、3MF のダウンロードには Bambu Lab のアカウントが要ります。`bambuctl login` はメールアドレスとパスワードを聞いてログインし、受け取ったトークンを設定ファイルの隣(Linux なら `~/.config/bambuctl/bambu-account.json`、モード 0600)に保存します。**パスワードは保存しません。** トークンには期限があり、切れたらそう表示するので、もう一度ログインしてください。

- 新しい端末からのログインでは、Bambu Lab からメールで確認コードが届きます。2 段階認証(認証アプリ)を設定していれば、そのコードを聞きます。
- メールアドレスとパスワードでログインできるアカウントが要ります。Google や Apple で登録したアカウントなら、先に Bambu Handy アプリのアカウントのセキュリティの設定でパスワードを作ってください(Google などでのログインもそのまま使えます)。
- `bambuctl login -logout` でトークンを消します。
- 環境変数 `BAMBU_CLOUD_TOKEN` にトークンを入れておくと、保存したものよりそちらを使います。

使っているのは Bambu Studio などが使う非公開の API です。予告なく変わることがあります。対応しているのは makerworld.com だけで、中国版(makerworld.com.cn)には対応していません。

## 自動印刷サーバー(bambuctl serve)

GitHub の公開リポジトリを見張り、新しいコミットで増えたり変わったりしたモデルを、待ち行列に入れて順に印刷します。設計は [docs/design.md](docs/design.md) にあります。

ブラウザの画面(`base_url`)で、アプリ(見張るリポジトリとフォルダ)の登録、プリンタと待ち行列の様子、ジョブの保留・取り消し・もう一度印刷、履歴を扱えます。スマートフォンでも使えます。

### 画面のログインの準備

画面には GitHub のアカウントでログインします。設定の `serve.auth.allowed_users` に書いた人だけが使えます。

1. GitHub の Settings → Developer settings → OAuth Apps → New OAuth App で作ります。
   - Homepage URL: 画面の URL(例: `http://bambuctl.lan`)
   - Authorization callback URL: その後ろに `/auth/callback`(例: `http://bambuctl.lan/auth/callback`)
2. できた Client ID と Client secret を、環境変数 `GITHUB_CLIENT_ID` と `GITHUB_CLIENT_SECRET` で渡します。
3. 環境変数 `BAMBUCTL_SESSION_KEY` に 32 文字以上のランダムな文字列を渡します(`openssl rand -hex 32` など)。変えると全員がログインし直しになります。
4. 設定の `serve.base_url` に画面の URL、`serve.auth.allowed_users` に GitHub のユーザー名を書きます。

どれかが欠けていると `serve` は起動しません。スコープは要求しないので、ログインしたアカウントの非公開の情報には触れません。使えるのは公開リポジトリだけです。

### 印刷のしかた


- 見張るフォルダに `bambu.yaml` を置き、印刷するファイルと条件を書きます。

  ```yaml
  version: 1
  defaults:
    process: 0.20mm Standard @BBL A1M
  prints:
    - file: case/top.3mf      # Bambu Studio のプロジェクト
      plates: [1, 2]
    - file: parts/*.stl       # 形状だけのファイル
      process: 0.12mm Fine @BBL A1M
  ```

- 印刷するかどうかは、ファイルの中身(git の blob)とプレートで決めます。名前を変えただけ、前の中身に戻しただけ、`bambu.yaml` の印刷条件を変えただけでは印刷しません。
- コミットメッセージに `[skip print]` があれば、そのコミットの変更は印刷しません。
- 1 回に `max_jobs_per_sync` 件より多く見つかったら、保留にして知らせます。
- 印刷が失敗したら待ち行列を一時停止します。`bed_mode: confirm` なら、印刷が終わるたびに「プレートを空けた」が押されるまで待ちます。
- 環境変数 `DISCORD_BOT_TOKEN` があれば、Discord の Bot として知らせ、ボタン(プレートを空けた・次を印刷、片付けた・再開、待ち行列を一時停止、保留を解除)で操作できます。設定は `config.example.yaml` の `serve` を見てください。

```bash
export GITHUB_CLIENT_ID=... GITHUB_CLIENT_SECRET=... BAMBUCTL_SESSION_KEY=$(openssl rand -hex 32)
bambuctl serve -config config.yaml
```

ログは stdout に、1 行に 1 つの JSON で出します(k8s のログの収集向け)。手元で読むなら `-log-format text`、通信の詳細も出すなら `-v` を付けます。

`serve` は、リリースの `bambuctl-serve_<版>_linux_*` か、`-tags serve` を付けてビルドしたバイナリにだけ入っています(`go install -tags serve github.com/sat0ken/bambuctl@latest`)。ふつうのバイナリには、データベースや Discord のライブラリを入れていません。

### k8s で動かす

Helm のチャート(`charts/bambuctl`)があります。リリースのたびに、チャートを `oci://ghcr.io/sat0ken/charts/bambuctl`、イメージを `ghcr.io/sat0ken/bambuctl:<版>` に置きます。Bambu Studio はイメージに入れず、Pod の起動時に init container が公式のリリースから取ってきて PVC に展開します(版ごとに 1 回だけ)。

1. 値のファイル(例: `values.yaml`)を書きます。どれかが欠けていると、インストールの時点で止まります。

   ```yaml
   config:
     host: 192.168.1.50               # プリンタの IP アドレス
     serve:
       base_url: http://bambuctl.lan  # 画面の URL
       auth:
         allowed_users: [sat0ken]     # 画面にログインしてよい GitHub のユーザー名
   secret:
     existingSecret: bambuctl         # 下で作る Secret
   ingress:
     enabled: true
     className: nginx
     host: bambuctl.lan
   ```

   ほかの値(Discord、印刷のプロファイル、PVC の大きさ、Bambu Studio の版など)は `charts/bambuctl/values.yaml` にあります。

2. 秘密の値を Secret に入れます(`secret.existingSecret` を使わず、値のファイルの `secret.values` に書くこともできます)。

   ```bash
   kubectl create namespace bambuctl
   ```

   ```bash
   kubectl -n bambuctl create secret generic bambuctl --from-literal=BAMBU_ACCESS_CODE=12345678 --from-literal=GITHUB_CLIENT_ID=... --from-literal=GITHUB_CLIENT_SECRET=... --from-literal=BAMBUCTL_SESSION_KEY="$(openssl rand -hex 32)" --from-literal=DISCORD_BOT_TOKEN=...
   ```

3. インストールします。

   ```bash
   helm install bambuctl oci://ghcr.io/sat0ken/charts/bambuctl --version 0.2.0 -n bambuctl -f values.yaml
   ```

   ArgoCD では、Application の `source` に `repoURL: ghcr.io/sat0ken/charts`、`chart: bambuctl`、`targetRevision: 0.2.0` を書きます。

- Pod はレプリカ 1、amd64 のノードで、root 以外の利用者、読み取り専用のルートで動きます。PVC(5Gi)に SQLite、git のクローン、展開した Bambu Studio を置きます。PVC はアンインストールしても残します。
- 初回は Bambu Studio のダウンロードと展開に数分かかります。
- 取ってくる Bambu Studio(Ubuntu 24.04 版の AppImage)は、値の `slicer.version`・`slicer.url`・`slicer.sha256` で決めます。チャートには確かめた版を入れてあります。新しい版にするときは、次の出力を値のファイルに書きます。SHA-256 が合わなければ Pod は起動しません。

  ```bash
  scripts/slicer-release.sh
  ```

- init container が実行するのは次のコマンドです。手元の Linux でも使えます。

  ```bash
  bambuctl slicer fetch -version 02.09.02.65 -url https://... -sha256 ... -dir /slicer
  ```

## A1 / A1 mini の FTP について

Bambu のプリンタは、FTP のデータ通路も TLS で暗号化して送るのが基本です。ところが A1 / A1 mini はファームウェアによって、暗号化したデータ通路で止まったり失敗したりし、暗号化しない通路(PROT C)なら通ることがあります(bambuddy でも同じ対処をしています)。

`-ftp-data auto`(既定)では TLS → 平文の順に試し、うまくいった方式をプリンタごとに覚えて、次からはそれを先に使います。決め打ちしたいときは `-ftp-data tls` か `-ftp-data clear` を指定してください。平文でもログイン(制御通路)は TLS のままで、アクセスコードは暗号化されます。

## つながらないとき

`-v` を付けると、通信の詳細(プリンタの証明書、使ったシリアル番号、送ったもの、届いたもの)を表示します。

```sh
bambuctl status -v
```

- **「プリンタから何も届きません」**: プリンタが要求に答えていません。まず、表示されたシリアル番号がプリンタの画面(設定 → デバイス)のものと同じか確かめてください。違っていれば、設定ファイルの `serial` に画面の番号を書きます。同じなら、LAN Only Mode と開発者モードがオンか確かめてください。
- **「接続を切られました」**: シリアル番号が違うと、プリンタに接続を切られることがあります。上と同じく確かめてください。
- **「MQTTに接続できません」**: アクセスコードが違うか、LAN Only Mode がオフです。アクセスコードは、LAN Only Mode を切り替えると変わることがあります。

## 注意

- 印刷中・一時停止中・準備中のプリンタには送りません。A1 mini は使用中に印刷指示を受けると、実行中の印刷が中止されることがあるためです。
- 同じ名前のファイルが SD カードにあれば上書きされます。
- プリンタの証明書は検証していません(Bambu の独自 CA で発行され、IP アドレスでは検証できないため。Bambu Studio や bambuddy も同様)。信頼できる LAN 内で使ってください。

## ライセンス

[MIT](LICENSE)

## リリースの作り方

GitHub Actions(`.github/workflows/ci.yml`)が、プッシュとプルリクエストのたびにテストし、macOS / Windows / Linux 向けのバイナリを作ります。できたものは Actions の実行結果の Artifacts から取れます。

コマンドだけの `bambuctl_<版>_<OS>_<CPU>` と、`serve` 入りの `bambuctl-serve_<版>_linux_<CPU>`(`-tags serve` でビルド)の 2 種類を作ります。

CI は、`serve` のイメージ(`Dockerfile`)も作り、チャートの値にある本物の Bambu Studio を取ってきて、`testdata/image/cube.stl` をイメージの中でスライスできるか確かめます。Helm のチャートは `helm lint` と kubeconform で検査します。

`v` で始まるタグをプッシュすると、同じバイナリを添えた GitHub のリリースを作り、イメージを `ghcr.io/sat0ken/bambuctl:<タグ>`、Helm のチャートを `oci://ghcr.io/sat0ken/charts/bambuctl`(版はタグから `v` を除いたもの)に置きます。初めて置いたイメージとチャートは非公開なので、クラスタから取れるように GitHub の Packages の設定で公開にしてください(イメージだけ非公開にするなら、値の `imagePullSecrets` を使います)。

```sh
git tag v0.1.0
git push origin v0.1.0
```

手元で同じものを作るには `scripts/build.sh v0.1.0` を実行します(`dist/` にできます)。

## テスト

実機がなくても、テストの中で偽のプリンタ(FTPS サーバと MQTT ブローカー)を立てて、アップロードから印刷開始・完了までを確認します。

```sh
go test ./...              # コマンドだけのビルド
go test -tags serve ./...  # serve 入りのビルド(serve のテストも含む)
```
