package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testProfiles is a small set of Bambu Lab system profiles, layered the way
// the real ones are: a common parent, a template pulled in with "include",
// and the presets themselves.
var testProfiles = map[string]map[string]map[string]any{
	profMachine: {
		"fdm_machine_common": {
			"type": "machine", "name": "fdm_machine_common", "from": "system", "instantiation": "false",
			"setting_id": "GM000", "nozzle_diameter": []any{"0.4"}, "printable_height": "250",
			"machine_start_gcode": "common start", "machine_end_gcode": "common end",
		},
		"Bambu Lab A1 mini 0.4 nozzle template machine_start_gcode": {
			"name": "Bambu Lab A1 mini 0.4 nozzle template machine_start_gcode", "instantiation": "false",
			"machine_start_gcode": "A1 mini start",
		},
		"Bambu Lab A1 mini 0.4 nozzle": {
			"type": "machine", "name": "Bambu Lab A1 mini 0.4 nozzle", "inherits": "fdm_machine_common",
			"from": "system", "setting_id": "GM020", "instantiation": "true",
			"printer_model": "Bambu Lab A1 mini", "printable_height": "180",
			"include": []any{"Bambu Lab A1 mini 0.4 nozzle template machine_start_gcode"},
		},
		"Bambu Lab X1 Carbon 0.4 nozzle": {
			"type": "machine", "name": "Bambu Lab X1 Carbon 0.4 nozzle", "inherits": "fdm_machine_common",
			"from": "system", "instantiation": "true", "printer_model": "Bambu Lab X1 Carbon",
		},
	},
	// The A1 mini's model file: it comes with a textured PEI plate and
	// takes no Cool Plate. The X1 Carbon has none here.
	profMachineModel: {
		"Bambu Lab A1 mini": {
			"type": "machine_model", "name": "Bambu Lab A1 mini", "default_bed_type": "Textured PEI Plate",
			"not_support_bed_type": "Cool Plate;Engineering Plate;3D Effect Plate",
		},
	},
	profProcess: {
		"fdm_process_common": {
			"type": "process", "name": "fdm_process_common", "from": "system", "instantiation": "false",
			"setting_id": "GP000", "layer_height": "0.2", "wall_loops": "2",
		},
		"0.20mm Standard @BBL A1M": {
			"type": "process", "name": "0.20mm Standard @BBL A1M", "inherits": "fdm_process_common",
			"from": "system", "instantiation": "true", "wall_loops": "3",
			"compatible_printers": []any{"Bambu Lab A1 mini 0.4 nozzle"},
		},
		"0.12mm Fine @BBL A1M": {
			"type": "process", "name": "0.12mm Fine @BBL A1M", "inherits": "fdm_process_common",
			"from": "system", "instantiation": "true", "layer_height": "0.12",
			"compatible_printers": []any{"Bambu Lab A1 mini 0.4 nozzle"},
		},
		"0.20mm Standard @BBL X1C": {
			"type": "process", "name": "0.20mm Standard @BBL X1C", "inherits": "fdm_process_common",
			"from": "system", "instantiation": "true",
			"compatible_printers": []any{"Bambu Lab X1 Carbon 0.4 nozzle"},
		},
	},
	profFilament: {
		"Bambu PLA Basic @base": {
			"type": "filament", "name": "Bambu PLA Basic @base", "from": "system", "instantiation": "false",
			"filament_id": "GFA00", "filament_type": []any{"PLA"}, "nozzle_temperature": []any{"220"},
			"cool_plate_temp": []any{"35"}, "textured_plate_temp": []any{"65"}, "hot_plate_temp": []any{"60"},
			"eng_plate_temp": []any{"55"}, "supertack_plate_temp": []any{"45"}, "effect_plate_temp": []any{"55"},
		},
		// PETG does not stick to the Cool Plate: its temperature there is 0.
		"Generic PETG @base": {
			"type": "filament", "name": "Generic PETG @base", "from": "system", "instantiation": "false",
			"filament_id": "GFG99", "filament_type": []any{"PETG"},
			"cool_plate_temp": []any{"0"}, "textured_plate_temp": []any{"70"}, "hot_plate_temp": []any{"70"},
			"eng_plate_temp": []any{"70"}, "supertack_plate_temp": []any{"70"}, "effect_plate_temp": []any{"70"},
		},
		"Generic PETG @BBL A1M": {
			"type": "filament", "name": "Generic PETG @BBL A1M", "inherits": "Generic PETG @base",
			"from": "system", "instantiation": "true",
			"compatible_printers": []any{"Bambu Lab A1 mini 0.4 nozzle"},
		},
		"Bambu PLA Basic @BBL A1M": {
			"type": "filament", "name": "Bambu PLA Basic @BBL A1M", "inherits": "Bambu PLA Basic @base",
			"from": "system", "setting_id": "GFSA00_02", "instantiation": "true",
			"compatible_printers": []any{"Bambu Lab A1 mini 0.4 nozzle"},
		},
	},
}

// writeProfiles writes testProfiles into dir as Bambu Studio lays them out:
// BBL.json listing every profile, and the files under BBL/.
func writeProfiles(t *testing.T, dir string) string {
	t.Helper()
	index := map[string]any{"name": "Bambu Lab", "version": "02.00.00.00"}
	for typ, profiles := range testProfiles {
		var list []map[string]string
		for name, p := range profiles {
			sub := typ + "/" + name + ".json"
			list = append(list, map[string]string{"name": name, "sub_path": sub})
			b, _ := json.MarshalIndent(p, "", "    ")
			path := filepath.Join(dir, "BBL", filepath.FromSlash(sub))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		index[typ+"_list"] = list
	}
	b, _ := json.Marshal(index)
	if err := os.WriteFile(filepath.Join(dir, "BBL.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// profilesConfig is the slicer part of a config file that names profiles.
func profilesConfig(dir, machine, process string, filaments ...string) string {
	var b strings.Builder
	if dir != "" {
		fmt.Fprintf(&b, "  profiles_dir: %q\n", dir)
	}
	fmt.Fprintf(&b, "  machine: %q\n  process: %q\n  filaments:\n", machine, process)
	for _, f := range filaments {
		fmt.Fprintf(&b, "    - %q\n", f)
	}
	return b.String()
}

func writeSTL(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("solid part\nendsolid part\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeMesh3MF writes a 3MF with shapes only, as programs other than Bambu
// Studio export it.
func writeMesh3MF(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("3D/3dmodel.model")
	io.WriteString(w, "<model/>")
	zw.Create("[Content_Types].xml")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}

// loadedSettings returns the profiles the fake slicer was given, as it
// recorded them in the sliced file.
func loadedSettings(t *testing.T, sliced string) (machine, process map[string]any, filaments []map[string]any) {
	t.Helper()
	zr, err := zip.OpenReader(sliced)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	r, err := zr.Open(projectSettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var s struct {
		Settings  []map[string]any
		Filaments []map[string]any
	}
	if err := json.NewDecoder(r).Decode(&s); err != nil {
		t.Fatal(err)
	}
	if len(s.Settings) != 2 {
		t.Fatalf("--load-settings had %d files", len(s.Settings))
	}
	return s.Settings[0], s.Settings[1], s.Filaments
}

func TestProfileLayersResolved(t *testing.T) {
	idx, err := openProfiles(writeProfiles(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	m, err := idx.load(profMachine, "Bambu Lab A1 mini 0.4 nozzle")
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{
		"name":                "Bambu Lab A1 mini 0.4 nozzle", // its own
		"from":                "system",
		"setting_id":          "GM020",
		"printable_height":    "180",           // its own over the parent's
		"machine_start_gcode": "A1 mini start", // the include over the parent's
		"machine_end_gcode":   "common end",    // the parent's
		"nozzle_diameter":     []any{"0.4"},
	} {
		if !reflect.DeepEqual(m[k], want) {
			t.Errorf("machine %s = %v, want %v", k, m[k], want)
		}
	}
	if _, ok := m["include"]; ok {
		t.Error("include left in the resolved profile")
	}
	if m["instantiation"] != "true" {
		t.Errorf("instantiation %v taken from a parent", m["instantiation"])
	}

	p, err := idx.load(profProcess, "0.20mm Standard @BBL A1M")
	if err != nil {
		t.Fatal(err)
	}
	if p["wall_loops"] != "3" || p["layer_height"] != "0.2" || p["setting_id"] != nil {
		t.Errorf("process: %v", p)
	}

	// A user preset saved by Bambu Studio is a file holding its changes and
	// the name of the system preset it is based on.
	user := filepath.Join(t.TempDir(), "My PLA.json")
	os.WriteFile(user, []byte(`{"type":"filament","name":"My PLA","inherits":"Bambu PLA Basic @BBL A1M","nozzle_temperature":["230"]}`), 0o644)
	f, err := idx.load(profFilament, user)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{
		"name": "My PLA", "from": "User", "inherits": "Bambu PLA Basic @BBL A1M",
		"nozzle_temperature": []any{"230"}, "filament_id": "GFA00", "filament_type": []any{"PLA"},
		"compatible_printers": []any{"Bambu Lab A1 mini 0.4 nozzle"},
	} {
		if !reflect.DeepEqual(f[k], want) {
			t.Errorf("user filament %s = %v, want %v", k, f[k], want)
		}
	}

	if _, err := idx.load(profProcess, "Bambu Lab A1 mini 0.4 nozzle"); err == nil {
		t.Error("a machine profile was accepted as a process")
	}
	_, err = idx.load(profProcess, "0.28mm Draft @BBL A1M")
	if err == nil || !strings.Contains(err.Error(), "0.20mm Standard @BBL A1M") || !strings.Contains(err.Error(), "0.12mm Fine @BBL A1M") {
		t.Errorf("unknown profile: err = %v", err)
	}
}

func TestPrintSTLWithProfiles(t *testing.T) {
	ftps, broker := fakePrinter(t, "IDLE")
	dir := writeProfiles(t, t.TempDir())
	log := useFakeSlicer(t, profilesConfig(dir, a1miniMachine, a1miniProcess, a1miniFilament))
	stl := writeSTL(t, "bracket.stl")
	if err := runPrint([]string{stl, "-save-sliced"}, true); err != nil {
		t.Fatal(err)
	}

	args, _ := os.ReadFile(log)
	for _, want := range []string{"--slice\n1\n", "--load-settings\n", "--load-filaments\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("slicer args lack %q:\n%s", want, args)
		}
	}
	if _, ok := ftps.file("bracket.gcode.3mf"); !ok {
		t.Fatal("not uploaded as bracket.gcode.3mf")
	}
	saved := filepath.Join(filepath.Dir(stl), "bracket.gcode.3mf")
	m, p, f := loadedSettings(t, saved)
	if m["name"] != a1miniMachine || m["machine_start_gcode"] != "A1 mini start" || m["machine_end_gcode"] != "common end" {
		t.Errorf("machine profile given to the slicer: %v", m)
	}
	if p["name"] != a1miniProcess || p["layer_height"] != "0.2" {
		t.Errorf("process profile given to the slicer: %v", p)
	}
	if len(f) != 1 || f[0]["filament_id"] != "GFA00" {
		t.Errorf("filament profiles given to the slicer: %v", f)
	}
	// Not the command line's Cool Plate, which the A1 mini does not take.
	if p["curr_bed_type"] != "Textured PEI Plate" {
		t.Errorf("curr_bed_type = %v", p["curr_bed_type"])
	}
	if cmd := lastProjectFile(t, broker); cmd["subtask_name"] != "bracket" {
		t.Errorf("subtask_name %v", cmd["subtask_name"])
	}
}

func TestMesh3MFUsesProfiles(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	// Bambu Studio's own data directory is found without profiles_dir.
	home, _ := os.UserConfigDir()
	writeProfiles(t, filepath.Join(home, "BambuStudio", "system"))
	log := useFakeSlicer(t, profilesConfig("", a1miniMachine, "0.12mm Fine @BBL A1M", a1miniFilament, a1miniFilament))
	mesh := writeMesh3MF(t, "cover.3mf")
	if err := runPrint([]string{mesh, "-ams", "0,1"}, true); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(log)
	if !strings.Contains(string(args), "filament_1.json;") || !strings.Contains(string(args), "filament_2.json") {
		t.Errorf("slicer args:\n%s", args)
	}
	if _, ok := ftps.file("cover.gcode.3mf"); !ok {
		t.Error("not uploaded")
	}
}

func TestMeshWithoutProfilesRefused(t *testing.T) {
	ftps, broker := fakePrinter(t, "IDLE")
	log := useFakeSlicer(t, "")
	mesh := writeMesh3MF(t, "cover.3mf")
	err := runPrint([]string{mesh}, true)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"cover.3mf は形状だけのファイル", "machine: " + a1miniMachine, defaultConfigPath()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if _, statErr := os.Stat(log); statErr == nil {
		t.Error("the slicer ran")
	}
	if _, ok := ftps.file("cover.gcode.3mf"); ok || len(broker.sent()) != 0 {
		t.Error("something was sent")
	}
}

func TestProfilesMustFitThePrinter(t *testing.T) {
	fakePrinter(t, "IDLE")
	dir := writeProfiles(t, t.TempDir())
	stl := writeSTL(t, "part.stl")
	for _, c := range []struct {
		conf, want string
	}{
		{profilesConfig(dir, "Bambu Lab X1 Carbon 0.4 nozzle", "0.20mm Standard @BBL X1C", a1miniFilament), "Bambu Lab X1 Carbon 用"},
		{profilesConfig(dir, a1miniMachine, "0.20mm Standard @BBL X1C", a1miniFilament), "用ではありません"},
		{profilesConfig(dir, a1miniMachine, a1miniProcess, "Bambu PLA Basic @base"), ""}, // no compatible_printers: any
		{profilesConfig(filepath.Join(dir, "nowhere"), a1miniMachine, a1miniProcess, a1miniFilament), "profiles_dir"},
	} {
		log := useFakeSlicer(t, c.conf)
		err := runSlice([]string{stl, "-o", filepath.Join(t.TempDir(), "out.gcode.3mf")})
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", c.conf, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.conf, err, c.want)
		}
		if _, statErr := os.Stat(log); statErr == nil {
			t.Errorf("%s: the slicer ran", c.conf)
		}
	}

	useFakeSlicer(t, profilesConfig(dir, a1miniMachine, a1miniProcess, a1miniFilament))
	if err := runSlice([]string{stl, "-plate", "2"}); err == nil || !strings.Contains(err.Error(), "-plate 1") {
		t.Errorf("plate 2 of an STL: err = %v", err)
	}
	if err := runSlice([]string{writeSTL(t, "notes.txt")}); err == nil || !strings.Contains(err.Error(), ".stl") {
		t.Errorf("text file: err = %v", err)
	}
}

func TestOSMesaHint(t *testing.T) {
	fakePrinter(t, "IDLE")
	dir := writeProfiles(t, t.TempDir())
	useFakeSlicer(t, profilesConfig(dir, a1miniMachine, a1miniProcess, a1miniFilament))
	t.Setenv("BAMBUCTL_FAKE_SLICER_FAIL", "error_code 65542, description: OSMesa: Library not found")
	err := runSlice([]string{writeSTL(t, "part.stl")})
	if err == nil || !strings.Contains(err.Error(), "libosmesa6") {
		t.Errorf("err = %v", err)
	}
}
