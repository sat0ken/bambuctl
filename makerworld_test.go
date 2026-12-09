package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIsMakerWorld(t *testing.T) {
	for s, want := range map[string]bool{
		"https://makerworld.com/ja/models/12703-bambu-bed-scraper?from=recommend#profileId-12705": true,
		"https://www.makerworld.com/en/models/12703":                                              true,
		"https://makerworld.com.cn/zh/models/1":                                                   false,
		"https://example.com/models/1":                                                            false,
		"model.3mf":                                                                               false,
		"/tmp/makerworld.com/models/1.3mf":                                                        false,
	} {
		if got := isMakerWorld(s); got != want {
			t.Errorf("isMakerWorld(%q) = %v", s, got)
		}
	}
}

func TestParseMakerWorld(t *testing.T) {
	for _, c := range []struct {
		in             string
		model, profile int64
	}{
		{"https://makerworld.com/ja/models/12703-bambu-bed-scraper?from=recommend#profileId-12705", 12703, 12705},
		{"https://makerworld.com/en/models/12703-bambu-bed-scraper", 12703, 0},
		{"https://makerworld.com/models/42#profileId-7", 42, 7},
	} {
		m, p, err := parseMakerWorld(c.in)
		if err != nil || m != c.model || p != c.profile {
			t.Errorf("%s: %d %d %v", c.in, m, p, err)
		}
	}
	if _, _, err := parseMakerWorld("https://makerworld.com/ja/@someone"); err == nil {
		t.Error("a user page was taken as a model")
	}
}

func instance(id int64, printer string, nozzle float64, def bool, prints int) mwInstance {
	var in mwInstance
	in.ID, in.Title, in.IsDefault, in.PrintCount = id, fmt.Sprintf("profile %d", id), def, prints
	in.ProfileID = id * 1000
	in.Extention.ModelInfo.F3MF.Size = 12345
	in.Extention.ModelInfo.Compatibility.DevProductName = printer
	in.Extention.ModelInfo.Compatibility.NozzleDiameter = nozzle
	return in
}

func TestPickInstance(t *testing.T) {
	cfg := defaultConfig() // A1 mini, 0.4 nozzle
	d := mwDesign{Title: "Thing", Instances: []mwInstance{
		instance(1, "X1 Carbon", 0.4, true, 900),
		instance(2, "A1 mini", 0.4, false, 10),
		instance(3, "A1 mini", 0.4, false, 50),
		instance(4, "A1 mini", 0.2, false, 999),
	}}
	pick := func(profile int64, cfg config) int64 {
		t.Helper()
		in, err := pickInstance(d, profile, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return in.ID
	}
	if got := pick(0, cfg); got != 3 {
		t.Errorf("most printed A1 mini 0.4: got %d", got)
	}
	d.Instances[1].IsDefault = true
	if got := pick(0, cfg); got != 2 {
		t.Errorf("default A1 mini 0.4: got %d", got)
	}
	if got := pick(3, cfg); got != 3 {
		t.Errorf("named: got %d", got)
	}
	cfg.Slicer.Machine = "Bambu Lab A1 mini 0.2 nozzle"
	if got := pick(0, cfg); got != 4 {
		t.Errorf("0.2 nozzle: got %d", got)
	}
	cfg = defaultConfig()

	if _, err := pickInstance(d, 1, cfg); err == nil || !strings.Contains(err.Error(), "X1 Carbon 用") {
		t.Errorf("other printer's profile: %v", err)
	}
	if _, err := pickInstance(d, 99, cfg); err == nil || !strings.Contains(err.Error(), "プロファイル 99 がありません") {
		t.Errorf("missing profile: %v", err)
	}
	cfg.PrinterModel = "Bambu Lab P1S"
	if _, err := pickInstance(d, 0, cfg); err == nil || !strings.Contains(err.Error(), "X1 Carbon 0.4 mm") {
		t.Errorf("no profile for the printer: %v", err)
	}
	cfg.PrinterModel = "" // no guard: any printer with this nozzle
	if got := pick(0, cfg); got != 1 {
		t.Errorf("no printer model: got %d", got)
	}
}

func zip3MF(t *testing.T) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create("3D/3dmodel.model")
	w.Write([]byte("<model/>"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// fakeMakerWorld serves model 12703 with profiles 12704 (X1) and 12705
// (A1 mini); body is what the 3MF download returns.
func fakeMakerWorld(t *testing.T, body []byte) (downloads *atomic.Int32) {
	t.Helper()
	downloads = new(atomic.Int32)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/design-service/design/12703":
			if r.Header.Get("Authorization") != "" {
				t.Error("the token was sent with a public request")
			}
			json.NewEncoder(w).Encode(mwDesign{ID: 12703, Title: "Bambu Bed Scraper!", License: "BY-NC",
				Instances: []mwInstance{instance(12704, "X1 Carbon", 0.4, true, 5), instance(12705, "A1 mini", 0.4, false, 3)}})
		case "/api/v1/design-service/instance/12705/f3mf":
			if r.Header.Get("Authorization") != "Bearer TOK" {
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"code":1,"error":"Please log in to download models."}`))
				return
			}
			fmt.Fprintf(w, `{"name":"x.3mf","url":%q}`, srv.URL+"/files/x.3mf")
		case "/files/x.3mf":
			downloads.Add(1)
			w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := makerWorldURL
	makerWorldURL = srv.URL
	t.Cleanup(func() { makerWorldURL = old })
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("BAMBU_CLOUD_TOKEN", "")
	return downloads
}

const mwTestURL = "https://makerworld.com/ja/models/12703-bambu-bed-scraper?from=recommend"

func TestFetchMakerWorld(t *testing.T) {
	file := zip3MF(t)
	downloads := fakeMakerWorld(t, file)
	var log strings.Builder
	logf := func(f string, a ...any) { fmt.Fprintf(&log, f+"\n", a...) }
	ctx := context.Background()

	if _, err := fetchMakerWorld(ctx, mwTestURL, defaultConfig(), logf); err != errNotLoggedIn {
		t.Fatalf("not logged in: %v", err)
	}
	t.Setenv("BAMBU_CLOUD_TOKEN", "WRONG")
	if _, err := fetchMakerWorld(ctx, mwTestURL, defaultConfig(), logf); err == nil || !strings.Contains(err.Error(), "bambuctl login をやり直して") {
		t.Fatalf("refused token: %v", err)
	}

	t.Setenv("BAMBU_CLOUD_TOKEN", "TOK")
	path, err := fetchMakerWorld(ctx, mwTestURL, defaultConfig(), logf)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, file) {
		t.Errorf("%s is not the downloaded file", path)
	}
	if filepath.Base(path) != "Bambu_Bed_Scraper.3mf" || filepath.Base(filepath.Dir(path)) != "12705-12705000-12345" {
		t.Errorf("path %s", path)
	}
	for _, want := range []string{`"Bambu Bed Scraper!"`, "BY-NC", "#profileId-12705", "このプリンタ用"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}
	if strings.Contains(log.String(), "TOK") {
		t.Errorf("the token was logged:\n%s", log.String())
	}

	// Again: from the cache, without asking for the token.
	t.Setenv("BAMBU_CLOUD_TOKEN", "")
	again, err := fetchMakerWorld(ctx, mwTestURL+"#profileId-12705", defaultConfig(), logf)
	if err != nil || again != path || downloads.Load() != 1 {
		t.Errorf("cache: %s %v, %d downloads", again, err, downloads.Load())
	}

	if _, err := fetchMakerWorld(ctx, mwTestURL+"#profileId-12704", defaultConfig(), logf); err == nil || !strings.Contains(err.Error(), "X1 Carbon 用") {
		t.Errorf("X1 profile on an A1 mini: %v", err)
	}
	if _, err := fetchMakerWorld(ctx, "https://makerworld.com/ja/models/1-gone", defaultConfig(), logf); err == nil || !strings.Contains(err.Error(), "モデルがありません") {
		t.Errorf("missing model: %v", err)
	}
}

func TestFetchMakerWorldNotZip(t *testing.T) {
	fakeMakerWorld(t, []byte("<html>error</html>"))
	t.Setenv("BAMBU_CLOUD_TOKEN", "TOK")
	_, err := fetchMakerWorld(context.Background(), mwTestURL, defaultConfig(), func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "3MF ではありません") {
		t.Fatalf("%v", err)
	}
	cache, _ := os.UserCacheDir()
	var left []string
	filepath.WalkDir(filepath.Join(cache, "bambuctl"), func(p string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			left = append(left, p)
		}
		return nil
	})
	if len(left) != 0 {
		t.Errorf("left behind: %q", left)
	}
}
