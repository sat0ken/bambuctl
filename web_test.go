//go:build serve

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sat0ken/bambuctl/internal/store"
)

// fakeGitHub plays GitHub's OAuth web flow and the few API calls used.
// Codes are "<login>-code"; tokens are "tok-<login>".
func fakeGitHub(t *testing.T, cloneURL string) *httptest.Server {
	repo := func(name string, private bool) map[string]any {
		return map[string]any{
			"full_name": "alice/" + name, "name": name, "private": private, "description": name + " の部品",
			"clone_url": cloneURL, "html_url": "https://github.com/alice/" + name, "default_branch": "main",
		}
	}
	login := func(r *http.Request) string {
		return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		code := r.PostFormValue("code")
		if !strings.HasSuffix(code, "-code") || r.PostFormValue("client_secret") != "secret" {
			json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-" + strings.TrimSuffix(code, "-code")})
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"login": login(r)})
	})
	mux.HandleFunc("GET /user/repos", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]any{repo("prints", false), repo("secret", true)})
	})
	mux.HandleFunc("GET /repos/alice/{name}", func(w http.ResponseWriter, r *http.Request) {
		switch n := r.PathValue("name"); n {
		case "prints", "secret":
			json.NewEncoder(w).Encode(repo(n, n == "secret"))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("GET /repos/alice/prints/branches", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]any{map[string]string{"name": "main"}, map[string]string{"name": "wip"}})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	return gh
}

// webEnv is a running server with its screen, and a browser.
type webEnv struct {
	*serveEnv
	web      *httptest.Server
	client   *http.Client
	stopOnce sync.Once
}

// shutdown does what the HTTP server's shutdown does to the screen.
func (w *webEnv) shutdown() { w.stopOnce.Do(func() { close(w.srv.stopping) }) }

func newWebEnv(t *testing.T) *webEnv {
	t.Helper()
	e := newServeEnv(t, "")
	e.up.commit("first", map[string]string{"bambu.yaml": stlManifest, "parts/a.stl": stl("a")})
	gh := fakeGitHub(t, e.up.url())
	e.start(func(s *server) {
		s.eventGap = 10 * time.Millisecond
		s.gh = &githubClient{ClientID: "id", ClientSecret: "secret", WebURL: gh.URL, APIURL: gh.URL, HTTP: gh.Client()}
	})
	w := &webEnv{serveEnv: e}
	w.web = httptest.NewUnstartedServer(nil)
	w.srv.auth = newAuth(w.srv.gh, e.st, []byte(strings.Repeat("k", 32)), []string{"Alice"}, "http://"+w.web.Listener.Addr().String())
	w.web.Config.Handler = w.srv.handler()
	w.web.Start()
	t.Cleanup(func() {
		w.shutdown()
		w.web.Close()
	})
	w.client = w.browser()
	return w
}

// browser is a client with its own cookies that does not follow redirects.
func (w *webEnv) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// login goes through GitHub's login as who and returns the callback's answer.
func (w *webEnv) login(c *http.Client, who, next string) *http.Response {
	w.t.Helper()
	resp := w.do(c, "GET", "/auth/login?next="+url.QueryEscape(next), nil)
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Path != "/login/oauth/authorize" {
		w.t.Fatalf("login went to %q", resp.Header.Get("Location"))
	}
	if loc.Query().Get("redirect_uri") != w.web.URL+"/auth/callback" || loc.Query().Get("scope") != "" {
		w.t.Errorf("authorize URL = %s", loc)
	}
	return w.do(c, "GET", "/auth/callback?"+url.Values{"code": {who + "-code"}, "state": {loc.Query().Get("state")}}.Encode(), nil)
}

func (w *webEnv) do(c *http.Client, method, path string, form url.Values) *http.Response {
	w.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, w.web.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(strings.NewReader(string(b)))
	return resp
}

func text(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(strings.NewReader(string(b)))
	return string(b)
}

// get fetches a page that must render.
func (w *webEnv) get(path string) string {
	w.t.Helper()
	resp := w.do(w.client, "GET", path, nil)
	body := text(resp)
	if resp.StatusCode != 200 {
		w.t.Fatalf("GET %s = %d %s", path, resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		w.t.Errorf("GET %s: CSP = %q", path, resp.Header.Get("Content-Security-Policy"))
	}
	return body
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// post sends a form from the screen, with the CSRF token of a page.
func (w *webEnv) post(path string, form url.Values) *http.Response {
	w.t.Helper()
	m := csrfRe.FindStringSubmatch(w.get("/"))
	if m == nil {
		w.t.Fatal("no CSRF token on the dashboard")
	}
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", m[1])
	form.Set("back", "/")
	return w.do(w.client, "POST", path, form)
}

func (w *webEnv) flash(resp *http.Response) string {
	for _, c := range resp.Cookies() {
		if c.Name == flashCookie {
			s, _ := url.QueryUnescape(c.Value)
			return s
		}
	}
	return ""
}

func TestWebLogin(t *testing.T) {
	w := newWebEnv(t)

	// Not logged in: pages send to the login, the rest is refused.
	resp := w.do(w.client, "GET", "/apps", nil)
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/auth/login?next=%2Fapps" {
		t.Fatalf("GET /apps = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := w.do(w.client, "POST", "/printers/default/pause", url.Values{}); resp.StatusCode != 401 {
		t.Errorf("POST without login = %d", resp.StatusCode)
	}
	// Health and the static files need no login.
	for _, p := range []string{"/healthz", "/readyz", "/static/app.js", "/static/style.css"} {
		if resp := w.do(w.client, "GET", p, nil); resp.StatusCode != 200 {
			t.Errorf("GET %s = %d", p, resp.StatusCode)
		}
	}

	// A callback without the login's cookie, or with another state, fails.
	if resp := w.do(w.browser(), "GET", "/auth/callback?code=alice-code&state=x", nil); resp.StatusCode != 400 {
		t.Errorf("callback without cookie = %d", resp.StatusCode)
	}
	c := w.browser()
	w.do(c, "GET", "/auth/login", nil)
	if resp := w.do(c, "GET", "/auth/callback?code=alice-code&state=forged", nil); resp.StatusCode != 400 {
		t.Errorf("callback with a forged state = %d", resp.StatusCode)
	}

	// Someone not in allowed_users gets no session.
	bob := w.browser()
	if resp := w.login(bob, "bob", "/"); resp.StatusCode != 403 || !strings.Contains(text(resp), "bob はこの bambuctl を使えません") {
		t.Fatalf("bob's login = %d %s", resp.StatusCode, text(resp))
	}
	if resp := w.do(bob, "GET", "/", nil); resp.StatusCode != 303 {
		t.Errorf("bob sees the dashboard: %d", resp.StatusCode)
	}

	// alice (allowed as "Alice") goes back where she was going.
	resp = w.login(w.client, "alice", "/apps")
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/apps" {
		t.Fatalf("alice's login = %d %s %s", resp.StatusCode, resp.Header.Get("Location"), text(resp))
	}
	var sess *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			sess = ck
		}
	}
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteLaxMode || sess.Secure {
		t.Fatalf("session cookie = %+v", sess)
	}
	if body := w.get("/apps"); !strings.Contains(body, "alice") || !strings.Contains(body, "ログアウト") {
		t.Errorf("apps page:\n%s", body)
	}
	// An outside next is not followed.
	if resp := w.login(w.browser(), "alice", "//evil.example/"); resp.Header.Get("Location") != "/" {
		t.Errorf("next //evil.example/ went to %q", resp.Header.Get("Location"))
	}

	// Taken out of allowed_users: the session no longer works.
	w.srv.auth.allowed = map[string]bool{}
	if resp := w.do(w.client, "GET", "/", nil); resp.StatusCode != 303 {
		t.Errorf("removed user sees the dashboard: %d", resp.StatusCode)
	}
	w.srv.auth.allowed = map[string]bool{"alice": true}

	// Logging out ends the session.
	if resp := w.post("/auth/logout", nil); resp.StatusCode != 303 {
		t.Fatalf("logout = %d", resp.StatusCode)
	}
	if resp := w.do(w.client, "GET", "/", nil); resp.StatusCode != 303 {
		t.Errorf("dashboard after logout = %d", resp.StatusCode)
	}
}

func TestWebCSRF(t *testing.T) {
	w := newWebEnv(t)
	w.login(w.client, "alice", "/")
	for _, csrf := range []string{"", "wrong"} {
		resp := w.do(w.client, "POST", "/printers/default/pause", url.Values{"csrf": {csrf}})
		if resp.StatusCode != 403 {
			t.Errorf("pause with csrf %q = %d", csrf, resp.StatusCode)
		}
	}
	if w.printerState().Paused {
		t.Fatal("paused without a CSRF token")
	}
	// Another login's token does not work either.
	other := w.browser()
	w.login(other, "alice", "/")
	m := csrfRe.FindStringSubmatch(text(w.do(other, "GET", "/", nil)))
	if resp := w.do(w.client, "POST", "/printers/default/pause", url.Values{"csrf": {m[1]}}); resp.StatusCode != 403 {
		t.Errorf("pause with another session's token = %d", resp.StatusCode)
	}
	resp := w.post("/printers/default/pause", nil)
	if resp.StatusCode != 303 || !w.printerState().Paused {
		t.Fatalf("pause = %d, printer %+v", resp.StatusCode, w.printerState())
	}
	if f := w.flash(resp); f == "" || strings.HasPrefix(f, "エラー") {
		t.Errorf("flash = %q", f)
	}
	if body := w.get("/"); !strings.Contains(body, "待ち行列は一時停止中です") || !strings.Contains(body, "alice") {
		t.Errorf("dashboard after pause:\n%s", body)
	}
}

func TestWebAddApp(t *testing.T) {
	w := newWebEnv(t)
	w.login(w.client, "alice", "/")

	body := w.get("/apps/new")
	if !strings.Contains(body, "alice/prints") || strings.Contains(body, "alice/secret") {
		t.Errorf("repository list:\n%s", body)
	}
	if body := w.get("/apps/new?q=nothing"); strings.Contains(body, "alice/prints") {
		t.Error("filter kept alice/prints")
	}
	if body := w.get("/apps/new?repo=alice/secret"); !strings.Contains(body, "非公開リポジトリ") {
		t.Errorf("private repository:\n%s", body)
	}
	if body := w.get("/apps/new?repo=alice/none"); !strings.Contains(body, "見つかりません") {
		t.Errorf("missing repository:\n%s", body)
	}
	if body := w.get("/apps/new?repo=https://github.com/alice/prints"); !strings.Contains(body, "branch=wip") {
		t.Errorf("branches:\n%s", body)
	}
	if body := w.get("/apps/new?repo=alice/prints&branch=main"); !strings.Contains(body, "(ルート)") {
		t.Errorf("folders:\n%s", body)
	}
	body = w.get("/apps/new?repo=alice/prints&branch=main&path=")
	if !strings.Contains(body, "parts/a.stl") || !strings.Contains(body, `value="prints"`) {
		t.Errorf("preview:\n%s", body)
	}

	// The form's name is checked; the URL comes from GitHub.
	resp := w.post("/apps", url.Values{"repo": {"alice/prints"}, "branch": {"main"}, "path": {""}, "name": {"bad name"}})
	if resp.StatusCode != 303 || !strings.Contains(w.flash(resp), "使えません") || !strings.HasPrefix(resp.Header.Get("Location"), "/apps/new?") {
		t.Fatalf("bad name = %d %s %q", resp.StatusCode, resp.Header.Get("Location"), w.flash(resp))
	}
	if resp := w.post("/apps", url.Values{"repo": {"alice/secret"}, "branch": {"main"}, "name": {"x"}}); !strings.Contains(w.flash(resp), "非公開") {
		t.Errorf("private repository added: %q", w.flash(resp))
	}
	resp = w.post("/apps", url.Values{"repo": {"alice/prints"}, "branch": {"main"}, "path": {""}, "name": {"prints"}})
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/apps/1" {
		t.Fatalf("add = %d %s %q", resp.StatusCode, resp.Header.Get("Location"), w.flash(resp))
	}
	a, err := w.st.App(w.ctx, 1)
	if err != nil || a.Name != "prints" || a.RepoURL != w.up.url() || a.CreatedBy != "alice" || !a.Enabled {
		t.Fatalf("app = %+v, %v", a, err)
	}
	body = w.get("/apps/1")
	if !strings.Contains(body, "parts/a.stl") || !strings.Contains(body, "alice") {
		t.Errorf("app page:\n%s", body)
	}

	// Disable, enable, check, delete.
	if resp := w.post("/apps/1/disable", nil); resp.StatusCode != 303 {
		t.Fatalf("disable = %d", resp.StatusCode)
	}
	if a, _ := w.st.App(w.ctx, 1); a.Enabled {
		t.Error("still enabled")
	}
	if resp := w.post("/apps/1/check", nil); !strings.Contains(w.flash(resp), "一時停止中") {
		t.Errorf("check of a paused app: %q", w.flash(resp))
	}
	w.post("/apps/1/enable", nil)
	if a, _ := w.st.App(w.ctx, 1); !a.Enabled {
		t.Error("not enabled")
	}
	if resp := w.post("/apps/1/delete", url.Values{"confirm": {"print"}}); !strings.Contains(w.flash(resp), "名前を入れて") {
		t.Errorf("delete without the name: %q", w.flash(resp))
	}
	if resp := w.post("/apps/1/delete", url.Values{"confirm": {"prints"}}); resp.Header.Get("Location") != "/apps" {
		t.Fatalf("delete = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, err := w.st.App(w.ctx, 1); err != store.ErrNotFound {
		t.Errorf("app after delete: %v", err)
	}
	if resp := w.do(w.client, "GET", "/apps/1", nil); resp.StatusCode != 404 {
		t.Errorf("deleted app page = %d", resp.StatusCode)
	}
}

func TestWebJobs(t *testing.T) {
	w := newWebEnv(t)
	w.login(w.client, "alice", "/")
	w.addApp()
	w.post("/printers/default/pause", nil)
	w.up.commit("2 つ", map[string]string{"parts/b.stl": stl("b"), "parts/c.stl": stl("c")})
	w.check()

	body := w.get("/")
	if !strings.Contains(body, "parts/b.stl") || !strings.Contains(body, "待ち行列(2 件)") {
		t.Fatalf("dashboard:\n%s", body)
	}
	if resp := w.post("/jobs/1/hold", nil); w.jobState(1) != store.JobHeld {
		t.Fatalf("hold = %d %q, job %s", resp.StatusCode, w.flash(resp), w.jobState(1))
	}
	if resp := w.post("/jobs/1/hold", nil); !strings.Contains(w.flash(resp), "ではありません") {
		t.Errorf("held twice: %q", w.flash(resp))
	}
	if body := w.get("/jobs/1"); !strings.Contains(body, "保留を解除") || !strings.Contains(body, "alice が保留にしました") {
		t.Errorf("job page:\n%s", body)
	}
	w.post("/jobs/2/cancel", nil)
	if w.jobState(2) != store.JobCanceled {
		t.Fatalf("job 2 = %s", w.jobState(2))
	}
	w.post("/jobs/1/release", nil)
	if w.jobState(1) != store.JobQueued {
		t.Fatalf("job 1 = %s", w.jobState(1))
	}
	w.post("/printers/default/resume", nil)
	w.waitState(1, store.JobFinished)

	if body := w.get("/history"); !strings.Contains(body, "parts/b.stl") || !strings.Contains(body, "完了") || !strings.Contains(body, "取り消し") {
		t.Errorf("history:\n%s", body)
	}
	resp := w.post("/jobs/1/reprint", nil)
	if !strings.Contains(w.flash(resp), "ジョブ 3") {
		t.Fatalf("reprint: %q", w.flash(resp))
	}
	w.waitState(3, store.JobFinished)

	w.post("/printers/default/mode", url.Values{"mode": {"confirm"}})
	if w.printerState().BedMode != bedConfirm {
		t.Errorf("mode = %q", w.printerState().BedMode)
	}
	if resp := w.post("/printers/default/mode", url.Values{"mode": {"manual"}}); !strings.HasPrefix(w.flash(resp), "エラー") {
		t.Errorf("bad mode: %q", w.flash(resp))
	}
	for _, p := range []string{"/jobs/99", "/jobs/x", "/apps/99"} {
		if resp := w.do(w.client, "GET", p, nil); resp.StatusCode != 404 {
			t.Errorf("GET %s = %d", p, resp.StatusCode)
		}
	}
	if resp := w.post("/printers/other/pause", nil); resp.StatusCode != 404 {
		t.Errorf("other printer = %d", resp.StatusCode)
	}
	// The dashboard shows the printer's report.
	if body := w.get("/"); !strings.Contains(body, "待機中") && !strings.Contains(body, "完了") {
		t.Errorf("printer state missing:\n%s", body)
	}
}

func TestWebEvents(t *testing.T) {
	w := newWebEnv(t)
	w.login(w.client, "alice", "/")

	// Without a login, the stream is refused rather than redirected.
	req, _ := http.NewRequest("GET", w.web.URL+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	if resp, err := w.browser().Do(req); err != nil || resp.StatusCode != 401 {
		t.Fatalf("events without login = %v %v", resp, err)
	}

	req, _ = http.NewRequest("GET", w.web.URL+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	c := *w.client
	c.Timeout = 10 * time.Second
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events = %v %v", resp, err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	update := func(what string) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("%s: stream ended", what)
				}
				if l == "event: update" {
					return
				}
			case <-timeout:
				t.Fatalf("%s: no update", what)
			}
		}
	}
	if l := <-lines; l != "retry: 3000" {
		t.Fatalf("first line = %q", l)
	}
	w.st.UpdatePrinter(w.ctx, defaultPrinter, func(p *store.PrinterState) { p.Paused = true })
	update("store change")

	// Shutting down ends the stream.
	w.shutdown()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("stream still open after shutdown")
		}
	}
}

func TestScreenAuthConfig(t *testing.T) {
	t.Setenv("GITHUB_CLIENT_ID", "")
	t.Setenv("GITHUB_CLIENT_SECRET", "")
	t.Setenv("BAMBUCTL_SESSION_KEY", "short")
	_, _, err := screenAuth(serveConfig{})
	for _, want := range []string{"allowed_users", "GITHUB_CLIENT_ID", "BAMBUCTL_SESSION_KEY", "base_url"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not name %s", err, want)
		}
	}
	t.Setenv("GITHUB_CLIENT_ID", "id")
	t.Setenv("GITHUB_CLIENT_SECRET", "secret")
	t.Setenv("BAMBUCTL_SESSION_KEY", strings.Repeat("x", 32))
	gh, key, err := screenAuth(serveConfig{BaseURL: "https://print.example", Auth: authConfig{AllowedUsers: []string{"alice"}}})
	if err != nil || gh.ClientID != "id" || len(key) != 32 {
		t.Fatalf("screenAuth = %v %q %v", gh, key, err)
	}
	a := newAuth(gh, nil, key, []string{"Alice"}, "https://print.example/")
	if !a.secure || a.callbackURL() != "https://print.example/auth/callback" || !a.allowed["alice"] {
		t.Errorf("auth = %+v", a)
	}
}

func TestRepoName(t *testing.T) {
	for in, want := range map[string]string{
		"alice/prints": "alice/prints", "https://github.com/alice/prints": "alice/prints",
		"github.com/alice/prints.git": "alice/prints", " alice/prints/ ": "alice/prints",
	} {
		if got, err := repoName(in); err != nil || got != want {
			t.Errorf("repoName(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"alice", "alice/prints/tree/main", "../x/y", "a/b c"} {
		if _, err := repoName(in); err == nil {
			t.Errorf("repoName(%q) accepted", in)
		}
	}
	if got := defaultAppName("my prints", "parts/clips"); got != "my-prints-clips" {
		t.Errorf("defaultAppName = %q", got)
	}
}

func TestTrays(t *testing.T) {
	var f map[string]any
	json.Unmarshal([]byte(`{"ams":{"ams":[{"id":"0","tray":[{"id":"0","tray_type":"PLA","tray_color":"FF0000FF"},{"id":"2","tray_type":"","tray_color":""}]},
		{"id":"1","tray":[{"id":"3","tray_type":"PETG","tray_color":"00FF00FF"}]}]},"vt_tray":{"id":"254","tray_type":"TPU","tray_color":"000000"}}`), &f)
	got := trays(f)
	want := []tray{{0, "PLA", "FF0000"}, {2, "", ""}, {7, "PETG", "00FF00"}, {254, "TPU", "000000"}}
	if len(got) != len(want) {
		t.Fatalf("trays = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("tray %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// The CSP (style-src 'self') drops style attributes and <style> blocks, so
// the pages must not rely on them: a progress bar drawn with style="width"
// showed full whatever the progress.
func TestTemplatesHaveNoInlineStyle(t *testing.T) {
	names, _ := fs.Glob(webFiles, "web/*.html")
	if len(names) == 0 {
		t.Fatal("no templates")
	}
	re := regexp.MustCompile(`(?i)\sstyle\s*=|<style[\s>]`)
	for _, n := range names {
		b, _ := webFiles.ReadFile(n)
		if loc := re.FindIndex(b); loc != nil {
			line := 1 + strings.Count(string(b[:loc[0]]), "\n")
			t.Errorf("%s:%d: inline style is blocked by the CSP; use a class in style.css", n, line)
		}
	}
}
