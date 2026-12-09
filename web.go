//go:build serve

package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sat0ken/bambuctl/internal/gitrepo"
	"github.com/sat0ken/bambuctl/internal/store"
)

//go:embed web
var webFiles embed.FS

var pages = map[string]*template.Template{}

func init() {
	funcs := template.FuncMap{
		"stateJa":  stateJa,
		"jobState": jobStateJa,
		"short":    short,
		"minutes":  formatMinutes,
		"ago":      ago,
		"clock":    func(t time.Time) string { return t.Local().Format("1/2 15:04") },
		"commitURL": func(repoURL, sha string) string {
			if web := strings.TrimSuffix(repoURL, ".git"); strings.HasPrefix(web, "https://") {
				return web + "/commit/" + sha
			}
			return ""
		},
		"trayName": func(id int) string {
			if id == 254 {
				return "外部スプール"
			}
			return fmt.Sprintf("AMS%d-%d", id/4+1, id%4+1)
		},
		"done":      store.Done,
		"hasPrefix": strings.HasPrefix,
		"onoff": func(b bool) string {
			if b {
				return "する"
			}
			return "しない"
		},
		"recordState": func(st string) string {
			if v, ok := recordStates[st]; ok {
				return v
			}
			return st
		},
		"options": func(s string) jobOptions { o, _ := decodeJobOptions(s); return o },
		"ams":     func(a []int) string { return amsList(a).String() },
		"folder": func(p string) string {
			if p == "" {
				return "(ルート)"
			}
			return p
		},
	}
	layout := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(webFiles, "web/layout.html"))
	names, _ := fs.Glob(webFiles, "web/*.html")
	for _, n := range names {
		base := path.Base(n)
		if base == "layout.html" {
			continue
		}
		pages[strings.TrimSuffix(base, ".html")] = template.Must(template.Must(layout.Clone()).ParseFS(webFiles, n))
	}
}

var jobStates = map[string]string{
	store.JobQueued: "待ち", store.JobHeld: "保留", store.JobSlicing: "スライス中", store.JobUploading: "送信中",
	store.JobStarting: "開始中", store.JobPrinting: "印刷中", store.JobFinished: "完了", store.JobFailed: "失敗",
	store.JobCanceled: "取り消し",
}

var recordStates = map[string]string{
	store.RecordBaseline: "登録時からあった", store.RecordSkipped: "印刷しない([skip print])", store.RecordQueued: "印刷待ち",
	store.RecordPrinted: "印刷済み", store.RecordFailed: "失敗", store.RecordCanceled: "取り消し",
}

func jobStateJa(s string) string {
	if v, ok := jobStates[s]; ok {
		return v
	}
	return s
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "たった今"
	case d < time.Hour:
		return fmt.Sprintf("%d分前", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d時間前", int(d.Hours()))
	}
	return fmt.Sprintf("%d日前", int(d.Hours()/24))
}

// page is what every page's template gets.
type page struct {
	Title string
	Nav   string
	User  *user
	Flash string
	Live  bool // follows changes over SSE
	Data  any
}

const flashCookie = "bambuctl_flash"

func (s *server) render(w http.ResponseWriter, r *http.Request, name string, p page) {
	p.User = currentUser(r)
	if c, err := r.Cookie(flashCookie); err == nil {
		p.Flash, _ = url.QueryUnescape(c.Value)
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1})
	}
	var buf bytes.Buffer
	if err := pages[name].ExecuteTemplate(&buf, "layout.html", p); err != nil {
		s.log.Error("画面を作れません", "page", name, "err", err)
		http.Error(w, "画面を作れません", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(buf.Bytes())
}

// done answers a form: back where it came from, with a message.
func (s *server) done(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if err != nil {
		msg = "エラー: " + err.Error()
	}
	if msg != "" {
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(msg), Path: "/", MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	back := r.PostFormValue("back")
	if back == "" {
		if ref, err := url.Parse(r.Referer()); err == nil {
			back = ref.RequestURI()
		}
	}
	http.Redirect(w, r, safeNext(back), http.StatusSeeOther)
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.st.Ping(ctx); err != nil {
			http.Error(w, "database: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	if s.auth == nil {
		return mux
	}
	static, _ := fs.Sub(webFiles, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /auth/login", s.auth.login)
	mux.HandleFunc("GET /auth/callback", s.auth.callback)

	app := http.NewServeMux()
	app.HandleFunc("POST /auth/logout", s.auth.logout)
	app.HandleFunc("GET /{$}", s.dashboard)
	app.HandleFunc("GET /events", s.events)
	app.HandleFunc("GET /apps", s.appsPage)
	app.HandleFunc("GET /apps/new", s.newAppPage)
	app.HandleFunc("POST /apps", s.createApp)
	app.HandleFunc("GET /apps/{id}", s.appPage)
	app.HandleFunc("POST /apps/{id}/check", s.appAction)
	app.HandleFunc("POST /apps/{id}/enable", s.appAction)
	app.HandleFunc("POST /apps/{id}/disable", s.appAction)
	app.HandleFunc("POST /apps/{id}/release", s.appAction)
	app.HandleFunc("POST /apps/{id}/delete", s.appAction)
	app.HandleFunc("GET /jobs/{id}", s.jobPage)
	app.HandleFunc("POST /jobs/{id}/{action}", s.jobAction)
	app.HandleFunc("GET /history", s.historyPage)
	app.HandleFunc("POST /printers/{name}/{action}", s.printerAction)
	mux.Handle("/", securityHeaders(s.auth.require(app)))
	return mux
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// ---- dashboard ----

type printerView struct {
	Name         string
	Connected    bool
	Error        string
	Status       status
	Busy         bool
	ETA          string
	Current      *store.Job
	Paused       bool
	PauseReason  string
	Mode         string
	WaitingPlate bool
}

func (s *server) printerView(ctx context.Context) printerView {
	ls, _ := s.link.state()
	ps, _ := s.st.Printer(ctx, s.printer)
	v := printerView{
		Name: s.printer, Connected: ls.Known(), Error: ls.Error, Status: ls.Status, Busy: ls.Busy(),
		Paused: ps.Paused, PauseReason: ps.PauseReason, Mode: s.bedMode(ps), WaitingPlate: ps.WaitingPlate && s.bedMode(ps) == bedConfirm,
	}
	if v.Busy && ls.Status.RemainingMin > 0 {
		v.ETA = time.Now().Add(time.Duration(ls.Status.RemainingMin) * time.Minute).Local().Format("15:04")
	}
	s.mu.Lock()
	if s.current != nil {
		j := *s.current
		v.Current = &j
	}
	s.mu.Unlock()
	if v.Current != nil {
		if j, err := s.st.Job(ctx, v.Current.ID); err == nil {
			v.Current = &j
		}
	}
	return v
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	queue, _ := s.st.Queue(ctx, s.printer)
	recent, _ := s.st.Recent(ctx, 10)
	s.render(w, r, "dashboard", page{Title: "ダッシュボード", Nav: "dashboard", Live: true, Data: map[string]any{
		"Printer": s.printerView(ctx), "Queue": queue, "Recent": recent,
	}})
}

func (s *server) historyPage(w http.ResponseWriter, r *http.Request) {
	recent, _ := s.st.Recent(r.Context(), 200)
	s.render(w, r, "history", page{Title: "履歴", Nav: "history", Live: true, Data: recent})
}

// events tells the browser when something changed, so it can redraw.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE を使えません", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 3000\n\n")
	fl.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		stored := s.st.Changed()
		_, linked := s.link.state()
		select {
		case <-r.Context().Done():
			return
		case <-s.stopping:
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
			continue
		case <-stored:
		case <-linked:
		}
		fmt.Fprint(w, "event: update\ndata: {}\n\n")
		fl.Flush()
		// At most one redraw a second, however fast the printer reports.
		select {
		case <-time.After(s.eventGap):
		case <-r.Context().Done():
			return
		case <-s.stopping:
			return
		}
	}
}

// ---- printers and jobs ----

func (s *server) printerAction(w http.ResponseWriter, r *http.Request) {
	ctx, name, by := r.Context(), r.PathValue("name"), currentUser(r).Login
	if name != s.printer {
		http.NotFound(w, r)
		return
	}
	var res actionResult
	var err error
	switch r.PathValue("action") {
	case "pause":
		res, err = s.pauseQueue(ctx, name, by)
	case "resume":
		res, err = s.resumeQueue(ctx, name, by)
	case "plate":
		seq, _ := strconv.ParseInt(r.PostFormValue("seq"), 10, 64)
		if seq == 0 {
			seq = -1
		}
		res, err = s.clearPlate(ctx, name, seq, by)
	case "mode":
		mode := r.PostFormValue("mode")
		if err = s.setBedMode(ctx, name, mode); err == nil {
			res = actionResult{done: true, text: "プレートのモードを " + mode + " にしました。"}
		}
	default:
		http.NotFound(w, r)
		return
	}
	s.done(w, r, res.text, err)
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *server) jobPage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	j, err := s.st.Job(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	events, _ := s.st.Events(r.Context(), id)
	s.render(w, r, "job", page{Title: fmt.Sprintf("ジョブ %d", id), Live: true, Data: map[string]any{"Job": j, "Events": events}})
}

func (s *server) jobAction(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx, by := r.Context(), currentUser(r).Login
	var res actionResult
	var err error
	switch r.PathValue("action") {
	case "cancel":
		res, err = s.cancelJob(ctx, id, by)
	case "hold":
		res, err = s.holdJob(ctx, id, by)
	case "release":
		res, err = s.unholdJob(ctx, id, by)
	case "reprint":
		var n store.Job
		if n, err = s.reprint(ctx, id, by); err == nil {
			res.text = fmt.Sprintf("ジョブ %d として待ち行列に入れました。", n.ID)
		}
	default:
		http.NotFound(w, r)
		return
	}
	s.done(w, r, res.text, err)
}

// ---- apps ----

func (s *server) appsPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	apps, err := s.st.Apps(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	counts, _ := s.st.QueueCounts(ctx)
	s.render(w, r, "apps", page{Title: "アプリ", Nav: "apps", Live: true, Data: map[string]any{
		"Apps": apps, "Counts": counts, "Interval": s.sc.PollInterval,
	}})
}

func (s *server) appPage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	a, err := s.st.App(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jobs, _ := s.st.AppJobs(ctx, id, 50)
	records, _ := s.st.Records(ctx, id, 200)
	held, _ := s.st.Held(ctx, id)
	s.render(w, r, "app", page{Title: a.Name, Nav: "apps", Live: true, Data: map[string]any{
		"App": a, "Jobs": jobs, "Records": records, "Held": len(held),
	}})
}

func (s *server) appAction(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx, by := r.Context(), currentUser(r).Login
	a, err := s.st.App(ctx, id)
	if err != nil {
		s.done(w, r, "", err)
		return
	}
	var msg string
	switch path.Base(r.URL.Path) {
	case "check":
		if !a.Enabled {
			err = errors.New("一時停止中のアプリです")
			break
		}
		s.checkNow(id)
		msg = a.Name + " を確かめます。"
	case "enable":
		err = s.st.SetAppEnabled(ctx, id, true)
		msg = a.Name + " の見張りを再開しました。"
		s.checkNow(id)
	case "disable":
		err = s.st.SetAppEnabled(ctx, id, false)
		msg = a.Name + " の見張りを一時停止しました。"
	case "release":
		var res actionResult
		res, err = s.releaseHeld(ctx, id, by)
		msg = res.text
	case "delete":
		if r.PostFormValue("confirm") != a.Name {
			err = errors.New("確認のためアプリの名前を入れてください")
			break
		}
		if err = s.st.DeleteApp(ctx, id); err == nil {
			s.log.Info("アプリを削除しました", "app", a.Name, "by", by)
			http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(a.Name + " を削除しました。"), Path: "/", MaxAge: 60, HttpOnly: true})
			http.Redirect(w, r, "/apps", http.StatusSeeOther)
			return
		}
	}
	s.done(w, r, msg, err)
}

// newApp is what the add page shows at each step.
type newApp struct {
	Error    string
	Query    string
	Repos    []ghRepo
	Repo     ghRepo
	Branches []string
	Branch   string
	Folders  []string
	Path     string
	PathSet  bool
	Targets  []target
	SHA      string
	Name     string
}

var nameCleanRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// defaultAppName makes an app name from a repository and folder.
func defaultAppName(repo, folder string) string {
	n := repo
	if folder != "" {
		n += "-" + path.Base(folder)
	}
	n = strings.Trim(nameCleanRe.ReplaceAllString(n, "-"), "-._")
	if len(n) > 40 {
		n = n[:40]
	}
	if n == "" {
		n = "app"
	}
	return n
}

// newAppPage walks through adding an app: repository, branch, folder,
// then a preview of what bambu.yaml selects and the name.
func (s *server) newAppPage(w http.ResponseWriter, r *http.Request) {
	ctx, u, q := r.Context(), currentUser(r), r.URL.Query()
	v := newApp{Query: q.Get("q")}
	show := func() { s.render(w, r, "appnew", page{Title: "アプリの追加", Nav: "apps", Data: v}) }
	fail := func(err error) {
		v.Error = err.Error()
		show()
	}
	repo := q.Get("repo")
	if repo == "" {
		repos, err := s.gh.repos(ctx, u.Token)
		if err != nil {
			fail(err)
			return
		}
		for _, rp := range repos {
			if v.Query == "" || strings.Contains(strings.ToLower(rp.FullName), strings.ToLower(v.Query)) {
				v.Repos = append(v.Repos, rp)
			}
		}
		show()
		return
	}
	name, err := repoName(repo)
	if err != nil {
		fail(err)
		return
	}
	if v.Repo, err = s.gh.repo(ctx, u.Token, name); errors.Is(err, errGitHubNotFound) {
		fail(fmt.Errorf("リポジトリ %s が見つかりません(公開リポジトリだけを使えます)", name))
		return
	} else if err != nil {
		fail(err)
		return
	}
	if v.Repo.Private {
		fail(fmt.Errorf("%s は非公開リポジトリです。公開リポジトリだけを使えます", name))
		return
	}
	if v.Branches, err = s.gh.branches(ctx, u.Token, name); err != nil {
		fail(err)
		return
	}
	v.Branch = q.Get("branch")
	if v.Branch == "" {
		show()
		return
	}
	if !slices.Contains(v.Branches, v.Branch) {
		fail(fmt.Errorf("ブランチ %s がありません", v.Branch))
		return
	}
	if v.Folders, v.SHA, err = s.manifestFolders(ctx, v.Repo.CloneURL, v.Branch); err != nil {
		fail(err)
		return
	}
	if !q.Has("path") {
		show()
		return
	}
	v.Path, v.PathSet = strings.Trim(q.Get("path"), "/"), true
	if !slices.Contains(v.Folders, v.Path) {
		fail(fmt.Errorf("%s に %s がありません", folderName(v.Path), manifestName))
		return
	}
	snap, err := s.read(ctx, store.App{RepoURL: v.Repo.CloneURL, Branch: v.Branch, Path: v.Path})
	if err != nil {
		fail(err)
		return
	}
	v.Targets, v.SHA = snap.Targets, snap.SHA
	v.Name = defaultAppName(v.Repo.Name, v.Path)
	show()
}

func folderName(p string) string {
	if p == "" {
		return "ルート"
	}
	return p
}

// manifestFolders lists the folders of a branch that hold a bambu.yaml.
func (s *server) manifestFolders(ctx context.Context, url, branch string) ([]string, string, error) {
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	repo, err := s.openRepo(ctx, url)
	if err != nil {
		return nil, "", err
	}
	sha, err := repo.Fetch(ctx, branch)
	if err != nil {
		return nil, "", err
	}
	files, err := repo.LsTree(ctx, sha, "")
	if err != nil {
		return nil, "", err
	}
	var dirs []string
	for _, f := range files {
		if path.Base(f.Path) == manifestName {
			dir := path.Dir(f.Path)
			if dir == "." {
				dir = ""
			}
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return nil, sha, fmt.Errorf("ブランチ %s に %s がありません。印刷するファイルと条件を書いた %s を置いてください", branch, manifestName, manifestName)
	}
	return dirs, sha, nil
}

func (s *server) createApp(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), currentUser(r)
	back := "/apps/new?" + url.Values{"repo": {r.PostFormValue("repo")}, "branch": {r.PostFormValue("branch")}, "path": {r.PostFormValue("path")}}.Encode()
	fail := func(err error) {
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape("エラー: " + err.Error()), Path: "/", MaxAge: 60, HttpOnly: true})
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
	name, err := repoName(r.PostFormValue("repo"))
	if err != nil {
		fail(err)
		return
	}
	// The URL comes from GitHub, not from the form.
	rp, err := s.gh.repo(ctx, u.Token, name)
	if err != nil {
		fail(err)
		return
	}
	if rp.Private {
		fail(errors.New("非公開リポジトリは使えません"))
		return
	}
	if err := gitrepo.CheckURL(rp.CloneURL); err != nil {
		fail(err)
		return
	}
	a, n, err := s.addApp(ctx, store.App{
		Name: r.PostFormValue("name"), RepoURL: rp.CloneURL, Branch: r.PostFormValue("branch"),
		Path: r.PostFormValue("path"), Printer: s.printer, Enabled: true, CreatedBy: u.Login,
	})
	if err != nil {
		fail(err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(fmt.Sprintf("%s を登録しました。今ある %d 件は印刷済みとして記録し、これからのコミットを印刷します。", a.Name, n)), Path: "/", MaxAge: 60, HttpOnly: true})
	http.Redirect(w, r, fmt.Sprintf("/apps/%d", a.ID), http.StatusSeeOther)
}
