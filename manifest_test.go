//go:build serve

package main

import (
	"strings"
	"testing"
)

func TestParseManifest(t *testing.T) {
	m, err := parseManifest([]byte(`
version: 1
defaults:
  process: 0.12mm Fine @BBL A1M
  timelapse: true
prints:
  - file: case/top.3mf
    plates: [1, 2]
    bed_type: smooth
    ams: [0, 2]
  - file: parts/*.stl
    timelapse: false
  - file: parts/clip.stl
    process: never used
    bed_type: cool # never used
  - file: "*.gcode.3mf"
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Slicer.Machine = "M"
	cfg.Slicer.Process = "P"
	cfg.Slicer.Filaments = []string{"F"}
	cfg.Print.AMS = amsList{1}
	files := []repoFile{
		{"models/case/top.3mf", "b1"},
		{"models/parts/clip.stl", "b2"},
		{"models/parts/deep/x.stl", "b3"}, // * does not cross folders
		{"models/README.md", "b4"},        // not a model
		{"models/a.gcode.3mf", "b5"},
		{"other/parts/y.stl", "b6"}, // outside the folder
	}
	ts := m.targets("models", files, cfg)
	var got []string
	for _, tg := range ts {
		got = append(got, tg.Path)
	}
	want := "models/case/top.3mf models/case/top.3mf models/parts/clip.stl models/a.gcode.3mf"
	if strings.Join(got, " ") != want {
		t.Fatalf("targets = %v, want %s", got, want)
	}
	top, clip := ts[0].Options, ts[2].Options
	if top.BedType != "smooth" {
		t.Errorf("top bed_type = %q", top.BedType)
	}
	if ts[1].Plate != 2 || len(top.AMS) != 2 || top.AMS[1] != 2 || !top.Timelapse || top.Process != "0.12mm Fine @BBL A1M" || top.Machine != "M" {
		t.Errorf("top options = %+v", top)
	}
	// The first matching entry wins; the config file fills the rest.
	if clip.Timelapse || clip.BedType != "" || clip.Process != "0.12mm Fine @BBL A1M" || len(clip.AMS) != 1 || clip.BedLevel != "auto" || clip.Filaments[0] != "F" {
		t.Errorf("clip options = %+v", clip)
	}
	back, err := decodeJobOptions(clip.encode())
	if err != nil || back.Process != clip.Process || back.Timelapse != clip.Timelapse {
		t.Errorf("options round trip = %+v, %v", back, err)
	}
	applied := back.apply(cfg)
	if applied.Slicer.Process != "0.12mm Fine @BBL A1M" || applied.Print.AMS[0] != 1 || applied.Slicer.BedType != "" {
		t.Errorf("apply = %+v", applied)
	}

	// ams: none in the entry clears the config file's AMS.
	m2, err := parseManifest([]byte("version: 1\nprints:\n  - file: a.3mf\n    ams: none\n"))
	if err != nil {
		t.Fatal(err)
	}
	if o := m2.targets("", []repoFile{{"a.3mf", "b"}}, cfg)[0].Options; o.AMS != nil {
		t.Errorf("ams none = %v", o.AMS)
	}
}

func TestManifestErrors(t *testing.T) {
	for _, c := range []struct{ yaml, want string }{
		{"", "空です"},
		{"version: 2\nprints: [{file: a.stl}]", "version は 1"},
		{"version: 1", "prints が空"},
		{"version: 1\nprints: [{file: a.stl, palte: 2}]", "palte"},
		{"version: 1\nprints: [{plates: [1]}]", "file がありません"},
		{"version: 1\nprints: [{file: '**/*.stl'}]", "** は使えません"},
		{"version: 1\nprints: [{file: ../x.stl}]", ".."},
		{"version: 1\nprints: [{file: /x.stl}]", "相対パス"},
		{"version: 1\nprints: [{file: '[.stl'}]", "不正"},
		{"version: 1\nprints: [{file: a.stl, plates: [2]}]", "形状だけ"},
		{"version: 1\nprints: [{file: a.3mf, plates: [0]}]", "1 以上"},
		{"version: 1\nprints: [{file: a.3mf, bed_level: maybe}]", "auto / on / off"},
		{"version: 1\ndefaults: {flow_cali: x}\nprints: [{file: a.3mf}]", "defaults.flow_cali"},
		{"version: 1\nprints: [{file: a.3mf, ams: [99]}]", "AMS"},
		{"version: 1\nprints: [{file: a.stl, bed_type: glass}]", "bed_type"},
	} {
		_, err := parseManifest([]byte(c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("parseManifest(%q) error = %v, want %q", c.yaml, err, c.want)
		}
	}
}
