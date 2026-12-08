package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// runConfig writes a config file with every setting at its default, filled
// in with what the flags give and the Bambu Studio found on this machine.
func runConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	path := fs.String("config", "", "作る設定ファイル。省略時は "+defaultConfigPath())
	host := fs.String("host", "", "書き込むプリンタのIPアドレス")
	code := fs.String("code", "", "書き込むLANアクセスコード")
	serial := fs.String("serial", "", "書き込むシリアル番号(空なら証明書から読み取る)")
	force := fs.Bool("force", false, "既にあるファイルを上書きする")
	stdout := fs.Bool("stdout", false, "ファイルに書かず、内容を表示する")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("余分な引数があります: %v", pos)
	}

	c := defaultConfig()
	c.Host = *host
	c.AccessCode = *code
	c.Serial = strings.ToUpper(*serial)
	if s, err := findSlicer(""); err == nil {
		c.Slicer.Path = s
	}
	// The A1 mini's standard profiles, for files with shapes only.
	c.Slicer.Machine = a1miniMachine
	c.Slicer.Process = a1miniProcess
	c.Slicer.Filaments = []string{a1miniFilament}
	b, err := marshalConfig(c)
	if err != nil {
		return err
	}
	if *stdout {
		_, err := os.Stdout.Write(b)
		return err
	}

	if *path == "" {
		*path = defaultConfigPath()
	}
	if _, err := os.Stat(*path); err == nil && !*force {
		return fmt.Errorf("%s は既にあります。上書きするには -force を付けてください", *path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*path), 0o700); err != nil {
		return err
	}
	// The file holds the access code: readable by its owner only.
	if err := os.WriteFile(*path, b, 0o600); err != nil {
		return err
	}
	logf("設定ファイルを作りました: %s", *path)
	if c.Host == "" || c.AccessCode == "" {
		logf("host と access_code を書き込んでから bambuctl status で接続を確かめてください")
	} else {
		logf("bambuctl status で接続を確かめてください")
	}
	if c.Slicer.Path == "" {
		logf("Bambu Studioが見つからなかったので slicer.path は空です。自動スライスを使うなら場所を書いてください")
	}
	return nil
}

// marshalConfig renders c as YAML, in the same order and with the same
// keys loadConfig reads.
func marshalConfig(c config) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	// time.Duration prints as 10m0s; 10m reads better and parses the same.
	t := c.Slicer.Timeout
	return bytes.Replace(buf.Bytes(),
		[]byte("timeout: "+t.String()+"\n"),
		[]byte("timeout: "+shortDuration(t)+"\n"), 1), nil
}

func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
