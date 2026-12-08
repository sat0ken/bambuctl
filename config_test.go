package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, path, body string) string {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "bambuctl.yaml")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func lastProjectFile(t *testing.T, b *fakeBroker) map[string]any {
	t.Helper()
	var cmd map[string]any
	for _, c := range b.sent() {
		if c["command"] == "project_file" {
			cmd = c
		}
	}
	if cmd == nil {
		t.Fatalf("no project_file sent: %v", b.sent())
	}
	return cmd
}

func TestLoadConfig(t *testing.T) {
	path := writeConfig(t, "", `
host: 192.168.1.50
access_code: 01234567   # unquoted, leading zero must survive
print:
  plate: 3
  ams: [0, 2, 254]
  bed_level: off
  vibration_cali: false
  wait: true
`)
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "192.168.1.50" || c.AccessCode != "01234567" {
		t.Errorf("host=%q access_code=%q", c.Host, c.AccessCode)
	}
	want := printConfig{Plate: 3, AMS: amsList{0, 2, 254}, BedLevel: "off", FlowCali: "auto", VibrationCali: false, Wait: true, FTPData: "auto"}
	if !reflect.DeepEqual(c.Print, want) {
		t.Errorf("print = %+v\nwant    %+v", c.Print, want)
	}
}

func TestLoadConfigAMSAsText(t *testing.T) {
	for body, want := range map[string]amsList{
		"print:\n  ams: 0,2\n":   {0, 2},
		"print:\n  ams: none\n":  nil,
		"print:\n  ams: \"1\"\n": {1},
	} {
		c, err := loadConfig(writeConfig(t, "", body))
		if err != nil || !reflect.DeepEqual(c.Print.AMS, want) {
			t.Errorf("%q: ams=%v err=%v, want %v", body, c.Print.AMS, err, want)
		}
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for body, want := range map[string]string{
		"hots: 1.2.3.4\n":          "hots",
		"print:\n  amss: [0]\n":    "amss",
		"print:\n  ams: [0, 99]\n": "99",
		"print:\n  plate: first\n": "first",
		"print:\n  ams: [a]\n":     "a",
		"host: [\n":                "設定ファイル",
	} {
		_, err := loadConfig(writeConfig(t, "", body))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want mention of %q", body, err, want)
		}
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing -config file was accepted")
	}
}

func TestDefaultConfigOptional(t *testing.T) {
	fakePrinter(t, "IDLE") // points the config directory at a temp dir
	c, err := loadConfig("")
	if err != nil || !reflect.DeepEqual(c.Print, defaultConfig().Print) {
		t.Errorf("print=%+v err=%v", c.Print, err)
	}
}

func TestConfigFromArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"a.3mf", "-config", "x.yaml"}, "x.yaml"},
		{[]string{"--config=y.yaml", "a.3mf"}, "y.yaml"},
		{[]string{"a.3mf", "-plate", "2"}, ""},
		{[]string{"--", "-config", "z.yaml"}, ""},
	} {
		if got := configFromArgs(tc.args); got != tc.want {
			t.Errorf("configFromArgs(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestPrintWithConfig(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	// The default location: $XDG_CONFIG_HOME/bambuctl/config.yaml.
	writeConfig(t, defaultConfigPath(), `
host: 127.0.0.1
access_code: "`+testCode+`"
print:
  plate: 2
  ams: [1, 3]
  bed_level: "on"
  timelapse: true
`)
	path := writeSliced3MF(t, "box.gcode.3mf", 1, 2)
	if err := runPrint([]string{path}, true); err != nil {
		t.Fatal(err)
	}
	cmd := lastProjectFile(t, broker)
	for k, v := range map[string]any{
		"param":        "Metadata/plate_2.gcode",
		"ams_mapping":  []any{1.0, 3.0},
		"use_ams":      true,
		"bed_leveling": true,
		"timelapse":    true,
	} {
		if !reflect.DeepEqual(cmd[k], v) {
			t.Errorf("from config: %s = %#v, want %#v", k, cmd[k], v)
		}
	}

	// Flags win over the config file. Let the first simulated print finish
	// first: its reports would otherwise read as the second one starting.
	broker.progress.Wait()
	if err := runPrint([]string{path, "-plate", "1", "-ams", "none", "-timelapse=false"}, true); err != nil {
		t.Fatal(err)
	}
	cmd = lastProjectFile(t, broker)
	for k, v := range map[string]any{
		"param":     "Metadata/plate_1.gcode",
		"use_ams":   false,
		"timelapse": false,
	} {
		if !reflect.DeepEqual(cmd[k], v) {
			t.Errorf("flag override: %s = %#v, want %#v", k, cmd[k], v)
		}
	}
	if _, ok := cmd["ams_mapping"]; ok {
		t.Errorf("-ams none still sent ams_mapping %v", cmd["ams_mapping"])
	}
}

func TestPrintWithExplicitConfig(t *testing.T) {
	_, broker := fakePrinter(t, "IDLE")
	cfg := writeConfig(t, "", "host: 127.0.0.1\naccess_code: \""+testCode+"\"\nprint:\n  plate: 2\n")
	path := writeSliced3MF(t, "box.gcode.3mf", 1, 2)
	if err := runPrint([]string{"-config", cfg, path}, true); err != nil {
		t.Fatal(err)
	}
	if got := lastProjectFile(t, broker)["param"]; got != "Metadata/plate_2.gcode" {
		t.Errorf("param = %v", got)
	}
	// A bad value in the file is reported with its YAML name.
	bad := writeConfig(t, "", "host: 127.0.0.1\naccess_code: x\nprint:\n  bed_level: sometimes\n")
	err := runPrint([]string{"-config", bad, path}, true)
	if err == nil || !strings.Contains(err.Error(), "bed_level") {
		t.Errorf("err = %v, want mention of bed_level", err)
	}
}
