package tmuxctl

import (
	"context"
	"reflect"
	"testing"
)

func TestParseVersion(t *testing.T) {
	cases := []struct {
		in           string
		major, minor int
		supported    bool
	}{
		{"tmux 3.8a\n", 3, 8, true},
		{"tmux 3.8", 3, 8, true},
		{"tmux 3.7c", 3, 7, false},
		{"tmux next-3.9", 3, 9, true},
		{"tmux 4.0", 4, 0, true},
		{"tmux 2.9a", 2, 9, false},
	}
	for _, c := range cases {
		v, err := ParseVersion(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if v.Major != c.major || v.Minor != c.minor || v.Supported() != c.supported {
			t.Errorf("%q: got %d.%d supported=%v", c.in, v.Major, v.Minor, v.Supported())
		}
	}
	if _, err := ParseVersion("tmux master"); err == nil {
		t.Error("expected an error for a version without numbers")
	}
}

func TestArgs(t *testing.T) {
	cases := []struct {
		t    Target
		want []string
	}{
		{Target{}, []string{"-u", "ls"}},
		{Target{SocketName: "n"}, []string{"-u", "-L", "n", "ls"}},
		{Target{SocketPath: "/p"}, []string{"-u", "-S", "/p", "ls"}},
		{Target{SocketName: "n", SocketPath: "/p"}, []string{"-u", "-S", "/p", "ls"}},
	}
	for _, c := range cases {
		if got := c.t.Args("ls"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%+v: got %v, want %v", c.t, got, c.want)
		}
	}
}

func TestDefaultServerIsRefusedInTests(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a Target without a socket must panic in a test binary")
		}
	}()
	Target{}.Command(context.Background(), "list-sessions")
}

func TestCleanEnv(t *testing.T) {
	got := cleanEnv([]string{"A=1", "TMUX=/tmp/x,1,0", "TMUX_PANE=%1", "TMUX_TMPDIR=/t", "B=2"})
	want := []string{"A=1", "TMUX_TMPDIR=/t", "B=2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
