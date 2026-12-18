package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A file with shapes only says nothing about the build plate, and Bambu
// Studio's command line then slices for the Cool Plate: the bed is heated
// to the Cool Plate's temperature, and a filament that does not stick to
// it (PETG) is refused with "Cool Plate does not support filament". The
// A1 mini does not even take a Cool Plate. So bambuctl names the plate in
// the process profile it writes (curr_bed_type): the one asked for, else
// the printer's own (default_bed_type in its model file), else the first
// one that the printer and every filament can use.

// bedType is a build plate as Bambu Studio names it in curr_bed_type.
type bedType struct {
	Name    string   // curr_bed_type
	TempKey string   // the filament's bed temperature on it; 0 means it cannot be used there
	Aliases []string // short names for the config file and -bed-type
}

// bedTypes, in the order tried when the printer names none that fits.
var bedTypes = []bedType{
	{"Textured PEI Plate", "textured_plate_temp", []string{"textured", "textured-pei"}},
	{"High Temp Plate", "hot_plate_temp", []string{"smooth", "smooth-pei", "high-temp"}},
	{"Supertack Plate", "supertack_plate_temp", []string{"supertack"}},
	{"Cool Plate", "cool_plate_temp", []string{"cool"}},
	{"Engineering Plate", "eng_plate_temp", []string{"engineering"}},
	{"3D Effect Plate", "effect_plate_temp", []string{"3d-effect"}},
}

func normBed(s string) string {
	return strings.NewReplacer(" ", "-", "_", "-").Replace(strings.ToLower(strings.TrimSpace(s)))
}

// bedTypeNames is the help text for the accepted values.
func bedTypeNames() string {
	var s []string
	for _, b := range bedTypes {
		s = append(s, fmt.Sprintf("%s(%s)", b.Aliases[0], b.Name))
	}
	return strings.Join(s, "、")
}

// parseBedType reads a plate's name or short name; "" means choose.
func parseBedType(s string) (string, error) {
	if strings.TrimSpace(s) == "" {
		return "", nil
	}
	n := normBed(s)
	for _, b := range bedTypes {
		if n == normBed(b.Name) || slices.Contains(b.Aliases, n) {
			return b.Name, nil
		}
	}
	return "", fmt.Errorf("造形プレート %q がわかりません。%s のどれかです", s, bedTypeNames())
}

func findBedType(name string) (bedType, bool) {
	for _, b := range bedTypes {
		if b.Name == name {
			return b, true
		}
	}
	return bedType{}, false
}

// printerBeds is what a printer's model file says about plates.
type printerBeds struct {
	Model       string
	Default     string   // default_bed_type
	Unsupported []string // not_support_bed_type
}

// printerBeds reads the model file of the machine profile's printer_model;
// zero if there is none (a profile directory without model files).
func (idx *profileIndex) printerBeds(machine map[string]any) printerBeds {
	pb := printerBeds{Model: str(machine["printer_model"])}
	path, ok := idx.paths[profMachineModel][pb.Model]
	if !ok {
		return pb
	}
	m, err := readProfile(path)
	if err != nil {
		return pb
	}
	pb.Default = str(m["default_bed_type"])
	for _, s := range strings.Split(str(m["not_support_bed_type"]), ";") {
		if s = strings.TrimSpace(s); s != "" {
			pb.Unsupported = append(pb.Unsupported, s)
		}
	}
	return pb
}

// bedTemp is a filament's bed temperature on a plate; ok is false when
// the profile does not say.
func bedTemp(f map[string]any, key string) (temp int, ok bool) {
	v := f[key]
	if l, isList := v.([]any); isList {
		if len(l) == 0 {
			return 0, false
		}
		v = l[0]
	}
	switch v := v.(type) {
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	case float64:
		return int(v), true
	}
	return 0, false
}

// chooseBedType picks the plate to slice for and says why. want is the
// one asked for ("" to choose).
func chooseBedType(want string, pb printerBeds, filaments []map[string]any) (name, why string, err error) {
	printer := firstNonEmpty(pb.Model, "このプリンタ")
	// refuses lists the filaments that cannot be used on b.
	refuses := func(b bedType) []string {
		var bad []string
		for _, f := range filaments {
			if t, ok := bedTemp(f, b.TempKey); ok && t <= 0 {
				bad = append(bad, str(f["name"]))
			}
		}
		return bad
	}
	usable := func() []string {
		var ok []string
		for _, b := range bedTypes {
			if !slices.Contains(pb.Unsupported, b.Name) && len(refuses(b)) == 0 {
				ok = append(ok, b.Name)
			}
		}
		return ok
	}
	if want != "" {
		b, _ := findBedType(want)
		if slices.Contains(pb.Unsupported, b.Name) {
			return "", "", fmt.Errorf("%s は %s に対応していません。使えるプレート: %s", printer, b.Name, strings.Join(usable(), "、"))
		}
		if bad := refuses(b); len(bad) > 0 {
			return "", "", fmt.Errorf("フィラメント %s は %s に対応していません(プロファイルのこのプレートの温度が 0)。使えるプレート: %s", strings.Join(bad, ", "), b.Name, strings.Join(usable(), "、"))
		}
		return b.Name, "指定", nil
	}
	why = "フィラメントが使えるもの"
	if def, ok := findBedType(pb.Default); ok && !slices.Contains(pb.Unsupported, def.Name) {
		bad := refuses(def)
		if len(bad) == 0 {
			return def.Name, printer + " の標準", nil
		}
		why = fmt.Sprintf("%s の標準の %s には %s が対応していないため", printer, def.Name, strings.Join(bad, ", "))
	}
	if ok := usable(); len(ok) > 0 {
		return ok[0], why, nil
	}
	return "", "", fmt.Errorf("%s とフィラメント %s の両方で使える造形プレートがありません", printer, strings.Join(filamentNames(filaments), ", "))
}

func filamentNames(filaments []map[string]any) []string {
	var n []string
	for _, f := range filaments {
		n = append(n, str(f["name"]))
	}
	return n
}

// expandHome turns a leading ~/ into the home directory, as a shell would.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
