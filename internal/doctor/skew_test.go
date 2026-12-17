package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/danhper/telepane/internal/fleet"
)

func TestVersionSkew(t *testing.T) {
	hosts := func(hs ...fleet.HostFile) func() ([]fleet.HostFile, error) {
		return func() ([]fleet.HostFile, error) { return hs, nil }
	}
	tests := []struct {
		name  string
		hosts func() ([]fleet.HostFile, error)
		level Level
		want  string
	}{
		{"same", hosts(fleet.HostFile{Host: "a", Version: "v2"}, fleet.HostFile{Host: "b", Version: "v2"}), OK, "all 2 peer(s) run v2"},
		{"differs", hosts(fleet.HostFile{Host: "a", Version: "v2"}, fleet.HostFile{Host: "b", Version: "v1"}), Warn, "b runs v1"},
		{"none", hosts(), OK, "no peer versions"},
		{"unknown version ignored", hosts(fleet.HostFile{Host: "a"}), OK, "no peer versions"},
		{"cache error", func() ([]fleet.HostFile, error) { return nil, errors.New("boom") }, Warn, "boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := VersionSkew("v2", tt.hosts)(context.Background())
			if r.Level != tt.level || !strings.Contains(r.Message, tt.want) {
				t.Errorf("result = %+v", r)
			}
			if tt.name == "differs" && !strings.Contains(r.Hint, "telepane update --hosts all") {
				t.Errorf("hint = %q", r.Hint)
			}
		})
	}
}
