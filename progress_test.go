package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestBar(t *testing.T) {
	for _, tc := range []struct {
		percent, width int
		want           string
	}{
		{0, 12, "[>         ]"},
		{50, 12, "[=====>    ]"},
		{99, 12, "[=========>]"},
		{100, 12, "[==========]"},
		{150, 12, "[==========]"},
		{-5, 12, "[>         ]"},
	} {
		if got := bar(tc.percent, tc.width); got != tc.want || len(got) != tc.width {
			t.Errorf("bar(%d, %d) = %q, want %q", tc.percent, tc.width, got, tc.want)
		}
	}
}

func TestDisplayWidth(t *testing.T) {
	for s, want := range map[string]int{
		"RUNNING":           7,
		"印刷中 RUNNING":       14,
		"レイヤー 38/73":        14,
		"残り 1時間15分(15:42頃)": 23,
		"[==>]":             5,
	} {
		if got := displayWidth(s); got != want {
			t.Errorf("displayWidth(%q) = %d, want %d", s, got, want)
		}
	}
	if got := fitWidth("印刷中です", 5); got != "印刷" {
		t.Errorf("fitWidth cut a wide rune in half: %q", got)
	}
}

func TestPrintLineFitsTerminal(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 27, 0, 0, time.Local)
	s := status{GcodeState: "RUNNING", Percent: 52, Layer: 38, TotalLayers: 73, RemainingMin: 75}
	for _, width := range []int{40, 60, 80, 100, 200} {
		line := printLine(s, now, width)
		if w := displayWidth(line); w > width-1 {
			t.Errorf("width %d: line is %d columns: %q", width, w, line)
		}
		if !strings.HasPrefix(line, "印刷中 RUNNING") || width >= 80 && !strings.Contains(line, "残り 1時間15分(15:42頃)") {
			t.Errorf("width %d: %q", width, line)
		}
		hasBar := strings.Contains(line, "[")
		if width >= 80 && !hasBar {
			t.Errorf("width %d: no bar: %q", width, line)
		}
		if width == 40 && hasBar {
			t.Errorf("width %d: bar squeezed in: %q", width, line)
		}
	}
	if line := printLine(s, now, 200); !strings.Contains(line, bar(52, 50)) {
		t.Errorf("bar not capped at 50 columns: %q", line)
	}
}

func TestLiveLineTerminal(t *testing.T) {
	var buf bytes.Buffer
	l := &liveLine{w: &buf, tty: true, width: func() int { return 20 }}
	l.set("one", false)
	l.set("one", false) // unchanged: not redrawn
	l.set("two", false)
	l.println("message")
	l.set("三四五六七八九十一二", false) // 20 columns: cut to 19
	l.done()
	l.println("after")
	want := eraseLine + "one" +
		eraseLine + "two" +
		eraseLine + "message\ntwo" +
		eraseLine + "三四五六七八九十一" +
		"\n" +
		"after\n"
	if buf.String() != want {
		t.Errorf("got  %q\nwant %q", buf.String(), want)
	}
}

func TestLiveLineNotTerminal(t *testing.T) {
	var buf bytes.Buffer
	l := &liveLine{w: &buf, tty: false, width: func() int { return 80 }}
	l.set("10%", false)
	l.set("20%", false) // within 5 s: skipped
	l.println("message")
	l.set("100%", true) // final: always written
	l.done()
	want := "10%\nmessage\n100%\n"
	if buf.String() != want {
		t.Errorf("got  %q\nwant %q", buf.String(), want)
	}
	if strings.Contains(buf.String(), "\r") {
		t.Error("redraw codes written to a non-terminal")
	}
}
