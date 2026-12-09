// Package store keeps the state of bambuctl serve in SQLite: the watched
// apps, what has been printed, the print queue and the printers' flags.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure Go: no CGO in the image
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("見つかりません")

// Store is the database. One process writes to it.
type Store struct {
	db  *sql.DB
	now func() time.Time

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every change
}

// Open opens (creating if needed) the database at path and brings its
// schema up to date.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: writes are serialised and transactions see their
	// own changes without surprises.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, now: time.Now, changed: make(chan struct{})}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("データベース %s を準備できません: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SetClock replaces the clock, for tests.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Changed returns a channel closed at the next change, for the screen.
func (s *Store) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func (s *Store) touch() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

// commit commits tx and tells of the change.
func (s *Store) commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	s.touch()
	return nil
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// migrations are applied in order; the number of the last one applied is
// kept in schema_version. Never edit one that has been released: add one.
var migrations = []string{
	`CREATE TABLE apps (
		id            INTEGER PRIMARY KEY,
		name          TEXT NOT NULL UNIQUE,
		repo_url      TEXT NOT NULL,
		branch        TEXT NOT NULL,
		path          TEXT NOT NULL DEFAULT '',
		printer       TEXT NOT NULL,
		enabled       INTEGER NOT NULL DEFAULT 1,
		last_sha      TEXT NOT NULL DEFAULT '',
		last_checked  INTEGER NOT NULL DEFAULT 0,
		last_error    TEXT NOT NULL DEFAULT '',
		created_by    TEXT NOT NULL DEFAULT '',
		created_at    INTEGER NOT NULL
	);
	CREATE TABLE jobs (
		id             INTEGER PRIMARY KEY,
		app_id         INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		printer        TEXT NOT NULL,
		commit_sha     TEXT NOT NULL,
		commit_message TEXT NOT NULL DEFAULT '',
		commit_author  TEXT NOT NULL DEFAULT '',
		path           TEXT NOT NULL,
		blob           TEXT NOT NULL,
		plate          INTEGER NOT NULL,
		options        TEXT NOT NULL DEFAULT '{}',
		state          TEXT NOT NULL,
		position       INTEGER NOT NULL,
		error          TEXT NOT NULL DEFAULT '',
		attempts       INTEGER NOT NULL DEFAULT 0,
		remote_name    TEXT NOT NULL DEFAULT '',
		created_at     INTEGER NOT NULL,
		started_at     INTEGER NOT NULL DEFAULT 0,
		finished_at    INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX jobs_queue ON jobs(printer, state, position);
	CREATE TABLE print_records (
		app_id      INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
		path        TEXT NOT NULL,
		blob        TEXT NOT NULL,
		plate       INTEGER NOT NULL,
		state       TEXT NOT NULL,
		job_id      INTEGER,
		recorded_at INTEGER NOT NULL,
		PRIMARY KEY (app_id, path, blob, plate)
	);
	CREATE INDEX print_records_content ON print_records(app_id, blob, plate);
	CREATE TABLE job_events (
		id      INTEGER PRIMARY KEY,
		job_id  INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
		at      INTEGER NOT NULL,
		kind    TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE printer_state (
		printer       TEXT PRIMARY KEY,
		paused        INTEGER NOT NULL DEFAULT 0,
		pause_reason  TEXT NOT NULL DEFAULT '',
		bed_mode      TEXT NOT NULL DEFAULT '',
		waiting_plate INTEGER NOT NULL DEFAULT 0,
		plate_seq     INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE discord_messages (
		id         INTEGER PRIMARY KEY,
		channel_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		kind       TEXT NOT NULL,
		printer    TEXT NOT NULL DEFAULT '',
		job_id     INTEGER NOT NULL DEFAULT 0,
		app_id     INTEGER NOT NULL DEFAULT 0,
		plate_seq  INTEGER NOT NULL DEFAULT 0,
		used       INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	);`,
	`CREATE TABLE sessions (
		id         TEXT PRIMARY KEY, -- SHA-256 of the cookie's value
		login      TEXT NOT NULL,
		token      BLOB NOT NULL,    -- the GitHub token, encrypted by the caller
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	);`,
}

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.Exec(`INSERT INTO schema_version VALUES (0)`); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("データベースの版 %d は、この bambuctl(%d まで)より新しいものです", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("移行 %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`UPDATE schema_version SET version = ?`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

// ---- apps ----

// App is a watched repository.
type App struct {
	ID          int64
	Name        string
	RepoURL     string
	Branch      string
	Path        string // folder holding bambu.yaml, "" for the root
	Printer     string
	Enabled     bool
	LastSHA     string // last commit taken in
	LastChecked time.Time
	LastError   string
	CreatedBy   string
	CreatedAt   time.Time
}

const appCols = `id, name, repo_url, branch, path, printer, enabled, last_sha, last_checked, last_error, created_by, created_at`

func scanApp(row interface{ Scan(...any) error }) (App, error) {
	var a App
	var checked, created int64
	err := row.Scan(&a.ID, &a.Name, &a.RepoURL, &a.Branch, &a.Path, &a.Printer, &a.Enabled, &a.LastSHA, &checked, &a.LastError, &a.CreatedBy, &created)
	a.LastChecked, a.CreatedAt = fromUnix(checked), fromUnix(created)
	return a, err
}

// Target is one plate of one file a bambu.yaml selects.
type Target struct {
	Path  string // in the repository
	Blob  string // git blob id of its content
	Plate int
}

// CreateApp adds an app whose current files (baseline) count as printed,
// taken in at commit sha.
func (s *Store) CreateApp(ctx context.Context, a App, sha string, baseline []Target) (App, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	a.CreatedAt = s.now()
	a.LastSHA = sha
	a.LastChecked = a.CreatedAt
	res, err := tx.ExecContext(ctx, `INSERT INTO apps (name, repo_url, branch, path, printer, enabled, last_sha, last_checked, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Name, a.RepoURL, a.Branch, a.Path, a.Printer, a.Enabled, a.LastSHA, unix(a.LastChecked), a.CreatedBy, unix(a.CreatedAt))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return a, fmt.Errorf("アプリ %q は既にあります", a.Name)
		}
		return a, err
	}
	a.ID, _ = res.LastInsertId()
	for _, t := range baseline {
		if err := insertRecord(ctx, tx, a.ID, t, RecordBaseline, 0, a.CreatedAt); err != nil {
			return a, err
		}
	}
	return a, s.commit(tx)
}

// App returns one app.
func (s *Store) App(ctx context.Context, id int64) (App, error) {
	a, err := scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM apps WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// Apps lists the apps by name.
func (s *Store) Apps(ctx context.Context) ([]App, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+appCols+` FROM apps ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, a)
	}
	return apps, rows.Err()
}

// SetAppEnabled starts or stops watching an app.
func (s *Store) SetAppEnabled(ctx context.Context, id int64, enabled bool) error {
	return s.exec1(ctx, `UPDATE apps SET enabled = ? WHERE id = ?`, enabled, id)
}

// DeleteApp removes an app with its records and jobs.
func (s *Store) DeleteApp(ctx context.Context, id int64) error {
	return s.exec1(ctx, `DELETE FROM apps WHERE id = ?`, id)
}

// AppChecked records a check that found nothing new, or failed (errText).
func (s *Store) AppChecked(ctx context.Context, id int64, errText string) error {
	return s.exec1(ctx, `UPDATE apps SET last_checked = ?, last_error = ? WHERE id = ?`, unix(s.now()), errText, id)
}

func (s *Store) exec1(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.touch()
	return nil
}

// ---- print records ----

// Record states.
const (
	RecordBaseline = "baseline" // there when the app was added
	RecordSkipped  = "skipped"  // changed by [skip print] commits only
	RecordQueued   = "queued"   // a job prints it
	RecordPrinted  = "printed"
	RecordFailed   = "failed"
	RecordCanceled = "canceled"
)

func insertRecord(ctx context.Context, tx *sql.Tx, app int64, t Target, state string, job int64, at time.Time) error {
	var jobID any
	if job != 0 {
		jobID = job
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO print_records (app_id, path, blob, plate, state, job_id, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (app_id, path, blob, plate) DO UPDATE SET state = excluded.state, job_id = excluded.job_id, recorded_at = excluded.recorded_at`,
		app, t.Path, t.Blob, t.Plate, state, jobID, unix(at))
	return err
}

// Recorded reports whether this content and plate has a record in the app,
// under any path: a renamed or moved file counts as printed.
func (s *Store) Recorded(ctx context.Context, app int64, blob string, plate int) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM print_records WHERE app_id = ? AND blob = ? AND plate = ?`, app, blob, plate).Scan(&n)
	return n > 0, err
}

// ---- jobs ----

// Job states.
const (
	JobQueued    = "queued"
	JobHeld      = "held"
	JobSlicing   = "slicing"
	JobUploading = "uploading"
	JobStarting  = "starting"
	JobPrinting  = "printing"
	JobFinished  = "finished"
	JobFailed    = "failed"
	JobCanceled  = "canceled"
)

// Done reports whether a job state is final.
func Done(state string) bool {
	return state == JobFinished || state == JobFailed || state == JobCanceled
}

// Job is one print.
type Job struct {
	ID            int64
	AppID         int64
	AppName       string
	RepoURL       string
	Printer       string
	CommitSHA     string
	CommitMessage string
	CommitAuthor  string
	Path          string
	Blob          string
	Plate         int
	Options       string // JSON of the print settings, fixed when queued
	State         string
	Position      int64
	Error         string
	Attempts      int
	RemoteName    string
	CreatedAt     time.Time
	StartedAt     time.Time
	FinishedAt    time.Time
}

const jobCols = `j.id, j.app_id, a.name, a.repo_url, j.printer, j.commit_sha, j.commit_message, j.commit_author, j.path, j.blob, j.plate,
	j.options, j.state, j.position, j.error, j.attempts, j.remote_name, j.created_at, j.started_at, j.finished_at`

const jobFrom = ` FROM jobs j JOIN apps a ON a.id = j.app_id `

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var created, started, finished int64
	err := row.Scan(&j.ID, &j.AppID, &j.AppName, &j.RepoURL, &j.Printer, &j.CommitSHA, &j.CommitMessage, &j.CommitAuthor, &j.Path, &j.Blob, &j.Plate,
		&j.Options, &j.State, &j.Position, &j.Error, &j.Attempts, &j.RemoteName, &created, &started, &finished)
	j.CreatedAt, j.StartedAt, j.FinishedAt = fromUnix(created), fromUnix(started), fromUnix(finished)
	return j, err
}

func (s *Store) queryJobs(ctx context.Context, where string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobCols+jobFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// Take is what one check of an app found.
type Take struct {
	SHA     string // the commit taken in
	Jobs    []Job  // to queue (State JobQueued or JobHeld)
	Skipped []Target
}

// TakeIn records a check that found commit t.SHA: the jobs join the end of
// their printer's queue, their targets and the skipped ones are recorded,
// and the app moves on to the commit. It returns the jobs with their ids.
func (s *Store) TakeIn(ctx context.Context, app int64, t Take) ([]Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.now()
	var pos int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) FROM jobs`).Scan(&pos); err != nil {
		return nil, err
	}
	jobs := append([]Job(nil), t.Jobs...)
	for i := range jobs {
		j := &jobs[i]
		pos++
		j.AppID, j.Position, j.CreatedAt = app, pos, now
		if j.Options == "" {
			j.Options = "{}"
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO jobs (app_id, printer, commit_sha, commit_message, commit_author, path, blob, plate, options, state, position, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			app, j.Printer, j.CommitSHA, j.CommitMessage, j.CommitAuthor, j.Path, j.Blob, j.Plate, j.Options, j.State, j.Position, unix(now))
		if err != nil {
			return nil, err
		}
		j.ID, _ = res.LastInsertId()
		if err := insertRecord(ctx, tx, app, Target{j.Path, j.Blob, j.Plate}, RecordQueued, j.ID, now); err != nil {
			return nil, err
		}
		if err := addEvent(ctx, tx, j.ID, now, j.State, "コミット "+short(j.CommitSHA)+" から"); err != nil {
			return nil, err
		}
	}
	for _, sk := range t.Skipped {
		if err := insertRecord(ctx, tx, app, sk, RecordSkipped, 0, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE apps SET last_sha = ?, last_checked = ?, last_error = '' WHERE id = ?`, t.SHA, unix(now), app); err != nil {
		return nil, err
	}
	if err := s.commit(tx); err != nil {
		return nil, err
	}
	var name, url string
	s.db.QueryRowContext(ctx, `SELECT name, repo_url FROM apps WHERE id = ?`, app).Scan(&name, &url)
	for i := range jobs {
		jobs[i].AppName, jobs[i].RepoURL = name, url
	}
	return jobs, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// NewJob queues a job outside a check, such as a reprint.
func (s *Store) NewJob(ctx context.Context, j Job) (Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return j, err
	}
	defer tx.Rollback()
	now := s.now()
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1 FROM jobs`).Scan(&j.Position); err != nil {
		return j, err
	}
	j.State, j.CreatedAt = JobQueued, now
	if j.Options == "" {
		j.Options = "{}"
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO jobs (app_id, printer, commit_sha, commit_message, commit_author, path, blob, plate, options, state, position, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.AppID, j.Printer, j.CommitSHA, j.CommitMessage, j.CommitAuthor, j.Path, j.Blob, j.Plate, j.Options, j.State, j.Position, unix(now))
	if err != nil {
		return j, err
	}
	j.ID, _ = res.LastInsertId()
	if err := addEvent(ctx, tx, j.ID, now, JobQueued, "もう一度印刷"); err != nil {
		return j, err
	}
	return j, s.commit(tx)
}

// Job returns one job.
func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	jobs, err := s.queryJobs(ctx, `WHERE j.id = ?`, id)
	if err != nil {
		return Job{}, err
	}
	if len(jobs) == 0 {
		return Job{}, ErrNotFound
	}
	return jobs[0], nil
}

// Queue lists a printer's waiting jobs (queued and held) in order.
func (s *Store) Queue(ctx context.Context, printer string) ([]Job, error) {
	return s.queryJobs(ctx, `WHERE j.printer = ? AND j.state IN ('queued', 'held') ORDER BY j.position`, printer)
}

// NextQueued returns the printer's next job to print, or ErrNotFound.
func (s *Store) NextQueued(ctx context.Context, printer string) (Job, error) {
	jobs, err := s.queryJobs(ctx, `WHERE j.printer = ? AND j.state = 'queued' ORDER BY j.position LIMIT 1`, printer)
	if err != nil {
		return Job{}, err
	}
	if len(jobs) == 0 {
		return Job{}, ErrNotFound
	}
	return jobs[0], nil
}

// Active lists jobs being worked on (sliced, uploaded, started, printed).
func (s *Store) Active(ctx context.Context) ([]Job, error) {
	return s.queryJobs(ctx, `WHERE j.state IN ('slicing', 'uploading', 'starting', 'printing') ORDER BY j.position`)
}

// Recent lists the latest finished, failed or canceled jobs.
func (s *Store) Recent(ctx context.Context, limit int) ([]Job, error) {
	return s.queryJobs(ctx, `WHERE j.state IN ('finished', 'failed', 'canceled') ORDER BY j.finished_at DESC, j.id DESC LIMIT ?`, limit)
}

// Held lists an app's held jobs.
func (s *Store) Held(ctx context.Context, app int64) ([]Job, error) {
	return s.queryJobs(ctx, `WHERE j.app_id = ? AND j.state = 'held' ORDER BY j.position`, app)
}

// SetJobState moves a job to state. msg is kept with the event and, for a
// failure, as the job's error.
func (s *Store) SetJobState(ctx context.Context, id int64, state, msg string) error {
	_, err := s.MoveJob(ctx, id, nil, state, msg)
	return err
}

// MoveJob moves a job to state if it is in one of the states in from (in
// any state if from is nil), and reports whether it moved.
func (s *Store) MoveJob(ctx context.Context, id int64, from []string, state, msg string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, id).Scan(&cur); errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	} else if err != nil {
		return false, err
	}
	if from != nil && !slices.Contains(from, cur) {
		return false, nil
	}
	now := unix(s.now())
	q := `UPDATE jobs SET state = ?`
	args := []any{state}
	switch state {
	case JobSlicing:
		q += `, started_at = ?, error = ''`
		args = append(args, now)
	case JobFinished, JobFailed, JobCanceled:
		q += `, finished_at = ?`
		args = append(args, now)
	}
	if state == JobFailed {
		q += `, error = ?`
		args = append(args, msg)
	}
	if _, err := tx.ExecContext(ctx, q+` WHERE id = ?`, append(args, id)...); err != nil {
		return false, err
	}
	if rec, ok := recordStates[state]; ok {
		if _, err := tx.ExecContext(ctx, `UPDATE print_records SET state = ? WHERE job_id = ?`, rec, id); err != nil {
			return false, err
		}
	}
	if err := addEvent(ctx, tx, id, s.now(), state, msg); err != nil {
		return false, err
	}
	return true, s.commit(tx)
}

// recordStates are the print record states of a job's final states.
var recordStates = map[string]string{JobFinished: RecordPrinted, JobFailed: RecordFailed, JobCanceled: RecordCanceled}

// ReleaseHeld queues an app's held jobs and returns how many there were.
func (s *Store) ReleaseHeld(ctx context.Context, app int64, msg string) (int, error) {
	held, err := s.Held(ctx, app)
	if err != nil {
		return 0, err
	}
	for _, j := range held {
		if _, err := s.MoveJob(ctx, j.ID, []string{JobHeld}, JobQueued, msg); err != nil {
			return 0, err
		}
	}
	return len(held), nil
}

// SetJobUpload records the name on the SD card and the attempts so far.
func (s *Store) SetJobUpload(ctx context.Context, id int64, remote string, attempts int) error {
	return s.exec1(ctx, `UPDATE jobs SET remote_name = ?, attempts = ? WHERE id = ?`, remote, attempts, id)
}

// AddEvent notes something that happened to a job.
func (s *Store) AddEvent(ctx context.Context, job int64, kind, msg string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := addEvent(ctx, tx, job, s.now(), kind, msg); err != nil {
		return err
	}
	return s.commit(tx)
}

func addEvent(ctx context.Context, tx *sql.Tx, job int64, at time.Time, kind, msg string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO job_events (job_id, at, kind, message) VALUES (?, ?, ?, ?)`, job, unix(at), kind, msg)
	return err
}

// Event is something that happened to a job.
type Event struct {
	At      time.Time
	Kind    string
	Message string
}

// Events lists a job's events, oldest first.
func (s *Store) Events(ctx context.Context, job int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, kind, message FROM job_events WHERE job_id = ? ORDER BY id`, job)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ev []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&at, &e.Kind, &e.Message); err != nil {
			return nil, err
		}
		e.At = fromUnix(at)
		ev = append(ev, e)
	}
	return ev, rows.Err()
}

// ---- printers ----

// PrinterState is what serve keeps about a printer between restarts.
type PrinterState struct {
	Printer      string
	Paused       bool
	PauseReason  string
	BedMode      string // "" until changed from the UI: the config file's
	WaitingPlate bool   // confirm mode: a print ended, the plate is not cleared yet
	PlateSeq     int64  // counts the waits, to tell an old button from a current one
}

// Printer returns a printer's state; a printer never seen has the zero one.
func (s *Store) Printer(ctx context.Context, name string) (PrinterState, error) {
	p := PrinterState{Printer: name}
	err := s.db.QueryRowContext(ctx, `SELECT paused, pause_reason, bed_mode, waiting_plate, plate_seq FROM printer_state WHERE printer = ?`, name).
		Scan(&p.Paused, &p.PauseReason, &p.BedMode, &p.WaitingPlate, &p.PlateSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// UpdatePrinter changes a printer's state with f, atomically, and returns
// the new state.
func (s *Store) UpdatePrinter(ctx context.Context, name string, f func(*PrinterState)) (PrinterState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PrinterState{}, err
	}
	defer tx.Rollback()
	p := PrinterState{Printer: name}
	err = tx.QueryRowContext(ctx, `SELECT paused, pause_reason, bed_mode, waiting_plate, plate_seq FROM printer_state WHERE printer = ?`, name).
		Scan(&p.Paused, &p.PauseReason, &p.BedMode, &p.WaitingPlate, &p.PlateSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	f(&p)
	_, err = tx.ExecContext(ctx, `INSERT INTO printer_state (printer, paused, pause_reason, bed_mode, waiting_plate, plate_seq) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (printer) DO UPDATE SET paused = excluded.paused, pause_reason = excluded.pause_reason, bed_mode = excluded.bed_mode,
		waiting_plate = excluded.waiting_plate, plate_seq = excluded.plate_seq`,
		name, p.Paused, p.PauseReason, p.BedMode, p.WaitingPlate, p.PlateSeq)
	if err != nil {
		return p, err
	}
	return p, s.commit(tx)
}

// ---- Discord messages ----

// Message is a Discord message sent with buttons.
type Message struct {
	ID        int64
	ChannelID string
	MessageID string
	Kind      string
	Printer   string
	JobID     int64
	AppID     int64
	PlateSeq  int64
	Used      bool
}

// AddMessage records a message with buttons.
func (s *Store) AddMessage(ctx context.Context, m Message) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO discord_messages (channel_id, message_id, kind, printer, job_id, app_id, plate_seq, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, m.ChannelID, m.MessageID, m.Kind, m.Printer, m.JobID, m.AppID, m.PlateSeq, unix(s.now()))
	return err
}

// OpenMessages lists the messages of a kind for a printer whose buttons
// are still up.
func (s *Store) OpenMessages(ctx context.Context, kind, printer string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, channel_id, message_id, kind, printer, job_id, app_id, plate_seq, used
		FROM discord_messages WHERE kind = ? AND printer = ? AND used = 0 ORDER BY id`, kind, printer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ms []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.ChannelID, &m.MessageID, &m.Kind, &m.Printer, &m.JobID, &m.AppID, &m.PlateSeq, &m.Used); err != nil {
			return nil, err
		}
		ms = append(ms, m)
	}
	return ms, rows.Err()
}

// HasMessage reports whether a message of the kind was sent for a
// printer's plate wait.
func (s *Store) HasMessage(ctx context.Context, kind, printer string, seq int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM discord_messages WHERE kind = ? AND printer = ? AND plate_seq = ?`, kind, printer, seq).Scan(&n)
	return n > 0, err
}

// MessageUsed marks a message's buttons as gone.
func (s *Store) MessageUsed(ctx context.Context, channelID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE discord_messages SET used = 1 WHERE channel_id = ? AND message_id = ?`, channelID, messageID)
	return err
}

// ---- screen ----

// AppJobs lists an app's jobs, newest first.
func (s *Store) AppJobs(ctx context.Context, app int64, limit int) ([]Job, error) {
	return s.queryJobs(ctx, `WHERE j.app_id = ? ORDER BY j.id DESC LIMIT ?`, app, limit)
}

// QueueCounts counts each app's waiting jobs (queued and held).
func (s *Store) QueueCounts(ctx context.Context) (map[int64]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT app_id, COUNT(*) FROM jobs WHERE state IN ('queued', 'held') GROUP BY app_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	n := map[int64]int{}
	for rows.Next() {
		var app int64
		var c int
		if err := rows.Scan(&app, &c); err != nil {
			return nil, err
		}
		n[app] = c
	}
	return n, rows.Err()
}

// Record is a print record.
type Record struct {
	Path       string
	Blob       string
	Plate      int
	State      string
	JobID      int64
	RecordedAt time.Time
}

// Records lists an app's print records, newest first.
func (s *Store) Records(ctx context.Context, app int64, limit int) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, blob, plate, state, COALESCE(job_id, 0), recorded_at FROM print_records
		WHERE app_id = ? ORDER BY recorded_at DESC, path LIMIT ?`, app, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []Record
	for rows.Next() {
		var r Record
		var at int64
		if err := rows.Scan(&r.Path, &r.Blob, &r.Plate, &r.State, &r.JobID, &at); err != nil {
			return nil, err
		}
		r.RecordedAt = fromUnix(at)
		rs = append(rs, r)
	}
	return rs, rows.Err()
}

// ---- sessions ----

// Session is a login.
type Session struct {
	Login     string
	Token     []byte // as the caller stored it
	ExpiresAt time.Time
}

// CreateSession records a login under id (a hash of the cookie's value).
func (s *Store) CreateSession(ctx context.Context, id string, sess Session) error {
	now := s.now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id, login, token, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		id, sess.Login, sess.Token, unix(now), unix(sess.ExpiresAt))
	if err != nil {
		return err
	}
	// Expired sessions go now and then.
	_, err = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, unix(now))
	return err
}

// Session returns a login that has not expired, or ErrNotFound.
func (s *Store) Session(ctx context.Context, id string) (Session, error) {
	var sess Session
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT login, token, expires_at FROM sessions WHERE id = ?`, id).Scan(&sess.Login, &sess.Token, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, ErrNotFound
	} else if err != nil {
		return sess, err
	}
	sess.ExpiresAt = fromUnix(exp)
	if !s.now().Before(sess.ExpiresAt) {
		return sess, ErrNotFound
	}
	return sess, nil
}

// DeleteSession ends a login.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}
