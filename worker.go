//go:build serve

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/sat0ken/bambuctl/internal/store"
)

// runWorker prints the printer's queue, one job at a time.
func (s *server) runWorker(ctx context.Context) {
	s.recoverJobs(ctx)
	for {
		j, ok := s.nextJob(ctx)
		if !ok {
			return
		}
		s.runJob(ctx, j)
	}
}

// bedMode is the printer's plate mode: the screen's choice, else the
// config file's.
func (s *server) bedMode(ps store.PrinterState) string {
	if ps.BedMode != "" {
		return ps.BedMode
	}
	return s.sc.BedMode
}

// taskID is the id a job's print carries on the printer.
func taskID(job int64) string { return strconv.FormatInt(job%2147483647, 10) }

// sdName is a job's file name on the SD card, apart from other apps' and
// from files sent by hand.
func sdName(app, name string) string { return app + "_" + name }

// ownPrint reports whether the printer's report is about a job's print.
func ownPrint(st status, j store.Job) bool {
	if st.TaskID != "" && st.TaskID != "0" {
		return st.TaskID == taskID(j.ID)
	}
	return j.RemoteName != "" && st.SubtaskName == subtaskName(j.RemoteName)
}

// recoverJobs settles the jobs a restart interrupted.
func (s *server) recoverJobs(ctx context.Context) {
	active, err := s.st.Active(ctx)
	if err != nil {
		s.log.Error("処理中のジョブを読めません", "err", err)
	}
	// First what needs no printer: jobs not yet sent start over.
	for _, j := range active {
		if j.State == store.JobSlicing || j.State == store.JobUploading {
			s.st.MoveJob(ctx, j.ID, []string{j.State}, store.JobQueued, "再起動したので最初からやり直します")
			s.log.Info("再起動で中断したジョブを待ち行列に戻しました", "job", j.ID)
		}
	}
	printing := false
	for _, j := range active {
		if j.State == store.JobStarting || j.State == store.JobPrinting {
			if s.recoverPrint(ctx, j) {
				printing = true
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	// Whatever the last print left on the plate is unknown.
	ps, err := s.st.Printer(ctx, s.printer)
	if err == nil && !printing && s.bedMode(ps) == bedConfirm && !ps.WaitingPlate {
		s.st.UpdatePrinter(ctx, s.printer, func(p *store.PrinterState) { p.WaitingPlate = true; p.PlateSeq++ })
		s.log.Info("confirm モードなので、プレートを空けたと押されるまで待ちます")
	}
}

// recoverPrint finds out what became of a print started before a restart,
// following it to its end if it goes on. It reports whether it followed one.
func (s *server) recoverPrint(ctx context.Context, j store.Job) bool {
	deadline := time.After(s.recoverWait)
	for {
		ls, changed := s.link.state()
		if ls.Known() {
			st := ls.Status
			switch {
			case ownPrint(st, j) && ls.Busy():
				s.log.Info("再起動の前に始めた印刷が続いています", "job", j.ID)
				s.st.MoveJob(ctx, j.ID, []string{store.JobStarting}, store.JobPrinting, "再起動のあとも印刷が続いています")
				s.setCurrent(&j)
				defer s.setCurrent(nil)
				s.followPrint(ctx, j, -1)
				return true
			case ownPrint(st, j) && st.GcodeState == "FINISH":
				s.finish(ctx, j)
			case ownPrint(st, j) && st.GcodeState == "FAILED":
				s.fail(ctx, j, failedPrintReason(st), true)
			default:
				s.fail(ctx, j, "再起動で印刷の状態がわからなくなりました。プリンタとプレートを確かめてください", true)
			}
			return false
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		case <-deadline:
			s.fail(ctx, j, "再起動のあと、プリンタにつながらず印刷の状態がわかりません。プリンタとプレートを確かめてください", true)
			return false
		}
	}
}

func failedPrintReason(st status) string {
	r := "印刷が失敗するか、プリンタで中止されました"
	if st.PrintError != 0 {
		r += fmt.Sprintf("(エラーコード %08X)", st.PrintError)
	}
	return r
}

func (s *server) setCurrent(j *store.Job) {
	s.mu.Lock()
	s.current = j
	s.mu.Unlock()
}

// nextJob waits until the printer can take the next job and returns it.
func (s *server) nextJob(ctx context.Context) (store.Job, bool) {
	for {
		ls, changed := s.link.state()
		ps, err := s.st.Printer(ctx, s.printer)
		if err == nil && !ps.Paused {
			next, err := s.st.NextQueued(ctx, s.printer)
			switch {
			case errors.Is(err, store.ErrNotFound):
			case err != nil:
				if ctx.Err() == nil {
					s.log.Error("待ち行列を読めません", "err", err)
				}
			case ps.WaitingPlate && s.bedMode(ps) == bedConfirm:
				s.announceWait(ctx, ps, next)
			case ls.Known() && !ls.Busy():
				return next, true
			}
		}
		t := time.NewTimer(s.idleCheck)
		select {
		case <-ctx.Done():
			t.Stop()
			return store.Job{}, false
		case <-changed:
		case <-s.kickCh:
		case <-t.C:
		}
		t.Stop()
	}
}

// announceWait says once per plate wait that a job waits for the plate,
// unless a message (the finish, or the job's arrival) already offered the
// button.
func (s *server) announceWait(ctx context.Context, ps store.PrinterState, next store.Job) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	s.mu.Lock()
	noticed := s.noticedSeq == ps.PlateSeq
	s.noticedSeq = ps.PlateSeq
	s.mu.Unlock()
	if noticed {
		return
	}
	if sent, err := s.st.HasMessage(ctx, msgPlate, s.printer, ps.PlateSeq); err != nil || sent {
		return
	}
	q, _ := s.st.Queue(ctx, s.printer)
	s.notify.notify(ctx, event{Kind: evWaiting, Job: store.Job{Printer: s.printer}, PlateSeq: ps.PlateSeq, Next: &next, NextCount: len(q)})
}

func (s *server) jobLog(j store.Job) func(string, ...any) {
	return func(format string, args ...any) {
		s.log.Info(fmt.Sprintf(format, args...), "job", j.ID)
	}
}

// runJob slices, uploads and starts a job, then follows the print.
func (s *server) runJob(ctx context.Context, j store.Job) {
	if moved, err := s.st.MoveJob(ctx, j.ID, []string{store.JobQueued}, store.JobSlicing, ""); err != nil || !moved {
		return // canceled meanwhile
	}
	s.setCurrent(&j)
	defer s.setCurrent(nil)
	s.log.Info("ジョブを始めます", "job", j.ID, "app", j.AppName, "file", j.Path, "plate", j.Plate)

	opts, err := decodeJobOptions(j.Options)
	if err != nil {
		s.fail(ctx, j, "ジョブの設定を読めません: "+err.Error(), false)
		return
	}
	prepared, err := s.prepareJob(ctx, j, opts)
	if err != nil {
		if ctx.Err() == nil {
			s.fail(ctx, j, "スライスに失敗しました: "+err.Error(), false)
		}
		return
	}
	defer prepared.Close()

	remote := sdName(j.AppName, prepared.RemoteName)
	j.RemoteName = remote
	s.st.SetJobState(ctx, j.ID, store.JobUploading, remote)
	if err := s.uploadJob(ctx, j, prepared.Path, remote); err != nil {
		if ctx.Err() == nil {
			s.fail(ctx, j, "送信に失敗しました: "+err.Error(), false)
		}
		return
	}

	// The printer may have been given a print another way meanwhile.
	if ls, _ := s.link.state(); !ls.Known() || ls.Busy() {
		s.st.MoveJob(ctx, j.ID, []string{store.JobUploading}, store.JobQueued, "プリンタが使用中か、つながっていないので待ち行列に戻します")
		return
	}
	s.st.SetJobState(ctx, j.ID, store.JobStarting, "")
	pj := printJob{
		FileName:      remote,
		Plate:         j.Plate,
		Timelapse:     opts.Timelapse,
		BedLevel:      opts.BedLevel,
		FlowCali:      opts.FlowCali,
		VibrationCali: opts.VibrationCali,
		AMSMapping:    opts.AMS,
		TaskID:        taskID(j.ID),
	}
	before, _ := s.link.state()
	if err := s.link.startPrint(pj, s.startReply); err != nil {
		// A refusal leaves the plate as it was; anything else may have
		// started a print we cannot see.
		s.fail(ctx, j, "印刷を始められません: "+err.Error(), !errors.Is(err, errPrintRefused))
		return
	}
	s.st.SetJobState(ctx, j.ID, store.JobPrinting, "")
	j.StartedAt = time.Now()
	s.notify.notify(ctx, event{Kind: evStarted, Job: j})
	s.followPrint(ctx, j, before.BusyReports)
}

// jobFile is a job's file made ready to upload.
type jobFile struct {
	*preparedFile
	dir string
}

func (f *jobFile) Close() {
	f.preparedFile.Close()
	os.RemoveAll(f.dir)
}

// prepareJob takes the job's file out of git and slices it if needed.
func (s *server) prepareJob(ctx context.Context, j store.Job, opts jobOptions) (*jobFile, error) {
	dir, err := os.MkdirTemp("", "bambuctl-job-")
	if err != nil {
		return nil, err
	}
	b, err := func() ([]byte, error) {
		s.gitMu.Lock()
		defer s.gitMu.Unlock()
		repo, err := s.openRepo(ctx, j.RepoURL)
		if err != nil {
			return nil, err
		}
		return repo.Blob(ctx, j.Blob)
	}()
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("%s を git から取り出せません: %w", j.Path, err)
	}
	input := filepath.Join(dir, path.Base(j.Path))
	if err := os.WriteFile(input, b, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	p, err := prepareCtx(ctx, input, j.Plate, opts.apply(s.cfg), "", s.jobLog(j))
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &jobFile{preparedFile: p, dir: dir}, nil
}

// uploadJob sends the file to the SD card, trying again after each of
// retryDelays.
func (s *server) uploadJob(ctx context.Context, j store.Job, file, remote string) error {
	if ls, _ := s.link.state(); ls.Status.SDCard != nil && !*ls.Status.SDCard {
		return errors.New("プリンタに SD カードが入っていません")
	}
	modes, err := ftpModes(s.cfg.Print.FTPData, s.host)
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		mode, err := upload(file, remote, uploadOptions{
			Host: s.host, Port: ftpsPort, AccessCode: s.code, Modes: modes, Timeout: 30 * time.Second,
			Logf: s.jobLog(j),
		})
		s.st.SetJobUpload(ctx, j.ID, remote, attempt)
		if err == nil {
			saveFTPMode(s.host, mode)
			s.log.Info("送信しました", "job", j.ID, "name", remote, "mode", mode.String())
			return nil
		}
		if isAuthError(err) || attempt > len(s.retryDelays) {
			return err
		}
		wait := s.retryDelays[attempt-1]
		s.log.Warn("送信に失敗しました。試し直します", "job", j.ID, "attempt", attempt, "retry_in", wait, "err", err)
		s.st.AddEvent(ctx, j.ID, "retry", fmt.Sprintf("送信に失敗しました(%d 回目)。%s 後に試し直します: %v", attempt, wait, err))
		if !sleepCtx(ctx, wait) {
			return ctx.Err()
		}
	}
}

// followPrint watches a started print until it ends. busyBefore is the
// link's count of busy reports before the print was started; -1 means the
// print was already seen running.
func (s *server) followPrint(ctx context.Context, j store.Job, busyBefore int64) {
	began := time.Now()
	busy := busyBefore < 0
	for {
		ls, changed := s.link.state()
		if ls.Known() {
			st := ls.Status
			// A busy report may have been overwritten by the next one; and
			// if every one was missed (the connection was down), the end
			// still counts when it carries this job's task id.
			if ls.BusyReports > busyBefore && busyBefore >= 0 {
				busy = true
			}
			ended := st.GcodeState == "FINISH" || st.GcodeState == "FAILED"
			if ended && st.TaskID == taskID(j.ID) {
				busy = true
			}
			if ls.Busy() {
				busy = true
			} else if busy {
				switch st.GcodeState {
				case "FINISH":
					s.finish(ctx, j)
				case "FAILED":
					s.fail(ctx, j, failedPrintReason(st), true)
				default:
					s.fail(ctx, j, fmt.Sprintf("印刷の終わりを確かめられませんでした(状態 %s)。プレートを確かめてください", st.GcodeState), true)
				}
				return
			}
		}
		var timeout <-chan time.Time
		if !busy {
			timeout = time.After(max(s.startWait-time.Since(began), 0))
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return // still printing: a restart takes it up again
		case <-timeout:
			s.fail(ctx, j, "印刷を始めたのに、プリンタが印刷中になりません。プリンタとプレートを確かめてください", true)
			return
		}
	}
}

// finish records a finished print and, in confirm mode, waits for the plate.
func (s *server) finish(ctx context.Context, j store.Job) {
	s.st.SetJobState(ctx, j.ID, store.JobFinished, "")
	ps, _ := s.st.Printer(ctx, j.Printer)
	ev := event{Kind: evFinished, Job: j}
	if s.bedMode(ps) == bedConfirm {
		ps, _ = s.st.UpdatePrinter(ctx, j.Printer, func(p *store.PrinterState) { p.WaitingPlate = true; p.PlateSeq++ })
		ev.Confirm, ev.PlateSeq = true, ps.PlateSeq
	}
	if got, err := s.st.Job(ctx, j.ID); err == nil {
		ev.Job = got
		ev.Took = got.FinishedAt.Sub(got.StartedAt)
	}
	if q, err := s.st.Queue(ctx, j.Printer); err == nil {
		for i := range q {
			if q[i].State == store.JobQueued {
				ev.Next = &q[i]
				break
			}
		}
		ev.NextCount = len(q)
	}
	if ev.Confirm && ev.Next != nil {
		s.mu.Lock()
		s.noticedSeq = ev.PlateSeq // the finish message offers the button
		s.mu.Unlock()
	}
	s.log.Info("印刷が終わりました", "job", j.ID, "file", j.Path, "confirm", ev.Confirm)
	s.notify.notify(ctx, ev)
}

// fail records a failed job; pause stops the queue, for a plate that may
// hold a failed print.
func (s *server) fail(ctx context.Context, j store.Job, reason string, pause bool) {
	s.st.SetJobState(ctx, j.ID, store.JobFailed, reason)
	if pause {
		s.st.UpdatePrinter(ctx, j.Printer, func(p *store.PrinterState) {
			p.Paused = true
			p.PauseReason = fmt.Sprintf("ジョブ %d(%s)が失敗しました", j.ID, j.Path)
		})
	}
	if got, err := s.st.Job(ctx, j.ID); err == nil {
		j = got
	}
	s.notify.notify(ctx, event{Kind: evFailed, Job: j, Reason: reason, Paused: pause})
}

// ---- actions, shared by the screen and the Discord buttons ----

// actionResult says what an action did; done false means there was
// nothing to do (an old button), and text says why.
type actionResult struct {
	done bool
	text string
}

var stale = actionResult{text: "既に処理されています。"}

// closeButtons takes the buttons off Discord messages whose action is
// done. It does not wait: a button press must be answered within 3 seconds.
func (s *server) closeButtons(ctx context.Context, kind, printer string) {
	if s.bot != nil {
		go s.bot.closeButtons(context.WithoutCancel(ctx), kind, printer)
	}
}

// clearPlate says the plate is clear so the next job may start. seq is the
// plate wait the button was made for; -1 accepts the current one.
func (s *server) clearPlate(ctx context.Context, printer string, seq int64, by string) (actionResult, error) {
	cleared := false
	_, err := s.st.UpdatePrinter(ctx, printer, func(p *store.PrinterState) {
		if p.WaitingPlate && (seq < 0 || seq == p.PlateSeq) {
			p.WaitingPlate = false
			cleared = true
		}
	})
	if err != nil || !cleared {
		return stale, err
	}
	s.log.Info("プレートを空けたと確認しました", "printer", printer, "by", by)
	s.closeButtons(ctx, msgPlate, printer)
	s.kick()
	text := "次の印刷を始めます。"
	if next, err := s.st.NextQueued(ctx, printer); err == nil {
		text = jobLine(next) + " の印刷を始めます。"
	} else {
		text = "待っているジョブはありません。次のジョブはすぐに始めます。"
	}
	if ps, _ := s.st.Printer(ctx, printer); ps.Paused {
		text += "(待ち行列は一時停止中です)"
	}
	return actionResult{done: true, text: text}, nil
}

// resumeQueue lifts a pause; the plate counts as cleared too.
func (s *server) resumeQueue(ctx context.Context, printer, by string) (actionResult, error) {
	resumed := false
	_, err := s.st.UpdatePrinter(ctx, printer, func(p *store.PrinterState) {
		if p.Paused {
			p.Paused, p.PauseReason, p.WaitingPlate = false, "", false
			resumed = true
		}
	})
	if err != nil || !resumed {
		return stale, err
	}
	s.log.Info("待ち行列を再開しました", "printer", printer, "by", by)
	s.closeButtons(ctx, msgResume, printer)
	s.closeButtons(ctx, msgPlate, printer)
	s.kick()
	return actionResult{done: true, text: "待ち行列を再開しました。"}, nil
}

// pauseQueue stops starting jobs; a running print goes on.
func (s *server) pauseQueue(ctx context.Context, printer, by string) (actionResult, error) {
	paused := false
	_, err := s.st.UpdatePrinter(ctx, printer, func(p *store.PrinterState) {
		if !p.Paused {
			p.Paused, p.PauseReason = true, by+" が一時停止しました"
			paused = true
		}
	})
	if err != nil || !paused {
		return actionResult{text: "待ち行列は既に一時停止しています。"}, err
	}
	s.log.Info("待ち行列を一時停止しました", "printer", printer, "by", by)
	s.closeButtons(ctx, msgPause, printer)
	return actionResult{done: true, text: "待ち行列を一時停止しました(今の印刷は続きます)。"}, nil
}

// releaseHeld queues an app's held jobs.
func (s *server) releaseHeld(ctx context.Context, app int64, by string) (actionResult, error) {
	a, err := s.st.App(ctx, app)
	if errors.Is(err, store.ErrNotFound) {
		return stale, nil
	} else if err != nil {
		return stale, err
	}
	n, err := s.st.ReleaseHeld(ctx, app, by+" が保留を解除しました")
	if err != nil || n == 0 {
		return stale, err
	}
	s.log.Info("保留を解除しました", "app", a.Name, "jobs", n, "by", by)
	s.closeButtons(ctx, msgRelease, a.Printer)
	s.kick()
	return actionResult{done: true, text: fmt.Sprintf("%d 件を待ち行列に入れました。", n)}, nil
}

// setBedMode changes the printer's plate mode.
func (s *server) setBedMode(ctx context.Context, printer, mode string) error {
	if mode != bedAuto && mode != bedConfirm {
		return fmt.Errorf("モードは auto か confirm です: %q", mode)
	}
	_, err := s.st.UpdatePrinter(ctx, printer, func(p *store.PrinterState) {
		p.BedMode = mode
		if mode == bedAuto {
			p.WaitingPlate = false
		}
	})
	s.kick()
	return err
}

// cancelJob takes a waiting job off the queue.
func (s *server) cancelJob(ctx context.Context, id int64, by string) (actionResult, error) {
	moved, err := s.st.MoveJob(ctx, id, []string{store.JobQueued, store.JobHeld}, store.JobCanceled, by+" が取り消しました")
	if err != nil || !moved {
		return actionResult{text: "待っているジョブではありません。"}, err
	}
	return actionResult{done: true, text: "取り消しました。"}, nil
}

// holdJob keeps a waiting job from printing until it is released.
func (s *server) holdJob(ctx context.Context, id int64, by string) (actionResult, error) {
	moved, err := s.st.MoveJob(ctx, id, []string{store.JobQueued}, store.JobHeld, by+" が保留にしました")
	if err != nil || !moved {
		return actionResult{text: "待ち行列にあるジョブではありません。"}, err
	}
	s.log.Info("ジョブを保留にしました", "job", id, "by", by)
	return actionResult{done: true, text: "保留にしました。"}, nil
}

// unholdJob puts one held job back on the queue.
func (s *server) unholdJob(ctx context.Context, id int64, by string) (actionResult, error) {
	moved, err := s.st.MoveJob(ctx, id, []string{store.JobHeld}, store.JobQueued, by+" が保留を解除しました")
	if err != nil || !moved {
		return actionResult{text: "保留中のジョブではありません。"}, err
	}
	s.log.Info("ジョブの保留を解除しました", "job", id, "by", by)
	s.kick()
	return actionResult{done: true, text: "待ち行列に入れました。"}, nil
}

// reprint queues a finished job's file again.
func (s *server) reprint(ctx context.Context, id int64, by string) (store.Job, error) {
	j, err := s.st.Job(ctx, id)
	if err != nil {
		return j, err
	}
	if !store.Done(j.State) {
		return j, errors.New("終わったジョブだけをもう一度印刷できます")
	}
	n, err := s.st.NewJob(ctx, store.Job{
		AppID: j.AppID, Printer: j.Printer, CommitSHA: j.CommitSHA, CommitMessage: j.CommitMessage,
		CommitAuthor: j.CommitAuthor, Path: j.Path, Blob: j.Blob, Plate: j.Plate, Options: j.Options,
	})
	if err == nil {
		s.log.Info("もう一度印刷します", "job", n.ID, "from", id, "by", by)
		s.kick()
	}
	return n, err
}
