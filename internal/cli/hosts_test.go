package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestPrintHostsPointsToDoctorOnDialTimeout(t *testing.T) {
	var b bytes.Buffer
	printHosts(&b, []hostsEntry{
		{Host: "slow", Addr: "100.64.0.2:29808", Error: "dial tcp 100.64.0.2:29808: i/o timeout"},
		{Host: "down", Addr: "100.64.0.3:29808", Error: "dial tcp 100.64.0.3:29808: connect: connection refused"},
		{Host: "read", Addr: "100.64.0.4:29808", Error: "read tcp 1.2.3.4:5->100.64.0.4:29808: i/o timeout"},
	})
	lines := strings.Split(b.String(), "\n")
	for _, l := range lines {
		has := strings.Contains(l, "(run telepane doctor)")
		if want := strings.HasPrefix(l, "slow"); has != want {
			t.Errorf("line %q: pointer = %v, want %v", l, has, want)
		}
	}
}
