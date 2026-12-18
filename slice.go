package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Unsliced project 3MFs are sliced with the Bambu Studio command line, the
// way bambuddy's slicer service does it: the project's own embedded settings
// (printer, process, filaments, as saved in Bambu Studio) are used as they
// are, so the result is what "Slice plate" in the GUI would give.
//
//	bambu-studio --slice N --outputdir DIR --export-3mf OUT.gcode.3mf IN.3mf
//
// Files with shapes only (STL, OBJ, STEP, or a 3MF without project
// settings) are sliced with the profiles named in the config file
// (profiles.go), passed with --load-settings and --load-filaments.

const projectSettingsPath = "Metadata/project_settings.config"

// sliceConfig is the slicer section of the config file.
type sliceConfig struct {
	Path    string        `yaml:"path"`    // Bambu Studio executable; empty: look in the usual places
	Timeout time.Duration `yaml:"timeout"` // how long one slice may take
	Save    bool          `yaml:"save"`    // keep the sliced file next to the input

	// Profiles for files that carry no settings: a system profile's name
	// or the path of a profile file.
	Machine   string   `yaml:"machine"`
	Process   string   `yaml:"process"`
	Filaments []string `yaml:"filaments"`
	// BedType is the build plate (curr_bed_type, or a short name such as
	// textured); empty: the printer's own, if the filaments can use it.
	BedType string `yaml:"bed_type"`
	// ProfilesDir holds BBL.json; empty: look in the usual places.
	ProfilesDir string `yaml:"profiles_dir"`
}

// modelExts are the files that can be sliced. Only a 3MF can carry the
// settings to slice with, or G-code that is already sliced.
var modelExts = []string{".3mf", ".stl", ".obj", ".step", ".stp"}

func isModelFile(path string) bool {
	for _, ext := range modelExts {
		if strings.HasSuffix(strings.ToLower(path), ext) {
			return true
		}
	}
	return false
}

// slicerCandidates are the usual install locations of Bambu Studio.
func slicerCandidates() []string {
	switch runtime.GOOS {
	case "darwin":
		home, _ := os.UserHomeDir()
		return []string{
			"/Applications/BambuStudio.app/Contents/MacOS/BambuStudio",
			filepath.Join(home, "Applications/BambuStudio.app/Contents/MacOS/BambuStudio"),
		}
	case "windows":
		var c []string
		for _, env := range []string{"ProgramFiles", "ProgramW6432", "LOCALAPPDATA"} {
			if dir := os.Getenv(env); dir != "" {
				c = append(c, filepath.Join(dir, "Bambu Studio", "bambu-studio.exe"))
			}
		}
		return c
	}
	return []string{"/usr/bin/bambu-studio", "/usr/local/bin/bambu-studio", "/opt/bambu-studio/bin/bambu-studio"}
}

// findSlicer returns the Bambu Studio executable: the configured one, the
// BAMBU_STUDIO environment variable, a usual install location, or one on PATH.
func findSlicer(configured string) (string, error) {
	if configured == "" {
		configured = os.Getenv("BAMBU_STUDIO")
	}
	if configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", fmt.Errorf("Bambu Studioが見つかりません(設定ファイルの slicer.path): %w", err)
		}
		return configured, nil
	}
	for _, c := range slicerCandidates() {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	for _, name := range []string{"bambu-studio", "BambuStudio", "bambu-studio.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("スライスに使うBambu Studioが見つかりません。設定ファイルの slicer.path に実行ファイルの場所を書いてください")
}

// projectSettings reports whether a 3MF carries Bambu Studio's project
// settings, and the printer they are for, e.g. "Bambu Lab A1 mini" ("" if
// they do not say).
func projectSettings(path string) (found bool, model string, err error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return false, "", fmt.Errorf("%sを3MF(zip)として開けません: %w", path, err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != projectSettingsPath {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return false, "", err
		}
		defer r.Close()
		var s struct {
			PrinterModel string `json:"printer_model"`
		}
		if json.NewDecoder(r).Decode(&s) != nil {
			return true, "", nil
		}
		return true, s.PrinterModel, nil
	}
	return false, "", nil
}

// normModel makes "Bambu Lab A1 mini", "A1 Mini" and "A1M" compare equal.
func normModel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "bambu lab")
	s = strings.ReplaceAll(s, " ", "")
	if s == "a1m" {
		s = "a1mini"
	}
	return s
}

// checkPrinterModel refuses a 3MF set up for another printer: G-code for a
// bigger machine can drive an A1 mini's head off its bed. want "" disables it.
func checkPrinterModel(path, want string) error {
	if want == "" {
		return nil
	}
	_, got, err := projectSettings(path)
	if err != nil || got == "" {
		return err
	}
	if normModel(got) != normModel(want) {
		return fmt.Errorf("%s は %s 用の設定です(このプリンタは %s)。Bambu Studioでプリンタを切り替えて保存し直してください。確認を外すには設定ファイルの printer_model を空にします", filepath.Base(path), got, want)
	}
	return nil
}

// slicedName is the name of the sliced output for an input file:
// box.3mf -> box.gcode.3mf.
func slicedName(input string) string {
	return subtaskName(filepath.Base(input)) + ".gcode.3mf"
}

// slicerResult is the result.json Bambu Studio writes into --outputdir.
type slicerResult struct {
	ReturnCode  int    `json:"return_code"`
	ErrorString string `json:"error_string"`
}

// sliceProject slices plate of input into dir and returns the path of the
// sliced .gcode.3mf. settings are the arguments that load the profiles to
// slice with; none for a project, which carries its own.
func sliceProject(ctx context.Context, slicer, input string, plate int, dir string, settings []string) (string, error) {
	abs, err := filepath.Abs(input)
	if err != nil {
		return "", err
	}
	name := slicedName(input)
	args := append([]string{
		"--slice", strconv.Itoa(plate),
		"--outputdir", dir,
		"--export-3mf", name,
	}, settings...)
	cmd := exec.CommandContext(ctx, slicer, append(args, abs)...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", fmt.Errorf("スライスが時間内に終わりませんでした(設定ファイルの slicer.timeout で延ばせます): %w", ctx.Err())
	}

	var res slicerResult
	if b, err := os.ReadFile(filepath.Join(dir, "result.json")); err == nil {
		json.Unmarshal(b, &res)
	}
	output := filepath.Join(dir, name)
	if _, err := os.Stat(output); runErr != nil || res.ReturnCode != 0 || err != nil {
		msg := res.ErrorString
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = "スライス結果のファイルができませんでした"
		}
		err := fmt.Errorf("スライスに失敗しました: %s\n--- Bambu Studioの出力(末尾) ---\n%s", msg, tail(out.String(), 20))
		if strings.Contains(out.String(), "OSMesa") {
			err = fmt.Errorf("%w\n%s", err, osmesaHint)
		}
		if strings.Contains(out.String(), "does not support filament") {
			err = fmt.Errorf("%w\n%s", err, bedTypeHint)
		}
		return "", err
	}
	return output, nil
}

// bedTypeHint explains a plate the filament cannot be used on. bambuctl
// picks a plate for a file with shapes only, so this is a project's own.
const bedTypeHint = "ヒント: 造形プレートとフィラメントが合いません。プロジェクト(.3mf)なら、Bambu Studio でプレートの種類を変えて保存し直してください。" +
	"形状だけのファイルなら、設定ファイルの slicer.bed_type か -bed-type でプレートを指定できます(textured、smooth など)"

// osmesaHint explains a crash while drawing the plate thumbnails. On Linux
// the Bambu Studio command line draws them with OSMesa, off screen, when the
// file has none: always for a file with shapes only.
const osmesaHint = "ヒント: Linux の Bambu Studio は、プレートのサムネイル画像を OSMesa で描きます。" +
	"OSMesa のライブラリを入れてから、もう一度実行してください" +
	"(Debian / Ubuntu: sudo apt install libosmesa6、Fedora: sudo dnf install mesa-libOSMesa)"

func tail(s string, lines int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > lines {
		l = l[len(l)-lines:]
	}
	return strings.Join(l, "\n")
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// preparedFile is a file ready to upload.
type preparedFile struct {
	Path       string // what to upload
	RemoteName string // default name on the SD card
	Sliced     bool   // Path was made by slicing
	cleanup    func()
}

func (p *preparedFile) Close() {
	if p.cleanup != nil {
		p.cleanup()
	}
}

// prepare checks that input can be printed on plate, slicing it first if it
// is a project that has not been sliced. savePath, if not empty, receives a
// copy of the sliced file.
func prepare(input string, plate int, cfg config, savePath string, logf func(string, ...any)) (*preparedFile, error) {
	return prepareCtx(context.Background(), input, plate, cfg, savePath, logf)
}

// prepareCtx is prepare that stops slicing when ctx ends.
func prepareCtx(ctx context.Context, input string, plate int, cfg config, savePath string, logf func(string, ...any)) (*preparedFile, error) {
	base := filepath.Base(input)
	if !isModelFile(input) {
		return nil, fmt.Errorf("%s は .3mf / .stl / .obj / .step のどれでもありません", input)
	}
	project := false
	if strings.HasSuffix(strings.ToLower(input), ".3mf") {
		plates, err := slicedPlates(input)
		if err != nil {
			return nil, err
		}
		if project, _, err = projectSettings(input); err != nil {
			return nil, err
		}
		if err := checkPrinterModel(input, cfg.PrinterModel); err != nil {
			return nil, err
		}
		if len(plates) > 0 {
			if err := checkPlate(input, plate); err != nil {
				return nil, err
			}
			return &preparedFile{Path: input, RemoteName: base}, nil
		}
	}
	if !project && plate != 1 {
		return nil, fmt.Errorf("%s は形状だけのファイルなので、プレートは1つです(-plate 1)", base)
	}

	slicer, err := findSlicer(cfg.Slicer.Path)
	if err != nil {
		return nil, fmt.Errorf("%s はスライスされていません。%w", base, err)
	}
	var profiles *sliceProfiles
	if !project {
		if profiles, err = loadSliceProfiles(cfg, slicer); err != nil {
			return nil, fmt.Errorf("%s は形状だけのファイルです。%w", base, err)
		}
	}
	dir, err := os.MkdirTemp("", "bambuctl-slice-")
	if err != nil {
		return nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	var settings []string
	if project {
		logf("%s はスライスされていないので、Bambu Studioでプレート%dをスライスします(%s)", base, plate, slicer)
	} else {
		if settings, err = profiles.write(dir); err != nil {
			cleanup()
			return nil, err
		}
		logf("%s にはスライスの設定がないので、設定ファイルのプロファイルでスライスします(%s)", base, slicer)
		logf("  %s", profiles.describe())
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Slicer.Timeout)
	defer cancel()
	began := time.Now()
	out, err := sliceProject(ctx, slicer, input, plate, dir, settings)
	if err == nil {
		err = checkPlate(out, plate)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	logf("スライス完了(%.0f秒)", time.Since(began).Seconds())
	if savePath != "" {
		if err := copyFile(savePath, out); err != nil {
			cleanup()
			return nil, fmt.Errorf("スライス済みファイルを保存できません: %w", err)
		}
		logf("スライス済みファイルを保存しました: %s", savePath)
	}
	return &preparedFile{Path: out, RemoteName: slicedName(input), Sliced: true, cleanup: cleanup}, nil
}

// defaultSavePath is where a sliced file is kept: next to the input, never
// over it (an unsliced file may already be named .gcode.3mf).
func defaultSavePath(input string) string {
	p := filepath.Join(filepath.Dir(input), slicedName(input))
	if filepath.Clean(p) == filepath.Clean(input) {
		p = filepath.Join(filepath.Dir(input), subtaskName(filepath.Base(input))+".sliced.gcode.3mf")
	}
	return p
}
