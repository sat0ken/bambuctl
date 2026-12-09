//go:build serve

package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// printerLink keeps an MQTT connection to a printer open for serve,
// connecting again when it drops, and keeps the printer's latest state.
type printerLink struct {
	name               string
	host, serial, code string
	timeout            time.Duration
	log                *slog.Logger

	// Waits between connection attempts: from minBackoff, doubling up to
	// maxBackoff.
	minBackoff, maxBackoff time.Duration

	mu      sync.Mutex
	p       *printer // nil while disconnected
	st      status
	busy    int64 // reports of a busy state, over all connections
	lastErr string
	changed chan struct{} // closed and replaced on every change
}

func newPrinterLink(name, host, serial, code string, timeout time.Duration, log *slog.Logger) *printerLink {
	return &printerLink{
		name: name, host: host, serial: serial, code: code, timeout: timeout, log: log,
		minBackoff: 5 * time.Second, maxBackoff: time.Minute,
		changed: make(chan struct{}),
	}
}

// linkState is what the link knows of the printer.
type linkState struct {
	Connected bool
	Status    status // zero while not connected
	Error     string // why the last connection failed or dropped
	// BusyReports counts the printer's reports of a busy state since the
	// link started, even those overwritten before Status showed them.
	BusyReports int64
}

// Known reports whether the printer has said what it is doing.
func (s linkState) Known() bool { return s.Connected && s.Status.GcodeState != "" }

// Busy reports whether the printer is printing (or about to).
func (s linkState) Busy() bool { return busyStates[s.Status.GcodeState] }

// state returns the printer's state and a channel closed when it changes.
func (l *printerLink) state() (linkState, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return linkState{Connected: l.p != nil, Status: l.st, Error: l.lastErr, BusyReports: l.busy}, l.changed
}

func (l *printerLink) set(f func()) {
	l.mu.Lock()
	f()
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

// run connects and stays connected until ctx ends.
func (l *printerLink) run(ctx context.Context) {
	backoff := l.minBackoff
	for ctx.Err() == nil {
		p, err := l.connect()
		if err != nil {
			l.log.Warn("プリンタに接続できません", "printer", l.name, "err", err, "retry_in", backoff)
			l.set(func() { l.lastErr = err.Error() })
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, l.maxBackoff)
			continue
		}
		backoff = l.minBackoff
		l.log.Info("プリンタに接続しました", "printer", l.name, "serial", p.serial)
		l.set(func() { l.p, l.st, l.lastErr = p, status{}, "" })
		err = l.follow(ctx, p)
		p.Close()
		l.set(func() {
			l.p, l.st = nil, status{}
			if err != nil {
				l.lastErr = err.Error()
			}
		})
		if ctx.Err() != nil {
			return
		}
		l.log.Warn("プリンタとの接続が切れました。つなぎ直します", "printer", l.name, "err", err)
		if !sleepCtx(ctx, backoff) {
			return
		}
	}
}

func (l *printerLink) connect() (*printer, error) {
	from := "設定で指定"
	if l.serial == "" {
		s, err := serialFromCert(l.host, mqttPort, l.timeout)
		if err != nil {
			return nil, err
		}
		l.serial = s
		from = "証明書から読み取り"
	}
	p, err := connectPrinter(l.host, mqttPort, l.serial, l.code, l.timeout)
	if err != nil {
		return nil, err
	}
	p.serialFrom = from
	return p, nil
}

// follow copies the printer's reports into the link until the connection
// drops or ctx ends.
func (l *printerLink) follow(ctx context.Context, p *printer) error {
	pushall := map[string]any{"pushing": map[string]any{"sequence_id": "0", "command": "pushall"}}
	if err := p.publish(pushall); err != nil {
		return err
	}
	check := time.NewTicker(time.Minute)
	defer check.Stop()
	asked := time.Now()
	counted := 0
	for {
		s, changed := p.snapshot()
		n := p.busyCount()
		l.set(func() {
			l.st = s
			l.busy += int64(n - counted)
		})
		counted = n
		select {
		case <-changed:
		case <-p.lost:
			return p.lostError()
		case <-ctx.Done():
			return nil
		case <-check.C:
			if !p.client.IsConnected() {
				return errors.New("プリンタとの接続が切れました")
			}
			// A report may have been lost; ask again now and then while
			// the state is unknown.
			if s.GcodeState == "" && time.Since(asked) > 30*time.Second {
				p.publish(pushall)
				asked = time.Now()
			}
		}
	}
}

// startPrint starts a print over the open connection.
func (l *printerLink) startPrint(j printJob, timeout time.Duration) error {
	l.mu.Lock()
	p := l.p
	l.mu.Unlock()
	if p == nil {
		return errors.New("プリンタに接続していません")
	}
	return p.startPrint(j, timeout)
}

// sleepCtx waits d and reports false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
