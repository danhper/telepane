package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyEncodings(t *testing.T) {
	cases := map[string]string{
		"ctrl+v":       `["\x16" "\x1b[118;5u" "\x1b[27;5;118~"]`,
		"Ctrl+V":       `["\x16" "\x1b[118;5u" "\x1b[27;5;118~"]`,
		"alt+v":        `["\x1bv" "\x1b[118;3u" "\x1b[27;3;118~"]`,
		"alt+shift+v":  `["\x1bV" "\x1b[118;4u" "\x1b[27;4;118~"]`,
		"ctrl+alt+v":   `["\x1b\x16" "\x1b[118;7u" "\x1b[27;7;118~"]`,
		"ctrl+shift+v": `["\x1b[118;6u" "\x1b[27;6;118~"]`,
	}
	for name, want := range cases {
		got, err := KeyEncodings(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var qs []string
		for _, g := range got {
			qs = append(qs, fmt.Sprintf("%q", g))
		}
		if s := "[" + strings.Join(qs, " ") + "]"; s != want {
			t.Errorf("%s: got %s, want %s", name, s, want)
		}
	}
	for _, bad := range []string{"v", "shift+v", "ctrl+1", "ctrl+", "super+v", "ctrl+enter"} {
		if _, err := KeyEncodings(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestViewerClipboardConfig(t *testing.T) {
	load := func(body string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	cfg, err := load("[viewer]\nscrollback = 5\n")
	if err != nil || cfg.Viewer.Clipboard != ClipboardAuto || fmt.Sprint(cfg.Viewer.ImagePasteKeys) != "[ctrl+v]" {
		t.Fatalf("defaults: %+v %v", cfg.Viewer, err)
	}
	cfg, err = load("[viewer]\nclipboard = \"off\"\nimage_paste_keys = []\n")
	if err != nil || cfg.Viewer.Clipboard != ClipboardOff || cfg.Viewer.ImagePasteKeys == nil || len(cfg.Viewer.ImagePasteKeys) != 0 {
		t.Fatalf("off: %+v %v", cfg.Viewer, err)
	}
	if _, err := load("[viewer]\nclipboard = \"yes\"\n"); err == nil {
		t.Fatal("bad clipboard mode accepted")
	}
	if _, err := load("[viewer]\nimage_paste_keys = [\"v\"]\n"); err == nil {
		t.Fatal("bad paste key accepted")
	}
}
