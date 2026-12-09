package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// print, upload and slice take a MakerWorld model's URL: bambuctl picks
// one of its print profiles, downloads the profile's 3MF (a Bambu Studio
// project) with the Bambu Lab account of bambuctl login, then goes on as
// with a local 3MF.

// makerWorldURL is where MakerWorld's API is; tests point it at a fake.
var makerWorldURL = "https://makerworld.com"

var makerWorldClient = &http.Client{Timeout: 5 * time.Minute}

var (
	mwModelRe   = regexp.MustCompile(`/models/(\d+)`)
	mwProfileRe = regexp.MustCompile(`profileId-(\d+)`)
	nozzleRe    = regexp.MustCompile(`(\d+(?:\.\d+)?) nozzle`)
	safeNameRe  = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// isMakerWorld tells a MakerWorld URL from a file name.
func isMakerWorld(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") &&
		(u.Host == "makerworld.com" || u.Host == "www.makerworld.com")
}

// parseMakerWorld reads the model and, if the URL names one, the print
// profile: https://makerworld.com/ja/models/12703-bambu-bed-scraper#profileId-12705
func parseMakerWorld(s string) (model, profile int64, err error) {
	u, err := url.Parse(s)
	if err != nil {
		return 0, 0, err
	}
	m := mwModelRe.FindStringSubmatch(u.Path)
	if m == nil {
		return 0, 0, fmt.Errorf("%s はモデルの URL ではありません(https://makerworld.com/ja/models/番号-名前 の形)", s)
	}
	model, _ = strconv.ParseInt(m[1], 10, 64)
	if p := mwProfileRe.FindStringSubmatch(u.Fragment); p != nil {
		profile, _ = strconv.ParseInt(p[1], 10, 64)
	}
	return model, profile, nil
}

// mwDesign is a MakerWorld model as its API describes it.
type mwDesign struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	License       string `json:"license"`
	DesignCreator struct {
		Name string `json:"name"`
	} `json:"designCreator"`
	Instances []mwInstance `json:"instances"`
}

// mwInstance is one print profile of a model.
type mwInstance struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	IsDefault     bool   `json:"isDefault"`
	DownloadCount int    `json:"downloadCount"`
	PrintCount    int    `json:"printCount"`
	NeedAMS       bool   `json:"needAms"`
	ProfileID     int64  `json:"profileId"` // the profile's file: changes when it is uploaded again
	Extention     struct {
		ModelInfo struct {
			F3MF struct {
				Size int64 `json:"size"`
			} `json:"f3mf"`
			Compatibility struct {
				DevProductName string  `json:"devProductName"`
				NozzleDiameter float64 `json:"nozzleDiameter"`
			} `json:"compatibility"`
			Plates []json.RawMessage `json:"plates"`
		} `json:"modelInfo"`
	} `json:"extention"`
}

func (in mwInstance) printer() string {
	return in.Extention.ModelInfo.Compatibility.DevProductName
}

func (in mwInstance) nozzle() float64 {
	return in.Extention.ModelInfo.Compatibility.NozzleDiameter
}

func (in mwInstance) describe() string {
	return fmt.Sprintf("%q(%s、%.1f mm ノズル)", strings.TrimSpace(in.Title), in.printer(), in.nozzle())
}

func mwGet(ctx context.Context, path, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", makerWorldURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "bambuctl/"+buildVersion())
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return makerWorldClient.Do(req)
}

func mwJSON(ctx context.Context, path, token string, v any) error {
	resp, err := mwGet(ctx, path, token)
	if err != nil {
		return fmt.Errorf("MakerWorld につながりません: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(body, &e)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			if token != "" {
				return fmt.Errorf("MakerWorld に断られました(%s)。ログインの期限が切れたかもしれません。bambuctl login をやり直してください", firstNonEmpty(e.Error, resp.Status))
			}
		case http.StatusNotFound:
			return errors.New("MakerWorld にそのモデルがありません")
		}
		return fmt.Errorf("MakerWorld が %s を返しました: %s", resp.Status, e.Error)
	}
	return json.Unmarshal(body, v)
}

// machineNozzle is the nozzle of the slicer's machine profile, 0.4 if it
// does not say.
func machineNozzle(cfg config) float64 {
	if m := nozzleRe.FindStringSubmatch(cfg.Slicer.Machine); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			return v
		}
	}
	return 0.4
}

// pickInstance chooses the print profile: the one the URL names, else the
// most printed one made for this printer and nozzle.
func pickInstance(d mwDesign, profile int64, cfg config) (mwInstance, error) {
	fits := func(in mwInstance) bool {
		return (cfg.PrinterModel == "" || normModel(in.printer()) == normModel(cfg.PrinterModel)) &&
			math.Abs(in.nozzle()-machineNozzle(cfg)) < 0.01
	}
	if profile != 0 {
		for _, in := range d.Instances {
			if in.ID == profile {
				if cfg.PrinterModel != "" && normModel(in.printer()) != normModel(cfg.PrinterModel) {
					return in, fmt.Errorf("プロファイル %s は %s 用です(このプリンタは %s)。URL の #profileId- を外すと、このプリンタ用のプロファイルを選びます", in.describe(), in.printer(), cfg.PrinterModel)
				}
				return in, nil
			}
		}
		return mwInstance{}, fmt.Errorf("モデル %q にプロファイル %d がありません", d.Title, profile)
	}
	var cands []mwInstance
	for _, in := range d.Instances {
		if fits(in) {
			cands = append(cands, in)
		}
	}
	if len(cands) == 0 {
		var have []string
		for _, in := range d.Instances {
			if p := fmt.Sprintf("%s %.1f mm", in.printer(), in.nozzle()); !slices.Contains(have, p) {
				have = append(have, p)
			}
		}
		return mwInstance{}, fmt.Errorf("モデル %q に %s(%.1f mm ノズル)用のプロファイルがありません。あるのは %s 用です。URL の末尾に #profileId-番号 を付けると、ほかのプロファイルを選べます", d.Title, cfg.PrinterModel, machineNozzle(cfg), strings.Join(have, "、"))
	}
	slices.SortStableFunc(cands, func(a, b mwInstance) int {
		if a.IsDefault != b.IsDefault {
			if a.IsDefault {
				return -1
			}
			return 1
		}
		return (b.PrintCount + b.DownloadCount) - (a.PrintCount + a.DownloadCount)
	})
	return cands[0], nil
}

// fetchMakerWorld downloads the 3MF of the URL's model and returns its
// path. Downloads are kept in the cache, so printing it again is quick.
func fetchMakerWorld(ctx context.Context, rawURL string, cfg config, logf func(string, ...any)) (string, error) {
	model, profile, err := parseMakerWorld(rawURL)
	if err != nil {
		return "", err
	}
	var d mwDesign
	if err := mwJSON(ctx, fmt.Sprintf("/api/v1/design-service/design/%d", model), "", &d); err != nil {
		return "", err
	}
	in, err := pickInstance(d, profile, cfg)
	if err != nil {
		return "", err
	}
	logf("MakerWorld: %q(作者 %s、ライセンス %s)", d.Title, firstNonEmpty(d.DesignCreator.Name, "不明"), firstNonEmpty(d.License, "不明"))
	how := "URL で指定"
	if profile == 0 {
		how = "このプリンタ用で印刷数が多いもの"
	}
	logf("プロファイル: %s #profileId-%d(%s)", in.describe(), in.ID, how)
	if in.NeedAMS {
		logf("このプロファイルは AMS を使います。-ams でスロットを割り当ててください")
	}

	name := strings.Trim(safeNameRe.ReplaceAllString(d.Title, "_"), "_.-")
	if len(name) > 60 {
		name = strings.TrimRight(name[:60], "_.-")
	}
	if name == "" {
		name = fmt.Sprintf("makerworld-%d", d.ID)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	// updateTime changes every day (with the counts), so the profile's
	// file and its size tell versions apart.
	dir := filepath.Join(cache, "bambuctl", "makerworld", fmt.Sprintf("%d-%d-%d", in.ID, in.ProfileID, in.Extention.ModelInfo.F3MF.Size))
	path := filepath.Join(dir, name+".3mf")
	if _, err := os.Stat(path); err == nil {
		logf("ダウンロード済みのものを使います: %s", path)
		return path, nil
	}

	tok, err := loadToken()
	if err != nil {
		return "", err
	}
	var link struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := mwJSON(ctx, fmt.Sprintf("/api/v1/design-service/instance/%d/f3mf?type=download", in.ID), tok.AccessToken, &link); err != nil {
		return "", err
	}
	if link.URL == "" {
		return "", errors.New("MakerWorld がダウンロードの URL を返しませんでした")
	}
	if err := download3MF(ctx, link.URL, dir, path); err != nil {
		return "", err
	}
	logf("ダウンロードしました: %s", path)
	return path, nil
}

// download3MF saves the file at link as path, whole or not at all.
func download3MF(ctx context.Context, link, dir, path string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "bambuctl/"+buildVersion())
	resp, err := makerWorldClient.Do(req)
	if err != nil {
		return fmt.Errorf("3MF をダウンロードできません: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("3MF をダウンロードできません: %s", resp.Status)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := io.Copy(f, io.LimitReader(resp.Body, 1<<30)); err != nil {
		f.Close()
		return fmt.Errorf("3MF のダウンロードが途中で止まりました: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	// A 3MF is a zip: refuse an error page saved under the name.
	head := make([]byte, 4)
	if g, err := os.Open(f.Name()); err == nil {
		io.ReadFull(g, head)
		g.Close()
	}
	if string(head) != "PK\x03\x04" {
		return errors.New("MakerWorld から届いたものが 3MF ではありません")
	}
	return os.Rename(f.Name(), path)
}
