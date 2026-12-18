package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBedType(t *testing.T) {
	for in, want := range map[string]string{
		"":                   "",
		"textured":           "Textured PEI Plate",
		"Textured PEI Plate": "Textured PEI Plate",
		"textured_pei_plate": "Textured PEI Plate",
		"smooth":             "High Temp Plate",
		"High Temp Plate":    "High Temp Plate",
		"SuperTack":          "Supertack Plate",
		"cool":               "Cool Plate",
		"3d-effect":          "3D Effect Plate",
	} {
		if got, err := parseBedType(in); err != nil || got != want {
			t.Errorf("parseBedType(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := parseBedType("glass"); err == nil || !strings.Contains(err.Error(), "textured(Textured PEI Plate)") {
		t.Errorf("unknown plate: %v", err)
	}
}

func TestChooseBedType(t *testing.T) {
	pla := map[string]any{"name": "PLA", "cool_plate_temp": []any{"35"}, "textured_plate_temp": []any{"65"}}
	petg := map[string]any{"name": "PETG", "cool_plate_temp": []any{"0"}, "textured_plate_temp": []any{"70"}, "hot_plate_temp": []any{"70"}}
	noTextured := map[string]any{"name": "X", "textured_plate_temp": []any{"0"}, "hot_plate_temp": []any{"60"}}
	a1mini := printerBeds{Model: "Bambu Lab A1 mini", Default: "Textured PEI Plate", Unsupported: []string{"Cool Plate", "Engineering Plate", "3D Effect Plate"}}
	coolDefault := printerBeds{Model: "P", Default: "Cool Plate"}

	for _, c := range []struct {
		name      string
		want      string
		pb        printerBeds
		filaments []map[string]any
		got, why  string
	}{
		{"printer's own", "", a1mini, []map[string]any{pla}, "Textured PEI Plate", "A1 mini の標準"},
		{"PETG on the printer's own", "", a1mini, []map[string]any{petg}, "Textured PEI Plate", "の標準"},
		{"PETG where the default is Cool", "", coolDefault, []map[string]any{pla, petg}, "Textured PEI Plate", "Cool Plate には PETG が対応していない"},
		{"a filament not for the default", "", a1mini, []map[string]any{noTextured}, "High Temp Plate", "X が対応していない"},
		{"no model file", "", printerBeds{}, []map[string]any{petg}, "Textured PEI Plate", "フィラメントが使えるもの"},
		{"asked for", "High Temp Plate", a1mini, []map[string]any{petg}, "High Temp Plate", "指定"},
		{"no temperature given", "Supertack Plate", a1mini, []map[string]any{pla}, "Supertack Plate", "指定"},
	} {
		got, why, err := chooseBedType(c.want, c.pb, c.filaments)
		if err != nil || got != c.got || !strings.Contains(why, c.why) {
			t.Errorf("%s: %q (%q), %v; want %q (%q)", c.name, got, why, err, c.got, c.why)
		}
	}

	for _, c := range []struct {
		name, want string
		pb         printerBeds
		filaments  []map[string]any
		err        string
	}{
		{"printer does not take it", "Cool Plate", a1mini, []map[string]any{pla}, "A1 mini は Cool Plate に対応していません。使えるプレート: Textured PEI Plate、High Temp Plate、Supertack Plate"},
		{"filament does not take it", "Cool Plate", printerBeds{}, []map[string]any{pla, petg}, "フィラメント PETG は Cool Plate に対応していません"},
		{"nothing fits", "", printerBeds{Unsupported: []string{"Textured PEI Plate", "High Temp Plate", "Supertack Plate", "Cool Plate", "Engineering Plate", "3D Effect Plate"}}, []map[string]any{pla}, "使える造形プレートがありません"},
	} {
		if _, _, err := chooseBedType(c.want, c.pb, c.filaments); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.name, err, c.err)
		}
	}
}

// sliceSTL slices an STL with the fake slicer and returns the process
// profile it was given.
func sliceSTL(t *testing.T, args ...string) (map[string]any, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "part.gcode.3mf")
	if err := runSlice(append([]string{"-o", out}, append(args, writeSTL(t, "part.stl"))...)); err != nil {
		return nil, err
	}
	_, p, _ := loadedSettings(t, out)
	return p, nil
}

func TestSlicePETG(t *testing.T) {
	dir := writeProfiles(t, t.TempDir())
	conf := profilesConfig(dir, a1miniMachine, a1miniProcess, "Generic PETG @BBL A1M")
	useFakeSlicer(t, conf)

	p, err := sliceSTL(t)
	if err != nil || p["curr_bed_type"] != "Textured PEI Plate" {
		t.Fatalf("PETG: %v, %v", p["curr_bed_type"], err)
	}
	if p, err := sliceSTL(t, "-bed-type", "smooth"); err != nil || p["curr_bed_type"] != "High Temp Plate" {
		t.Errorf("-bed-type smooth: %v, %v", p["curr_bed_type"], err)
	}
	if _, err := sliceSTL(t, "-bed-type", "cool"); err == nil || !strings.Contains(err.Error(), "Cool Plate に対応していません") {
		t.Errorf("-bed-type cool: %v", err)
	}
	if _, err := sliceSTL(t, "-bed-type", "glass"); err == nil || !strings.Contains(err.Error(), "-bed-type") {
		t.Errorf("-bed-type glass: %v", err)
	}

	// The config file's bed_type, and -bed-type over it.
	useFakeSlicer(t, conf+"  bed_type: supertack\n")
	if p, err := sliceSTL(t); err != nil || p["curr_bed_type"] != "Supertack Plate" {
		t.Errorf("slicer.bed_type: %v, %v", p["curr_bed_type"], err)
	}
	if p, err := sliceSTL(t, "-bed-type", "textured"); err != nil || p["curr_bed_type"] != "Textured PEI Plate" {
		t.Errorf("-bed-type over slicer.bed_type: %v, %v", p["curr_bed_type"], err)
	}

	// A user process preset that names a plate, written with ~/ (the
	// workaround in the issue).
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.WriteFile(filepath.Join(home, "smooth.json"), []byte(`{"type":"process","name":"Smooth","inherits":"0.20mm Standard @BBL A1M","curr_bed_type":"High Temp Plate"}`), 0o644)
	useFakeSlicer(t, profilesConfig(dir, a1miniMachine, "~/smooth.json", "Generic PETG @BBL A1M"))
	if p, err := sliceSTL(t); err != nil || p["curr_bed_type"] != "High Temp Plate" || p["name"] != "Smooth" {
		t.Errorf("user preset: %v %v, %v", p["name"], p["curr_bed_type"], err)
	}
}

func TestBedTypeHint(t *testing.T) {
	fakePrinter(t, "IDLE")
	useFakeSlicer(t, "")
	t.Setenv("BAMBUCTL_FAKE_SLICER_FAIL", "Plate 1: Cool Plate does not support filament 1")
	err := runSlice([]string{writeProject3MF(t, "box.3mf", "Bambu Lab A1 mini")})
	if err == nil || !strings.Contains(err.Error(), "slicer.bed_type") {
		t.Errorf("err = %v", err)
	}
}
