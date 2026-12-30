package frame

import (
	"bytes"
	"testing"
)

func TestRowCellsAndRenderRow(t *testing.T) {
	t.Run("plain and trailing blanks", func(t *testing.T) {
		cells := RowCells([]byte("hi"), 6)
		if len(cells) != 6 {
			t.Fatalf("len = %d, want 6", len(cells))
		}
		if cells[0].Text != "h" || cells[1].Text != "i" || !cells[2].Blank() {
			t.Fatalf("cells = %+v", cells)
		}
		if got := string(RenderRow(cells)); got != "hi" {
			t.Fatalf("RenderRow = %q, want %q", got, "hi")
		}
	})

	t.Run("sgr accumulation and reset", func(t *testing.T) {
		row := []byte("\x1b[32m$ \x1b[0m\x1b[38;2;1;2;3m\x1b[48;2;4;5;6ma\x1b[0;31mb")
		cells := RowCells(row, 10)
		if cells[0].SGR != "\x1b[32m" || cells[1].SGR != "\x1b[32m" {
			t.Fatalf("prompt SGR = %q, %q", cells[0].SGR, cells[1].SGR)
		}
		if cells[2].SGR != "\x1b[38;2;1;2;3m\x1b[48;2;4;5;6m" || cells[2].Text != "a" {
			t.Fatalf("cell 2 = %+v", cells[2])
		}
		if cells[3].SGR != "\x1b[31m" || cells[3].Text != "b" {
			t.Fatalf("cell 3 = %+v", cells[3])
		}
		if cells[4].SGR != "" {
			t.Fatalf("trailing cell SGR = %q, want empty", cells[4].SGR)
		}

		// Round-tripping through RenderRow and RowCells preserves every cell.
		rt := RowCells(RenderRow(cells), 10)
		for i := range cells {
			if rt[i] != cells[i] {
				t.Fatalf("col %d mismatch:\n got: %+v\nwant: %+v", i, rt[i], cells[i])
			}
		}
	})

	t.Run("wide runes and combining marks", func(t *testing.T) {
		row := []byte("e\u0301日a")
		cells := RowCells(row, 6)
		if cells[0].Text != "e\u0301" || cells[0].Width != 1 {
			t.Fatalf("col 0 = %+v", cells[0])
		}
		if cells[1].Text != "日" || cells[1].Width != 2 {
			t.Fatalf("col 1 = %+v", cells[1])
		}
		if cells[2].Width != 0 || cells[2].Text != "" {
			t.Fatalf("col 2 = %+v", cells[2])
		}
		if cells[3].Text != "a" || cells[3].Width != 1 {
			t.Fatalf("col 3 = %+v", cells[3])
		}
		if got := string(RenderRow(cells)); got != "e\u0301日a" {
			t.Fatalf("RenderRow = %q, want %q", got, "e\u0301日a")
		}
	})

	t.Run("tabs and osc8 hyperlinks", func(t *testing.T) {
		row := []byte("a\tb\x1b]8;;https://example.com\x07link\x1b]8;;\x07!")
		cells := RowCells(row, 20)
		if cells[0].Text != "a" || !cells[1].Blank() || !cells[7].Blank() || cells[8].Text != "b" {
			t.Fatalf("tab layout wrong: col0=%+v col8=%+v", cells[0], cells[8])
		}
		wantLink := "\x1b]8;;https://example.com\x07"
		for col := 9; col <= 12; col++ {
			if cells[col].Link != wantLink {
				t.Fatalf("col %d link = %q, want %q", col, cells[col].Link, wantLink)
			}
		}
		if cells[13].Link != "" || cells[13].Text != "!" {
			t.Fatalf("col 13 = %+v", cells[13])
		}
		rendered := RenderRow(cells)
		if !bytes.Contains(rendered, []byte(wantLink)) || !bytes.Contains(rendered, []byte(closeLink)) {
			t.Fatalf("rendered missing OSC 8 markers: %q", rendered)
		}
		rt := RowCells(rendered, 20)
		if rt[9].Text != "l" || rt[9].Link != wantLink || rt[13].Text != "!" || rt[13].Link != "" {
			t.Fatalf("round-trip hyperlink mismatch: col9=%+v col13=%+v", rt[9], rt[13])
		}
	})

	t.Run("shaded trailing blank cells preserved", func(t *testing.T) {
		row := []byte("\x1b[48;5;236mhi  ")
		cells := RowCells(row, 6)
		if got := RenderRow(cells); !bytes.Contains(got, []byte("\x1b[48;5;236mhi  \x1b[0m")) {
			t.Fatalf("RenderRow = %q, want shaded spaces preserved", got)
		}
	})
}
