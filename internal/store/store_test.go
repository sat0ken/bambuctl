package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bambuctl.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func TestAppsRecordsAndJobs(t *testing.T) {
	ctx := context.Background()
	s, path := open(t)

	a, err := s.CreateApp(ctx, App{Name: "case", RepoURL: "https://example.com/r.git", Branch: "main", Printer: "default", Enabled: true},
		"sha1", []Target{{"a.stl", "blob-a", 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateApp(ctx, App{Name: "case", Printer: "default"}, "sha1", nil); err == nil {
		t.Error("a second app with the same name was accepted")
	}
	// Baseline content counts as printed under any path.
	if ok, _ := s.Recorded(ctx, a.ID, "blob-a", 1); !ok {
		t.Error("baseline not recorded")
	}
	if ok, _ := s.Recorded(ctx, a.ID, "blob-a", 2); ok {
		t.Error("another plate counted as recorded")
	}

	jobs, err := s.TakeIn(ctx, a.ID, Take{
		SHA: "sha2",
		Jobs: []Job{
			{Printer: "default", CommitSHA: "sha2", Path: "b.stl", Blob: "blob-b", Plate: 1, State: JobQueued},
			{Printer: "default", CommitSHA: "sha2", Path: "c.stl", Blob: "blob-c", Plate: 1, State: JobHeld},
		},
		Skipped: []Target{{"d.stl", "blob-d", 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].ID == 0 || jobs[0].Position >= jobs[1].Position || jobs[0].AppName != "case" {
		t.Fatalf("TakeIn = %+v", jobs)
	}
	for _, blob := range []string{"blob-b", "blob-c", "blob-d"} {
		if ok, _ := s.Recorded(ctx, a.ID, blob, 1); !ok {
			t.Errorf("%s not recorded", blob)
		}
	}
	if got, _ := s.App(ctx, a.ID); got.LastSHA != "sha2" {
		t.Errorf("LastSHA = %s", got.LastSHA)
	}

	next, err := s.NextQueued(ctx, "default")
	if err != nil || next.ID != jobs[0].ID {
		t.Fatalf("NextQueued = %+v, %v", next, err)
	}
	if q, _ := s.Queue(ctx, "default"); len(q) != 2 {
		t.Errorf("Queue = %d jobs", len(q))
	}
	moved, err := s.MoveJob(ctx, next.ID, []string{JobQueued}, JobSlicing, "")
	if err != nil || !moved {
		t.Fatalf("MoveJob = %v, %v", moved, err)
	}
	if moved, _ := s.MoveJob(ctx, next.ID, []string{JobQueued}, JobSlicing, ""); moved {
		t.Error("MoveJob moved a job that was not in the from state")
	}
	if err := s.SetJobState(ctx, next.ID, JobFailed, "スライスに失敗"); err != nil {
		t.Fatal(err)
	}
	j, _ := s.Job(ctx, next.ID)
	if j.State != JobFailed || j.Error != "スライスに失敗" || j.FinishedAt.IsZero() || j.StartedAt.IsZero() {
		t.Errorf("failed job = %+v", j)
	}
	var rec string
	s.db.QueryRow(`SELECT state FROM print_records WHERE job_id = ?`, next.ID).Scan(&rec)
	if rec != RecordFailed {
		t.Errorf("record state = %q", rec)
	}
	if ev, _ := s.Events(ctx, next.ID); len(ev) != 3 {
		t.Errorf("events = %+v", ev)
	}

	if n, err := s.ReleaseHeld(ctx, a.ID, "解除"); err != nil || n != 1 {
		t.Errorf("ReleaseHeld = %d, %v", n, err)
	}
	if next, err := s.NextQueued(ctx, "default"); err != nil || next.Path != "c.stl" {
		t.Errorf("NextQueued after release = %+v, %v", next, err)
	}

	p, err := s.UpdatePrinter(ctx, "default", func(p *PrinterState) { p.WaitingPlate = true; p.PlateSeq++ })
	if err != nil || !p.WaitingPlate || p.PlateSeq != 1 {
		t.Fatalf("UpdatePrinter = %+v, %v", p, err)
	}

	// Reopening keeps everything and does not migrate again.
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if p, _ := s2.Printer(ctx, "default"); p.PlateSeq != 1 {
		t.Errorf("printer state lost: %+v", p)
	}
	if apps, _ := s2.Apps(ctx); len(apps) != 1 {
		t.Errorf("apps = %+v", apps)
	}
	if err := s2.DeleteApp(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Job(ctx, jobs[1].ID); err != ErrNotFound {
		t.Errorf("job of a deleted app: %v", err)
	}
}

func TestMessages(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	if err := s.AddMessage(ctx, Message{ChannelID: "c", MessageID: "m1", Kind: "plate", Printer: "default", PlateSeq: 3}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasMessage(ctx, "plate", "default", 3); !ok {
		t.Error("HasMessage = false")
	}
	if ms, _ := s.OpenMessages(ctx, "plate", "default"); len(ms) != 1 || ms[0].MessageID != "m1" {
		t.Errorf("OpenMessages = %+v", ms)
	}
	s.MessageUsed(ctx, "c", "m1")
	if ms, _ := s.OpenMessages(ctx, "plate", "default"); len(ms) != 0 {
		t.Errorf("OpenMessages after use = %+v", ms)
	}
}

func TestSessionsAndChanges(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	if err := s.CreateSession(ctx, "h1", Session{Login: "sat0ken", Token: []byte("enc"), ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Session(ctx, "h1"); err != nil || got.Login != "sat0ken" || string(got.Token) != "enc" {
		t.Errorf("Session = %+v, %v", got, err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := s.Session(ctx, "h1"); err != ErrNotFound {
		t.Errorf("expired session: %v", err)
	}
	s.CreateSession(ctx, "h2", Session{Login: "x", ExpiresAt: now.Add(time.Hour)})
	if _, err := s.Session(ctx, "h1"); err != ErrNotFound {
		t.Error("expired session kept")
	}
	s.DeleteSession(ctx, "h2")
	if _, err := s.Session(ctx, "h2"); err != ErrNotFound {
		t.Error("deleted session kept")
	}

	ch := s.Changed()
	a, _ := s.CreateApp(ctx, App{Name: "a", Printer: "p"}, "sha", []Target{{"x.stl", "b", 1}})
	select {
	case <-ch:
	default:
		t.Error("no change told")
	}
	s.TakeIn(ctx, a.ID, Take{SHA: "s2", Jobs: []Job{{Printer: "p", Path: "y.stl", Blob: "c", Plate: 1, State: JobQueued}}})
	if n, _ := s.QueueCounts(ctx); n[a.ID] != 1 {
		t.Errorf("QueueCounts = %v", n)
	}
	if rs, _ := s.Records(ctx, a.ID, 10); len(rs) != 2 {
		t.Errorf("Records = %+v", rs)
	}
	if js, _ := s.AppJobs(ctx, a.ID, 10); len(js) != 1 {
		t.Errorf("AppJobs = %+v", js)
	}
}
