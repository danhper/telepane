package tmuxtest

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// sgrState tracks which attributes are active while walking a captured row.
type sgrState struct {
	attrs map[string]string
	link  bool
}

func (g *sgrState) isDefault() bool { return len(g.attrs) == 0 && !g.link }

func (g *sgrState) apply(params string) {
	if params == "" {
		params = "0"
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		head, _, hasSub := strings.Cut(p, ":")
		n, _ := strconv.Atoi(head)
		switch {
		case n == 0 && !hasSub:
			g.attrs = map[string]string{}
		case n == 38 || n == 48 || n == 58:
			key := map[int]string{38: "fg", 48: "bg", 58: "ul"}[n]
			val := p
			if !hasSub && i+1 < len(parts) { // semicolon form: 38;5;n or 38;2;r;g;b
				take := 2
				if parts[i+1] == "2" {
					take = 4
				}
				end := min(i+1+take, len(parts))
				val = strings.Join(parts[i:end], ";")
				i = end - 1
			}
			g.attrs[key] = val
		case n == 39:
			delete(g.attrs, "fg")
		case n == 49:
			delete(g.attrs, "bg")
		case n == 59:
			delete(g.attrs, "ul")
		case n >= 30 && n <= 37, n >= 90 && n <= 97:
			g.attrs["fg"] = p
		case n >= 40 && n <= 47, n >= 100 && n <= 107:
			g.attrs["bg"] = p
		case n == 4 || n == 21:
			g.attrs["underline"] = p
		case n == 24:
			delete(g.attrs, "underline")
		case n == 22:
			delete(g.attrs, "bold")
			delete(g.attrs, "dim")
		case n >= 23 && n <= 29:
			delete(g.attrs, map[int]string{23: "italic", 25: "blink", 27: "reverse", 28: "hidden", 29: "strike"}[n])
		case n == 55:
			delete(g.attrs, "overline")
		default:
			g.attrs[strconv.Itoa(n)] = p
		}
	}
}

// Normalize drops everything after the last cell that is visibly different
// from an untouched cell: a space drawn with default attributes outside a
// hyperlink, together with any escape sequences that follow it.
//
// Why this is the right equivalence: the painter clears each row to the end
// of line before writing it, so cells past the row bytes are blank defaults,
// while tmux's capture of the source pane may or may not pad the same cells
// with spaces (it keeps spaces that were explicitly written, e.g. by a TAB
// expansion or an erase). Both render identically. Spaces with a background,
// reverse video, underline or inside a link are visible and are kept, as are
// all bytes before the last visible cell, so any real difference in styling,
// content or ordering is still caught.
func Normalize(row string) string {
	g := &sgrState{attrs: map[string]string{}}
	keep := 0
	for i := 0; i < len(row); {
		c := row[i]
		switch {
		case c == 0x1b && i+1 < len(row) && row[i+1] == '[':
			j := i + 2
			for j < len(row) && (row[j] < 0x40 || row[j] > 0x7e) {
				j++
			}
			if j < len(row) && row[j] == 'm' {
				g.apply(row[i+2 : j])
			}
			i = j + 1
		case c == 0x1b && i+1 < len(row) && row[i+1] == ']':
			j := i + 2
			for j < len(row) && row[j] != 0x07 && (row[j] != 0x1b || j+1 >= len(row) || row[j+1] != '\\') {
				j++
			}
			body := row[i+2 : min(j, len(row))]
			if rest, ok := strings.CutPrefix(body, "8;"); ok {
				_, url, _ := strings.Cut(rest, ";")
				g.link = url != ""
			}
			if j < len(row) && row[j] == 0x1b {
				j++
			}
			i = j + 1
		case c == 0x1b:
			i += 2
		default:
			_, n := utf8.DecodeRuneInString(row[i:])
			i += n
			if c != ' ' || !g.isDefault() {
				keep = i
			}
		}
	}
	return row[:min(keep, len(row))]
}

// NormalizeRows applies Normalize to every row.
func NormalizeRows(rows []string) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = Normalize(r)
	}
	return out
}
