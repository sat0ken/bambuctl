package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeAppImage is a script that extracts like an AppImage does.
func fakeAppImage(label string) []byte {
	return []byte(`#!/bin/sh
[ "$1" = --appimage-extract ] || exit 3
mkdir -p squashfs-root/bin squashfs-root/resources/profiles
printf '#!/bin/sh\necho ` + label + `\n' > squashfs-root/bin/bambu-studio
printf '#!/bin/sh\nexec "$(dirname "$0")/bin/bambu-studio" "$@"\n' > squashfs-root/AppRun
chmod 700 squashfs-root squashfs-root/bin squashfs-root/bin/bambu-studio squashfs-root/AppRun
echo '{}' > squashfs-root/resources/profiles/BBL.json
`)
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestSlicerFetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AppImage は Linux のもの")
	}
	files := map[string][]byte{"/v1.AppImage": fakeAppImage("v1"), "/v2.AppImage": fakeAppImage("v2"), "/broken.AppImage": []byte("#!/bin/sh\nmkdir squashfs-root\n")}
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	old := fetchClient
	fetchClient = srv.Client()
	defer func() { fetchClient = old }()

	ctx, dir := context.Background(), t.TempDir()
	quiet := func(string, ...any) {}
	src := func(v, path string) slicerSource {
		return slicerSource{Version: v, URL: srv.URL + path, SHA256: strings.ToUpper(sum(files[path]))}
	}

	// Bad values are refused before anything is downloaded.
	for _, s := range []slicerSource{
		{Version: "../x", URL: srv.URL + "/v1.AppImage", SHA256: sum(files["/v1.AppImage"])},
		{Version: "v1", URL: "http://example.com/a", SHA256: sum(files["/v1.AppImage"])},
		{Version: "v1", URL: srv.URL + "/v1.AppImage", SHA256: "abc"},
	} {
		if _, err := fetchSlicer(ctx, s, dir, quiet); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("downloaded with bad values")
	}

	// A wrong checksum leaves nothing behind.
	bad := src("v1", "/v1.AppImage")
	bad.SHA256 = sum([]byte("other"))
	if _, err := fetchSlicer(ctx, bad, dir, quiet); err == nil || !strings.Contains(err.Error(), "SHA-256 が合いません") {
		t.Fatalf("wrong checksum: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
	if _, err := fetchSlicer(ctx, src("x", "/missing"), dir, quiet); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("missing file: %v", err)
	}
	if _, err := fetchSlicer(ctx, src("broken", "/broken.AppImage"), dir, quiet); err == nil || !strings.Contains(err.Error(), "実行ファイル") {
		t.Errorf("AppImage without the slicer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "broken")); !os.IsNotExist(err) {
		t.Error("kept a broken version")
	}

	res, err := fetchSlicer(ctx, src("v1", "/v1.AppImage"), dir, quiet)
	if err != nil || !res.Downloaded {
		t.Fatalf("fetch v1 = %+v, %v", res, err)
	}
	for p, want := range map[string]os.FileMode{"v1": 0o755, "v1/bin": 0o755, "v1/bin/bambu-studio": 0o755, "v1/resources/profiles/BBL.json": 0o644} {
		if st, err := os.Stat(filepath.Join(dir, p)); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s mode = %v, %v", p, st.Mode(), err)
		}
	}
	current := filepath.Join(dir, "current", "bin", "bambu-studio")
	if b, _ := os.ReadFile(current); !strings.Contains(string(b), "v1") {
		t.Fatalf("current = %q", b)
	}
	if res.Slicer != filepath.Join(dir, "v1", "AppRun") || res.Profiles != filepath.Join(dir, "v1", "resources", "profiles") {
		t.Errorf("layout = %+v", res)
	}
	slicer, err := findSlicer(filepath.Join(dir, "current", "AppRun"))
	if err != nil {
		t.Fatal(err)
	}
	if c := profileDirCandidates(slicer); !contains(c, res.Profiles) {
		t.Errorf("profiles not among %v", c)
	}

	// Again: nothing is downloaded.
	n := hits.Load()
	if res, err := fetchSlicer(ctx, src("v1", "/v1.AppImage"), dir, quiet); err != nil || res.Downloaded || hits.Load() != n {
		t.Fatalf("second fetch = %+v, %v, %d requests", res, err, hits.Load()-n)
	}
	// The same name for another AppImage is refused.
	if _, err := fetchSlicer(ctx, slicerSource{Version: "v1", URL: srv.URL + "/v2.AppImage", SHA256: sum(files["/v2.AppImage"])}, dir, quiet); err == nil {
		t.Error("v1 taken for another AppImage")
	}

	// A new version replaces the old one.
	os.MkdirAll(filepath.Join(dir, ".fetch-123"), 0o755)
	if _, err := fetchSlicer(ctx, src("v2", "/v2.AppImage"), dir, quiet); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(current); !strings.Contains(string(b), "v2") {
		t.Errorf("current = %q", b)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "current v2" {
		t.Errorf("dir holds %v", names)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if filepath.Clean(v) == filepath.Clean(s) {
			return true
		}
	}
	return false
}
