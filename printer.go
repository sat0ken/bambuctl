package main

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// The printer runs an MQTT broker on port 8883 (TLS, user "bblp", password =
// access code). It publishes its state on device/<serial>/report and takes
// commands on device/<serial>/request. Third-party control needs LAN Only
// Mode and Developer Mode switched on at the printer.

var mqttPort = "8883"

// busyStates are gcode_state values in which a new print must not be sent:
// the printer refuses with "device is busy", and an A1 mini has been seen to
// cancel the running job when that happens.
var busyStates = map[string]bool{"PREPARE": true, "SLICING": true, "RUNNING": true, "PAUSE": true}

var serialRe = regexp.MustCompile(`^[0-9A-Z]{8,20}$`)

// serialFromCert reads the printer's serial number from the common name of
// the certificate its MQTT broker presents.
func serialFromCert(host, port string, timeout time.Duration) (string, error) {
	d := &net.Dialer{Timeout: timeout}
	c, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort(host, port), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return "", fmt.Errorf("MQTT(%s)に接続できません: %w", port, err)
	}
	defer c.Close()
	certs := c.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("プリンタが証明書を返しませんでした")
	}
	cn := strings.TrimSpace(certs[0].Subject.CommonName)
	debugf("証明書: subject=%q issuer=%q", certs[0].Subject.String(), certs[0].Issuer.String())
	if !serialRe.MatchString(cn) {
		return "", fmt.Errorf("証明書の名前 %q はシリアル番号に見えません", cn)
	}
	return cn, nil
}

// status is the subset of the printer's report this tool shows.
type status struct {
	GcodeState   string
	Percent      int
	RemainingMin int
	Layer        int
	TotalLayers  int
	SubtaskName  string
	TaskID       string
	PrintError   int
	NozzleTemp   float64
	BedTemp      float64
	SDCard       *bool
	Trays        []tray // AMS slots, then the external spool
}

// tray is a filament slot: an AMS slot (ID ams*4+slot) or the external
// spool (ID 254).
type tray struct {
	ID    int
	Type  string // PLA, PETG, ... "" when empty
	Color string // RRGGBB
}

// trays reads the AMS and external spool of a report:
// "ams": {"ams": [{"id": "0", "tray": [{"id": "0", "tray_type": "PLA", "tray_color": "FFFFFFFF"}]}]}
// "vt_tray": {"id": "254", "tray_type": "PLA", "tray_color": "000000FF"}
func trays(f map[string]any) []tray {
	var ts []tray
	read := func(id int, t map[string]any) {
		color := str(t["tray_color"])
		if len(color) >= 6 {
			color = color[:6]
		}
		ts = append(ts, tray{ID: id, Type: str(t["tray_type"]), Color: color})
	}
	if ams, ok := f["ams"].(map[string]any); ok {
		units, _ := ams["ams"].([]any)
		for _, u := range units {
			unit, _ := u.(map[string]any)
			n := num(unit["id"])
			slots, _ := unit["tray"].([]any)
			for _, sl := range slots {
				if t, ok := sl.(map[string]any); ok {
					read(n*4+num(t["id"]), t)
				}
			}
		}
	}
	if vt, ok := f["vt_tray"].(map[string]any); ok {
		read(254, vt)
	}
	return ts
}

// startReply is the printer's answer to a project_file command.
type startReply struct {
	Result string
	Reason string
}

type printer struct {
	client mqtt.Client
	serial string

	mu      sync.Mutex
	fields  map[string]any // merged "print" fields; A1/P1 send deltas
	changed chan struct{}  // closed and replaced on every report
	replies chan startReply
	reports int // messages received on the report topic
	// busyReports counts reports of a busy state. Reports can follow
	// each other faster than fields is read, so a short PREPARE or
	// RUNNING may never be seen there; it is counted here.
	busyReports int

	// serialFrom says where the serial number came from, for messages.
	serialFrom string

	lostOnce sync.Once
	lost     chan struct{} // closed when the broker drops the connection
	lostErr  error
}

func connectPrinter(host, port, serial, accessCode string, timeout time.Duration) (*printer, error) {
	p := &printer{
		serial:  serial,
		fields:  map[string]any{},
		changed: make(chan struct{}),
		replies: make(chan startReply, 4),
		lost:    make(chan struct{}),
	}
	id := make([]byte, 4)
	rand.Read(id)
	broker := "ssl://" + net.JoinHostPort(host, port)
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID("bambuctl-" + hex.EncodeToString(id)).
		SetUsername("bblp").
		SetPassword(accessCode).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: true}).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectRetry(false).
		SetKeepAlive(30 * time.Second).
		SetConnectTimeout(timeout).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			debugf("MQTT: 接続が切れました: %v", err)
			p.lostOnce.Do(func() {
				p.lostErr = err
				close(p.lost)
			})
		})
	p.client = mqtt.NewClient(opts)
	debugf("MQTT: %s に接続します(ユーザー bblp)", broker)
	if err := wait(p.client.Connect(), timeout); err != nil {
		return nil, fmt.Errorf("MQTTに接続できません(アクセスコード、LANモード、開発者モードを確認してください): %w", err)
	}
	debugf("MQTT: 接続しました。%s を購読します", p.reportTopic())
	tok := p.client.Subscribe(p.reportTopic(), 0, p.onReport)
	if err := wait(tok, timeout); err != nil {
		p.client.Disconnect(0)
		return nil, fmt.Errorf("MQTTの購読に失敗: %w", err)
	}
	if st, ok := tok.(*mqtt.SubscribeToken); ok {
		for topic, code := range st.Result() {
			debugf("MQTT: 購読の結果 %s: 0x%02x", topic, code)
			if code == 0x80 {
				p.client.Disconnect(0)
				return nil, fmt.Errorf("プリンタが %s の購読を拒否しました。シリアル番号 %s が正しいか確認してください", topic, serial)
			}
		}
	}
	return p, nil
}

func wait(t mqtt.Token, timeout time.Duration) error {
	if !t.WaitTimeout(timeout) {
		return errors.New("タイムアウト")
	}
	return t.Error()
}

func (p *printer) reportTopic() string  { return "device/" + p.serial + "/report" }
func (p *printer) requestTopic() string { return "device/" + p.serial + "/request" }

func (p *printer) Close() { p.client.Disconnect(250) }

func (p *printer) onReport(_ mqtt.Client, m mqtt.Message) {
	p.mu.Lock()
	p.reports++
	p.mu.Unlock()
	var msg struct {
		Print map[string]any `json:"print"`
	}
	if err := json.Unmarshal(m.Payload(), &msg); err != nil || msg.Print == nil {
		debugf("MQTT: 受信 %s %dバイト(printなし): %s", m.Topic(), len(m.Payload()), truncate(string(m.Payload()), 300))
		return
	}
	if verbose {
		keys := make([]string, 0, len(msg.Print))
		for k := range msg.Print {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		debugf("MQTT: 受信 %s %dバイト command=%v gcode_state=%v result=%v reason=%v キー=%v",
			m.Topic(), len(m.Payload()), msg.Print["command"], msg.Print["gcode_state"], msg.Print["result"], msg.Print["reason"], keys)
	}
	if msg.Print["command"] == "project_file" {
		if r, ok := msg.Print["result"]; ok {
			reply := startReply{Result: fmt.Sprint(r)}
			if reason, ok := msg.Print["reason"]; ok {
				reply.Reason = fmt.Sprint(reason)
			}
			select {
			case p.replies <- reply:
			default:
			}
		}
		return
	}
	p.mu.Lock()
	for k, v := range msg.Print {
		p.fields[k] = v
	}
	if gs, _ := msg.Print["gcode_state"].(string); busyStates[gs] {
		p.busyReports++
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

// busyCount returns how many reports of a busy state have come.
func (p *printer) busyCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busyReports
}

// snapshot returns the current status and a channel closed on the next report.
func (p *printer) snapshot() (status, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.fields
	s := status{
		GcodeState:   str(f["gcode_state"]),
		Percent:      num(f["mc_percent"]),
		RemainingMin: num(f["mc_remaining_time"]),
		Layer:        num(f["layer_num"]),
		TotalLayers:  num(f["total_layer_num"]),
		SubtaskName:  str(f["subtask_name"]),
		TaskID:       idString(f["task_id"]),
		PrintError:   num(f["print_error"]),
		NozzleTemp:   flt(f["nozzle_temper"]),
		BedTemp:      flt(f["bed_temper"]),
	}
	s.Trays = trays(f)
	if b, ok := f["sdcard"].(bool); ok {
		s.SDCard = &b
	}
	return s, p.changed
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func flt(v any) float64 {
	switch v := v.(type) {
	case float64:
		return v
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	return 0
}

func num(v any) int { return int(flt(v)) }

// idString reads an id the printer may send as a string or a number.
func idString(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	}
	return ""
}

// publish sends a request. It uses QoS 0, as Home Assistant's Bambu Lab
// integration does: whether the printer acted on it shows in its reports,
// and some firmwares have been seen not to acknowledge QoS 1 requests.
func (p *printer) publish(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	debugf("MQTT: 送信 %s: %s", p.requestTopic(), truncate(string(b), 300))
	if err := wait(p.client.Publish(p.requestTopic(), 0, false, b), 10*time.Second); err != nil {
		return fmt.Errorf("プリンタへ要求を送れません: %w", err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// lostError explains a dropped connection.
func (p *printer) lostError() error {
	return fmt.Errorf("プリンタに接続を切られました(%v)。シリアル番号 %s(%s)が違うと切られることがあります。プリンタの画面のシリアル番号と比べてください", p.lostErr, p.serial, p.serialFrom)
}

// silentError explains why no report came.
func (p *printer) silentError(waited time.Duration) error {
	p.mu.Lock()
	n := p.reports
	p.mu.Unlock()
	if n > 0 {
		return fmt.Errorf("プリンタから%d件届きましたが、状態(gcode_state)が含まれていません。-v を付けて実行し、内容を確認してください", n)
	}
	return fmt.Errorf("プリンタから何も届きません(%.0f秒待ちました)。次を確認してください:\n"+
		"  1. シリアル番号 %s(%s)が、プリンタの画面(設定 → デバイス)の表示と同じか\n"+
		"  2. プリンタで LAN Only Mode と開発者モードがオンになっているか\n"+
		"-v を付けて実行すると、通信の詳細を表示します", waited.Seconds(), p.serial, p.serialFrom)
}

// requestStatus asks the printer for a full report and waits until it has
// told us its gcode_state. The request is repeated now and then in case one
// is lost.
func (p *printer) requestStatus(timeout time.Duration) (status, error) {
	pushall := map[string]any{"pushing": map[string]any{"sequence_id": "0", "command": "pushall"}}
	if err := p.publish(pushall); err != nil {
		return status{}, err
	}
	began := time.Now()
	deadline := time.After(timeout)
	resend := time.NewTicker(5 * time.Second)
	defer resend.Stop()
	for {
		s, changed := p.snapshot()
		if s.GcodeState != "" {
			return s, nil
		}
		select {
		case <-changed:
		case <-p.lost:
			return s, p.lostError()
		case <-resend.C:
			if err := p.publish(pushall); err != nil {
				return s, err
			}
		case <-deadline:
			return s, p.silentError(time.Since(began))
		}
	}
}

// simpleCommand sends a print command without parameters (stop, pause, resume).
func (p *printer) simpleCommand(command string) error {
	return p.publish(map[string]any{"print": map[string]any{"sequence_id": "0", "command": command}})
}

// printJob describes a project_file command.
type printJob struct {
	FileName      string // name on the SD card root
	Plate         int
	Timelapse     bool
	BedLevel      string // off, on, auto
	FlowCali      string // off, on, auto
	VibrationCali bool
	LayerInspect  bool
	AMSMapping    []int  // tray per filament (ams*4+slot, -1 none, 254 external); nil: no AMS
	TaskID        string // positive 31-bit number; empty: a fresh one
}

func tristate(s string) int {
	switch s {
	case "off":
		return 0
	case "on":
		return 1
	}
	return 2
}

func subtaskName(file string) string {
	for _, ext := range []string{".gcode.3mf", ".3mf", ".gcode", ".stl", ".obj", ".step", ".stp"} {
		if strings.HasSuffix(strings.ToLower(file), ext) {
			return file[:len(file)-len(ext)]
		}
	}
	return file
}

// command builds the MQTT payload. id identifies the job to the printer.
func (j printJob) command(id string) map[string]any {
	c := map[string]any{
		"sequence_id":              "20000",
		"command":                  "project_file",
		"param":                    fmt.Sprintf("Metadata/plate_%d.gcode", j.Plate),
		"url":                      "ftp://" + j.FileName,
		"file":                     j.FileName,
		"md5":                      "",
		"bed_type":                 "auto",
		"timelapse":                j.Timelapse,
		"bed_leveling":             j.BedLevel == "on",
		"auto_bed_leveling":        tristate(j.BedLevel),
		"flow_cali":                j.FlowCali == "on",
		"extrude_cali_flag":        tristate(j.FlowCali),
		"extrude_cali_manual_mode": 0,
		"vibration_cali":           j.VibrationCali,
		"layer_inspect":            j.LayerInspect,
		"nozzle_offset_cali":       0,
		"use_ams":                  false,
		"subtask_name":             subtaskName(j.FileName),
		"profile_id":               "0",
		"project_id":               id,
		"subtask_id":               id,
		"task_id":                  id,
	}
	if j.AMSMapping != nil {
		flat := make([]int, len(j.AMSMapping))
		detail := make([]map[string]int, len(j.AMSMapping))
		useAMS := false
		for i, t := range j.AMSMapping {
			switch {
			case t < 0:
				flat[i] = -1
				detail[i] = map[string]int{"ams_id": 255, "slot_id": 255}
			case t >= 254:
				flat[i] = -1
				detail[i] = map[string]int{"ams_id": 255, "slot_id": 0}
			default:
				flat[i] = t
				detail[i] = map[string]int{"ams_id": t / 4, "slot_id": t % 4}
				useAMS = true
			}
		}
		c["ams_mapping"] = flat
		c["ams_mapping2"] = detail
		c["use_ams"] = useAMS
	}
	return map[string]any{"print": c}
}

// jobID returns a fresh positive 31-bit id.
func jobID() string {
	return strconv.FormatInt(time.Now().UnixMilli()%2147483647+1, 10)
}

// errPrintRefused is the printer saying no to a print.
var errPrintRefused = errors.New("プリンタが印刷を拒否しました")

// startPrint sends the job and waits until the printer accepts it, refuses
// it, or starts preparing.
func (p *printer) startPrint(j printJob, timeout time.Duration) error {
	id := j.TaskID
	if id == "" {
		id = jobID()
	}
	if err := p.publish(j.command(id)); err != nil {
		return fmt.Errorf("印刷コマンドを送れません: %w", err)
	}
	deadline := time.After(timeout)
	for {
		s, changed := p.snapshot()
		if busyStates[s.GcodeState] && s.GcodeState != "PAUSE" {
			return nil
		}
		select {
		case r := <-p.replies:
			if strings.EqualFold(r.Result, "success") {
				return nil
			}
			return fmt.Errorf("%w: result=%s reason=%s", errPrintRefused, r.Result, r.Reason)
		case <-changed:
		case <-p.lost:
			return p.lostError()
		case <-deadline:
			return errors.New("印刷開始の応答が届きません。プリンタの画面を確認してください")
		}
	}
}
