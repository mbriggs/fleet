package main

import (
	"strings"
	"testing"

	"rsc.io/qr"
)

// A code drawn a row off, inverted or without its margin looks fine to a person and never scans.
func TestTerminalQRDrawsEveryModuleDarkOnLight(t *testing.T) {
	const link = "https://mac.example.ts.net/auth?nonce=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	drawn, err := terminalQR(link, 200, 100)
	if err != nil {
		t.Fatal(err)
	}
	want, err := qr.Encode(link, qr.M)
	if err != nil {
		t.Fatal(err)
	}
	// At its narrowest, the link below it wraps to three lines.
	wide, high := want.Size+8, (want.Size+9)/2+4
	if fits, err := terminalQR(link, wide, high); err != nil || fits != drawn {
		t.Fatalf("didn't draw a code that just fits: %q, %v", fits, err)
	}
	for _, room := range [][2]int{{wide - 1, 100}, {wide, high - 1}} {
		if small, err := terminalQR(link, room[0], room[1]); err != nil || strings.ContainsAny(small, "█▀▄") {
			t.Fatalf("drew a code that doesn't fit in %v: %v", room, err)
		}
	}
	var rows [][]bool
	for line := range strings.Lines(drawn) {
		line, ok := strings.CutPrefix(line, "\x1b[38;5;16;48;5;231m") // Black on white.
		if !ok || !strings.HasSuffix(line, "\x1b[0m\n") {
			t.Fatalf("line doesn't set and reset its colors: %q", line)
		}
		var top, bottom []bool
		for _, r := range strings.TrimSuffix(line, "\x1b[0m\n") {
			top = append(top, r == '█' || r == '▀')
			bottom = append(bottom, r == '█' || r == '▄')
		}
		rows = append(rows, top, bottom)
	}
	if len(rows) < want.Size+8 {
		t.Fatalf("%d rows can't hold %d and a margin of 4", len(rows), want.Size)
	}
	for y, row := range rows {
		if len(row) != want.Size+8 {
			t.Fatalf("row %d is %d wide, want %d", y, len(row), want.Size+8)
		}
		for x, dark := range row {
			if dark != want.Black(x-4, y-4) {
				t.Fatalf("module %d,%d: dark = %v", x-4, y-4, dark)
			}
		}
	}
}
