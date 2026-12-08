package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConfigCommandWritesLoadableFile(t *testing.T) {
	fakePrinter(t, "IDLE") // config and cache dirs in a temp dir
	t.Setenv("BAMBU_STUDIO", "")
	if err := runConfig([]string{"-host", "192.168.1.50", "-code", "01234567"}); err != nil {
		t.Fatal(err)
	}
	path := defaultConfigPath()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "#") {
		t.Errorf("template has comments:\n%s", b)
	}
	if !strings.Contains(string(b), "timeout: 10m\n") {
		t.Errorf("timeout not shortened:\n%s", b)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}

	c, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultConfig()
	want.Host, want.AccessCode, want.path = "192.168.1.50", "01234567", path
	want.Slicer.Path = c.Slicer.Path // depends on this machine
	want.Slicer.Machine, want.Slicer.Process = a1miniMachine, a1miniProcess
	want.Slicer.Filaments = []string{a1miniFilament}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("read back %+v\nwant         %+v", c, want)
	}

	// No overwrite without -force.
	err = runConfig([]string{"-host", "10.0.0.1"})
	if err == nil || !strings.Contains(err.Error(), "-force") {
		t.Errorf("err = %v", err)
	}
	if c, _ := loadConfig(""); c.Host != "192.168.1.50" {
		t.Errorf("overwritten: host %q", c.Host)
	}
	if err := runConfig([]string{"-host", "10.0.0.1", "-force"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := loadConfig(""); c.Host != "10.0.0.1" || c.AccessCode != "" {
		t.Errorf("after -force: host %q code %q", c.Host, c.AccessCode)
	}
}

func TestConfigCommandOtherPathAndSlicer(t *testing.T) {
	fakePrinter(t, "IDLE")
	exe, _ := os.Executable()
	t.Setenv("BAMBU_STUDIO", exe) // stands in for a found Bambu Studio
	path := filepath.Join(t.TempDir(), "sub", "printer2.yaml")
	if err := runConfig([]string{"-config", path, "-serial", "0309da4a1234567"}); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Slicer.Path != exe || c.Serial != testSerial {
		t.Errorf("slicer.path %q serial %q", c.Slicer.Path, c.Serial)
	}
	if _, err := os.Stat(defaultConfigPath()); err == nil {
		t.Error("wrote the default file too")
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Minute:        "10m",
		90 * time.Second:        "1m30s",
		2 * time.Hour:           "2h",
		time.Hour + time.Minute: "1h1m",
		45 * time.Second:        "45s",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%v) = %q, want %q", d, got, want)
		}
		if p, err := time.ParseDuration(shortDuration(d)); err != nil || p != d {
			t.Errorf("%q does not parse back to %v", shortDuration(d), d)
		}
	}
}
