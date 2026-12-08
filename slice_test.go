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

// The test binary doubles as a fake Bambu Studio: run with
// BAMBUCTL_FAKE_SLICER=1, it takes the slicer's arguments and writes a sliced
// copy of the input, or fails like the real one when BAMBUCTL_FAKE_SLICER_FAIL
// is set.
func TestMain(m *testing.M) {
	if os.Getenv("BAMBUCTL_FAKE_SLICER") == "1" {
		os.Exit(fakeSlicer(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeSlicer(args []string) int {
	if log := os.Getenv("BAMBUCTL_FAKE_SLICER_LOG"); log != "" {
		os.WriteFile(log, []byte(strings.Join(args, "\n")), 0o644)
	}
	opt := map[string]string{}
	var input string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--") && i+1 < len(args) {
			opt[args[i]] = args[i+1]
			i++
			continue
		}
		input = args[i]
	}
	dir := opt["--outputdir"]
	result := func(code int, msg string) {
		os.WriteFile(filepath.Join(dir, "result.json"), []byte(fmt.Sprintf(`{"error_string":%q,"return_code":%d}`, msg, code)), 0o644)
	}
	if msg := os.Getenv("BAMBUCTL_FAKE_SLICER_FAIL"); msg != "" {
		fmt.Println("[error] " + msg)
		result(-50, msg)
		return 1
	}
	fmt.Println("[info] slicing", input)
	f, _ := os.Create(filepath.Join(dir, opt["--export-3mf"]))
	zw := zip.NewWriter(f)
	if zr, err := zip.OpenReader(input); err == nil {
		for _, e := range zr.File {
			w, _ := zw.Create(e.Name)
			r, _ := e.Open()
			io.Copy(w, r)
			r.Close()
		}
		zr.Close()
	} else { // a mesh such as STL
		w, _ := zw.Create("3D/3dmodel.model")
		io.WriteString(w, "<model/>")
	}
	// Profiles passed on the command line end up in the project settings;
	// here they are kept as they were given, for the tests to look at.
	if opt["--load-settings"] != "" {
		settings := map[string]any{}
		for key, files := range map[string]string{"settings": opt["--load-settings"], "filaments": opt["--load-filaments"]} {
			var loaded []any
			for _, file := range strings.Split(files, ";") {
				b, err := os.ReadFile(file)
				if err != nil {
					fmt.Println("[error] can not find setting file:", file)
					result(-2, "can not find setting file")
					return 1
				}
				var p any
				json.Unmarshal(b, &p)
				loaded = append(loaded, p)
			}
			settings[key] = loaded
		}
		w, _ := zw.Create(projectSettingsPath)
		json.NewEncoder(w).Encode(settings)
	}
	w, _ := zw.Create("Metadata/plate_" + opt["--slice"] + ".gcode")
	io.WriteString(w, "; sliced by fake slicer\nG28\n")
	zw.Close()
	f.Close()
	result(0, "Success.")
	return 0
}

// writeProject3MF writes an unsliced project 3MF set up for model.
func writeProject3MF(t *testing.T, name, model string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("3D/3dmodel.model")
	io.WriteString(w, "<model/>")
	w, _ = zw.Create(projectSettingsPath)
	fmt.Fprintf(w, `{"printer_model": %q, "layer_height": "0.2"}`, model)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}

// useFakeSlicer configures the test binary as the slicer and returns the file
// its arguments are logged to. extra is appended to the config file.
func useFakeSlicer(t *testing.T, extra string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "slicer-args")
	t.Setenv("BAMBUCTL_FAKE_SLICER", "1")
	t.Setenv("BAMBUCTL_FAKE_SLICER_LOG", log)
	writeConfig(t, defaultConfigPath(), fmt.Sprintf("host: 127.0.0.1\naccess_code: %q\nslicer:\n  path: %q\n%s", testCode, exe, extra))
	return log
}

func TestPrintSlicesProject(t *testing.T) {
	ftps, broker := fakePrinter(t, "IDLE")
	log := useFakeSlicer(t, "")
	project := writeProject3MF(t, "box.3mf", "Bambu Lab A1 mini")
	if err := runPrint([]string{project, "-plate", "2", "-save-sliced"}, true); err != nil {
		t.Fatal(err)
	}

	args, _ := os.ReadFile(log)
	if !strings.Contains(string(args), "--slice\n2\n") || !strings.HasSuffix(string(args), project) {
		t.Errorf("slicer args:\n%s", args)
	}
	got, ok := ftps.file("box.gcode.3mf")
	if !ok {
		t.Fatal("sliced file not uploaded as box.gcode.3mf")
	}
	saved := filepath.Join(filepath.Dir(project), "box.gcode.3mf")
	want, err := os.ReadFile(saved)
	if err != nil || string(got) != string(want) {
		t.Errorf("saved copy %s differs from the upload (err %v)", saved, err)
	}
	if plates, _ := slicedPlates(saved); !reflect.DeepEqual(plates, []int{2}) {
		t.Errorf("sliced plates = %v", plates)
	}
	cmd := lastProjectFile(t, broker)
	if cmd["url"] != "ftp://box.gcode.3mf" || cmd["param"] != "Metadata/plate_2.gcode" {
		t.Errorf("url=%v param=%v", cmd["url"], cmd["param"])
	}
}

func TestSliceFailureIsReported(t *testing.T) {
	ftps, broker := fakePrinter(t, "IDLE")
	useFakeSlicer(t, "")
	t.Setenv("BAMBUCTL_FAKE_SLICER_FAIL", "Nothing to be sliced, Either the print is empty or no object is fully inside the plate boundary.")
	project := writeProject3MF(t, "box.3mf", "Bambu Lab A1 mini")
	err := runPrint([]string{project}, true)
	if err == nil || !strings.Contains(err.Error(), "Nothing to be sliced") || !strings.Contains(err.Error(), "[error]") {
		t.Fatalf("err = %v", err)
	}
	if _, ok := ftps.file("box.gcode.3mf"); ok || len(broker.sent()) != 0 {
		t.Error("something was sent after a failed slice")
	}
}

func TestOtherPrinterModelRefused(t *testing.T) {
	ftps, _ := fakePrinter(t, "IDLE")
	log := useFakeSlicer(t, "")
	project := writeProject3MF(t, "big.3mf", "Bambu Lab X1 Carbon")
	err := runPrint([]string{project}, true)
	if err == nil || !strings.Contains(err.Error(), "X1 Carbon") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(log); statErr == nil {
		t.Error("the slicer ran for a file set up for another printer")
	}
	if _, ok := ftps.file("big.gcode.3mf"); ok {
		t.Error("uploaded")
	}

	// printer_model: "" turns the check off.
	useFakeSlicer(t, "printer_model: \"\"\n")
	if err := runPrint([]string{project}, false); err != nil {
		t.Fatal(err)
	}
}

func TestSliceCommand(t *testing.T) {
	fakePrinter(t, "IDLE")
	useFakeSlicer(t, "print:\n  plate: 3\n")
	project := writeProject3MF(t, "part.gcode.3mf", "A1 Mini") // unsliced despite its name
	if err := runSlice([]string{project}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(filepath.Dir(project), "part.sliced.gcode.3mf")
	if plates, err := slicedPlates(out); err != nil || !reflect.DeepEqual(plates, []int{3}) {
		t.Errorf("%s: plates %v, err %v", out, plates, err)
	}
	if plates, _ := slicedPlates(project); len(plates) != 0 {
		t.Error("the input was overwritten")
	}

	custom := filepath.Join(t.TempDir(), "x.gcode.3mf")
	if err := runSlice([]string{"-o", custom, "-plate", "1", project}); err != nil {
		t.Fatal(err)
	}
	if plates, _ := slicedPlates(custom); !reflect.DeepEqual(plates, []int{1}) {
		t.Errorf("-o: plates %v", plates)
	}

	// An already sliced file is left alone.
	sliced := writeSliced3MF(t, "done.gcode.3mf", 3)
	if err := runSlice([]string{sliced}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(sliced), "done.sliced.gcode.3mf")); err == nil {
		t.Error("sliced an already sliced file")
	}
}

func TestNoSlicerFound(t *testing.T) {
	fakePrinter(t, "IDLE")
	writeConfig(t, defaultConfigPath(), "slicer:\n  path: /nonexistent/bambu-studio\n")
	project := writeProject3MF(t, "box.3mf", "Bambu Lab A1 mini")
	err := runSlice([]string{project})
	if err == nil || !strings.Contains(err.Error(), "slicer.path") {
		t.Errorf("err = %v", err)
	}
}

func TestNormModel(t *testing.T) {
	for _, s := range []string{"Bambu Lab A1 mini", "Bambu Lab A1 Mini", "A1 mini", "A1M", " a1mini "} {
		if normModel(s) != "a1mini" {
			t.Errorf("normModel(%q) = %q", s, normModel(s))
		}
	}
	if normModel("Bambu Lab A1") == normModel("Bambu Lab A1 mini") {
		t.Error("A1 and A1 mini compare equal")
	}
}

func TestOldConfigLocation(t *testing.T) {
	fakePrinter(t, "IDLE")
	old := filepath.Join(filepath.Dir(filepath.Dir(defaultConfigPath())), "bambuprint", "config.yaml")
	writeConfig(t, old, "host: 10.0.0.9\n")
	c, err := loadConfig("")
	if err != nil || c.Host != "10.0.0.9" {
		t.Errorf("host=%q err=%v", c.Host, err)
	}
}
