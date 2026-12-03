package web

import (
	"fmt"
	"testing"
)

// TestOutputChunks checks the output page's blocks: at least
// outputChunkLines lines each, ending only where an event ends, with every
// line kept in order.
func TestOutputChunks(t *testing.T) {
	if got := outputChunks(nil); len(got) != 0 {
		t.Fatalf("no lines: got %d blocks", len(got))
	}
	// Events of three lines each, then a few lines with no event (a
	// traceback), then a long event that runs past a block's size.
	var lines []outputLine
	for ev := 0; ev < 200; ev++ {
		for k := 0; k < 3; k++ {
			lines = append(lines, outputLine{UUID: fmt.Sprintf("e%d", ev)})
		}
	}
	for k := 0; k < 5; k++ {
		lines = append(lines, outputLine{})
	}
	for k := 0; k < 400; k++ {
		lines = append(lines, outputLine{UUID: "long"})
	}
	n := 0
	chunks := outputChunks(lines)
	for i, c := range chunks {
		if len(c) == 0 {
			t.Fatalf("block %d is empty", i)
		}
		if i < len(chunks)-1 {
			if len(c) < outputChunkLines {
				t.Errorf("block %d has %d lines, want at least %d", i, len(c), outputChunkLines)
			}
			next := chunks[i+1][0]
			if last := c[len(c)-1]; last.UUID != "" && last.UUID == next.UUID {
				t.Errorf("block %d splits event %s", i, last.UUID)
			}
		}
		n += len(c)
	}
	if n != len(lines) {
		t.Fatalf("blocks hold %d lines, want %d", n, len(lines))
	}
	// 600 event lines: blocks of 252 (84 events) and 252, then the rest,
	// the traceback and the long event, which is never split.
	if len(chunks) != 3 || len(chunks[0]) != 252 || len(chunks[1]) != 252 || len(chunks[2]) != 501 {
		sizes := []int{}
		for _, c := range chunks {
			sizes = append(sizes, len(c))
		}
		t.Errorf("block sizes %v, want [252 252 501]", sizes)
	}
}

// TestOutputRanges checks the placeholders the output page opens with:
// blocks of outputChunkLines covering every line once, all placeholders but
// the first, or the last while the job runs.
func TestOutputRanges(t *testing.T) {
	if got := outputRanges(0, false); len(got) != 0 {
		t.Fatalf("no lines: got %d blocks", len(got))
	}
	for _, tc := range []struct {
		total   int
		running bool
		blocks  int
		loaded  int
	}{
		{1, false, 1, 0},
		{250, false, 1, 0},
		{251, true, 2, 1},
		{60010, false, 241, 0},
		{60010, true, 241, 240},
	} {
		chunks := outputRanges(tc.total, tc.running)
		if len(chunks) != tc.blocks {
			t.Errorf("%d lines: %d blocks, want %d", tc.total, len(chunks), tc.blocks)
			continue
		}
		next := 0
		for i, c := range chunks {
			if c.Start != next || c.End <= c.Start || c.End-c.Start > outputChunkLines {
				t.Errorf("%d lines: block %d is [%d, %d) after %d", tc.total, i, c.Start, c.End, next)
			}
			next = c.End
			if c.Pending == (i == tc.loaded) {
				t.Errorf("%d lines (running %v): block %d pending %v", tc.total, tc.running, i, c.Pending)
			}
			if c.Pending && c.Count() != c.End-c.Start {
				t.Errorf("placeholder [%d, %d) counts %d lines", c.Start, c.End, c.Count())
			}
		}
		if next != tc.total {
			t.Errorf("%d lines: blocks end at %d", tc.total, next)
		}
	}
}
