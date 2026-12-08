package main

import (
	"archive/zip"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var plateGcodeRe = regexp.MustCompile(`^Metadata/plate_(\d+)\.gcode$`)

// slicedPlates lists the plate numbers that carry sliced G-code in a 3MF.
// The printer prints Metadata/plate_N.gcode from inside the archive, so a 3MF
// saved as a project but never sliced (or exported without G-code) cannot be
// printed.
func slicedPlates(path string) ([]int, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%sを3MF(zip)として開けません: %w", path, err)
	}
	defer zr.Close()
	var plates []int
	for _, f := range zr.File {
		if m := plateGcodeRe.FindStringSubmatch(f.Name); m != nil {
			n, _ := strconv.Atoi(m[1])
			plates = append(plates, n)
		}
	}
	sort.Ints(plates)
	return plates, nil
}

// checkPlate verifies that path is a sliced 3MF containing plate.
func checkPlate(path string, plate int) error {
	if !strings.HasSuffix(strings.ToLower(path), ".3mf") {
		return fmt.Errorf("%s は .3mf ではありません。Bambu Studioの「エクスポート → スライス済みプレートファイルをエクスポート」で作った .gcode.3mf を指定してください", path)
	}
	plates, err := slicedPlates(path)
	if err != nil {
		return err
	}
	if len(plates) == 0 {
		return fmt.Errorf("%s にスライス済みのG-codeがありません。スライスしてから「スライス済みプレートファイルをエクスポート」で保存してください", path)
	}
	for _, p := range plates {
		if p == plate {
			return nil
		}
	}
	return fmt.Errorf("%s にプレート%dのG-codeがありません(スライス済みのプレート: %v)。-plate で指定してください", path, plate, plates)
}
