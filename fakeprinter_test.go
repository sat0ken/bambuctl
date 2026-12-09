package main

import (
	"archive/zip"
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

const (
	testSerial = "0309DA4A1234567"
	testCode   = "12345678"
)

// testCert makes a self-signed certificate named after the serial number,
// like the one a Bambu printer presents.
func testCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: testSerial},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// fakeFTPS is an implicit FTPS server with the behaviours the client must
// cope with.
type fakeFTPS struct {
	tlsConf *tls.Config
	ln      net.Listener

	requireReuse bool // reject a TLS data channel that did not resume the session, like vsFTPd
	brokenTLS    bool // drop a TLS data channel before the handshake, like some A1 firmwares
	reply426     bool // answer 426 after storing the whole file

	mu    sync.Mutex
	files map[string][]byte
	prots []string
}

func startFakeFTPS(t *testing.T, cert tls.Certificate) *fakeFTPS {
	t.Helper()
	s := &fakeFTPS{
		tlsConf: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12},
		files:   map[string][]byte{},
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", s.tlsConf)
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeFTPS) port() string {
	_, p, _ := net.SplitHostPort(s.ln.Addr().String())
	return p
}

func (s *fakeFTPS) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(f string, a ...any) { fmt.Fprintf(c, f+"\r\n", a...) }
	say("220-Welcome\r\n220 Bambu FTP")
	prot := "C"
	var pasv net.Listener
	defer func() {
		if pasv != nil {
			pasv.Close()
		}
	}()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch cmd {
		case "USER":
			say("331 Password required")
		case "PASS":
			if arg != testCode {
				say("530 Login incorrect.")
				continue
			}
			say("230 Login successful.")
		case "PBSZ":
			say("200 PBSZ=0")
		case "PROT":
			prot = arg
			s.mu.Lock()
			s.prots = append(s.prots, arg)
			s.mu.Unlock()
			say("200 PROT now %s", arg)
		case "TYPE":
			say("200 Switching to Binary mode.")
		case "PASV":
			pasv, _ = net.Listen("tcp", "127.0.0.1:0")
			p := pasv.Addr().(*net.TCPAddr).Port
			// Announce a wrong address: the client must use the control host.
			say("227 Entering Passive Mode (192,168,254,254,%d,%d).", p>>8, p&0xff)
		case "STOR":
			if pasv == nil {
				say("425 Use PASV first.")
				continue
			}
			d, err := pasv.Accept()
			if err != nil {
				return
			}
			say("150 Ok to send data.")
			var data net.Conn = d
			if prot == "P" {
				if s.brokenTLS {
					d.Close()
					continue // and never answer, like a hung firmware
				}
				tc := tls.Server(d, s.tlsConf)
				if err := tc.Handshake(); err != nil {
					d.Close()
					say("522 SSL connection failed")
					continue
				}
				if s.requireReuse && !tc.ConnectionState().DidResume {
					tc.Close()
					say("522 SSL connection failed: session reuse required")
					continue
				}
				data = tc
			}
			b, _ := io.ReadAll(data)
			data.Close()
			s.mu.Lock()
			s.files[arg] = b
			s.mu.Unlock()
			if s.reply426 {
				say("426 Failure reading network stream.")
			} else {
				say("226 Transfer complete.")
			}
		case "SIZE":
			s.mu.Lock()
			b, ok := s.files[arg]
			s.mu.Unlock()
			if !ok {
				say("550 Could not get file size.")
				continue
			}
			say("213 %d", len(b))
		case "QUIT":
			say("221 Goodbye.")
			return
		default:
			say("502 Command not implemented.")
		}
	}
}

func (s *fakeFTPS) protSeq(reset bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prots
	if reset {
		s.prots = nil
	}
	return p
}

func (s *fakeFTPS) file(name string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[name]
	return b, ok
}

// fakeBroker is the printer's MQTT side: it answers pushall with its state
// and project_file by starting the print, if the file was uploaded.
type fakeBroker struct {
	srv   *mochi.Server
	ln    *listeners.TCP
	ftps  *fakeFTPS
	state string

	// kickWrongSerial drops a client that publishes to another printer's
	// request topic; otherwise such requests are ignored silently.
	kickWrongSerial atomic.Bool

	// progress tracks the simulated print after a project_file, so a test
	// can wait until its reports stop before starting another print.
	progress sync.WaitGroup

	mu       sync.Mutex
	commands []map[string]any
	qos      []byte // QoS of every request received

	// For serve tests, set under mu. track makes the simulated print
	// change the state pushall reports, with the job's names; outcome is
	// its last state (FINISH by default); a print waits on hold, if set,
	// before ending; step is the time between reports.
	track    bool
	burst    bool // send the print's reports with no pause between them
	silent   bool // send only the last report, as if the others were missed
	outcome  string
	hold     chan struct{}
	step     time.Duration
	subtask  string
	taskID   string
	pushalls int
}

// set changes the fake's settings under its lock.
func (b *fakeBroker) set(f func(b *fakeBroker)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

// report publishes a report as the printer.
func (b *fakeBroker) report(v map[string]any) {
	p, _ := json.Marshal(map[string]any{"print": v})
	b.srv.Publish("device/"+testSerial+"/report", p, false, 0)
}

func startFakeBroker(t *testing.T, cert tls.Certificate, ftps *fakeFTPS, state string) *fakeBroker {
	t.Helper()
	srv := mochi.New(&mochi.Options{InlineClient: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	err := srv.AddHook(new(auth.Hook), &auth.Options{Ledger: &auth.Ledger{Auth: auth.AuthRules{
		{Username: "bblp", Password: testCode, Allow: true},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ln := listeners.NewTCP(listeners.Config{ID: "printer", Address: "127.0.0.1:0", TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}})
	if err := srv.AddListener(ln); err != nil {
		t.Fatal(err)
	}
	b := &fakeBroker{srv: srv, ln: ln, ftps: ftps, state: state}
	report := "device/" + testSerial + "/report"
	err = srv.Subscribe("device/"+testSerial+"/request", 1, func(_ *mochi.Client, _ packets.Subscription, pk packets.Packet) {
		b.mu.Lock()
		b.qos = append(b.qos, pk.FixedHeader.Qos)
		b.mu.Unlock()
		var msg map[string]map[string]any
		if json.Unmarshal(pk.Payload, &msg) != nil {
			return
		}
		pub := func(v any) {
			p, _ := json.Marshal(v)
			srv.Publish(report, p, false, 0)
		}
		if msg["pushing"]["command"] == "pushall" {
			b.mu.Lock()
			b.pushalls++
			r := map[string]any{"gcode_state": b.state, "sdcard": true, "mc_percent": 0, "nozzle_temper": 25.0}
			if b.track {
				r["subtask_name"], r["task_id"] = b.subtask, b.taskID
			}
			b.mu.Unlock()
			pub(map[string]any{"print": r})
			return
		}
		pr := msg["print"]
		if pr == nil {
			return
		}
		b.mu.Lock()
		b.commands = append(b.commands, pr)
		b.mu.Unlock()
		if pr["command"] != "project_file" {
			return
		}
		name := strings.TrimPrefix(fmt.Sprint(pr["url"]), "ftp://")
		if _, ok := ftps.file(name); !ok {
			pub(map[string]any{"print": map[string]any{"command": "project_file", "result": "failed", "reason": "file not found"}})
			return
		}
		pub(map[string]any{"print": map[string]any{"command": "project_file", "result": "success", "sequence_id": "20000"}})
		b.mu.Lock()
		track, outcome, hold, step, burst, silent := b.track, b.outcome, b.hold, b.step, b.burst, b.silent
		if track {
			b.subtask, b.taskID = fmt.Sprint(pr["subtask_name"]), fmt.Sprint(pr["task_id"])
		}
		b.mu.Unlock()
		if outcome == "" {
			outcome = "FINISH"
		}
		if step == 0 {
			step = 20 * time.Millisecond
		}
		b.progress.Add(1)
		go func() {
			defer b.progress.Done()
			for i, st := range []string{"PREPARE", "RUNNING", "RUNNING", outcome} {
				if i == 3 && hold != nil {
					<-hold
				}
				if silent && i < 3 {
					continue
				}
				if !burst || i == 0 {
					time.Sleep(step)
				}
				r := map[string]any{"gcode_state": st, "mc_percent": min(i*50, 100), "layer_num": min(i, 2), "total_layer_num": 2}
				if track {
					b.mu.Lock()
					b.state = st
					r["subtask_name"], r["task_id"] = b.subtask, b.taskID
					b.mu.Unlock()
				}
				pub(map[string]any{"print": r})
			}
		}()
	})
	if err != nil {
		t.Fatal(err)
	}
	err = srv.Subscribe("device/+/request", 2, func(_ *mochi.Client, _ packets.Subscription, pk packets.Packet) {
		if pk.TopicName == "device/"+testSerial+"/request" || !b.kickWrongSerial.Load() {
			return
		}
		if cl, ok := srv.Clients.Get(pk.Origin); ok {
			cl.Stop(errors.New("request for another device"))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(func() { srv.Close() })
	return b
}

func (b *fakeBroker) port() string {
	_, p, _ := net.SplitHostPort(b.ln.Address())
	return p
}

func (b *fakeBroker) sent() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.commands...)
}

// fakePrinter starts both services and points the tool at them.
func fakePrinter(t *testing.T, state string) (*fakeFTPS, *fakeBroker) {
	cert := testCert(t)
	ftps := startFakeFTPS(t, cert)
	broker := startFakeBroker(t, cert, ftps, state)
	oldF, oldM := ftpsPort, mqttPort
	ftpsPort, mqttPort = ftps.port(), broker.port()
	t.Cleanup(func() { ftpsPort, mqttPort = oldF, oldM })
	// Keep the FTP mode cache and config out of the real home directory.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	return ftps, broker
}

// writeSliced3MF writes a minimal sliced 3MF with the given plates.
func writeSliced3MF(t *testing.T, name string, plates ...int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("3D/3dmodel.model")
	io.WriteString(w, "<model/>")
	for _, p := range plates {
		// Stored, not deflated, so the file takes several 64 KiB chunks.
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("Metadata/plate_%d.gcode", p), Method: zip.Store})
		io.WriteString(w, strings.Repeat("G1 X10 Y10\n", 30000))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}
