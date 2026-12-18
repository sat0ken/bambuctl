//go:build serve

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"go.yaml.in/yaml/v3"
)

// manifestName is the file in a watched folder that says what to print.
const manifestName = "bambu.yaml"

// manifest is a bambu.yaml.
type manifest struct {
	Version  int          `yaml:"version"`
	Defaults printOptions `yaml:"defaults"`
	Prints   []printEntry `yaml:"prints"`
}

// printOptions are the settings a bambu.yaml may give; nil means not given.
type printOptions struct {
	AMS           *amsList  `yaml:"ams"`
	BedLevel      *string   `yaml:"bed_level"`
	FlowCali      *string   `yaml:"flow_cali"`
	VibrationCali *bool     `yaml:"vibration_cali"`
	Timelapse     *bool     `yaml:"timelapse"`
	Machine       *string   `yaml:"machine"`
	Process       *string   `yaml:"process"`
	Filaments     *[]string `yaml:"filaments"`
	BedType       *string   `yaml:"bed_type"`
}

type printEntry struct {
	File         string `yaml:"file"`
	Plates       []int  `yaml:"plates"`
	printOptions `yaml:",inline"`
}

// jobOptions are a job's settings, fixed when it is queued so a later
// change to bambu.yaml or the config file does not change it.
type jobOptions struct {
	AMS           []int    `json:"ams,omitempty"`
	BedLevel      string   `json:"bed_level"`
	FlowCali      string   `json:"flow_cali"`
	VibrationCali bool     `json:"vibration_cali"`
	Timelapse     bool     `json:"timelapse"`
	Machine       string   `json:"machine,omitempty"`
	Process       string   `json:"process,omitempty"`
	Filaments     []string `json:"filaments,omitempty"`
	BedType       string   `json:"bed_type,omitempty"`
}

func (o jobOptions) encode() string {
	b, _ := json.Marshal(o)
	return string(b)
}

func decodeJobOptions(s string) (jobOptions, error) {
	var o jobOptions
	err := json.Unmarshal([]byte(s), &o)
	return o, err
}

// parseManifest reads a bambu.yaml, refusing unknown keys as the config
// file does, so a misspelt setting is not silently ignored.
func parseManifest(b []byte) (*manifest, error) {
	var m manifest
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s が空です", manifestName)
		}
		return nil, fmt.Errorf("%s を読めません: %w", manifestName, err)
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("%s の version は 1 です(%d)", manifestName, m.Version)
	}
	if len(m.Prints) == 0 {
		return nil, fmt.Errorf("%s の prints が空です", manifestName)
	}
	if err := m.Defaults.check("defaults"); err != nil {
		return nil, err
	}
	for i := range m.Prints {
		e := &m.Prints[i]
		where := fmt.Sprintf("prints[%d]", i)
		if e.File == "" {
			return nil, fmt.Errorf("%s: %s.file がありません", manifestName, where)
		}
		if err := checkPattern(e.File); err != nil {
			return nil, fmt.Errorf("%s: %s.file: %w", manifestName, where, err)
		}
		if len(e.Plates) == 0 {
			e.Plates = []int{1}
		}
		for _, p := range e.Plates {
			if p < 1 {
				return nil, fmt.Errorf("%s: %s.plates のプレート番号は 1 以上です: %d", manifestName, where, p)
			}
		}
		if shapeOnly(e.File) && (len(e.Plates) != 1 || e.Plates[0] != 1) {
			return nil, fmt.Errorf("%s: %s は形状だけのファイルなので、plates は [1] だけです", manifestName, where)
		}
		if err := e.check(where); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

func checkPattern(p string) error {
	if strings.Contains(p, "**") {
		return errors.New("** は使えません")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return errors.New("このファイルのあるフォルダからの相対パスで書いてください")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." || part == "" {
			return errors.New(". や .. や空の部分は使えません")
		}
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("パターン %q が不正です", p)
	}
	return nil
}

// shapeOnly reports whether a file name is a mesh without plates.
func shapeOnly(name string) bool {
	return isModelFile(name) && !strings.HasSuffix(strings.ToLower(name), ".3mf")
}

func (o printOptions) check(where string) error {
	for _, v := range []struct {
		name string
		val  *string
	}{{"bed_level", o.BedLevel}, {"flow_cali", o.FlowCali}} {
		if v.val != nil && *v.val != "auto" && *v.val != "on" && *v.val != "off" {
			return fmt.Errorf("%s: %s.%s は auto / on / off のどれかです: %q", manifestName, where, v.name, *v.val)
		}
	}
	if o.BedType != nil {
		if _, err := parseBedType(*o.BedType); err != nil {
			return fmt.Errorf("%s: %s.bed_type: %w", manifestName, where, err)
		}
	}
	return nil
}

// target is one plate of one file to print, with its settings.
type target struct {
	Path    string // in the repository
	Blob    string
	Plate   int
	Options jobOptions
}

// repoFile is a file of a commit.
type repoFile struct {
	Path string // in the repository
	Blob string
}

// targets lists the plates to print among files, the files of the folder
// dir ("" for the root) that holds the bambu.yaml. A file matched by
// several entries takes the first one's settings.
func (m *manifest) targets(dir string, files []repoFile, cfg config) []target {
	var ts []target
	for _, f := range files {
		rel := f.Path
		if dir != "" {
			var ok bool
			if rel, ok = strings.CutPrefix(f.Path, dir+"/"); !ok {
				continue
			}
		}
		if !isModelFile(rel) {
			continue
		}
		for _, e := range m.Prints {
			if ok, _ := path.Match(e.File, rel); !ok {
				continue
			}
			opts := resolveOptions(e.printOptions, m.Defaults, cfg)
			for _, p := range e.Plates {
				ts = append(ts, target{Path: f.Path, Blob: f.Blob, Plate: p, Options: opts})
			}
			break
		}
	}
	return ts
}

// resolveOptions picks each setting from the entry, the defaults, then the
// server's config file.
func resolveOptions(e, d printOptions, cfg config) jobOptions {
	pc := cfg.Print
	o := jobOptions{
		AMS:           pc.AMS,
		BedLevel:      pc.BedLevel,
		FlowCali:      pc.FlowCali,
		VibrationCali: pc.VibrationCali,
		Timelapse:     pc.Timelapse,
		Machine:       cfg.Slicer.Machine,
		Process:       cfg.Slicer.Process,
		Filaments:     cfg.Slicer.Filaments,
		BedType:       cfg.Slicer.BedType,
	}
	for _, src := range []printOptions{d, e} { // the entry wins
		if src.AMS != nil {
			o.AMS = *src.AMS
		}
		if src.BedLevel != nil {
			o.BedLevel = *src.BedLevel
		}
		if src.FlowCali != nil {
			o.FlowCali = *src.FlowCali
		}
		if src.VibrationCali != nil {
			o.VibrationCali = *src.VibrationCali
		}
		if src.Timelapse != nil {
			o.Timelapse = *src.Timelapse
		}
		if src.Machine != nil {
			o.Machine = *src.Machine
		}
		if src.Process != nil {
			o.Process = *src.Process
		}
		if src.Filaments != nil {
			o.Filaments = *src.Filaments
		}
		if src.BedType != nil {
			o.BedType = *src.BedType
		}
	}
	return o
}

// apply returns cfg with a job's settings in it, for prepare.
func (o jobOptions) apply(cfg config) config {
	cfg.Print.AMS = o.AMS
	cfg.Print.BedLevel = o.BedLevel
	cfg.Print.FlowCali = o.FlowCali
	cfg.Print.VibrationCali = o.VibrationCali
	cfg.Print.Timelapse = o.Timelapse
	cfg.Slicer.Machine = o.Machine
	cfg.Slicer.Process = o.Process
	cfg.Slicer.Filaments = o.Filaments
	cfg.Slicer.BedType = o.BedType
	return cfg
}
