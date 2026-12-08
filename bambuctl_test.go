package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testUpload(t *testing.T, ftps *fakeFTPS, path string, modes ...dataMode) (dataMode, error) {
	t.Helper()
	return upload(path, filepath.Base(path), uploadOptions{
		Host: "127.0.0.1", Port: ftps.port(), AccessCode: testCode,
		Modes: modes, Timeout: 5 * time.Second,
	})
}

func checkUploaded(t *testing.T, ftps *fakeFTPS, path string) {
	t.Helper()
	want, _ := os.ReadFile(path)
	got, ok := ftps.file(filepath.Base(path))
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("uploaded %d bytes (present %v), want %d", len(got), ok, len(want))
	}
}

func TestUploadTLSReusesSession(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	ftps.requireReuse = true
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	mode, err := testUpload(t, ftps, path, dataTLS)
	if err != nil {
		t.Fatal(err)
	}
	if mode != dataTLS {
		t.Errorf("mode = %v", mode)
	}
	checkUploaded(t, ftps, path)
}

func TestUploadFallsBackToClear(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	ftps.brokenTLS = true
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	mode, err := testUpload(t, ftps, path, dataTLS, dataClear)
	if err != nil {
		t.Fatal(err)
	}
	if mode != dataClear {
		t.Errorf("mode = %v, want clear", mode)
	}
	if !reflect.DeepEqual(ftps.protSeq(false), []string{"P", "C"}) {
		t.Errorf("PROT sequence = %v", ftps.protSeq(false))
	}
	checkUploaded(t, ftps, path)
}

func TestUpload426WithIntactFile(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	ftps.reply426 = true
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	if _, err := testUpload(t, ftps, path, dataTLS); err != nil {
		t.Fatal(err)
	}
	checkUploaded(t, ftps, path)
}

func TestUploadWrongCodeDoesNotRetry(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	_, err := upload(path, "cube.gcode.3mf", uploadOptions{
		Host: "127.0.0.1", Port: ftps.port(), AccessCode: "wrong",
		Modes: []dataMode{dataTLS, dataClear}, Timeout: 5 * time.Second,
	})
	if !isAuthError(err) {
		t.Fatalf("err = %v, want auth error", err)
	}
	if strings.Contains(err.Error(), dataClear.String()) {
		t.Errorf("retried after an auth error: %v", err)
	}
}

func TestPrintEndToEnd(t *testing.T) {
	ftps, broker := fakePrinter(t, "FINISH")
	ftps.brokenTLS = true // like an A1 mini that needs the clear data channel
	path := writeSliced3MF(t, "benchy.gcode.3mf", 1, 2)
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	// Flags after the file name, no -serial: read from the certificate.
	err := runPrint([]string{"-host", "127.0.0.1", path, "-plate", "2", "-ams", "0,254", "-timelapse", "-wait"}, true)
	if err != nil {
		t.Fatal(err)
	}
	checkUploaded(t, ftps, path)
	if loadFTPMode("127.0.0.1") != dataClear {
		t.Error("working FTP mode was not remembered")
	}

	var cmd map[string]any
	for _, c := range broker.sent() {
		if c["command"] == "project_file" {
			cmd = c
		}
	}
	if cmd == nil {
		t.Fatalf("no project_file sent: %v", broker.sent())
	}
	want := map[string]any{
		"url":          "ftp://benchy.gcode.3mf",
		"file":         "benchy.gcode.3mf",
		"param":        "Metadata/plate_2.gcode",
		"subtask_name": "benchy",
		"use_ams":      true,
		"timelapse":    true,
		"ams_mapping":  []any{0.0, -1.0},
	}
	for k, v := range want {
		if !reflect.DeepEqual(cmd[k], v) {
			t.Errorf("%s = %#v, want %#v", k, cmd[k], v)
		}
	}

	// The tool remembered the clear channel: the next upload goes straight to it.
	ftps.protSeq(true)
	if err := runPrint([]string{"-host", "127.0.0.1", path}, false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ftps.protSeq(false), []string{"C"}) {
		t.Errorf("second upload PROT sequence = %v, want [C]", ftps.protSeq(false))
	}
}

func TestPrintRefusedWhileBusy(t *testing.T) {
	ftps, broker := fakePrinter(t, "RUNNING")
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	err := runPrint([]string{"-host", "127.0.0.1", "-serial", testSerial, path}, true)
	if err == nil || !strings.Contains(err.Error(), "使用中") {
		t.Fatalf("err = %v, want busy error", err)
	}
	if _, ok := ftps.file("cube.gcode.3mf"); ok {
		t.Error("file uploaded to a busy printer")
	}
	if len(broker.sent()) != 0 {
		t.Errorf("commands sent to a busy printer: %v", broker.sent())
	}
}

func TestStatusAndControl(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	t.Setenv("BAMBU_HOST", "127.0.0.1")
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	if err := runStatus(nil); err != nil {
		t.Fatal(err)
	}
	if err := runControl("pause", nil); err != nil {
		t.Fatal(err)
	}
	// The broker handles the publish asynchronously.
	for i := 0; i < 50 && len(broker.sent()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s := broker.sent(); len(s) != 1 || s[0]["command"] != "pause" {
		t.Errorf("sent %v", s)
	}
}

func TestCheckPlate(t *testing.T) {
	sliced := writeSliced3MF(t, "a.gcode.3mf", 1, 3)
	project := writeSliced3MF(t, "project.3mf")
	for _, tc := range []struct {
		path  string
		plate int
		want  string
	}{
		{sliced, 1, ""},
		{sliced, 3, ""},
		{sliced, 2, "[1 3]"},
		{project, 1, "スライス済みのG-codeがありません"},
		{"model.stl", 1, ".3mf ではありません"},
	} {
		err := checkPlate(tc.path, tc.plate)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("checkPlate(%s, %d) = %v, want %q", filepath.Base(tc.path), tc.plate, err, tc.want)
		}
	}
}

func TestCommandWithoutAMS(t *testing.T) {
	c := printJob{FileName: "x.3mf", Plate: 1, BedLevel: "off", FlowCali: "auto"}.command("7")["print"].(map[string]any)
	if c["use_ams"] != false || c["ams_mapping"] != nil {
		t.Errorf("use_ams=%v ams_mapping=%v", c["use_ams"], c["ams_mapping"])
	}
	if c["auto_bed_leveling"] != 0 || c["bed_leveling"] != false || c["extrude_cali_flag"] != 2 {
		t.Errorf("calibration flags: %v %v %v", c["auto_bed_leveling"], c["bed_leveling"], c["extrude_cali_flag"])
	}
	if c["task_id"] != "7" || c["subtask_name"] != "x" {
		t.Errorf("task_id=%v subtask_name=%v", c["task_id"], c["subtask_name"])
	}
}

func TestParseAMS(t *testing.T) {
	m, err := parseAMS("0, 3,-1,254")
	if err != nil || !reflect.DeepEqual(m, amsList{0, 3, -1, 254}) {
		t.Errorf("parseAMS = %v, %v", m, err)
	}
	for _, bad := range []string{"x", "16", "-2", "0,,1"} {
		if _, err := parseAMS(bad); err == nil {
			t.Errorf("parseAMS(%q) accepted", bad)
		}
	}
}

func TestParseInterspersed(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	plate := fs.Int("plate", 1, "")
	wait := fs.Bool("wait", false, "")
	pos, err := parse(fs, []string{"a.3mf", "-plate", "2", "-wait", "--", "-b.3mf"})
	if err != nil {
		t.Fatal(err)
	}
	if *plate != 2 || !*wait || !reflect.DeepEqual(pos, []string{"a.3mf", "-b.3mf"}) {
		t.Errorf("plate=%d wait=%v pos=%v", *plate, *wait, pos)
	}
	if _, err := parse(fs, []string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: %v", err)
	}
}

func TestUploadUnreachableDoesNotRetry(t *testing.T) {
	path := writeSliced3MF(t, "cube.gcode.3mf", 1)
	_, err := upload(path, "cube.gcode.3mf", uploadOptions{
		Host: "127.0.0.1", Port: "1", AccessCode: testCode,
		Modes: []dataMode{dataTLS, dataClear}, Timeout: 2 * time.Second,
	})
	if err == nil || strings.Contains(err.Error(), dataClear.String()) {
		t.Errorf("err = %v, want one failed attempt", err)
	}
}

func TestRequestsUseQoS0(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	t.Setenv("BAMBU_HOST", "127.0.0.1")
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	if err := runStatus(nil); err != nil {
		t.Fatal(err)
	}
	broker.mu.Lock()
	defer broker.mu.Unlock()
	if len(broker.qos) == 0 {
		t.Fatal("no request reached the broker")
	}
	for _, q := range broker.qos {
		if q != 0 {
			t.Errorf("request sent with QoS %d, want 0", q)
		}
	}
}

func TestStatusWrongSerialSilent(t *testing.T) {
	fakePrinter(t, "IDLE")
	t.Setenv("BAMBU_HOST", "127.0.0.1")
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	err := runStatus([]string{"-serial", "01P00A000000000", "-timeout", "2s"})
	if err == nil {
		t.Fatal("status succeeded with a wrong serial")
	}
	for _, want := range []string{"何も届きません", "01P00A000000000", "設定で指定", "開発者モード", "-v"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestStatusWrongSerialKicked(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	broker.kickWrongSerial.Store(true)
	t.Setenv("BAMBU_HOST", "127.0.0.1")
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	err := runStatus([]string{"-serial", "01P00A000000000", "-timeout", "5s"})
	if err == nil || !strings.Contains(err.Error(), "接続を切られました") || !strings.Contains(err.Error(), "01P00A000000000") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerboseShowsSteps(t *testing.T) {
	fakePrinter(t, "IDLE")
	t.Setenv("BAMBU_HOST", "127.0.0.1")
	t.Setenv("BAMBU_ACCESS_CODE", testCode)
	t.Cleanup(func() { verbose = false })
	out := captureLive(t)
	err := runStatus([]string{"-v"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"証明書: subject=\"CN=" + testSerial, "シリアル番号: " + testSerial + "(証明書から読み取り)", "購読の結果", "送信 device/" + testSerial + "/request", "受信 device/" + testSerial + "/report", "gcode_state=IDLE"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("-v output lacks %q:\n%s", want, out)
		}
	}
}

// captureLive sends what the tool prints to stderr into a buffer, as if
// stderr were not a terminal.
func captureLive(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	saved := live
	live = &liveLine{w: &buf, width: func() int { return 80 }}
	t.Cleanup(func() { live = saved })
	return &buf
}
