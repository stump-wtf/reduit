package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/vt"
)

// sizes is the shared window-size table every visual-journey test replays a
// view through, from the widest desktop terminal down to the smallest usable
// one. Later stories in the visual-journey epic reuse it unchanged.
var sizes = [][2]int{{200, 50}, {145, 42}, {120, 40}, {100, 30}, {80, 24}}

// emulate renders a Model.View() string through a real x/vt terminal of the
// given size — the same emulator a terminal uses. Lines are joined with CRLF so
// each starts at column 0, exactly as a TTY receives frames. Tests can then
// assert the ON-SCREEN result (wrap, scroll, truncation), which the pre-render
// string alone can't show: an over-wide line here wraps and scrolls the grid,
// just like a real terminal.
func emulate(view string, w, h int) vt.Terminal {
	term := vt.NewEmulator(w, h)
	term.Write([]byte(strings.ReplaceAll(view, "\n", "\r\n")))
	return term
}

// rowText reads row y of the emulator grid as a string (trailing blanks
// trimmed).
func rowText(term vt.Terminal, y, w int) string {
	var b strings.Builder
	for x := 0; x < w; x++ {
		c := term.CellAt(x, y)
		if c == nil || c.String() == "" {
			b.WriteByte(' ')
		} else {
			b.WriteString(c.String())
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// TestRootGridFitsViewport is the foundation smoke test for the visual-journey
// epic (#163): it replays the root model through every size in the shared
// table and renders each frame through x/vt, asserting the frame never
// overflows the viewport — every rendered line fits the width, the frame fits
// the height, and the cursor never leaves the grid, which is what a wrapped or
// scrolled frame would show.
func TestRootGridFitsViewport(t *testing.T) {
	for _, size := range sizes {
		w, h := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			m := NewModel(context.Background(), fakeReader{})
			m = m.Update2(tea.WindowSizeMsg{Width: w, Height: h})
			m = m.Update2(summaryMsg{s: summary{schema: 1, messages: 42, mailboxes: []string{"a@b.co"}}})

			view := m.View().Content

			term := emulate(view, w, h)
			if pos := term.CursorPosition(); pos.Y >= h {
				t.Errorf("cursor row %d is outside the %d-row grid: the frame scrolled", pos.Y, h)
			}
			if top := rowText(term, 0, w); !strings.Contains(top, "reduit") {
				t.Errorf("top row %q does not contain the status line: the grid scrolled", top)
			}

			lines := strings.Split(view, "\n")
			if len(lines) > h {
				t.Errorf("rendered %d lines, want at most %d", len(lines), h)
			}
			for i, line := range lines {
				if got := lipgloss.Width(line); got > w {
					t.Errorf("line %d is %d cells wide, want at most %d: %q", i, got, w, rowText(term, i, w))
				}
			}
		})
	}
}
