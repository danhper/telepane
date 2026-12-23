package clipboard

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeRunner records commands and answers them from a script. It never runs
// anything, so no real clipboard is touched.
type fakeRunner struct {
	installed []string
	answer    func(c Cmd) ([]byte, error)
	ran       []Cmd
}

func (f *fakeRunner) Run(_ context.Context, c Cmd) ([]byte, error) {
	f.ran = append(f.ran, c)
	if f.answer == nil {
		return nil, nil
	}
	return f.answer(c)
}

func (f *fakeRunner) LookPath(name string) bool { return slices.Contains(f.installed, name) }

func newSystem(goos string, env map[string]string, files []string, r *fakeRunner) *System {
	return &System{
		GOOS:   goos,
		Getenv: func(k string) string { return env[k] },
		Glob: func(pattern string) ([]string, error) {
			var out []string
			for _, f := range files {
				if ok, _ := filepath.Match(pattern, f); ok {
					out = append(out, f)
				}
			}
			return out, nil
		},
		Run: r,
	}
}

func TestTextCommand(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		env       map[string]string
		installed []string
		want      string
	}{
		{"darwin", "darwin", nil, []string{"pbcopy"}, "pbcopy"},
		{"wayland", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0", "DISPLAY": ":0"}, []string{"wl-copy", "xclip"}, "wl-copy"},
		{"x11 xclip", "linux", map[string]string{"DISPLAY": ":0"}, []string{"xclip", "xsel"}, "xclip -selection clipboard -i"},
		{"x11 xsel", "linux", map[string]string{"DISPLAY": ":0"}, []string{"xsel"}, "xsel --clipboard --input"},
		{"ssh session", "linux", nil, []string{"xclip", "wl-copy"}, ""},
		{"wayland without tool", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, []string{"xclip"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &fakeRunner{installed: c.installed}
			s := newSystem(c.goos, c.env, nil, r)
			if s.CanSetText() != (c.want != "") {
				t.Fatalf("CanSetText = %v", s.CanSetText())
			}
			err := s.SetText(context.Background(), []byte("hi"))
			if c.want == "" {
				if !errors.Is(err, ErrUnavailable) || len(r.ran) != 0 {
					t.Fatalf("err %v, ran %v", err, r.ran)
				}
				return
			}
			if err != nil || len(r.ran) != 1 || r.ran[0].String() != c.want || string(r.ran[0].Stdin) != "hi" {
				t.Fatalf("err %v, ran %+v, want %s", err, r.ran, c.want)
			}
		})
	}
}

func TestDarwinImage(t *testing.T) {
	png := []byte("\x89PNG fake")
	count, out := "7", "png\n"+base64.StdEncoding.EncodeToString(png)
	r := &fakeRunner{answer: func(c Cmd) ([]byte, error) {
		if c.Name != "osascript" || c.Args[1] != "JavaScript" {
			t.Fatalf("ran %v", c)
		}
		if known := c.Args[4]; known == count {
			return []byte(count + "\nsame\n"), nil
		}
		return []byte(count + "\n" + out + "\n"), nil
	}}
	s := newSystem("darwin", nil, nil, r)
	ctx := context.Background()
	img, err := s.Image(ctx)
	if err != nil || string(img) != string(png) {
		t.Fatalf("got %q, %v", img, err)
	}
	if r.ran[0].Args[4] != "" {
		t.Fatalf("first look passed change count %q", r.ran[0].Args[4])
	}
	// Unchanged: the script says so and the image is remembered.
	img, err = s.Image(ctx)
	if err != nil || string(img) != string(png) || r.ran[1].Args[4] != "7" {
		t.Fatalf("got %q, %v, args %q", img, err, r.ran[1].Args)
	}
	count, out = "8", "none"
	if img, err = s.Image(ctx); err != nil || img != nil {
		t.Fatalf("got %q, %v, want no image", img, err)
	}
	if img, err = s.Image(ctx); err != nil || img != nil {
		t.Fatalf("got %q, %v, want no image (cached)", img, err)
	}
}

func TestLinuxImage(t *testing.T) {
	png := []byte("\x89PNG fake")
	cases := []struct {
		name      string
		env       map[string]string
		installed []string
		types     string
		want      []byte
		wantErr   error
		list, get string
	}{
		{"wayland png", map[string]string{"WAYLAND_DISPLAY": "w"}, []string{"wl-paste"}, "text/plain\nimage/png\n", png, nil,
			"wl-paste --list-types", "wl-paste --no-newline --type image/png"},
		{"wayland text", map[string]string{"WAYLAND_DISPLAY": "w"}, []string{"wl-paste"}, "text/plain\n", nil, nil, "wl-paste --list-types", ""},
		{"wayland xwayland fallback", map[string]string{"WAYLAND_DISPLAY": "w", "DISPLAY": ":0"}, []string{"xclip"}, "TARGETS\nimage/png\n", png, nil,
			"xclip -selection clipboard -t TARGETS -o", "xclip -selection clipboard -t image/png -o"},
		{"x11 png", map[string]string{"DISPLAY": ":0"}, []string{"xclip"}, "TARGETS\nimage/png\n", png, nil,
			"xclip -selection clipboard -t TARGETS -o", "xclip -selection clipboard -t image/png -o"},
		{"no display", nil, []string{"xclip", "wl-paste"}, "", nil, ErrUnavailable, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &fakeRunner{installed: c.installed, answer: func(cmd Cmd) ([]byte, error) {
				if strings.Contains(cmd.String(), "image/png") {
					return png, nil
				}
				return []byte(c.types), nil
			}}
			s := newSystem("linux", c.env, nil, r)
			img, err := s.Image(context.Background())
			if !errors.Is(err, c.wantErr) || string(img) != string(c.want) {
				t.Fatalf("got %q, %v", img, err)
			}
			var ran []string
			for _, cmd := range r.ran {
				ran = append(ran, cmd.String())
			}
			var want []string
			for _, w := range []string{c.list, c.get} {
				if w != "" {
					want = append(want, w)
				}
			}
			if !slices.Equal(ran, want) {
				t.Fatalf("ran %q, want %q", ran, want)
			}
		})
	}
}

func TestSetImage(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		env       map[string]string
		files     []string
		installed []string
		want      string
		wantEnv   []string
	}{
		{"darwin", "darwin", nil, nil, nil, "osascript -l JavaScript", nil},
		{"wayland env", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-1"}, nil, []string{"wl-copy"}, "wl-copy --type image/png", nil},
		{"wayland found", "linux", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1"},
			[]string{"/run/user/1/wayland-0.lock", "/run/user/1/wayland-0"}, []string{"wl-copy"}, "wl-copy --type image/png", []string{"WAYLAND_DISPLAY=wayland-0"}},
		{"wayland xwayland fallback", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-1", "DISPLAY": ":0"}, nil, []string{"xclip"},
			"xclip -selection clipboard -t image/png -i /p.png", nil},
		{"x11 env", "linux", map[string]string{"DISPLAY": ":1"}, nil, []string{"xclip"}, "xclip -selection clipboard -t image/png -i /p.png", nil},
		{"x11 found", "linux", nil, []string{"/tmp/.X11-unix/X0"}, []string{"xclip"}, "xclip -selection clipboard -t image/png -i /p.png", []string{"DISPLAY=:0"}},
		{"headless", "linux", nil, nil, []string{"xclip", "wl-copy"}, "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &fakeRunner{installed: c.installed}
			s := newSystem(c.goos, c.env, c.files, r)
			err := s.SetImage(context.Background(), "/p.png")
			if c.want == "" {
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("err %v, want ErrUnavailable", err)
				}
				return
			}
			if err != nil || len(r.ran) != 1 || !strings.HasPrefix(r.ran[0].String(), c.want) {
				t.Fatalf("err %v, ran %+v, want %s", err, r.ran, c.want)
			}
			if !slices.Equal(r.ran[0].Env, c.wantEnv) {
				t.Fatalf("env %q, want %q", r.ran[0].Env, c.wantEnv)
			}
			if strings.HasPrefix(c.want, "wl-copy") && r.ran[0].StdinFile != "/p.png" {
				t.Fatalf("wl-copy reads %q", r.ran[0].StdinFile)
			}
			if c.goos == "darwin" && r.ran[0].Args[len(r.ran[0].Args)-1] != "/p.png" {
				t.Fatalf("osascript args %q", r.ran[0].Args)
			}
		})
	}
}
