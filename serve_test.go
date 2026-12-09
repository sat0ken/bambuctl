//go:build serve

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/sat0ken/bambuctl/internal/gitrepo"
	"github.com/sat0ken/bambuctl/internal/store"
)

// ---- a repository playing GitHub ----

type upstream struct {
	t   *testing.T
	dir string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	old := gitrepo.AllowProtocols
	gitrepo.AllowProtocols = "file:https"
	t.Cleanup(func() { gitrepo.AllowProtocols = old })
	u := &upstream{t: t, dir: t.TempDir()}
	u.git("init", "--quiet", "-b", "main")
	u.git("config", "user.name", "Tester")
	u.git("config", "user.email", "tester@example.com")
	u.git("config", "uploadpack.allowFilter", "true")
	u.git("config", "uploadpack.allowAnySHA1InWant", "true")
	return u
}

func (u *upstream) url() string { return "file://" + u.dir }

func (u *upstream) git(args ...string) string {
	u.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = u.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		u.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files ("" removes one) and commits them.
func (u *upstream) commit(msg string, files map[string]string) string {
	u.t.Helper()
	for name, body := range files {
		if body == "" {
			u.git("rm", "--quiet", name)
			continue
		}
		p := filepath.Join(u.dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			u.t.Fatal(err)
		}
		u.git("add", name)
	}
	u.git("commit", "--quiet", "--allow-empty", "-m", msg)
	return u.git("rev-parse", "HEAD")
}

func stl(name string) string { return "solid " + name + "\nendsolid " + name + "\n" }

const stlManifest = "version: 1\nprints:\n  - file: parts/*.stl\n"

// ---- Discord ----

// fakeDiscord records what the bot sends.
type fakeDiscord struct {
	mu        sync.Mutex
	sent      []*discordgo.MessageSend
	ids       []string
	edits     []*discordgo.MessageEdit
	responses []*discordgo.InteractionResponse
	fail      bool
}

func (d *fakeDiscord) ChannelMessageSendComplex(ch string, m *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return nil, errors.New("discord is down")
	}
	d.sent = append(d.sent, m)
	id := fmt.Sprintf("m%d", len(d.sent))
	d.ids = append(d.ids, id)
	return &discordgo.Message{ID: id, ChannelID: ch, Embeds: m.Embeds}, nil
}

func (d *fakeDiscord) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.edits = append(d.edits, m)
	return &discordgo.Message{ID: m.ID, ChannelID: m.Channel}, nil
}

func (d *fakeDiscord) InteractionRespond(_ *discordgo.Interaction, r *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.responses = append(d.responses, r)
	return nil
}

// titles lists the embed titles sent, in order.
func (d *fakeDiscord) titles() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ts []string
	for _, m := range d.sent {
		ts = append(ts, m.Embeds[0].Title)
	}
	return ts
}

// button finds the newest message with a button whose id starts with
// prefix, and the button's whole id.
func (d *fakeDiscord) button(prefix string) (msgID, customID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := len(d.sent) - 1; i >= 0; i-- {
		for _, r := range d.sent[i].Components {
			for _, c := range r.(discordgo.ActionsRow).Components {
				if b := c.(discordgo.Button); strings.HasPrefix(b.CustomID, prefix) {
					return d.ids[i], b.CustomID
				}
			}
		}
	}
	return "", ""
}

func (d *fakeDiscord) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.responses)
}

func (d *fakeDiscord) lastResponse() *discordgo.InteractionResponse {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.responses) == 0 {
		return nil
	}
	return d.responses[len(d.responses)-1]
}

func (d *fakeDiscord) edited(msgID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range d.edits {
		if e.ID == msgID && e.Components != nil && len(*e.Components) == 0 {
			return true
		}
	}
	return false
}

// ---- the server ----

const (
	allowedUser = "234567890123456789"
	otherUser   = "999999999999999999"
)

type serveEnv struct {
	t      *testing.T
	ftps   *fakeFTPS
	broker *fakeBroker
	up     *upstream
	st     *store.Store
	cfg    config
	sc     serveConfig
	dc     *fakeDiscord
	srv    *server
	stop   func()
	app    store.App
	ctx    context.Context
}

func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newServeEnv sets up a fake printer, slicer, repository and Discord, and
// a database; start runs a server on them.
func newServeEnv(t *testing.T, serveYAML string) *serveEnv {
	t.Helper()
	ftps, broker := fakePrinter(t, "IDLE")
	broker.set(func(b *fakeBroker) { b.track = true; b.step = 5 * time.Millisecond })
	dir := writeProfiles(t, t.TempDir())
	useFakeSlicer(t, profilesConfig(dir, a1miniMachine, a1miniProcess, a1miniFilament)+serveYAML)
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	sc := cfg.Serve
	sc.DataDir = t.TempDir()
	if sc, err = sc.withDefaults(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(sc.DataDir, "bambuctl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &serveEnv{t: t, ftps: ftps, broker: broker, up: newUpstream(t), st: st, cfg: cfg, sc: sc, ctx: context.Background()}
	return e
}

// start runs a server (again) on the environment's database.
func (e *serveEnv) start(tweak func(*server)) {
	e.t.Helper()
	log := testLogger()
	link := newPrinterLink(defaultPrinter, "127.0.0.1", testSerial, testCode, 5*time.Second, log)
	link.minBackoff, link.maxBackoff = 20*time.Millisecond, 100*time.Millisecond
	s := newServer(e.cfg, e.sc, e.st, link, "127.0.0.1", testCode, log)
	s.idleCheck = 50 * time.Millisecond
	s.retryDelays = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	s.startWait = 5 * time.Second
	s.recoverWait = 5 * time.Second
	s.startReply = 5 * time.Second
	if e.dc == nil {
		e.dc = &fakeDiscord{}
	}
	s.bot = newDiscordBot(e.dc, discordConfig{ChannelID: "chan", AllowedUserIDs: []string{allowedUser}}, "http://bambuctl.lan", s, log)
	s.notify = s.bot
	if tweak != nil {
		tweak(s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); link.run(ctx) }()
		go func() { defer wg.Done(); s.runWorker(ctx) }()
		wg.Wait()
	}()
	e.srv = s
	var once sync.Once
	e.stop = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	e.t.Cleanup(e.stop)
}

// addApp registers the repository's root as app "demo".
func (e *serveEnv) addApp() {
	e.t.Helper()
	a, _, err := e.srv.addApp(e.ctx, store.App{Name: "demo", RepoURL: e.up.url(), Branch: "main", Enabled: true})
	if err != nil {
		e.t.Fatal(err)
	}
	e.app = a
}

// check checks the app now, as the watcher does.
func (e *serveEnv) check() {
	e.t.Helper()
	a, err := e.st.App(e.ctx, e.app.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	e.srv.check(e.ctx, a)
}

func (e *serveEnv) waitFor(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("待ちきれません: %s\njobs: %s\ndiscord: %q", what, e.describeJobs(), e.dc.titles())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// jobs lists every job, oldest first.
func (e *serveEnv) jobs() []store.Job {
	var all []store.Job
	for id := int64(1); ; id++ {
		j, err := e.st.Job(e.ctx, id)
		if err != nil {
			return all
		}
		all = append(all, j)
	}
}

func (e *serveEnv) describeJobs() string {
	var s []string
	for _, j := range e.jobs() {
		s = append(s, fmt.Sprintf("%d:%s:%s:%s", j.ID, j.Path, j.State, j.Error))
	}
	return strings.Join(s, " ")
}

func (e *serveEnv) jobState(id int64) string {
	j, err := e.st.Job(e.ctx, id)
	if err != nil {
		return err.Error()
	}
	return j.State
}

func (e *serveEnv) waitState(id int64, state string) {
	e.t.Helper()
	e.waitFor(fmt.Sprintf("ジョブ %d が %s になる", id, state), func() bool { return e.jobState(id) == state })
}

func (e *serveEnv) printerState() store.PrinterState {
	ps, err := e.st.Printer(e.ctx, defaultPrinter)
	if err != nil {
		e.t.Fatal(err)
	}
	return ps
}

// press presses a button as user.
func (e *serveEnv) press(msgID, customID, user string) *discordgo.InteractionResponse {
	e.t.Helper()
	before := e.dc.count()
	e.srv.bot.onInteraction(e.ctx, &discordgo.Interaction{
		Type:      discordgo.InteractionMessageComponent,
		ChannelID: "chan",
		Data:      discordgo.MessageComponentInteractionData{CustomID: customID, ComponentType: discordgo.ButtonComponent},
		Member:    &discordgo.Member{User: &discordgo.User{ID: user, Username: "user" + user[:3]}},
		Message:   &discordgo.Message{ID: msgID, ChannelID: "chan", Embeds: []*discordgo.MessageEmbed{{Title: "x"}}},
	})
	if e.dc.count() == before {
		e.t.Fatalf("ボタン %s に応答がありません", customID)
	}
	return e.dc.lastResponse()
}

func ephemeral(r *discordgo.InteractionResponse) bool {
	return r.Type == discordgo.InteractionResponseChannelMessageWithSource && r.Data.Flags&discordgo.MessageFlagsEphemeral != 0
}

func (e *serveEnv) projectFiles() []map[string]any {
	var cmds []map[string]any
	for _, c := range e.broker.sent() {
		if c["command"] == "project_file" {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

// ---- tests ----

func TestServePrintsNewCommits(t *testing.T) {
	e := newServeEnv(t, "")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest, "parts/a.stl": stl("a"), "README.md": "hi"})
	e.start(nil)
	e.addApp()

	// What was there when the app was added is not printed.
	e.check()
	time.Sleep(100 * time.Millisecond)
	if jobs := e.jobs(); len(jobs) != 0 {
		t.Fatalf("baseline printed: %s", e.describeJobs())
	}

	// A new file prints.
	sha := e.up.commit("クリップを追加", map[string]string{"parts/b.stl": stl("b")})
	e.check()
	jobs := e.jobs()
	if len(jobs) != 1 || jobs[0].Path != "parts/b.stl" || jobs[0].CommitSHA != sha || jobs[0].CommitMessage != "クリップを追加" || jobs[0].CommitAuthor != "Tester" {
		t.Fatalf("jobs = %+v", jobs)
	}
	e.waitState(1, store.JobFinished)
	if _, ok := e.ftps.file("demo_b.gcode.3mf"); !ok {
		t.Error("not uploaded as demo_b.gcode.3mf")
	}
	cmds := e.projectFiles()
	if len(cmds) != 1 || cmds[0]["task_id"] != taskID(1) || cmds[0]["subtask_name"] != "demo_b" {
		t.Errorf("project_file = %v", cmds)
	}
	e.waitFor("完了の通知", func() bool { return len(e.dc.titles()) == 3 })
	titles := e.dc.titles()
	for i, want := range []string{"待ち行列に入れました", "印刷を始めました", "印刷完了"} {
		if !strings.Contains(titles[i], want) {
			t.Errorf("Discord message %d = %q, want %q", i, titles[i], want)
		}
	}
	if _, id := e.dc.button("bambuctl:pause:"); id != "bambuctl:pause:default" {
		t.Errorf("pause button = %q", id)
	}

	// Renaming a file, or changing only the settings, does not print.
	e.up.git("mv", "parts/b.stl", "parts/c.stl")
	e.up.commit("名前を変える", map[string]string{"bambu.yaml": stlManifest + "    timelapse: true\n"})
	e.check()
	// Commits marked [skip print] are recorded but not printed.
	e.up.commit("直すだけ [skip print]", map[string]string{"parts/a.stl": stl("a2")})
	e.check()
	if jobs := e.jobs(); len(jobs) != 1 {
		t.Fatalf("printed again: %s", e.describeJobs())
	}
	a, _ := e.st.App(e.ctx, e.app.ID)
	if a.LastSHA != e.up.git("rev-parse", "HEAD") || a.LastError != "" {
		t.Errorf("app = %+v", a)
	}

	// Going back to printed content does not print; a change does, with
	// the settings of bambu.yaml at that commit.
	e.up.commit("戻す", map[string]string{"parts/a.stl": stl("a")})
	e.check()
	e.up.commit("a を変える", map[string]string{"parts/a.stl": stl("a3")})
	e.check()
	jobs = e.jobs()
	if len(jobs) != 2 || jobs[1].Path != "parts/a.stl" || !strings.Contains(jobs[1].Options, `"timelapse":true`) {
		t.Fatalf("jobs = %s", e.describeJobs())
	}
	e.waitState(2, store.JobFinished)

	// A broken bambu.yaml is told once and not taken in.
	e.up.commit("壊す", map[string]string{"bambu.yaml": "version: 1\nprints:\n  - flie: x.stl\n"})
	e.check()
	e.check()
	a, _ = e.st.App(e.ctx, e.app.ID)
	if !strings.Contains(a.LastError, "flie") || a.LastSHA == e.up.git("rev-parse", "HEAD") {
		t.Errorf("app after a broken bambu.yaml = %+v", a)
	}
	n := 0
	for _, title := range e.dc.titles() {
		if strings.Contains(title, "アプリのエラー") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("app errors told %d times: %q", n, e.dc.titles())
	}
}

func TestServeHoldsManyChanges(t *testing.T) {
	e := newServeEnv(t, "serve:\n  max_jobs_per_sync: 2\n")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.start(nil)
	e.addApp()
	e.up.commit("たくさん", map[string]string{"parts/a.stl": stl("a"), "parts/b.stl": stl("b"), "parts/c.stl": stl("c")})
	e.check()
	for _, j := range e.jobs() {
		if j.State != store.JobHeld {
			t.Fatalf("jobs = %s", e.describeJobs())
		}
	}
	msg, id := e.dc.button("bambuctl:release:")
	if id != fmt.Sprintf("bambuctl:release:%d", e.app.ID) {
		t.Fatalf("release button = %q (%q)", id, e.dc.titles())
	}
	time.Sleep(100 * time.Millisecond)
	if len(e.projectFiles()) != 0 {
		t.Fatal("held jobs printed")
	}

	// Only allowed people may press.
	if r := e.press(msg, id, otherUser); !ephemeral(r) || !strings.Contains(r.Data.Content, "できません") {
		t.Errorf("response to another user = %+v", r.Data)
	}
	if e.jobState(1) != store.JobHeld {
		t.Fatal("another user released the jobs")
	}
	r := e.press(msg, id, allowedUser)
	if r.Type != discordgo.InteractionResponseUpdateMessage || len(r.Data.Components) != 0 || !strings.Contains(r.Data.Content, "3 件を待ち行列に入れました") {
		t.Errorf("response = %+v", r.Data)
	}
	for id := int64(1); id <= 3; id++ {
		e.waitState(id, store.JobFinished)
	}
	// The button again: nothing to do, and it goes.
	if r := e.press(msg, id, allowedUser); !ephemeral(r) || !strings.Contains(r.Data.Content, "既に処理されています") {
		t.Errorf("response to an old button = %+v", r.Data)
	}
	if !e.dc.edited(msg) {
		t.Error("old button not removed")
	}
}

func TestServeConfirmMode(t *testing.T) {
	e := newServeEnv(t, "serve:\n  bed_mode: confirm\n")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.start(nil)
	e.addApp()
	// After a start the plate is not known to be clear.
	e.waitFor("プレート待ち", func() bool { return e.printerState().WaitingPlate })

	e.up.commit("2 つ", map[string]string{"parts/a.stl": stl("a"), "parts/b.stl": stl("b")})
	e.check()
	// The message of their arrival carries the plate button.
	waitMsg, waitID := e.dc.button("bambuctl:plate:")
	if ts := e.dc.titles(); len(ts) != 1 || !strings.Contains(ts[0], "待ち行列に入れました") || waitID != "bambuctl:plate:default:1" {
		t.Errorf("titles = %q, button %q", ts, waitID)
	}
	time.Sleep(100 * time.Millisecond)
	if len(e.projectFiles()) != 0 {
		t.Fatal("printed before the plate was cleared")
	}
	r := e.press(waitMsg, waitID, allowedUser)
	if r.Type != discordgo.InteractionResponseUpdateMessage || !strings.Contains(r.Data.Content, "parts/a.stl") {
		t.Errorf("response = %+v", r.Data)
	}
	e.waitState(1, store.JobFinished)

	// The finish message asks to clear the plate for the next job.
	e.waitFor("完了の知らせ", func() bool { _, id := e.dc.button("bambuctl:plate:"); return id != waitID })
	doneMsg, doneID := e.dc.button("bambuctl:plate:")
	time.Sleep(100 * time.Millisecond)
	if e.jobState(2) != store.JobQueued {
		t.Fatalf("next job did not wait for the plate: %s", e.describeJobs())
	}
	// The first button is spent.
	if r := e.press(waitMsg, waitID, allowedUser); !ephemeral(r) {
		t.Errorf("old button response = %+v", r.Data)
	}
	if e.jobState(2) != store.JobQueued {
		t.Fatal("an old button started the next job")
	}
	// The screen and the button both: the first wins.
	if res, err := e.srv.clearPlate(e.ctx, defaultPrinter, -1, "画面"); err != nil || !res.done {
		t.Fatalf("clearPlate = %+v, %v", res, err)
	}
	e.waitFor("完了の知らせのボタンが消える", func() bool { return e.dc.edited(doneMsg) })
	if r := e.press(doneMsg, doneID, allowedUser); !ephemeral(r) || !strings.Contains(r.Data.Content, "既に") {
		t.Errorf("second press = %+v", r.Data)
	}
	e.waitState(2, store.JobFinished)
	e.waitFor("プレート待ち", func() bool { return e.printerState().WaitingPlate })
	// Nothing waits: the finish message has no plate button.
	e.waitFor("2 回目の完了の知らせ", func() bool {
		ts := e.dc.titles()
		return strings.Contains(ts[len(ts)-1], "印刷完了: parts/b.stl")
	})
	if _, id := e.dc.button("bambuctl:plate:"); id != doneID {
		t.Errorf("a plate button with nothing to print: %q", id)
	}
	// A job that arrives otherwise (here a reprint) is announced with the
	// button, once.
	if _, err := e.srv.reprint(e.ctx, 1, "画面"); err != nil {
		t.Fatal(err)
	}
	e.waitFor("次の印刷を待っています", func() bool { _, id := e.dc.button("bambuctl:plate:"); return id == "bambuctl:plate:default:3" })
	time.Sleep(150 * time.Millisecond)
	n := 0
	for _, title := range e.dc.titles() {
		if strings.Contains(title, "次の印刷を待っています") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("waiting told %d times: %q", n, e.dc.titles())
	}
}

func TestServeFailurePausesQueue(t *testing.T) {
	e := newServeEnv(t, "")
	e.broker.set(func(b *fakeBroker) { b.outcome = "FAILED" })
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.start(nil)
	e.addApp()
	e.up.commit("2 つ", map[string]string{"parts/a.stl": stl("a"), "parts/b.stl": stl("b")})
	e.check()
	e.waitState(1, store.JobFailed)
	e.waitFor("一時停止", func() bool { return e.printerState().Paused })
	e.waitFor("失敗の知らせ", func() bool { m, _ := e.dc.button("bambuctl:resume:"); return m != "" })
	time.Sleep(100 * time.Millisecond)
	if e.jobState(2) != store.JobQueued {
		t.Fatalf("printed over a failed print: %s", e.describeJobs())
	}
	msg, id := e.dc.button("bambuctl:resume:")
	if id != "bambuctl:resume:default:1" {
		t.Errorf("resume button = %q", id)
	}
	e.broker.set(func(b *fakeBroker) { b.outcome = "FINISH" })
	if r := e.press(msg, id, allowedUser); r.Type != discordgo.InteractionResponseUpdateMessage {
		t.Errorf("response = %+v", r.Data)
	}
	e.waitState(2, store.JobFinished)
	if j, _ := e.st.Job(e.ctx, 1); !strings.Contains(j.Error, "失敗") {
		t.Errorf("error = %q", j.Error)
	}
}

func TestServeSliceAndUploadFailuresDoNotPause(t *testing.T) {
	e := newServeEnv(t, "")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	t.Setenv("BAMBUCTL_FAKE_SLICER_FAIL", "Nothing to be sliced")
	e.start(nil)
	e.addApp()
	e.up.commit("a", map[string]string{"parts/a.stl": stl("a")})
	e.check()
	e.waitState(1, store.JobFailed)
	if j, _ := e.st.Job(e.ctx, 1); !strings.Contains(j.Error, "スライスに失敗") {
		t.Errorf("error = %q", j.Error)
	}
	if e.printerState().Paused {
		t.Error("a slicing failure paused the queue")
	}
	e.stop()

	// The printer does not take the file: tried again, then failed.
	os.Unsetenv("BAMBUCTL_FAKE_SLICER_FAIL")
	oldPort := ftpsPort
	ftpsPort = deadPort(t)
	defer func() { ftpsPort = oldPort }()
	e.start(nil)
	e.up.commit("b", map[string]string{"parts/b.stl": stl("b")})
	e.check()
	e.waitState(2, store.JobFailed)
	j, _ := e.st.Job(e.ctx, 2)
	if j.Attempts != 3 || !strings.Contains(j.Error, "送信に失敗") {
		t.Errorf("job = %+v", j)
	}
	if e.printerState().Paused {
		t.Error("an upload failure paused the queue")
	}
}

// deadPort returns a port nothing answers on.
func deadPort(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func TestServeRecoversAfterRestart(t *testing.T) {
	e := newServeEnv(t, "")
	hold := make(chan struct{})
	e.broker.set(func(b *fakeBroker) { b.hold = hold })
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.start(nil)
	e.addApp()
	e.up.commit("a", map[string]string{"parts/a.stl": stl("a")})
	e.check()
	e.waitState(1, store.JobPrinting)
	e.waitFor("印刷中", func() bool { ls, _ := e.srv.link.state(); return ls.Status.GcodeState == "RUNNING" })

	// A restart while the print runs: it is followed to its end.
	e.stop()
	e.start(nil)
	time.Sleep(100 * time.Millisecond)
	if e.jobState(1) != store.JobPrinting {
		t.Fatalf("after restart: %s", e.describeJobs())
	}
	close(hold)
	e.waitState(1, store.JobFinished)
	if e.printerState().Paused {
		t.Error("paused after a print that went on")
	}

	// A job left printing that the printer knows nothing of: failed, and
	// the queue waits for someone to look.
	e.stop()
	e.broker.progress.Wait()
	jobs, err := e.st.TakeIn(e.ctx, e.app.ID, store.Take{SHA: e.app.LastSHA, Jobs: []store.Job{
		{Printer: defaultPrinter, CommitSHA: "x", Path: "parts/z.stl", Blob: "zz", Plate: 1, State: store.JobQueued},
		{Printer: defaultPrinter, CommitSHA: "x", Path: "parts/y.stl", Blob: "yy", Plate: 1, State: store.JobQueued},
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.st.SetJobState(e.ctx, jobs[0].ID, store.JobPrinting, "")
	e.st.SetJobUpload(e.ctx, jobs[0].ID, "demo_z.gcode.3mf", 1)
	e.st.SetJobState(e.ctx, jobs[1].ID, store.JobSlicing, "")
	e.start(nil)
	e.waitState(jobs[0].ID, store.JobFailed)
	e.waitFor("一時停止", func() bool { return e.printerState().Paused })
	// One that was being sliced starts again from the queue.
	if s := e.jobState(jobs[1].ID); s != store.JobQueued {
		t.Errorf("interrupted slicing job = %s", s)
	}
}

func TestServeWatcherPolls(t *testing.T) {
	e := newServeEnv(t, "")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.sc.PollInterval = 50 * time.Millisecond
	e.start(func(s *server) { s.watchTick = 10 * time.Millisecond })
	e.addApp()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.srv.runWatcher(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	e.up.commit("a", map[string]string{"parts/a.stl": stl("a")})
	e.waitFor("見張りがジョブを入れる", func() bool { return len(e.jobs()) == 1 })
	e.waitState(1, store.JobFinished)
	// Disabled apps are not checked.
	e.st.SetAppEnabled(e.ctx, e.app.ID, false)
	time.Sleep(50 * time.Millisecond)
	e.up.commit("b", map[string]string{"parts/b.stl": stl("b")})
	time.Sleep(200 * time.Millisecond)
	if len(e.jobs()) != 1 {
		t.Errorf("a disabled app was checked: %s", e.describeJobs())
	}
	// Asked to, the watcher checks at once.
	e.st.SetAppEnabled(e.ctx, e.app.ID, true)
	e.srv.checkNow(e.app.ID)
	e.waitFor("今すぐ確かめる", func() bool { return len(e.jobs()) == 2 })
}

func TestServeHealth(t *testing.T) {
	e := newServeEnv(t, "")
	e.start(nil)
	h := e.srv.handler()
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	e.stop()
	e.st.Close()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != 503 {
		t.Errorf("/readyz with the database closed = %d", rec.Code)
	}
}

func TestPrinterLinkReconnects(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	link := newPrinterLink(defaultPrinter, "127.0.0.1", testSerial, testCode, 5*time.Second, testLogger())
	link.minBackoff, link.maxBackoff = 20*time.Millisecond, 100*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { link.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	wait := func(what string, cond func(linkState) bool) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			ls, changed := link.state()
			if cond(ls) {
				return
			}
			select {
			case <-changed:
			case <-deadline:
				t.Fatalf("待ちきれません: %s (%+v)", what, ls)
			}
		}
	}
	wait("接続", func(ls linkState) bool { return ls.Known() && ls.Status.GcodeState == "IDLE" })
	for _, cl := range broker.srv.Clients.GetAll() {
		if !cl.Net.Inline {
			cl.Stop(errors.New("printer rebooted"))
		}
	}
	wait("切断", func(ls linkState) bool { return !ls.Connected })
	broker.set(func(b *fakeBroker) { b.state = "RUNNING" })
	wait("再接続", func(ls linkState) bool { return ls.Known() && ls.Status.GcodeState == "RUNNING" })
	broker.mu.Lock()
	n := broker.pushalls
	broker.mu.Unlock()
	if n < 2 {
		t.Errorf("pushall sent %d times", n)
	}
}

func TestServeConfigDefaults(t *testing.T) {
	sc, err := serveConfig{DataDir: "/data"}.withDefaults()
	if err != nil || sc.Listen != ":8080" || sc.PollInterval != 5*time.Minute || sc.MaxJobsPerSync != 5 || sc.BedMode != bedAuto {
		t.Errorf("defaults = %+v, %v", sc, err)
	}
	for _, bad := range []serveConfig{{BedMode: "manual"}, {PollInterval: time.Second}, {MaxJobsPerSync: -1}} {
		if _, err := bad.withDefaults(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	// serve: in the config file is read; without it, config writes none.
	c := defaultConfig()
	b, _ := marshalConfig(c)
	if strings.Contains(string(b), "serve") {
		t.Errorf("config template has serve:\n%s", b)
	}
}

func TestServeActions(t *testing.T) {
	e := newServeEnv(t, "")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
	e.start(nil)
	e.addApp()
	if r, _ := e.srv.pauseQueue(e.ctx, defaultPrinter, "画面"); !r.done {
		t.Fatal("pause did nothing")
	}
	if r, _ := e.srv.pauseQueue(e.ctx, defaultPrinter, "画面"); r.done {
		t.Error("paused twice")
	}
	e.up.commit("2 つ", map[string]string{"parts/a.stl": stl("a"), "parts/b.stl": stl("b")})
	e.check()
	if r, err := e.srv.cancelJob(e.ctx, 1, "画面"); err != nil || !r.done {
		t.Fatalf("cancel = %+v, %v", r, err)
	}
	if r, _ := e.srv.cancelJob(e.ctx, 1, "画面"); r.done {
		t.Error("canceled twice")
	}
	if _, err := e.srv.reprint(e.ctx, 2, "画面"); err == nil {
		t.Error("reprinted a job still waiting")
	}
	if err := e.srv.setBedMode(e.ctx, defaultPrinter, "manual"); err == nil {
		t.Error("bad mode accepted")
	}
	if r, _ := e.srv.resumeQueue(e.ctx, defaultPrinter, "画面"); !r.done {
		t.Fatal("resume did nothing")
	}
	e.waitState(2, store.JobFinished)
	if e.jobState(1) != store.JobCanceled {
		t.Errorf("canceled job = %s", e.jobState(1))
	}
	n, err := e.srv.reprint(e.ctx, 2, "画面")
	if err != nil || n.Path != "parts/b.stl" || n.Blob == "" {
		t.Fatalf("reprint = %+v, %v", n, err)
	}
	e.waitState(n.ID, store.JobFinished)
	if len(e.projectFiles()) != 2 {
		t.Errorf("project_file sent %d times", len(e.projectFiles()))
	}
	// Switching to confirm and back to auto drops a plate wait.
	e.srv.setBedMode(e.ctx, defaultPrinter, bedConfirm)
	e.st.UpdatePrinter(e.ctx, defaultPrinter, func(p *store.PrinterState) { p.WaitingPlate = true })
	e.srv.setBedMode(e.ctx, defaultPrinter, bedAuto)
	if ps := e.printerState(); ps.WaitingPlate || ps.BedMode != bedAuto {
		t.Errorf("printer = %+v", ps)
	}
}

func TestServeLogsJSON(t *testing.T) {
	var buf strings.Builder
	old := serveOut
	serveOut = &buf
	defer func() { serveOut = old }()
	path := filepath.Join(t.TempDir(), "c.yaml")
	writeConfig(t, path, "host: 127.0.0.1\naccess_code: x\nserve:\n  bed_mode: manual\n")
	if err := runServe([]string{"-config", path}); err != errLogged {
		t.Fatalf("runServe = %v", err)
	}
	if logSink != nil {
		t.Error("logSink left set")
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var rec map[string]any
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &rec) != nil {
		t.Fatalf("log is not JSON lines:\n%s", buf.String())
	}
	if rec["level"] != "ERROR" || !strings.Contains(fmt.Sprint(rec["err"]), "bed_mode") {
		t.Errorf("log = %v", rec)
	}

	// The printer's and slicer's messages go to the same log.
	log, err := newServeLogger(&buf, "json", true)
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	verbose = true
	defer func() { verbose = false }()
	logSink = func(debug bool, msg string) {
		if debug {
			log.Debug(msg)
		} else {
			log.Info(msg)
		}
	}
	defer func() { logSink = nil }()
	logf("スライス完了(%d秒)", 3)
	log.Warn("送信に失敗しました。試し直します", "retry_in", 30*time.Second)
	debugf("MQTT: 接続しました")
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("not JSON: %s", line)
		}
	}
	if !strings.Contains(buf.String(), `"msg":"スライス完了(3秒)"`) || !strings.Contains(buf.String(), `"level":"DEBUG"`) || !strings.Contains(buf.String(), `"retry_in":"30s"`) {
		t.Errorf("log:\n%s", buf.String())
	}
	if _, err := newServeLogger(&buf, "xml", false); err == nil {
		t.Error("-log-format xml accepted")
	}
	if l, err := newServeLogger(&buf, "text", false); err != nil || l == nil {
		t.Errorf("text logger: %v", err)
	}
}

// Reports that follow each other at once, or that were missed altogether,
// still end the print the right way.
func TestServeFollowsQuickOrMissedReports(t *testing.T) {
	for _, c := range []struct {
		name    string
		set     func(b *fakeBroker)
		outcome string
	}{
		{"一気に届く", func(b *fakeBroker) { b.burst = true; b.outcome = "FAILED" }, store.JobFailed},
		{"終わりだけ届く", func(b *fakeBroker) { b.silent = true }, store.JobFinished},
		{"終わりだけ届く・失敗", func(b *fakeBroker) { b.silent = true; b.outcome = "FAILED" }, store.JobFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newServeEnv(t, "")
			e.broker.set(c.set)
			e.up.commit("first", map[string]string{"bambu.yaml": stlManifest})
			e.start(nil)
			e.addApp()
			e.up.commit("a", map[string]string{"parts/a.stl": stl("a")})
			e.check()
			e.waitState(1, c.outcome)
			if j, _ := e.st.Job(e.ctx, 1); strings.Contains(j.Error, "印刷中になりません") {
				t.Errorf("the end was not taken for the print's: %q", j.Error)
			}
		})
	}
}
