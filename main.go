// bambuctl sends a sliced 3MF to a Bambu Lab printer on the local network
// and starts the print, without Bambu Studio. Built for the A1 mini.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

const usage = `使い方:
  bambuctl print  [オプション] FILE.3mf   アップロードして印刷を開始(MakerWorld のモデルの URL も可)
  bambuctl upload [オプション] FILE.3mf   SDカードへアップロードのみ
  bambuctl slice  [オプション] FILE.3mf   スライスだけして .gcode.3mf を保存
  bambuctl status [オプション]            プリンタの状態を表示
  bambuctl stop | pause | resume          印刷の中止・一時停止・再開
  bambuctl config [-host IP -code CODE]   設定ファイルのひな形を作る
  bambuctl login  [-account MAIL]         Bambu Lab のアカウントにログイン(MakerWorld から取るとき)
  bambuctl slicer fetch [オプション]      Bambu Studio の AppImage を取ってきて展開する
  bambuctl version                        バージョンを表示

スライスされていない 3MF(Bambu Studio のプロジェクト)は、Bambu Studio を
コマンドラインで呼び出して、プロジェクトの設定のままスライスしてから送ります。
STL / OBJ / STEP と、プリンタ設定のない 3MF は、設定ファイルの slicer に書いた
プロファイル(machine・process・filaments)でスライスします。

接続先は -host / -serial / -code、環境変数 BAMBU_HOST / BAMBU_SERIAL /
BAMBU_ACCESS_CODE、設定ファイルの順に探します。-serial を省くとプリンタの
証明書から読み取ります。

設定ファイル(YAML)は %s
にあれば読みます。-config FILE で別のファイルを指定できます。print の
オプション(plate、ams など)の既定値も書けます。

各コマンドのオプションは bambuctl <コマンド> -h で表示します。
`

// usageText is usage with the commands this build has.
func usageText() string {
	return strings.Replace(usage, "  bambuctl version", serveUsage+"  bambuctl version", 1)
}

// connFlags are the options every command takes.
type connFlags struct {
	cfg                config
	host, serial, code string
	timeout            time.Duration
}

// newFlagSet reads the config file named in args (or the default one) and
// returns a flag set with the options every command takes.
func newFlagSet(name string, args []string) (*flag.FlagSet, *connFlags, error) {
	cfg, err := loadConfig(configFromArgs(args))
	if err != nil {
		return nil, nil, err
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	cf := &connFlags{cfg: cfg}
	cf.register(fs)
	return fs, cf, nil
}

func (f *connFlags) register(fs *flag.FlagSet) {
	fs.String("config", "", "設定ファイル(YAML)。省略時は "+defaultConfigPath())
	fs.StringVar(&f.host, "host", "", "プリンタのIPアドレス")
	fs.StringVar(&f.serial, "serial", "", "プリンタのシリアル番号(省略時は証明書から取得)")
	fs.StringVar(&f.code, "code", "", "LANアクセスコード(シェル履歴に残るので環境変数か設定ファイルを推奨)")
	fs.DurationVar(&f.timeout, "timeout", 30*time.Second, "通信のタイムアウト")
	fs.BoolVar(&verbose, "v", false, "通信の詳細を表示する")
}

// resolve fills unset values from the environment and the config file.
func (f *connFlags) resolve() error {
	c := f.cfg
	pick := func(flagVal, env, file string) string {
		if flagVal != "" {
			return flagVal
		}
		if v := os.Getenv(env); v != "" {
			return v
		}
		return file
	}
	f.host = pick(f.host, "BAMBU_HOST", c.Host)
	f.serial = strings.ToUpper(pick(f.serial, "BAMBU_SERIAL", c.Serial))
	f.code = pick(f.code, "BAMBU_ACCESS_CODE", c.AccessCode)
	if f.host == "" || f.code == "" {
		return fmt.Errorf("プリンタのIPアドレスとアクセスコードが必要です(-host と -code、環境変数、または設定ファイル %s)", c.path)
	}
	return nil
}

func (f *connFlags) connect() (*printer, error) {
	from := "設定で指定"
	if f.serial == "" {
		s, err := serialFromCert(f.host, mqttPort, f.timeout)
		if err != nil {
			return nil, fmt.Errorf("シリアル番号を取得できません。-serial で指定してください: %w", err)
		}
		f.serial = s
		from = "証明書から読み取り"
	}
	debugf("シリアル番号: %s(%s)", f.serial, from)
	p, err := connectPrinter(f.host, mqttPort, f.serial, f.code, f.timeout)
	if err != nil {
		return nil, err
	}
	p.serialFrom = from
	return p, nil
}

// parse parses flags that may come before or after the positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usageText(), defaultConfigPath())
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "print":
		err = runPrint(args, true)
	case "upload":
		err = runPrint(args, false)
	case "slice":
		err = runSlice(args)
	case "status":
		err = runStatus(args)
	case "stop", "pause", "resume":
		err = runControl(cmd, args)
	case "config":
		err = runConfig(args)
	case "slicer":
		err = runSlicer(args)
	case "login":
		err = runLogin(args)
	case "serve":
		err = runServe(args)
	case "version", "-version", "--version":
		fmt.Println("bambuctl", buildVersion())
	case "-h", "-help", "--help", "help":
		fmt.Fprintf(os.Stdout, usageText(), defaultConfigPath())
	default:
		fmt.Fprintf(os.Stderr, "不明なコマンド: %s\n\n", cmd)
		fmt.Fprintf(os.Stderr, usageText(), defaultConfigPath())
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if errors.Is(err, errLogged) {
		os.Exit(1)
	}
	if err != nil {
		live.done()
		fmt.Fprintln(os.Stderr, "エラー:", err)
		os.Exit(1)
	}
}

// errLogged is an error already written to the log: main only exits.
var errLogged = errors.New("ログに書きました")

// logSink, when set (by serve), takes the messages of logf and debugf
// instead of the terminal.
var logSink func(debug bool, msg string)

// logf prints a message to stderr, above the progress line if one is up.
func logf(format string, args ...any) {
	if logSink != nil {
		logSink(false, fmt.Sprintf(format, args...))
		return
	}
	live.println(fmt.Sprintf(format, args...))
}

// verbose is set by -v.
var verbose bool

func debugf(format string, args ...any) {
	if !verbose {
		return
	}
	if logSink != nil {
		logSink(true, fmt.Sprintf(format, args...))
		return
	}
	live.println("[詳細] " + fmt.Sprintf(format, args...))
}

func parseTristate(flagName, yamlName, v string) error {
	if v != "auto" && v != "on" && v != "off" {
		return fmt.Errorf("-%s(設定ファイルでは %s)は auto / on / off のどれかです: %q", flagName, yamlName, v)
	}
	return nil
}

func runPrint(args []string, start bool) error {
	name := "upload"
	if start {
		name = "print"
	}
	fs, cf, err := newFlagSet(name, args)
	if err != nil {
		return err
	}
	pc := cf.cfg.Print
	remote := fs.String("name", "", "SDカード上のファイル名(省略時は元のファイル名。スライスした場合は NAME.gcode.3mf)")
	saveSliced := fs.Bool("save-sliced", cf.cfg.Slicer.Save, "スライスした場合、結果を元のファイルの隣に .gcode.3mf で保存する")
	ftpData := fs.String("ftp-data", pc.FTPData, "FTPのデータ通路: auto(TLS→平文の順に試す) / tls / clear")
	plate := fs.Int("plate", pc.Plate, "印刷するプレート番号")
	bedType := fs.String("bed-type", cf.cfg.Slicer.BedType, "造形プレート(形状だけのファイルをスライスするとき): textured / smooth / supertack / cool / engineering / 3d-effect。省略時はプリンタの標準(A1 mini は textured)")
	var job printJob
	var ams string
	var follow bool
	if start {
		fs.BoolVar(&job.Timelapse, "timelapse", pc.Timelapse, "タイムラプスを撮る")
		fs.StringVar(&job.BedLevel, "bed-level", pc.BedLevel, "ベッドレベリング: auto / on / off")
		fs.StringVar(&job.FlowCali, "flow-cali", pc.FlowCali, "流量キャリブレーション: auto / on / off")
		fs.BoolVar(&job.VibrationCali, "vibration-cali", pc.VibrationCali, "振動補正のキャリブレーション")
		fs.StringVar(&ams, "ams", pc.AMS.String(), "AMS liteの割り当て。フィラメント順にスロット番号をカンマ区切り(例: 0,2)。none または空で外部スプール")
		fs.BoolVar(&follow, "wait", pc.Wait, "印刷が終わるまで進捗を表示し続ける")
	}
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("ファイルか MakerWorld の URL を1つ指定してください: bambuctl %s [オプション] FILE.3mf", name)
	}
	file := pos[0]
	if err := cf.resolve(); err != nil {
		return err
	}
	if *plate < 1 {
		return fmt.Errorf("-plate(設定ファイルでは plate)は1以上です: %d", *plate)
	}
	if _, err := parseBedType(*bedType); err != nil {
		return fmt.Errorf("-bed-type(設定ファイルでは slicer.bed_type): %w", err)
	}
	cf.cfg.Slicer.BedType = *bedType
	if isMakerWorld(file) {
		if file, err = fetchMakerWorld(context.Background(), file, cf.cfg, logf); err != nil {
			return err
		}
	}
	if start {
		if err := parseTristate("bed-level", "bed_level", job.BedLevel); err != nil {
			return err
		}
		if err := parseTristate("flow-cali", "flow_cali", job.FlowCali); err != nil {
			return err
		}
		if job.AMSMapping, err = parseAMS(ams); err != nil {
			return err
		}
	}
	modes, err := ftpModes(*ftpData, cf.host)
	if err != nil {
		return err
	}
	if strings.ContainsAny(*remote, "/\\\r\n") {
		return fmt.Errorf("-name %q にはスラッシュや改行を含められません", *remote)
	}
	savePath := ""
	if *saveSliced {
		savePath = defaultSavePath(file)
	}
	prepared, err := prepare(file, *plate, cf.cfg, savePath, logf)
	if err != nil {
		return err
	}
	defer prepared.Close()
	remoteName := *remote
	if remoteName == "" {
		remoteName = prepared.RemoteName
	}

	// Check the printer before uploading: a print sent to a busy A1 mini can
	// cancel the job that is running.
	var p *printer
	if start {
		if p, err = cf.connect(); err != nil {
			return err
		}
		defer p.Close()
		s, err := p.requestStatus(min(15*time.Second, cf.timeout))
		if err != nil {
			return err
		}
		if busyStates[s.GcodeState] {
			return fmt.Errorf("プリンタは使用中です(%s)。終わってから実行してください", stateJa(s.GcodeState))
		}
		if s.SDCard != nil && !*s.SDCard {
			return errors.New("プリンタにSDカードが入っていません")
		}
	}

	logf("%s を %s へ送信します", remoteName, cf.host)
	began := time.Now()
	mode, err := upload(prepared.Path, remoteName, uploadOptions{
		Host: cf.host, Port: ftpsPort, AccessCode: cf.code,
		Modes: modes, Timeout: cf.timeout,
		Progress: progressPrinter(began),
		Logf:     logf,
	})
	live.done()
	if err != nil {
		return fmt.Errorf("アップロードに失敗しました: %w", err)
	}
	saveFTPMode(cf.host, mode)
	logf("アップロード完了(%s、%.0f秒)", mode, time.Since(began).Seconds())
	if !start {
		return nil
	}

	job.FileName = remoteName
	job.Plate = *plate
	if err := p.startPrint(job, 30*time.Second); err != nil {
		return err
	}
	logf("印刷を開始しました: %s (プレート%d)", subtaskName(remoteName), *plate)
	if follow {
		return followPrint(p)
	}
	return nil
}

func runSlice(args []string) error {
	fs, cf, err := newFlagSet("slice", args)
	if err != nil {
		return err
	}
	plate := fs.Int("plate", cf.cfg.Print.Plate, "スライスするプレート番号")
	bedType := fs.String("bed-type", cf.cfg.Slicer.BedType, "造形プレート(形状だけのファイルをスライスするとき): textured / smooth / supertack / cool / engineering / 3d-effect。省略時はプリンタの標準(A1 mini は textured)")
	out := fs.String("o", "", "出力ファイル(省略時は元のファイルの隣に NAME.gcode.3mf)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("ファイルか MakerWorld の URL を1つ指定してください: bambuctl slice [オプション] FILE.3mf")
	}
	file := pos[0]
	if *plate < 1 {
		return fmt.Errorf("-plate は1以上です: %d", *plate)
	}
	if _, err := parseBedType(*bedType); err != nil {
		return fmt.Errorf("-bed-type(設定ファイルでは slicer.bed_type): %w", err)
	}
	cf.cfg.Slicer.BedType = *bedType
	if isMakerWorld(file) {
		if file, err = fetchMakerWorld(context.Background(), file, cf.cfg, logf); err != nil {
			return err
		}
	}
	if *out == "" {
		*out = defaultSavePath(file)
	}
	prepared, err := prepare(file, *plate, cf.cfg, *out, logf)
	if err != nil {
		return err
	}
	defer prepared.Close()
	if !prepared.Sliced {
		logf("%s はスライス済みです。そのまま print で送れます", filepath.Base(file))
	}
	return nil
}

func progressPrinter(began time.Time) func(sent, total int64) {
	var last time.Time
	return func(sent, total int64) {
		if time.Since(last) < 200*time.Millisecond && sent != total {
			return
		}
		last = time.Now()
		rate := float64(sent) / max(time.Since(began).Seconds(), 0.001)
		percent := int(sent * 100 / max(total, 1))
		info := fmt.Sprintf("%3d%%  %.1f / %.1f MB  %.0f KB/s", percent, float64(sent)/1e6, float64(total)/1e6, rate/1e3)
		live.set(progressLine("送信中", percent, info, live.layoutWidth()), sent == total)
	}
}

// ftpModes decides the data channel modes to try. In auto mode the mode that
// worked last time for this printer goes first, so an A1 that needs the clear
// channel does not wait out a failing TLS attempt on every print.
func ftpModes(v, host string) ([]dataMode, error) {
	switch v {
	case "tls":
		return []dataMode{dataTLS}, nil
	case "clear":
		return []dataMode{dataClear}, nil
	case "auto":
		if loadFTPMode(host) == dataClear {
			return []dataMode{dataClear, dataTLS}, nil
		}
		return []dataMode{dataTLS, dataClear}, nil
	}
	return nil, fmt.Errorf("-ftp-data(設定ファイルでは ftp_data)は auto / tls / clear のどれかです: %q", v)
}

func ftpModeFile(host string) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "bambuctl", "ftp-mode-"+strings.NewReplacer(":", "_", "/", "_").Replace(host))
}

func loadFTPMode(host string) dataMode {
	if p := ftpModeFile(host); p != "" {
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) == "clear" {
			return dataClear
		}
	}
	return dataTLS
}

func saveFTPMode(host string, m dataMode) {
	p := ftpModeFile(host)
	if p == "" {
		return
	}
	v := "tls"
	if m == dataClear {
		v = "clear"
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte(v+"\n"), 0o644)
}

func stateJa(s string) string {
	ja := map[string]string{
		"IDLE": "待機中", "PREPARE": "準備中", "SLICING": "スライス中", "RUNNING": "印刷中",
		"PAUSE": "一時停止中", "FINISH": "完了", "FAILED": "失敗/中止",
	}
	if v, ok := ja[s]; ok {
		return v + " " + s
	}
	return s
}

func formatStatus(s status) string {
	var b strings.Builder
	fmt.Fprintf(&b, "状態: %s", stateJa(s.GcodeState))
	if s.SubtaskName != "" {
		fmt.Fprintf(&b, "\nジョブ: %s", s.SubtaskName)
	}
	if busyStates[s.GcodeState] || s.GcodeState == "FINISH" {
		fmt.Fprintf(&b, "\n進捗: %d%%  レイヤー %d/%d  残り %d分", s.Percent, s.Layer, s.TotalLayers, s.RemainingMin)
	}
	fmt.Fprintf(&b, "\nノズル: %.0f℃  ベッド: %.0f℃", s.NozzleTemp, s.BedTemp)
	if s.PrintError != 0 {
		fmt.Fprintf(&b, "\nエラーコード: %08X", s.PrintError)
	}
	return b.String()
}

func runStatus(args []string) error {
	fs, cf, err := newFlagSet("status", args)
	if err != nil {
		return err
	}
	follow := fs.Bool("wait", cf.cfg.Print.Wait, "印刷が終わるまで進捗を表示し続ける")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := cf.resolve(); err != nil {
		return err
	}
	p, err := cf.connect()
	if err != nil {
		return err
	}
	defer p.Close()
	s, err := p.requestStatus(min(15*time.Second, cf.timeout))
	if err != nil {
		return err
	}
	fmt.Println(formatStatus(s))
	if *follow && busyStates[s.GcodeState] {
		return followPrint(p)
	}
	return nil
}

func runControl(cmd string, args []string) error {
	fs, cf, err := newFlagSet(cmd, args)
	if err != nil {
		return err
	}
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := cf.resolve(); err != nil {
		return err
	}
	p, err := cf.connect()
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.simpleCommand(cmd); err != nil {
		return err
	}
	logf("%s を送信しました", cmd)
	return nil
}

// followPrint shows progress until the print ends or Ctrl+C. Interrupting
// only stops watching; the print goes on.
func followPrint(p *printer) error {
	intr := make(chan os.Signal, 1)
	signal.Notify(intr, os.Interrupt)
	defer signal.Stop(intr)
	seenBusy := false
	for {
		s, changed := p.snapshot()
		if busyStates[s.GcodeState] {
			seenBusy = true
			live.set(printLine(s, time.Now(), live.layoutWidth()), false)
		} else if seenBusy && s.GcodeState != "" {
			live.done()
			logf("%s", formatStatus(s))
			if s.GcodeState == "FAILED" {
				return errors.New("印刷が失敗または中止されました")
			}
			return nil
		}
		select {
		case <-changed:
		case <-p.lost:
			live.done()
			return p.lostError()
		case <-intr:
			live.done()
			logf("表示を終了します(印刷は続いています)")
			return nil
		case <-time.After(2 * time.Minute):
			// The printer reports only on change; check now and then that
			// the connection is still up.
			if !p.client.IsConnected() {
				live.done()
				return errors.New("プリンタとの接続が切れました")
			}
		}
	}
}

// printLine is the progress line of a running print:
// 印刷中 RUNNING [=====>    ]  52%  レイヤー 38/73  残り 12分(15:42頃)
func printLine(s status, now time.Time, width int) string {
	info := fmt.Sprintf("%3d%%  レイヤー %d/%d", s.Percent, s.Layer, s.TotalLayers)
	if s.RemainingMin > 0 {
		end := now.Add(time.Duration(s.RemainingMin) * time.Minute)
		info += fmt.Sprintf("  残り %s(%s頃)", formatMinutes(s.RemainingMin), end.Format("15:04"))
	}
	return progressLine(stateJa(s.GcodeState), s.Percent, info, width)
}

func formatMinutes(m int) string {
	if m >= 60 {
		return fmt.Sprintf("%d時間%02d分", m/60, m%60)
	}
	return fmt.Sprintf("%d分", m)
}
