package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func init() { AllowProtocols = "file:https" }

// upstream is a repository playing GitHub, served over file://.
type upstream struct {
	t   *testing.T
	dir string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{t: t, dir: t.TempDir()}
	u.run("init", "--quiet", "-b", "main")
	u.run("config", "user.name", "Tester")
	u.run("config", "user.email", "tester@example.com")
	// Without this the server ignores --filter and sends every blob.
	u.run("config", "uploadpack.allowFilter", "true")
	u.run("config", "uploadpack.allowAnySHA1InWant", "true")
	return u
}

func (u *upstream) url() string { return "file://" + u.dir }

func (u *upstream) run(args ...string) string {
	u.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = u.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		u.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (u *upstream) commit(msg string, files map[string]string) string {
	u.t.Helper()
	for name, body := range files {
		p := filepath.Join(u.dir, name)
		if body == "" {
			u.run("rm", "--quiet", name)
			continue
		}
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			u.t.Fatal(err)
		}
		u.run("add", name)
	}
	u.run("commit", "--quiet", "--allow-empty", "-m", msg)
	return u.run("rev-parse", "HEAD")
}

func TestPartialClone(t *testing.T) {
	ctx := context.Background()
	u := newUpstream(t)
	first := u.commit("first", map[string]string{"bambu.yaml": "version: 1\n", "parts/a.stl": "solid a", "other/b.stl": "solid b"})
	second := u.commit("change a\n\n[skip print]", map[string]string{"parts/a.stl": "solid a2"})

	sha, err := LsRemote(ctx, u.url(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if sha != second {
		t.Fatalf("LsRemote = %s, want %s", sha, second)
	}
	if _, err := LsRemote(ctx, u.url(), "nope"); err == nil {
		t.Error("LsRemote of a missing branch succeeded")
	}

	r, err := Open(ctx, filepath.Join(t.TempDir(), "repo.git"), u.url())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.Fetch(ctx, "main"); err != nil || got != second {
		t.Fatalf("Fetch = %s, %v", got, err)
	}
	files, err := r.LsTree(ctx, second, "parts")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "parts/a.stl" {
		t.Fatalf("LsTree(parts) = %v", files)
	}
	all, _ := r.LsTree(ctx, second, "")
	if len(all) != 3 {
		t.Errorf("LsTree() = %v", all)
	}

	// The fetch brought trees only: the blob comes when it is read.
	missing, err := r.Missing(ctx, files[0].Blob)
	if err != nil {
		t.Fatal(err)
	}
	if !missing {
		t.Error("blob fetched before it was read: the clone is not partial")
	}
	b, err := r.Blob(ctx, files[0].Blob)
	if err != nil || string(b) != "solid a2" {
		t.Fatalf("Blob = %q, %v", b, err)
	}
	if missing, _ := r.Missing(ctx, files[0].Blob); missing {
		t.Error("blob still missing after it was read")
	}
	if b, err := r.Show(ctx, first, "parts/a.stl"); err != nil || string(b) != "solid a" {
		t.Errorf("Show(first) = %q, %v", b, err)
	}
	if _, err := r.Show(ctx, first, "nope.yaml"); err != ErrNoFile {
		t.Errorf("Show(missing) error = %v", err)
	}

	log, err := r.Log(ctx, first, second, "parts/a.stl")
	if err != nil || len(log) != 1 || log[0].SHA != second || log[0].Subject != "change a" || !strings.Contains(log[0].Message, "[skip print]") || log[0].Author != "Tester" {
		t.Errorf("Log = %+v, %v", log, err)
	}
	if log, _ := r.Log(ctx, first, second, "other/b.stl"); len(log) != 0 {
		t.Errorf("Log(other) = %+v", log)
	}
	if c, err := r.CommitInfo(ctx, first); err != nil || c.Subject != "first" {
		t.Errorf("CommitInfo = %+v, %v", c, err)
	}

	// A forced push: the old commit is no longer an ancestor.
	u.run("reset", "--quiet", "--hard", first)
	third := u.commit("rewritten", map[string]string{"parts/a.stl": "solid a3"})
	if got, err := r.Fetch(ctx, "main"); err != nil || got != third {
		t.Fatalf("Fetch after force push = %s, %v", got, err)
	}
	if ok, err := r.IsAncestor(ctx, second, third); err != nil || ok {
		t.Errorf("IsAncestor(second, third) = %v, %v", ok, err)
	}
	if ok, err := r.IsAncestor(ctx, first, third); err != nil || !ok {
		t.Errorf("IsAncestor(first, third) = %v, %v", ok, err)
	}
	if !r.HasCommit(ctx, second) || r.HasCommit(ctx, strings.Repeat("0", 40)) {
		t.Error("HasCommit is wrong")
	}

	// Opening again reuses the clone.
	if _, err := Open(ctx, r.Dir, u.url()); err != nil {
		t.Fatal(err)
	}
}

func TestCheckURL(t *testing.T) {
	for _, bad := range []string{"", "-oProxyCommand=x", "ext::sh -c id", "ssh://host/repo", "/local/path"} {
		if CheckURL(bad) == nil {
			t.Errorf("CheckURL(%q) accepted", bad)
		}
	}
	if err := CheckURL("https://github.com/sat0ken/models.git"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"", "-x", "a..b", "a b", "a:b"} {
		if CheckBranch(bad) == nil {
			t.Errorf("CheckBranch(%q) accepted", bad)
		}
	}
}
