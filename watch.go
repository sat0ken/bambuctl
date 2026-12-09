//go:build serve

package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/sat0ken/bambuctl/internal/gitrepo"
	"github.com/sat0ken/bambuctl/internal/store"
)

// skipPrint in every commit message that changed a file means: record the
// change but do not print it.
const skipPrint = "[skip print]"

// runWatcher checks each enabled app once per poll interval, and an app
// at once when asked.
func (s *server) runWatcher(ctx context.Context) {
	tick := time.NewTicker(s.watchTick)
	defer tick.Stop()
	for {
		apps, err := s.st.Apps(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("アプリを読めません", "err", err)
		}
		for _, a := range apps {
			if a.Enabled && time.Since(a.LastChecked) >= s.sc.PollInterval {
				s.check(ctx, a)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case id := <-s.checkCh:
			if a, err := s.st.App(ctx, id); err == nil {
				s.check(ctx, a)
			}
		}
	}
}

// check checks an app and records the outcome; an error is told once.
func (s *server) check(ctx context.Context, a store.App) {
	err := s.checkApp(ctx, a)
	switch {
	case ctx.Err() != nil, err == nil: // taken in: TakeIn noted the check
	case errors.Is(err, errUnchanged):
		s.st.AppChecked(ctx, a.ID, "")
	default:
		s.log.Warn("アプリを確かめられません", "app", a.Name, "err", err)
		if err.Error() != a.LastError {
			s.notify.notify(ctx, event{Kind: evAppError, App: a, Reason: err.Error()})
		}
		s.st.AppChecked(ctx, a.ID, err.Error())
	}
}

var errUnchanged = errors.New("変わっていません")

// snapshot is what a commit of an app asks to print.
type snapshot struct {
	SHA     string
	Repo    *gitrepo.Repo
	Targets []target
}

// read fetches a commit's bambu.yaml and files and lists its targets.
func (s *server) read(ctx context.Context, a store.App) (*snapshot, error) {
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	repo, err := s.openRepo(ctx, a.RepoURL)
	if err != nil {
		return nil, err
	}
	sha, err := repo.Fetch(ctx, a.Branch)
	if err != nil {
		return nil, err
	}
	mpath := path.Join(a.Path, manifestName)
	b, err := repo.Show(ctx, sha, mpath)
	if errors.Is(err, gitrepo.ErrNoFile) {
		return nil, fmt.Errorf("コミット %s に %s がありません", short(sha), mpath)
	} else if err != nil {
		return nil, err
	}
	m, err := parseManifest(b)
	if err != nil {
		return nil, fmt.Errorf("コミット %s の %s: %w", short(sha), mpath, err)
	}
	entries, err := repo.LsTree(ctx, sha, a.Path)
	if err != nil {
		return nil, err
	}
	files := make([]repoFile, len(entries))
	for i, e := range entries {
		files[i] = repoFile{Path: e.Path, Blob: e.Blob}
	}
	return &snapshot{SHA: sha, Repo: repo, Targets: m.targets(a.Path, files, s.cfg)}, nil
}

// checkApp takes in a new commit of an app, if there is one: the plates
// it adds or changes join the queue.
func (s *server) checkApp(ctx context.Context, a store.App) error {
	head, err := gitrepo.LsRemote(ctx, a.RepoURL, a.Branch)
	if err != nil {
		return err
	}
	if head == a.LastSHA {
		return errUnchanged
	}
	snap, err := s.read(ctx, a)
	if err != nil {
		return err
	}
	if snap.SHA == a.LastSHA {
		return errUnchanged
	}

	// New plates: content not printed in this app under any path.
	var news []target
	seen := map[string]bool{}
	for _, t := range snap.Targets {
		key := fmt.Sprintf("%s:%d", t.Blob, t.Plate)
		if seen[key] {
			continue // the same content twice in one commit prints once
		}
		seen[key] = true
		done, err := s.st.Recorded(ctx, a.ID, t.Blob, t.Plate)
		if err != nil {
			return err
		}
		if !done {
			news = append(news, t)
		}
	}

	take := store.Take{SHA: snap.SHA}
	var queue []store.Job
	s.gitMu.Lock()
	err = func() error {
		repo := snap.Repo
		headCommit, err := repo.CommitInfo(ctx, snap.SHA)
		if err != nil {
			return err
		}
		// Since the last commit, unless it was pushed away by force.
		from := ""
		if a.LastSHA != "" && repo.HasCommit(ctx, a.LastSHA) {
			if ok, err := repo.IsAncestor(ctx, a.LastSHA, snap.SHA); err != nil {
				return err
			} else if ok {
				from = a.LastSHA
			}
		}
		for _, t := range news {
			var commits []gitrepo.Commit
			if from != "" {
				if commits, err = repo.Log(ctx, from, snap.SHA, t.Path); err != nil {
					return err
				}
				if len(commits) == 0 { // the file is new to bambu.yaml, not changed
					if commits, err = repo.Log(ctx, from, snap.SHA, path.Join(a.Path, manifestName)); err != nil {
						return err
					}
				}
			}
			if len(commits) == 0 {
				commits = []gitrepo.Commit{headCommit}
			}
			var by *gitrepo.Commit
			for i := range commits {
				if !strings.Contains(commits[i].Message, skipPrint) {
					by = &commits[i]
					break
				}
			}
			if by == nil {
				take.Skipped = append(take.Skipped, store.Target{Path: t.Path, Blob: t.Blob, Plate: t.Plate})
				continue
			}
			queue = append(queue, store.Job{
				Printer: a.Printer, CommitSHA: by.SHA, CommitMessage: by.Subject, CommitAuthor: by.Author,
				Path: t.Path, Blob: t.Blob, Plate: t.Plate, Options: t.Options.encode(), State: store.JobQueued,
			})
		}
		return nil
	}()
	s.gitMu.Unlock()
	if err != nil {
		return err
	}

	held := len(queue) > s.sc.MaxJobsPerSync
	if held {
		for i := range queue {
			queue[i].State = store.JobHeld
		}
	}
	take.Jobs = queue
	// Held while the jobs are told about, so that a worker waiting for
	// the plate does not announce them first.
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	jobs, err := s.st.TakeIn(ctx, a.ID, take)
	if err != nil {
		return err
	}
	s.log.Info("新しいコミットを取り込みました", "app", a.Name, "commit", short(snap.SHA), "jobs", len(jobs), "skipped", len(take.Skipped), "held", held)
	a.LastSHA, a.LastError = snap.SHA, ""
	switch {
	case held:
		s.notify.notify(ctx, event{Kind: evHeld, App: a, Jobs: jobs})
	case len(jobs) > 0:
		ev := event{Kind: evQueued, App: a, Jobs: jobs}
		// In a plate wait, this message is where the plate is said clear.
		if ps, err := s.st.Printer(ctx, a.Printer); err == nil && ps.WaitingPlate && s.bedMode(ps) == bedConfirm {
			if sent, err := s.st.HasMessage(ctx, msgPlate, a.Printer, ps.PlateSeq); err == nil && !sent {
				if next, err := s.st.NextQueued(ctx, a.Printer); err == nil {
					ev.Confirm, ev.PlateSeq, ev.Next = true, ps.PlateSeq, &next
				}
			}
		}
		s.notify.notify(ctx, ev)
		s.kick()
	}
	return nil
}

var appNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// addApp registers an app. What its branch holds now is recorded as
// printed (baseline): only later commits print. It returns the app and
// how many plates the baseline holds.
func (s *server) addApp(ctx context.Context, a store.App) (store.App, int, error) {
	if !appNameRe.MatchString(a.Name) {
		return a, 0, fmt.Errorf("アプリの名前 %q は使えません(英数字と . _ -、40 文字まで。SD カードのファイル名に使います)", a.Name)
	}
	if err := gitrepo.CheckURL(a.RepoURL); err != nil {
		return a, 0, err
	}
	if err := gitrepo.CheckBranch(a.Branch); err != nil {
		return a, 0, err
	}
	a.Path = strings.Trim(a.Path, "/")
	if a.Path != "" && (path.Clean(a.Path) != a.Path || strings.HasPrefix(a.Path, "..") || strings.HasPrefix(a.Path, ".")) {
		return a, 0, fmt.Errorf("フォルダ %q は使えません", a.Path)
	}
	if a.Printer == "" {
		a.Printer = s.printer
	}
	snap, err := s.read(ctx, a)
	if err != nil {
		return a, 0, err
	}
	base := make([]store.Target, len(snap.Targets))
	for i, t := range snap.Targets {
		base[i] = store.Target{Path: t.Path, Blob: t.Blob, Plate: t.Plate}
	}
	a, err = s.st.CreateApp(ctx, a, snap.SHA, base)
	if err != nil {
		return a, 0, err
	}
	s.log.Info("アプリを登録しました", "app", a.Name, "repo", a.RepoURL, "branch", a.Branch, "commit", short(snap.SHA), "baseline", len(base))
	return a, len(base), nil
}

// queuePosition says where a job stands in its printer's queue (1 = next).
func (s *server) queuePosition(ctx context.Context, j store.Job) int {
	q, err := s.st.Queue(ctx, j.Printer)
	if err != nil {
		return 0
	}
	for i, q := range q {
		if q.ID == j.ID {
			return i + 1
		}
	}
	return 0
}
