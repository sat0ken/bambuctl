package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// A file with shapes only (STL, OBJ, STEP, or a 3MF that another program
// wrote) carries no printer, process or filament settings. Such a file is
// sliced with the profiles named in the config file, read from the Bambu
// Lab system profiles that come with Bambu Studio.
//
// Those profiles are layered: a preset names its parent in "inherits" and
// pulls in templates (the start and end G-code) with "include". Bambu Studio
// resolves the layers when it loads its presets, but its command line takes
// a file passed with --load-settings as it is, so the layers are resolved
// here and each profile is written out whole.

// The profile types, as named in BBL.json and in a profile's "type".
const (
	profMachine  = "machine"
	profProcess  = "process"
	profFilament = "filament"
	// A printer's model file: its plates, among other things.
	profMachineModel = "machine_model"
)

// The A1 mini's standard profiles, written into a new config file.
const (
	a1miniMachine  = "Bambu Lab A1 mini 0.4 nozzle"
	a1miniProcess  = "0.20mm Standard @BBL A1M"
	a1miniFilament = "Bambu PLA Basic @BBL A1M"
)

// profileKeys are a profile's own: a preset does not take them from its
// parent or from what it includes.
var profileKeys = []string{"name", "type", "from", "inherits", "include", "instantiation", "setting_id"}

// profileIndex finds Bambu Lab system profiles by name.
type profileIndex struct {
	dir   string                       // the directory holding BBL.json
	paths map[string]map[string]string // type -> name -> file
}

// profileDirCandidates are where Bambu Studio keeps the system profiles:
// the copy it keeps up to date in its data directory, then the one shipped
// with the program.
func profileDirCandidates(slicer string) []string {
	var c []string
	if dir, err := os.UserConfigDir(); err == nil {
		c = append(c, filepath.Join(dir, "BambuStudio", "system"))
	}
	if slicer != "" {
		if real, err := filepath.EvalSymlinks(slicer); err == nil {
			slicer = real
		}
		bin := filepath.Dir(slicer)
		c = append(c,
			filepath.Join(bin, "resources", "profiles"),
			filepath.Join(bin, "..", "resources", "profiles"),
			filepath.Join(bin, "..", "Resources", "profiles"), // macOS app bundle
			filepath.Join(bin, "..", "share", "BambuStudio", "resources", "profiles"),
			filepath.Join(bin, "..", "share", "bambu-studio", "resources", "profiles"),
		)
	}
	return c
}

// findProfiles opens the system profiles: those in configured, else the
// first of the usual places that has them.
func findProfiles(configured, slicer string) (*profileIndex, error) {
	if configured != "" {
		idx, err := openProfiles(expandHome(configured))
		if err != nil {
			return nil, fmt.Errorf("設定ファイルの slicer.profiles_dir: %w", err)
		}
		return idx, nil
	}
	for _, dir := range profileDirCandidates(slicer) {
		if idx, err := openProfiles(dir); err == nil {
			return idx, nil
		}
	}
	return nil, errors.New("Bambu Studioのプロファイル(BBL.json)が見つかりません。" +
		"設定ファイルの slicer.profiles_dir に、BBL.json と BBL フォルダのあるディレクトリを書いてください" +
		"(Linux の例: ~/.config/BambuStudio/system)")
}

// openProfiles reads the index BBL.json in dir.
func openProfiles(dir string) (*profileIndex, error) {
	b, err := os.ReadFile(filepath.Join(dir, "BBL.json"))
	if err != nil {
		return nil, err
	}
	var lists map[string]json.RawMessage
	if err := json.Unmarshal(b, &lists); err != nil {
		return nil, fmt.Errorf("%s を読めません: %w", filepath.Join(dir, "BBL.json"), err)
	}
	idx := &profileIndex{dir: dir, paths: map[string]map[string]string{}}
	for _, typ := range []string{profMachine, profProcess, profFilament, profMachineModel} {
		var entries []struct {
			Name    string `json:"name"`
			SubPath string `json:"sub_path"`
		}
		if raw, ok := lists[typ+"_list"]; ok {
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, fmt.Errorf("%s の %s_list を読めません: %w", filepath.Join(dir, "BBL.json"), typ, err)
			}
		}
		idx.paths[typ] = map[string]string{}
		for _, e := range entries {
			idx.paths[typ][e.Name] = filepath.Join(dir, "BBL", filepath.FromSlash(e.SubPath))
		}
	}
	if len(idx.paths[profMachine]) == 0 {
		return nil, fmt.Errorf("%s にプリンタのプロファイルがありません", filepath.Join(dir, "BBL.json"))
	}
	return idx, nil
}

// load returns the profile ref of type typ with its layers resolved. ref is
// a system profile's name, or the path of a profile file (such as a user
// preset Bambu Studio saved), whose parents are looked up by name.
func (idx *profileIndex) load(typ, ref string) (map[string]any, error) {
	var (
		p   map[string]any
		err error
	)
	if strings.HasSuffix(strings.ToLower(ref), ".json") {
		p, err = readProfile(expandHome(ref))
		if err == nil && p["from"] == nil {
			p["from"] = "User" // the command line refuses a profile without it
		}
	} else {
		path, ok := idx.paths[typ][ref]
		if !ok {
			return nil, idx.notFound(typ, ref)
		}
		p, err = readProfile(path)
	}
	if err != nil {
		return nil, err
	}
	if t, ok := p["type"].(string); ok && t != typ {
		return nil, fmt.Errorf("%s は %s のプロファイルです(%s のものを指定してください)", ref, t, typ)
	}
	p, err = idx.resolve(typ, p, 0)
	if err != nil {
		return nil, fmt.Errorf("プロファイル %s: %w", ref, err)
	}
	if p["type"] == nil {
		p["type"] = typ
	}
	return p, nil
}

func (idx *profileIndex) notFound(typ, ref string) error {
	// Suggest the profiles for the same printer: "... @BBL A1M" has "BBL A1M".
	var near []string
	if _, tag, ok := strings.Cut(ref, "@"); ok {
		tag = strings.ToLower(strings.TrimSpace(tag))
		for name := range idx.paths[typ] {
			if strings.Contains(strings.ToLower(name), tag) && !strings.Contains(name, "template") {
				near = append(near, name)
			}
		}
	}
	// Exact tag first: "@BBL A1M" before "@BBL A1M 0.2 nozzle".
	_, want, _ := strings.Cut(ref, "@")
	exact := func(name string) bool {
		_, tag, _ := strings.Cut(name, "@")
		return strings.EqualFold(strings.TrimSpace(tag), strings.TrimSpace(want))
	}
	sort.Slice(near, func(i, j int) bool {
		if exact(near[i]) != exact(near[j]) {
			return exact(near[i])
		}
		return near[i] < near[j]
	})
	msg := fmt.Sprintf("%s のプロファイル %q が %s にありません", typ, ref, idx.dir)
	if len(near) > 0 {
		if len(near) > 15 {
			near = near[:15]
		}
		msg += "。候補:\n  " + strings.Join(near, "\n  ")
	}
	return errors.New(msg)
}

func readProfile(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p map[string]any
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("%s を読めません: %w", path, err)
	}
	return p, nil
}

// resolve lays the profile over its parent and the templates it includes,
// the way Bambu Studio builds a preset: parent, then includes, then the
// profile's own values.
func (idx *profileIndex) resolve(typ string, p map[string]any, depth int) (map[string]any, error) {
	if depth > 20 {
		return nil, errors.New("inherits / include が循環しています")
	}
	out := map[string]any{}
	if parent, _ := p["inherits"].(string); parent != "" {
		base, err := idx.byName(typ, parent, depth)
		if err != nil {
			return nil, err
		}
		copyValues(out, base)
	}
	for _, name := range includes(p["include"]) {
		inc, err := idx.byName(typ, name, depth)
		if err != nil {
			return nil, err
		}
		copyValues(out, inc)
	}
	for k, v := range p {
		if k != "include" {
			out[k] = v
		}
	}
	return out, nil
}

func (idx *profileIndex) byName(typ, name string, depth int) (map[string]any, error) {
	path, ok := idx.paths[typ][name]
	if !ok {
		return nil, fmt.Errorf("%s が参照する %q が見つかりません", typ, name)
	}
	p, err := readProfile(path)
	if err != nil {
		return nil, err
	}
	return idx.resolve(typ, p, depth+1)
}

// copyValues copies src's settings into dst, leaving out the keys that
// belong to a profile itself.
func copyValues(dst, src map[string]any) {
	for k, v := range src {
		if !slices.Contains(profileKeys, k) {
			dst[k] = v
		}
	}
}

// includes reads "include": one name, or a list of names.
func includes(v any) []string {
	switch v := v.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		var names []string
		for _, n := range v {
			if s, ok := n.(string); ok && s != "" {
				names = append(names, s)
			}
		}
		return names
	}
	return nil
}

// sliceProfiles are the resolved profiles for one slice.
type sliceProfiles struct {
	Machine   map[string]any
	Process   map[string]any
	Filaments []map[string]any
	BedType   string // the build plate, also in Process as curr_bed_type
	BedWhy    string // why that plate
}

// loadSliceProfiles resolves the profiles named in the config file and
// checks that they fit together and fit the printer.
func loadSliceProfiles(cfg config, slicer string) (*sliceProfiles, error) {
	sc := cfg.Slicer
	if sc.Machine == "" || sc.Process == "" || len(sc.Filaments) == 0 {
		return nil, missingProfilesError(cfg)
	}
	idx, err := findProfiles(sc.ProfilesDir, slicer)
	if err != nil {
		return nil, err
	}
	sp := &sliceProfiles{}
	if sp.Machine, err = idx.load(profMachine, sc.Machine); err != nil {
		return nil, err
	}
	if sp.Process, err = idx.load(profProcess, sc.Process); err != nil {
		return nil, err
	}
	for _, f := range sc.Filaments {
		p, err := idx.load(profFilament, f)
		if err != nil {
			return nil, err
		}
		sp.Filaments = append(sp.Filaments, p)
	}

	model, _ := sp.Machine["printer_model"].(string)
	if cfg.PrinterModel != "" && normModel(model) != normModel(cfg.PrinterModel) {
		return nil, fmt.Errorf("slicer.machine の %s は %s 用です(このプリンタは %s)", sc.Machine, model, cfg.PrinterModel)
	}
	// A process or filament lists the machines it is made for; an empty
	// list means any. A user preset's machine counts as the system one it
	// inherits from.
	machines := []string{str(sp.Machine["name"]), str(sp.Machine["inherits"])}
	check := func(p map[string]any, what, ref string) error {
		list := stringList(p["compatible_printers"])
		if len(list) == 0 {
			return nil
		}
		for _, m := range machines {
			if m != "" && slices.Contains(list, m) {
				return nil
			}
		}
		return fmt.Errorf("slicer.%s の %s は %s 用ではありません(対応: %s)", what, ref, sc.Machine, strings.Join(list, ", "))
	}
	if err := check(sp.Process, "process", sc.Process); err != nil {
		return nil, err
	}
	for i, f := range sp.Filaments {
		if err := check(f, "filaments", sc.Filaments[i]); err != nil {
			return nil, err
		}
	}

	// The plate: asked for, else the one a user's process preset names.
	want, err := parseBedType(sc.BedType)
	if err != nil {
		return nil, fmt.Errorf("slicer.bed_type: %w", err)
	}
	if want == "" {
		if want, err = parseBedType(str(sp.Process["curr_bed_type"])); err != nil {
			return nil, fmt.Errorf("slicer.process の curr_bed_type: %w", err)
		}
	}
	if sp.BedType, sp.BedWhy, err = chooseBedType(want, idx.printerBeds(sp.Machine), sp.Filaments); err != nil {
		return nil, err
	}
	if want != "" && sc.BedType == "" {
		sp.BedWhy = "slicer.process で指定"
	}
	sp.Process["curr_bed_type"] = sp.BedType
	return sp, nil
}

func stringList(v any) []string {
	l, _ := v.([]any)
	var s []string
	for _, x := range l {
		if t, ok := x.(string); ok {
			s = append(s, t)
		}
	}
	return s
}

func missingProfilesError(cfg config) error {
	return fmt.Errorf("スライスの設定(プリンタ・プロセス・フィラメント)が入っていないので、設定ファイル %s の slicer に、使うプロファイルを書いてください。例:\n"+
		"  slicer:\n"+
		"    machine: %s\n"+
		"    process: %s\n"+
		"    filaments:\n"+
		"      - %s\n"+
		"Bambu Studioで開いてプロジェクト(.3mf)として保存し直しても印刷できます",
		cfg.path, a1miniMachine, a1miniProcess, a1miniFilament)
}

// write saves the profiles into dir and returns the slicer arguments that
// load them.
func (sp *sliceProfiles) write(dir string) ([]string, error) {
	save := func(name string, p map[string]any) (string, error) {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return "", err
		}
		path := filepath.Join(dir, name)
		return path, os.WriteFile(path, b, 0o644)
	}
	machine, err := save("machine.json", sp.Machine)
	if err != nil {
		return nil, err
	}
	process, err := save("process.json", sp.Process)
	if err != nil {
		return nil, err
	}
	var filaments []string
	for i, f := range sp.Filaments {
		path, err := save(fmt.Sprintf("filament_%d.json", i+1), f)
		if err != nil {
			return nil, err
		}
		filaments = append(filaments, path)
	}
	return []string{
		"--load-settings", machine + ";" + process,
		"--load-filaments", strings.Join(filaments, ";"),
	}, nil
}

// describe names the profiles for messages.
func (sp *sliceProfiles) describe() string {
	var f []string
	for _, p := range sp.Filaments {
		f = append(f, str(p["name"]))
	}
	return fmt.Sprintf("プリンタ %s / プロセス %s / フィラメント %s / プレート %s(%s)", str(sp.Machine["name"]), str(sp.Process["name"]), strings.Join(f, ", "), sp.BedType, sp.BedWhy)
}
