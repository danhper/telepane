package tmuxctl_test

import (
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestQuoteRoundTrip(t *testing.T) {
	s := tmuxtest.Start(t)
	c := attach(t, s, "main")
	for _, arg := range []string{
		"", "plain", "with space", `say "hi"`, "it's", "a ; b", ";", "#{pane_id}", "# comment",
		"$HOME ${HOME} $(x) `x`", "~ ~/x ~root", `back\slash \ \\ \n \"`, "{ braces } {{}}",
		"tab\there", "line\nbreak", "cr\rhere", "esc\x1b[31m", "del\x7f", "%1 @2 $3",
		"ünïcödé 日本語 🎉", "-t -flag --", "trailing\\", "'single'", `"`, `\`, "a\\\nb",
		strings.Repeat("long ", 2000),
	} {
		q := tmuxctl.Quote(arg)
		if strings.Contains(q, "\n") {
			t.Fatalf("Quote(%q) contains a newline: %q", arg, q)
		}
		// set-option stores the value without expanding formats.
		run(t, c, "set-option -g @q "+q)
		got := strings.Join(run(t, c, "show-options -gqv @q"), "\n")
		if got != arg {
			t.Errorf("round trip of %q gave %q (quoted as %s)", arg, got, q)
		}
	}
}
