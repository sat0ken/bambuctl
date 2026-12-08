package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// liveLine is the one line at the bottom of the terminal that shows
// progress, redrawn in place like curl's. Messages printed while it is up go
// above it. When stderr is not a terminal, nothing is redrawn: progress is
// written as ordinary lines, at most every few seconds.
type liveLine struct {
	mu    sync.Mutex
	w     io.Writer
	tty   bool
	width func() int // terminal columns

	cur      string    // the line on screen, "" if none
	last     string    // last line written when not a terminal
	lastTime time.Time // when it was written
}

var live = newLiveLine(os.Stderr)

func newLiveLine(f *os.File) *liveLine {
	fd := int(f.Fd())
	return &liveLine{
		w:   f,
		tty: term.IsTerminal(fd),
		width: func() int {
			if w, _, err := term.GetSize(fd); err == nil && w > 0 {
				return w
			}
			return 80
		},
	}
}

// eraseLine moves to the start of the line and clears it.
const eraseLine = "\r\x1b[K"

// set shows s as the progress line. final forces it out when stderr is not a
// terminal, where updates are otherwise thinned.
func (l *liveLine) set(s string, final bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tty {
		// One column short of the width: writing the last column makes
		// some terminals wrap, and the next \r would then redraw below.
		s = fitWidth(s, l.width()-1)
		if s != l.cur {
			fmt.Fprint(l.w, eraseLine+s)
			l.cur = s
		}
		return
	}
	if s == l.last || (!final && time.Since(l.lastTime) < 5*time.Second) {
		return
	}
	fmt.Fprintln(l.w, s)
	l.last, l.lastTime = s, time.Now()
}

// done leaves the progress line on screen and moves below it.
func (l *liveLine) done() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tty && l.cur != "" {
		fmt.Fprintln(l.w)
	}
	l.cur, l.last = "", ""
}

// clear removes the progress line.
func (l *liveLine) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tty && l.cur != "" {
		fmt.Fprint(l.w, eraseLine)
	}
	l.cur, l.last = "", ""
}

// println writes a message above the progress line.
func (l *liveLine) println(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tty && l.cur != "" {
		fmt.Fprint(l.w, eraseLine+s+"\n"+l.cur)
		return
	}
	fmt.Fprintln(l.w, s)
}

// runeWidth is the number of terminal columns r takes: 2 for East Asian
// wide and fullwidth characters, else 1.
func runeWidth(r rune) int {
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0x303E, // CJK radicals, punctuation
		r >= 0x3041 && r <= 0x33FF, // kana, CJK symbols
		r >= 0x3400 && r <= 0x4DBF, // CJK extension A
		r >= 0x4E00 && r <= 0x9FFF, // CJK ideographs
		r >= 0xA000 && r <= 0xA4CF, // Yi
		r >= 0xAC00 && r <= 0xD7A3, // Hangul syllables
		r >= 0xF900 && r <= 0xFAFF, // CJK compatibility ideographs
		r >= 0xFE30 && r <= 0xFE4F, // CJK compatibility forms
		r >= 0xFF00 && r <= 0xFF60, // fullwidth forms
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x20000 && r <= 0x3FFFD:
		return 2
	}
	return 1
}

func displayWidth(s string) int {
	n := 0
	for _, r := range s {
		n += runeWidth(r)
	}
	return n
}

// fitWidth cuts s to at most w columns.
func fitWidth(s string, w int) string {
	if displayWidth(s) <= w {
		return s
	}
	n := 0
	for i, r := range s {
		if n+runeWidth(r) > w {
			return s[:i]
		}
		n += runeWidth(r)
	}
	return s
}

// bar draws [=====>     ] for percent in width columns, brackets included.
func bar(percent, width int) string {
	inner := width - 2
	percent = min(max(percent, 0), 100)
	filled := inner * percent / 100
	var b strings.Builder
	b.WriteByte('[')
	b.WriteString(strings.Repeat("=", filled))
	if filled < inner {
		b.WriteByte('>')
		b.WriteString(strings.Repeat(" ", inner-filled-1))
	}
	b.WriteByte(']')
	return b.String()
}

// progressLine puts a bar between label and info, as wide as the terminal
// allows: label [=====>    ] info. Without room for a bar it is left out,
// and the rest is cut to the width.
func progressLine(label string, percent int, info string, width int) string {
	const minBar, maxBar = 10, 50
	room := width - 1 - displayWidth(label) - displayWidth(info) - 2 // two spaces around the bar
	if room < minBar {
		return fitWidth(label+" "+info, width-1)
	}
	return label + " " + bar(percent, min(room, maxBar)) + " " + info
}

// width is the terminal width to lay a line out for; not a terminal: 80.
func (l *liveLine) layoutWidth() int {
	if l.tty {
		return l.width()
	}
	return 80
}
