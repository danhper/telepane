package program

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestParsePS(t *testing.T) {
	out := `  100    99   100   100 -zsh
  250   100   250   250 vim  my file.txt
    7     1     7    -1 /usr/bin/python3 -c print("a  b")

`
	got, err := parsePS(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []Proc{
		{100, 99, 100, 100, "-zsh"},
		{250, 100, 250, 250, "vim  my file.txt"},
		{7, 1, 7, -1, `/usr/bin/python3 -c print("a  b")`},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: got %+v want %+v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"1 2 3", "a b c d e", "1 2 3 x cmd"} {
		if _, err := parsePS(bad); err == nil {
			t.Errorf("parsePS(%q) succeeded", bad)
		}
	}
}

func TestPSArgs(t *testing.T) {
	args := psArgs("/dev/pts/3")
	o, ww := 0, false
	for i, a := range args {
		switch a {
		case "-ww":
			ww = true
		case "-o":
			o++
			if i+1 >= len(args) || !strings.HasSuffix(args[i+1], "=") || strings.Contains(strings.TrimSuffix(args[i+1], "="), "=") || strings.Contains(args[i+1], ",") {
				t.Errorf("bad -o argument in %v", args)
			}
		}
	}
	if !ww || o != 5 {
		t.Errorf("want -ww and five -o, got %v", args)
	}
	if args[len(args)-2] != "-t" || args[len(args)-1] != "pts/3" {
		t.Errorf("tty not last: %v", args)
	}
}

func TestListRejectsBadTTY(t *testing.T) {
	for _, tty := range []string{"", "pts/3", "/dev/pts/3; rm", "/etc/passwd", "/dev/"} {
		if _, err := List(context.Background(), tty); err == nil {
			t.Errorf("List(%q) succeeded", tty)
		}
	}
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name      string
		procs     []Proc
		pane, ign int
		want      *Program
		unsupp    string
		wantErr   bool
	}{
		{
			name: "idle root shell with background jobs",
			procs: []Proc{
				{100, 1, 100, 100, "-zsh"},
				{200, 100, 200, 100, "sleep 100"},
			},
			pane: 100,
			want: &Program{KindShell, 100, "zsh", true, []string{"sleep"}},
		},
		{
			name: "vim in foreground",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{300, 100, 300, 300, "vim a.txt"},
			},
			pane: 100, unsupp: "vim",
		},
		{
			name: "claude from a shell",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{300, 100, 300, 300, "claude --resume x"},
			},
			pane: 100,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name:  "claude as first process",
			procs: []Proc{{100, 1, 100, 100, "/home/me/.local/bin/claude"}},
			pane:  100,
			want:  &Program{KindClaude, 100, "claude", false, nil},
		},
		{
			name: "claude via node",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{300, 100, 300, 300, "node /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"},
			},
			pane: 100,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name: "codex from a shell with helper child",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{300, 100, 300, 300, "/opt/homebrew/bin/codex resume 11111111-2222-4333-8444-555555555555"},
				{301, 300, 301, 300, "node helper.js"},
			},
			pane: 100,
			want: &Program{KindCodex, 300, "codex", true, nil},
		},
		{
			name: "codex via node package",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{300, 100, 300, 300, "node /usr/lib/node_modules/@openai/codex/bin/codex.js"},
			},
			pane: 100,
			want: &Program{KindCodex, 300, "codex", true, nil},
		},
		{
			name: "native Codex below npm launcher",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{300, 100, 300, 300, "node /usr/lib/node_modules/@openai/codex/bin/codex.js"},
				{301, 300, 300, 300, "/usr/lib/node_modules/@openai/codex/bin/codex"},
				{310, 301, 310, 300, "some-tool"},
			},
			pane: 100,
			want: &Program{KindCodex, 301, "codex", true, nil},
		},
		{
			name: "antigravity binary from a shell",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{300, 100, 300, 300, "/opt/homebrew/Caskroom/antigravity-cli/1.5.31/antigravity"},
				{301, 300, 301, 300, "mcp-server"},
			},
			pane: 100,
			want: &Program{KindAgy, 300, "agy", true, nil},
		},
		{
			name: "agy as first process with telepane run from tool",
			procs: []Proc{
				{100, 1, 100, 100, "agy --resume 11111111-2222-4333-8444-555555555555"},
				{200, 100, 200, 100, "sh -c telepane teleport"},
				{201, 200, 200, 100, "telepane teleport"},
			},
			pane: 100, ign: 201,
			want: &Program{KindAgy, 100, "agy", false, nil},
		},
		{
			name: "claude via bun and claude script",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{300, 100, 300, 300, "bun /x/bin/claude --foo"},
			},
			pane: 100,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name: "plain node is unsupported",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{300, 100, 300, 300, "node server.js"},
			},
			pane: 100, unsupp: "node",
		},
		{
			name: "telepane typed in idle shell, ignored",
			procs: []Proc{
				{100, 1, 100, 400, "-bash"},
				{400, 100, 400, 400, "/usr/local/bin/telepane teleport host"},
			},
			pane: 100, ign: 400,
			want: &Program{KindShell, 100, "bash", true, nil},
		},
		{
			name:  "idle shell alone",
			procs: []Proc{{100, 1, 100, 100, "-zsh"}},
			pane:  100,
			want:  &Program{KindShell, 100, "zsh", true, nil},
		},
		{
			name: "suspended vim and two background sleeps",
			procs: []Proc{
				{100, 1, 100, 100, "-zsh"},
				{200, 100, 200, 100, "vim a.txt"},
				{201, 100, 201, 100, "sleep 1000"},
				{202, 100, 202, 100, "/bin/sleep 2000"},
			},
			pane: 100,
			want: &Program{KindShell, 100, "zsh", true, []string{"sleep", "vim"}},
		},
		{
			name: "outer shells of a nested shell are not others",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{300, 100, 300, 300, "zsh"},
				{400, 300, 400, 300, "node server.js"},
			},
			pane: 100,
			want: &Program{KindShell, 300, "zsh", true, []string{"node"}},
		},
		{
			name: "claude children are not others",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{300, 100, 300, 300, "claude"},
				{310, 300, 310, 300, "node /x/mcp.js"},
				{311, 310, 310, 300, "rg foo"},
			},
			pane: 100,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name: "claude from a shell with a background job",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{200, 100, 200, 300, "tail -f log"},
				{300, 100, 300, 300, "claude"},
				{310, 300, 310, 300, "rg foo"},
			},
			pane: 100,
			want: &Program{KindClaude, 300, "claude", true, []string{"tail"}},
		},
		{
			name: "telepane typed in shell with its own child",
			procs: []Proc{
				{100, 1, 100, 400, "-bash"},
				{400, 100, 400, 400, "telepane teleport host"},
				{410, 400, 410, 400, "ssh host"},
			},
			pane: 100, ign: 400,
			want: &Program{KindShell, 100, "bash", true, nil},
		},
		{
			name: "telepane typed in shell with a background job",
			procs: []Proc{
				{100, 1, 100, 400, "-bash"},
				{200, 100, 200, 400, "sleep 5"},
				{400, 100, 400, 400, "telepane teleport host"},
			},
			pane: 100, ign: 400,
			want: &Program{KindShell, 100, "bash", true, []string{"sleep"}},
		},
		{
			name: "telepane run by claude's bash tool, same group",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{300, 100, 300, 300, "claude"},
				{500, 300, 300, 300, "bash -c telepane teleport"},
				{501, 500, 300, 300, "telepane teleport host"},
			},
			pane: 100, ign: 501,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name: "telepane run by claude's bash tool, own process group",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{300, 100, 300, 300, "claude"},
				{500, 300, 500, 300, "bash -c telepane teleport"},
				{501, 500, 500, 300, "telepane teleport host"},
				{502, 501, 500, 300, "ssh host"},
			},
			pane: 100, ign: 501,
			want: &Program{KindClaude, 300, "claude", true, nil},
		},
		{
			name: "telepane in own group under a shell that is the foreground",
			procs: []Proc{
				{100, 1, 100, 100, "-zsh"},
				{500, 100, 500, 100, "telepane teleport host"},
			},
			pane: 100, ign: 500,
			want: &Program{KindShell, 100, "zsh", true, nil},
		},
		{
			name: "telepane in unrelated background group does not apply",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{300, 100, 300, 300, "vim"},
				{500, 1, 500, 300, "telepane teleport host"},
			},
			pane: 100, ign: 500, unsupp: "vim",
		},
		{
			name: "telepane under a non-shell parent",
			procs: []Proc{
				{100, 1, 100, 400, "-zsh"},
				{300, 100, 400, 400, "make"},
				{400, 300, 400, 400, "telepane teleport host"},
			},
			pane: 100, ign: 400, unsupp: "make",
		},
		{
			name: "telepane without ignore",
			procs: []Proc{
				{100, 1, 100, 400, "-bash"},
				{400, 100, 400, 400, "telepane teleport host"},
			},
			pane: 100, unsupp: "telepane",
		},
		{
			name: "telepane typed in claude's shell parent",
			procs: []Proc{
				{100, 1, 100, 400, "bash"},
				{400, 100, 400, 400, "telepane teleport"},
			},
			pane: 100, ign: 999,
			unsupp: "telepane",
		},
		{
			name: "ignore pid whose parent is missing",
			procs: []Proc{
				{100, 1, 100, 400, "bash"},
				{400, 50, 400, 400, "telepane teleport"},
			},
			pane: 100, ign: 400, wantErr: true,
		},
		{
			name: "nested shell",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{300, 100, 300, 300, "zsh"},
			},
			pane: 100,
			want: &Program{KindShell, 300, "zsh", true, nil},
		},
		{
			name: "leader gone, lowest pid in group",
			procs: []Proc{
				{100, 1, 100, 300, "bash"},
				{320, 100, 300, 300, "claude"},
				{310, 100, 300, 300, "vim"},
			},
			pane: 100, unsupp: "vim",
		},
		{
			name: "pane pid missing uses any tpgid",
			procs: []Proc{
				{305, 1, 300, -1, "x"},
				{300, 1, 300, 300, "fish"},
			},
			pane: 100,
			want: &Program{KindShell, 300, "fish", false, []string{"x"}},
		},
		{
			name:    "no tpgid",
			procs:   []Proc{{100, 1, 100, -1, "bash"}},
			pane:    100,
			wantErr: true,
		},
		{
			name:    "no owner",
			procs:   []Proc{{100, 1, 100, 500, "bash"}},
			pane:    100,
			wantErr: true,
		},
		{
			name: "program shelling out to telepane via sh -c",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{200, 100, 200, 300, "vim notes.txt"},
				{300, 200, 300, 300, "sh -c telepane teleport --to x"},
				{301, 300, 300, 300, "telepane teleport --to x"},
			},
			pane: 100, ign: 301, unsupp: "vim",
		},
		{
			name: "nearest unsupported ancestor is named",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{150, 100, 150, 300, "tmux"},
				{200, 150, 200, 300, "vim"},
				{300, 200, 300, 300, "sh -c telepane teleport"},
				{301, 300, 300, 300, "telepane teleport"},
			},
			pane: 100, ign: 301, unsupp: "vim",
		},
		{
			name: "idle shell inside vim",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{200, 100, 200, 300, "vim"},
				{300, 200, 300, 300, "bash"},
			},
			pane: 100, unsupp: "vim",
		},
		{
			name: "nested plain shells stay a shell",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{200, 100, 200, 300, "bash"},
				{300, 200, 300, 300, "fish"},
			},
			pane: 100,
			want: &Program{KindShell, 300, "fish", true, nil},
		},
		{
			name: "nested shells with telepane typed in the innermost",
			procs: []Proc{
				{100, 1, 100, 300, "-zsh"},
				{200, 100, 200, 300, "bash"},
				{300, 200, 300, 300, "telepane teleport"},
			},
			pane: 100, ign: 300,
			want: &Program{KindShell, 200, "bash", true, nil},
		},
		{
			name: "root shell under sudo -s",
			procs: []Proc{
				{100, 1, 100, 300, "zsh"},
				{200, 100, 200, 300, "sudo -s"},
				{300, 200, 300, 300, "bash"},
			},
			pane: 100, unsupp: "sudo",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Detect(tc.procs, tc.pane, tc.ign)
			if tc.unsupp != "" {
				var ue *UnsupportedError
				if !errors.As(err, &ue) || ue.Name != tc.unsupp {
					t.Fatalf("got %v, %v; want unsupported %q", got, err, tc.unsupp)
				}
				if !strings.Contains(err.Error(), tc.unsupp) {
					t.Errorf("message %q", err)
				}
				return
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestListOwnTTY(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("unsupported OS")
	}
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("no ps")
	}
	f, err := os.Open("/dev/tty")
	if err != nil {
		t.Skip("no controlling terminal")
	}
	f.Close()
	out, err := exec.Command("ps", "-o", "tty=", "-p", itoa(os.Getpid())).Output()
	if err != nil {
		t.Skip("ps cannot name the tty")
	}
	name := strings.TrimSpace(string(out))
	if name == "" || strings.HasPrefix(name, "?") {
		t.Skip("no tty name")
	}
	procs, err := List(context.Background(), "/dev/"+name)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range procs {
		found = found || p.PID == os.Getpid()
	}
	if !found {
		t.Errorf("own pid not in %v", procs)
	}
	// Detect must not panic; the result depends on what runs here.
	_, _ = Detect(procs, os.Getppid(), 0)
}

func TestHas(t *testing.T) {
	procs := []Proc{
		{100, 1, 100, 300, "-zsh"},
		{300, 100, 300, 300, "node /x/@anthropic-ai/claude-code/cli.js"},
		{310, 300, 310, 300, "rg foo"},
	}
	tests := []struct {
		procs []Proc
		kind  Kind
		want  bool
	}{
		{procs, KindShell, true},
		{procs, KindClaude, true},
		{procs[:1], KindClaude, false},
		{procs[2:], KindShell, false},
		{nil, KindShell, false},
	}
	for i, tc := range tests {
		if got := Has(tc.procs, tc.kind); got != tc.want {
			t.Errorf("case %d: Has(%q) = %v", i, tc.kind, got)
		}
	}
}
