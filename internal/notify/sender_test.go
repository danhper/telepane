package notify

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestAppleScriptEscapes(t *testing.T) {
	got := AppleScript(`say "hi" \ there`, "line1\nline2\ttab\x01")
	want := `display notification "line1\nline2\ttab " with title "say \"hi\" \\ there"`
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	// An injection attempt stays inside the literal.
	got = AppleScript(`" & (do shell script "id") & "`, "")
	want = `display notification "" with title "\" & (do shell script \"id\") & \""`
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

type recorder struct {
	argv, env []string
	err       error
}

func (r *recorder) run(_ context.Context, argv, env []string) error {
	r.argv, r.env = argv, env
	return r.err
}

func newTestSender(goos string, command []string, have bool) (*SystemSender, *recorder) {
	r := &recorder{}
	s := NewSystemSender(command)
	s.goos, s.run = goos, r.run
	s.lookPath = func(name string) (string, error) {
		if have {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	return s, r
}

func TestSystemSenderPlatforms(t *testing.T) {
	s, r := newTestSender("darwin", nil, false)
	if err := s.Send(context.Background(), Notification{Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"osascript", "-e", `display notification "b" with title "t"`}; !slices.Equal(r.argv, want) {
		t.Errorf("darwin argv = %q", r.argv)
	}

	s, r = newTestSender("linux", nil, true)
	if err := s.Send(context.Background(), Notification{Title: "-t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/usr/bin/notify-send", "-a", "telepane", "--", "-t", "b"}; !slices.Equal(r.argv, want) {
		t.Errorf("linux argv = %q", r.argv)
	}

	s, r = newTestSender("linux", nil, false)
	if err := s.Send(context.Background(), Notification{Title: "t"}); !errors.Is(err, ErrNoNotifier) || r.argv != nil {
		t.Errorf("err = %v, ran %q", err, r.argv)
	}
	if _, err := s.Available(); !errors.Is(err, ErrNoNotifier) {
		t.Errorf("Available err = %v", err)
	}
}

func TestSystemSenderCommandOverride(t *testing.T) {
	s, r := newTestSender("darwin", []string{"my-notify", "--title={title}", "{body}", "--from", "{host}"}, false)
	n := Notification{Title: "T $(x)", Body: "B; rm", Host: "h", Pane: "%3"}
	if err := s.Send(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	want := []string{"my-notify", "--title=T $(x)", "B; rm", "--from", "h"}
	if !slices.Equal(r.argv, want) {
		t.Errorf("argv = %q", r.argv)
	}
	for _, e := range []string{"TELEPANE_TITLE=T $(x)", "TELEPANE_BODY=B; rm", "TELEPANE_HOST=h", "TELEPANE_PANE=%3"} {
		if !slices.Contains(r.env, e) {
			t.Errorf("env lacks %q: %q", e, r.env)
		}
	}
}
