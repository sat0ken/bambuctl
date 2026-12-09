package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// config is the YAML configuration file. The print section supplies the
// defaults of the print command's flags; a flag given on the command line
// wins over it.
type config struct {
	Host       string `yaml:"host"`
	Serial     string `yaml:"serial"`
	AccessCode string `yaml:"access_code"`
	// PrinterModel guards against printing a file set up for another
	// printer. Empty disables the check.
	PrinterModel string      `yaml:"printer_model"`
	Print        printConfig `yaml:"print"`
	Slicer       sliceConfig `yaml:"slicer"`
	Serve        serveConfig `yaml:"serve,omitempty"`

	path string // where it was read from, for messages
}

type printConfig struct {
	Plate         int     `yaml:"plate"`
	AMS           amsList `yaml:"ams"`
	BedLevel      string  `yaml:"bed_level"`
	FlowCali      string  `yaml:"flow_cali"`
	VibrationCali bool    `yaml:"vibration_cali"`
	Timelapse     bool    `yaml:"timelapse"`
	Wait          bool    `yaml:"wait"`
	FTPData       string  `yaml:"ftp_data"`
}

func defaultConfig() config {
	return config{
		PrinterModel: "Bambu Lab A1 mini",
		Print: printConfig{
			Plate:         1,
			BedLevel:      "auto",
			FlowCali:      "auto",
			VibrationCali: true,
			FTPData:       "auto",
		},
		Slicer: sliceConfig{Timeout: 10 * time.Minute},
	}
}

// amsList is a tray per filament. In YAML it is a list ([0, 2]) or the same
// text the -ams flag takes ("0,2", "none").
type amsList []int

func (a *amsList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.SequenceNode {
		var l []int
		if err := n.Decode(&l); err != nil {
			return err
		}
		if err := checkAMS(l); err != nil {
			return err
		}
		if len(l) == 0 {
			l = nil // [] means no AMS, the same as leaving it out
		}
		*a = l
		return nil
	}
	l, err := parseAMS(n.Value)
	*a = l
	return err
}

func (a amsList) String() string {
	if len(a) == 0 {
		return ""
	}
	s := make([]string, len(a))
	for i, t := range a {
		s[i] = strconv.Itoa(t)
	}
	return strings.Join(s, ",")
}

// parseAMS parses the -ams text: tray numbers separated by commas. Empty or
// "none" means no AMS.
func parseAMS(s string) (amsList, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "none") {
		return nil, nil
	}
	var m amsList
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("AMSの割り当て %q が不正です: 数字をカンマで区切ってください", part)
		}
		m = append(m, n)
	}
	return m, checkAMS(m)
}

func checkAMS(m []int) error {
	for _, n := range m {
		if n < -1 || (n > 15 && n != 254) {
			return fmt.Errorf("AMSの割り当て %d が不正です(0〜3: AMS liteのスロット、-1: 使わない、254: 外部スプール)", n)
		}
	}
	return nil
}

func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "bambuctl.yaml"
	}
	return filepath.Join(dir, "bambuctl", "config.yaml")
}

// configFromArgs finds -config FILE among the arguments. Flags are parsed
// after the config is read, because the config supplies their defaults.
func configFromArgs(args []string) string {
	for i, a := range args {
		if a == "--" {
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "config" {
			continue
		}
		if hasVal {
			return val
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// loadConfig reads path, or the default file when path is empty. A missing
// default file is not an error; a missing file named with -config is.
func loadConfig(path string) (config, error) {
	c := defaultConfig()
	explicit := path != ""
	if !explicit {
		path = defaultConfigPath()
	}
	c.path = path
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		// The tool used to be called bambuprint.
		old := filepath.Join(filepath.Dir(filepath.Dir(path)), "bambuprint", "config.yaml")
		if b, err = os.ReadFile(old); err != nil {
			return c, nil
		}
		logf("注意: 古い場所の設定ファイル %s を読みました。%s へ移してください", old, path)
		path, c.path = old, old
	}
	if err != nil {
		return c, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)                                             // report misspelt keys instead of ignoring them
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) { // io.EOF: empty file
		return c, fmt.Errorf("設定ファイル %s を読めません: %w", path, err)
	}
	return c, nil
}
