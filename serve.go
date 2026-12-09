//go:build serve

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/sat0ken/bambuctl/internal/gitrepo"
	"github.com/sat0ken/bambuctl/internal/store"
)

// serveUsage is serve's line in the usage text.
const serveUsage = "  bambuctl serve  [オプション]            リポジトリを見張って自動で印刷するサーバー\n"

// Plate modes.
const (
	bedAuto    = "auto"    // the next print starts as soon as one ends
	bedConfirm = "confirm" // someone says the plate is clear first
)

// withDefaults fills in what the config file leaves out.
func (c serveConfig) withDefaults() (serveConfig, error) {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DataDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return c, errors.New("serve.data_dir を設定してください")
		}
		c.DataDir = filepath.Join(dir, "bambuctl", "serve")
	}
	if c.PollInterval == 0 {
		c.PollInterval = 5 * time.Minute
	}
	if c.PollInterval < 30*time.Second {
		return c, fmt.Errorf("serve.poll_interval は 30 秒以上です: %s", c.PollInterval)
	}
	if c.MaxJobsPerSync == 0 {
		c.MaxJobsPerSync = 5
	}
	if c.MaxJobsPerSync < 1 {
		return c, fmt.Errorf("serve.max_jobs_per_sync は 1 以上です: %d", c.MaxJobsPerSync)
	}
	if c.BedMode == "" {
		c.BedMode = bedAuto
	}
	if c.BedMode != bedAuto && c.BedMode != bedConfirm {
		return c, fmt.Errorf("serve.bed_mode は auto か confirm です: %q", c.BedMode)
	}
	return c, nil
}

// defaultPrinter names the one printer of the config file. The tables
// and button ids carry a printer name for when there are several.
const defaultPrinter = "default"

// server is bambuctl serve: the watcher, the printer's worker, the
// Discord bot and the HTTP endpoints, around one database.
type server struct {
	cfg     config // the config file, with the printer connection resolved
	sc      serveConfig
	st      *store.Store
	log     *slog.Logger
	link    *printerLink
	printer string
	notify  notifier
	bot     *discordBot // nil without Discord

	host, code string // printer connection for uploads

	kickCh  chan struct{} // wakes the worker
	checkCh chan int64    // asks the watcher to check an app now
	gitMu   sync.Mutex    // one git command on the clones at a time
	waitMu  sync.Mutex    // one offer of the plate button at a time

	// Timing, shortened by tests.
	watchTick   time.Duration   // how often the watcher looks for apps due
	idleCheck   time.Duration   // how often an idle worker looks again
	retryDelays []time.Duration // waits before upload retries
	startWait   time.Duration   // how long a started print may take to show
	recoverWait time.Duration   // how long to wait for the printer after a restart
	startReply  time.Duration   // how long the printer may take to answer a start

	// The screen; nil when serve runs without a login (tests).
	auth     *webAuth
	gh       *githubClient
	stopping chan struct{} // closed when the HTTP server shuts down
	eventGap time.Duration // least time between two redraws

	mu         sync.Mutex
	current    *store.Job // the job being worked on
	noticedSeq int64      // the plate wait last announced
}

func newServer(cfg config, sc serveConfig, st *store.Store, link *printerLink, host, code string, log *slog.Logger) *server {
	return &server{
		cfg: cfg, sc: sc, st: st, link: link, host: host, code: code, log: log,
		printer:     defaultPrinter,
		notify:      logNotifier{log},
		kickCh:      make(chan struct{}, 1),
		checkCh:     make(chan int64, 16),
		watchTick:   15 * time.Second,
		idleCheck:   30 * time.Second,
		retryDelays: []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute},
		startWait:   5 * time.Minute,
		recoverWait: 2 * time.Minute,
		startReply:  30 * time.Second,
		stopping:    make(chan struct{}),
		eventGap:    time.Second,
	}
}

// kick wakes the worker.
func (s *server) kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// checkNow asks the watcher to check an app at once.
func (s *server) checkNow(app int64) {
	select {
	case s.checkCh <- app:
	default:
	}
}

// repoDir is where the clone of a repository is kept.
func (s *server) repoDir(url string) string {
	h := sha256.Sum256([]byte(url))
	return filepath.Join(s.sc.DataDir, "repos", hex.EncodeToString(h[:8])+".git")
}

func (s *server) openRepo(ctx context.Context, url string) (*gitrepo.Repo, error) {
	return gitrepo.Open(ctx, s.repoDir(url), url)
}

// run runs everything until ctx ends.
func (s *server) run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, f := range []func(context.Context){s.link.run, s.runWatcher, s.runWorker} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(ctx)
		}()
	}
	wg.Wait()
}

// screenAuth reads what the screen's GitHub login needs: who may log in
// (config), the OAuth app and the session key (environment).
func screenAuth(sc serveConfig) (*githubClient, []byte, error) {
	var missing []string
	if len(sc.Auth.AllowedUsers) == 0 {
		missing = append(missing, "serve.auth.allowed_users(ログインしてよい GitHub ユーザー)")
	}
	id, secret := os.Getenv("GITHUB_CLIENT_ID"), os.Getenv("GITHUB_CLIENT_SECRET")
	if id == "" || secret == "" {
		missing = append(missing, "環境変数 GITHUB_CLIENT_ID と GITHUB_CLIENT_SECRET(GitHub の OAuth App)")
	}
	key := os.Getenv("BAMBUCTL_SESSION_KEY")
	if len(key) < 32 {
		missing = append(missing, "環境変数 BAMBUCTL_SESSION_KEY(32 文字以上のランダムな文字列)")
	}
	if !strings.HasPrefix(sc.BaseURL, "http://") && !strings.HasPrefix(sc.BaseURL, "https://") {
		missing = append(missing, "serve.base_url(画面の URL。GitHub のコールバックに使います)")
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("画面のログインに次が必要です:\n  %s", strings.Join(missing, "\n  "))
	}
	return newGitHubClient(id, secret), []byte(key), nil
}

// serveOut is where serve's log goes; Kubernetes collects stdout.
var serveOut io.Writer = os.Stdout

// newServeLogger makes serve's logger: JSON lines (for a cluster's log
// collector) or text, with debug messages when debug is set.
func newServeLogger(w io.Writer, format string, debug bool) (*slog.Logger, error) {
	opts := &slog.HandlerOptions{
		Level: slog.LevelInfo,
		// Durations as "5s", not as nanoseconds.
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindDuration {
				a.Value = slog.StringValue(a.Value.Duration().String())
			}
			return a
		},
	}
	if debug {
		opts.Level = slog.LevelDebug
	}
	switch format {
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("-log-format は json か text です: %q", format)
}

func runServe(args []string) error {
	fs, cf, err := newFlagSet("serve", args)
	if err != nil {
		return err
	}
	logFormat := fs.String("log-format", "json", "ログの形式: json(1 行に 1 つの JSON)/ text")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	log, err := newServeLogger(serveOut, *logFormat, verbose)
	if err != nil {
		return err
	}
	// From here on, everything goes to the log, the printer's and the
	// slicer's messages too.
	logSink = func(debug bool, msg string) {
		if debug {
			log.Debug(msg)
		} else {
			log.Info(msg)
		}
	}
	defer func() { logSink = nil }()
	if err := serve(cf, log); err != nil {
		log.Error("bambuctl serve が止まりました", "err", err)
		return errLogged
	}
	return nil
}

func serve(cf *connFlags, log *slog.Logger) error {
	if err := cf.resolve(); err != nil {
		return err
	}
	sc, err := cf.cfg.Serve.withDefaults()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(sc.DataDir, 0o700); err != nil {
		return err
	}
	// The FTP data channel mode that worked is remembered next to the
	// database, which outlives the container.
	if os.Getenv("XDG_CACHE_HOME") == "" {
		os.Setenv("XDG_CACHE_HOME", filepath.Join(sc.DataDir, "cache"))
	}

	gh, key, err := screenAuth(sc)
	if err != nil {
		return err
	}

	st, err := store.Open(filepath.Join(sc.DataDir, "bambuctl.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	link := newPrinterLink(defaultPrinter, cf.host, cf.serial, cf.code, cf.timeout, log)
	s := newServer(cf.cfg, sc, st, link, cf.host, cf.code, log)
	s.gh = gh
	s.auth = newAuth(gh, st, key, sc.Auth.AllowedUsers, sc.BaseURL)

	if token := os.Getenv("DISCORD_BOT_TOKEN"); token != "" {
		if sc.Discord.ChannelID == "" {
			return errors.New("DISCORD_BOT_TOKEN があるときは serve.discord.channel_id を設定してください")
		}
		dg, err := discordgo.New("Bot " + token)
		if err != nil {
			return err
		}
		dg.Identify.Intents = discordgo.IntentsNone // buttons arrive without any intent
		s.bot = newDiscordBot(dg, sc.Discord, sc.BaseURL, s, log)
		s.notify = s.bot
		dg.AddHandler(func(_ *discordgo.Session, i *discordgo.InteractionCreate) {
			s.bot.onInteraction(ctx, i.Interaction)
		})
		// Messages go out over REST without the gateway; it is needed only
		// for buttons. Keep trying rather than stop printing.
		go func() {
			for wait := 5 * time.Second; ; wait = min(2*wait, 5*time.Minute) {
				err := dg.Open()
				if err == nil {
					log.Info("Discord の Gateway につなぎました", "channel", sc.Discord.ChannelID)
					return
				}
				log.Warn("Discord の Gateway につなげません", "err", err, "retry_in", wait)
				if !sleepCtx(ctx, wait) {
					return
				}
			}
		}()
		defer dg.Close()
		if !s.bot.buttons() {
			log.Warn("serve.discord.allowed_user_ids が空なので、Discord にはボタンを付けずに知らせます")
		}
	} else {
		log.Info("DISCORD_BOT_TOKEN がないので、出来事はログにだけ書きます")
	}

	hs := &http.Server{Addr: sc.Listen, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	hs.RegisterOnShutdown(func() { close(s.stopping) }) // ends the SSE streams
	httpErr := make(chan error, 1)
	go func() { httpErr <- hs.ListenAndServe() }()
	log.Info("bambuctl serve を始めました", "version", buildVersion(), "listen", sc.Listen, "base_url", sc.BaseURL, "data", sc.DataDir, "printer", cf.host, "bed_mode", sc.BedMode, "allowed_users", sc.Auth.AllowedUsers)

	done := make(chan struct{})
	go func() {
		s.run(ctx)
		close(done)
	}()
	select {
	case err = <-httpErr:
		stop()
		err = fmt.Errorf("HTTP サーバーが止まりました: %w", err)
	case <-ctx.Done():
		log.Info("終了します")
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hs.Shutdown(shut)
	<-done
	return err
}
