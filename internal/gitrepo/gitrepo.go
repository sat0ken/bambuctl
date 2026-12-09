// Package gitrepo reads remote git repositories with the git command:
// the newest commit of a branch, and a partial clone (without file
// contents until they are needed) to list and read the files of a commit.
package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// AllowProtocols are the transports git may use (GIT_ALLOW_PROTOCOL).
// Tests add "file".
var AllowProtocols = "https"

// Timeout bounds one git command.
var Timeout = 5 * time.Minute

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// CheckURL refuses what git could take for an option or a local path.
func CheckURL(url string) error {
	if url == "" || strings.HasPrefix(url, "-") || strings.ContainsAny(url, "\x00\r\n") {
		return fmt.Errorf("リポジトリの URL %q は使えません", url)
	}
	for _, p := range strings.Split(AllowProtocols, ":") {
		if strings.HasPrefix(url, p+"://") {
			return nil
		}
	}
	return fmt.Errorf("リポジトリの URL %q は使えません(%s:// で始まるものだけ)", url, strings.ReplaceAll(AllowProtocols, ":", ":// か "))
}

// CheckBranch refuses a branch name git would not take for a branch.
func CheckBranch(b string) error {
	if b == "" || strings.HasPrefix(b, "-") || strings.ContainsAny(b, " ~^:?*[\\\x00\r\n") || strings.Contains(b, "..") {
		return fmt.Errorf("ブランチ名 %q は使えません", b)
	}
	return nil
}

func git(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_ALLOW_PROTOCOL="+AllowProtocols,
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		if ctx.Err() != nil {
			msg = "時間切れ: " + msg
		}
		return out.Bytes(), &Error{Args: args, Msg: msg, err: err}
	}
	return out.Bytes(), nil
}

// Error is a failed git command.
type Error struct {
	Args []string
	Msg  string
	err  error
}

func (e *Error) Error() string { return "git " + e.Args[0] + ": " + e.Msg }
func (e *Error) Unwrap() error { return e.err }

// exitCode returns the exit status of a failed git command, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// LsRemote returns the commit the branch points to in the remote.
func LsRemote(ctx context.Context, url, branch string) (string, error) {
	if err := CheckURL(url); err != nil {
		return "", err
	}
	if err := CheckBranch(branch); err != nil {
		return "", err
	}
	out, err := git(ctx, "", nil, "ls-remote", "--", url, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if ok && ref == "refs/heads/"+branch && shaRe.MatchString(sha) {
			return sha, nil
		}
	}
	return "", fmt.Errorf("ブランチ %s がリポジトリ %s にありません", branch, url)
}

// Repo is a local bare partial clone of one remote.
type Repo struct {
	Dir string
	URL string
}

// Open makes (or reuses) a bare repository at dir fetching from url
// without file contents: they are fetched one by one when read.
func Open(ctx context.Context, dir, url string) (*Repo, error) {
	if err := CheckURL(url); err != nil {
		return nil, err
	}
	r := &Repo{Dir: dir, URL: url}
	if _, err := os.Stat(dir + "/HEAD"); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		if _, err := git(ctx, dir, nil, "init", "--bare", "--quiet"); err != nil {
			return nil, err
		}
	}
	for _, kv := range [][2]string{
		{"remote.origin.url", url},
		{"remote.origin.promisor", "true"},
		{"remote.origin.partialclonefilter", "blob:none"},
		{"extensions.partialclone", "origin"},
		{"core.repositoryformatversion", "1"},
		{"gc.auto", "0"},
	} {
		if _, err := git(ctx, dir, nil, "config", kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Repo) git(ctx context.Context, args ...string) ([]byte, error) {
	return git(ctx, r.Dir, nil, args...)
}

// Fetch brings the branch's commits and trees and returns its commit.
func (r *Repo) Fetch(ctx context.Context, branch string) (string, error) {
	if err := CheckBranch(branch); err != nil {
		return "", err
	}
	ref := "refs/remotes/origin/" + branch
	if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--filter=blob:none", "origin", "+refs/heads/"+branch+":"+ref); err != nil {
		return "", err
	}
	out, err := r.git(ctx, "rev-parse", "--verify", ref+"^{commit}")
	return strings.TrimSpace(string(out)), err
}

// HasCommit reports whether the commit is here (fetched).
func (r *Repo) HasCommit(ctx context.Context, sha string) bool {
	if !shaRe.MatchString(sha) {
		return false
	}
	_, err := r.git(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// Entry is a file in a commit.
type Entry struct {
	Path string
	Blob string
}

// LsTree lists the files under dir ("" for all) in commit rev.
func (r *Repo) LsTree(ctx context.Context, rev, dir string) ([]Entry, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", rev}
	if dir != "" {
		args = append(args, "--", dir+"/")
	}
	out, err := r.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	var files []Entry
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || f[1] != "blob" || f[0] == "120000" { // skip links and submodules
			continue
		}
		files = append(files, Entry{Path: path, Blob: f[2]})
	}
	return files, nil
}

// ErrNoFile is returned by Show for a path not in the commit.
var ErrNoFile = errors.New("ファイルがありません")

// Show returns the content of path in commit rev, fetching it if needed.
func (r *Repo) Show(ctx context.Context, rev, path string) ([]byte, error) {
	out, err := r.git(ctx, "ls-tree", "-z", "--full-tree", rev, "--", path)
	if err != nil {
		return nil, err
	}
	meta, _, ok := strings.Cut(string(out), "\t")
	f := strings.Fields(meta)
	if !ok || len(f) != 3 || f[1] != "blob" {
		return nil, ErrNoFile
	}
	return r.Blob(ctx, f[2])
}

// Blob returns a file's content by its id, fetching it if needed.
func (r *Repo) Blob(ctx context.Context, blob string) ([]byte, error) {
	if !shaRe.MatchString(blob) {
		return nil, fmt.Errorf("blob ID %q が不正です", blob)
	}
	return r.git(ctx, "cat-file", "blob", blob)
}

// Missing reports whether a blob has not been fetched yet.
func (r *Repo) Missing(ctx context.Context, blob string) (bool, error) {
	// Naming the blob itself would fetch it; walk from the refs instead.
	out, err := r.git(ctx, "rev-list", "--objects", "--missing=print", "--all")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "?"+blob {
			return true, nil
		}
	}
	return false, nil
}

// Commit is a commit's id, author and message.
type Commit struct {
	SHA     string
	Author  string
	Subject string
	Message string // the whole message
}

const logFormat = "--format=%H%x00%an%x00%s%x00%B%x00%x01"

func parseLog(out []byte) []Commit {
	var cs []Commit
	for _, rec := range strings.Split(string(out), "\x01") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x00")
		if len(f) < 4 || !shaRe.MatchString(f[0]) {
			continue
		}
		cs = append(cs, Commit{SHA: f[0], Author: f[1], Subject: f[2], Message: strings.TrimSpace(f[3])})
	}
	return cs
}

// CommitInfo returns one commit.
func (r *Repo) CommitInfo(ctx context.Context, sha string) (Commit, error) {
	out, err := r.git(ctx, "log", "-1", "--no-walk", logFormat, sha)
	if err != nil {
		return Commit{}, err
	}
	cs := parseLog(out)
	if len(cs) == 0 {
		return Commit{}, fmt.Errorf("コミット %s がありません", sha)
	}
	return cs[0], nil
}

// Log lists the commits after from up to to that changed one of paths,
// newest first. An empty from means all commits up to to.
func (r *Repo) Log(ctx context.Context, from, to string, paths ...string) ([]Commit, error) {
	rng := to
	if from != "" {
		rng = from + ".." + to
	}
	args := append([]string{"log", logFormat, rng, "--"}, paths...)
	out, err := r.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	return parseLog(out), nil
}

// IsAncestor reports whether a is an ancestor of (or the same as) b.
func (r *Repo) IsAncestor(ctx context.Context, a, b string) (bool, error) {
	_, err := r.git(ctx, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if exitCode(err) == 1 {
		return false, nil
	}
	return false, err
}
