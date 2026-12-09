package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// bambuctl slicer fetch downloads a Bambu Studio AppImage, checks its
// SHA-256 and extracts it into DIR/VERSION, then points DIR/current at it.
// In Kubernetes it runs as an init container on a volume that keeps the
// extracted versions, so each version is downloaded once.
//
//	DIR/
//	  current -> VERSION           symlink
//	  VERSION/                     the AppImage's squashfs-root
//	    .bambuctl-extracted        written last: the version is complete
//	  .fetch-*/                    work in progress; removed on the next run

const extractedMark = ".bambuctl-extracted"

var slicerVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// fetchClient downloads the AppImage; tests replace it.
var fetchClient = &http.Client{Timeout: 30 * time.Minute}

func runSlicer(args []string) error {
	if len(args) == 0 || args[0] != "fetch" {
		return errors.New("使い方: bambuctl slicer fetch -version 版 -url URL -sha256 値 [-dir /slicer]")
	}
	args = args[1:]
	fs := flag.NewFlagSet("slicer fetch", flag.ContinueOnError)
	version := fs.String("version", "", "Bambu Studio の版(フォルダの名前に使う)。例: 02.04.00.70")
	url := fs.String("url", "", "AppImage の URL(https)")
	sum := fs.String("sha256", "", "AppImage の SHA-256(16 進数)")
	dir := fs.String("dir", "/slicer", "展開する場所")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("余分な引数があります: %s", strings.Join(pos, " "))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := fetchSlicer(ctx, slicerSource{Version: *version, URL: *url, SHA256: *sum}, *dir, logf)
	if err != nil {
		return err
	}
	logf("Bambu Studio: %s", res.Slicer)
	logf("プロファイル: %s", res.Profiles)
	return nil
}

// slicerSource is one release of Bambu Studio.
type slicerSource struct {
	Version, URL, SHA256 string
}

func (s slicerSource) check() error {
	var bad []string
	if !slicerVersionRe.MatchString(s.Version) {
		bad = append(bad, fmt.Sprintf("-version %q(英数字と . _ -)", s.Version))
	}
	if !strings.HasPrefix(s.URL, "https://") {
		bad = append(bad, fmt.Sprintf("-url %q(https:// で始まる URL)", s.URL))
	}
	if b, err := hex.DecodeString(s.SHA256); err != nil || len(b) != sha256.Size {
		bad = append(bad, fmt.Sprintf("-sha256 %q(64 文字の 16 進数)", s.SHA256))
	}
	if len(bad) > 0 {
		return fmt.Errorf("次の値が正しくありません: %s", strings.Join(bad, "、"))
	}
	return nil
}

// fetchedSlicer is where an extracted version keeps what bambuctl uses.
type fetchedSlicer struct {
	Dir, Slicer, Profiles string
	Downloaded            bool
}

func fetchSlicer(ctx context.Context, src slicerSource, dir string, logf func(string, ...any)) (fetchedSlicer, error) {
	res := fetchedSlicer{}
	if err := src.check(); err != nil {
		return res, err
	}
	src.SHA256 = strings.ToLower(src.SHA256)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}
	// Leftovers of a run that was stopped.
	if old, _ := filepath.Glob(filepath.Join(dir, ".fetch-*")); len(old) > 0 {
		for _, o := range old {
			os.RemoveAll(o)
		}
	}
	dest := filepath.Join(dir, src.Version)
	mark := filepath.Join(dest, extractedMark)
	if b, err := os.ReadFile(mark); err == nil {
		if got := strings.TrimSpace(string(b)); got != src.SHA256 {
			return res, fmt.Errorf("%s は別の AppImage(SHA-256 %s)から展開してあります。版の名前を変えるか、フォルダを消してください", dest, got)
		}
		logf("Bambu Studio %s は展開済みです", src.Version)
	} else {
		if err := download(ctx, src, dir, dest, logf); err != nil {
			return res, err
		}
		res.Downloaded = true
	}
	res.Dir = dest
	var err error
	if res.Slicer, res.Profiles, err = extractedLayout(dest); err != nil {
		return res, err
	}
	if err := pointCurrent(dir, src.Version); err != nil {
		return res, err
	}
	// Older versions go once the new one is in place.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() && e.Name() != src.Version && !strings.HasPrefix(e.Name(), ".") {
			if _, err := os.Stat(filepath.Join(dir, e.Name(), extractedMark)); err == nil {
				logf("古い版 %s を消します", e.Name())
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	return res, nil
}

// download fetches the AppImage, checks it and extracts it into dest.
func download(ctx context.Context, src slicerSource, dir, dest string, logf func(string, ...any)) error {
	work, err := os.MkdirTemp(dir, ".fetch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	app := filepath.Join(work, "BambuStudio.AppImage")

	logf("Bambu Studio %s をダウンロードします: %s", src.Version, src.URL)
	req, err := http.NewRequestWithContext(ctx, "GET", src.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "bambuctl/"+buildVersion())
	resp, err := fetchClient.Do(req)
	if err != nil {
		return fmt.Errorf("ダウンロードできません: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ダウンロードできません: %s が %s を返しました", src.URL, resp.Status)
	}
	f, err := os.OpenFile(app, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	h := sha256.New()
	began := time.Now()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("ダウンロードが途中で止まりました: %w", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	logf("%.1f MB を %s で受け取りました。SHA-256 %s", float64(n)/1e6, time.Since(began).Round(time.Second), got)
	if got != src.SHA256 {
		return fmt.Errorf("SHA-256 が合いません: %s のはずが %s でした。URL と SHA-256 を確かめてください", src.SHA256, got)
	}

	// The AppImage extracts itself into ./squashfs-root, without FUSE.
	logf("展開します")
	cmd := exec.CommandContext(ctx, app, "--appimage-extract")
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "APPIMAGE_EXTRACT_AND_RUN=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("AppImage を展開できません: %w\n%s", err, tail(string(out), 10))
	}
	root := filepath.Join(work, "squashfs-root")
	if _, _, err := extractedLayout(root); err != nil {
		return err
	}
	if err := readableByAll(root); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, extractedMark), []byte(src.SHA256+"\n"), 0o644); err != nil {
		return err
	}
	os.RemoveAll(dest) // a half-done version from an older bambuctl
	return os.Rename(root, dest)
}

// readableByAll opens the extracted files to every user: the AppImage
// extracts folders as 0700, and a backup, a cache or a container running as
// another user may read them. They are a public download.
func readableByAll(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() | 0o444
		if d.IsDir() || mode&0o100 != 0 {
			mode |= 0o111
		}
		return os.Chmod(p, mode)
	})
}

// extractedLayout finds the executable and the system profiles in an
// extracted AppImage. AppRun comes first: it points the library path at the
// FFmpeg and other libraries the AppImage carries in bin/, then runs
// bin/bambu-studio.
func extractedLayout(root string) (slicer, profiles string, err error) {
	for _, c := range []string{"AppRun", "bin/bambu-studio"} {
		p := filepath.Join(root, c)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			slicer = p
			break
		}
	}
	if slicer == "" {
		return "", "", fmt.Errorf("%s に Bambu Studio の実行ファイル(AppRun か bin/bambu-studio)がありません", root)
	}
	profiles = filepath.Join(root, "resources", "profiles")
	if _, err := os.Stat(filepath.Join(profiles, "BBL.json")); err != nil {
		return "", "", fmt.Errorf("%s に Bambu Lab のプロファイル(BBL.json)がありません", profiles)
	}
	return slicer, profiles, nil
}

// pointCurrent makes dir/current point at version, atomically.
func pointCurrent(dir, version string) error {
	cur := filepath.Join(dir, "current")
	if t, err := os.Readlink(cur); err == nil && t == version {
		return nil
	}
	tmp := filepath.Join(dir, ".current-"+version)
	os.Remove(tmp)
	if err := os.Symlink(version, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, cur)
}
