package bench

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Profile is a simulated link, applied with netem to the loopback device of a
// private network namespace. Delay and loss apply in each direction, so a
// delay of 40ms is an 80 ms round trip.
type Profile struct {
	Name  string
	Netem string // arguments after "tc qdisc add dev lo root netem"; empty is no shaping
}

// Profiles are all the links the benchmark runs, in report order. Rate-limited
// links also get a short queue (100 packets of 1500 bytes) like a router
// would, instead of netem's default of 1000, which at these rates is seconds of
// bufferbloat that would dominate every number.
//
// thin is the link on which pacing by round trip alone would fail: the round
// trip is short enough for the highest frame rate, and the bandwidth is below
// what that frame rate needs.
var Profiles = []Profile{
	{"lan", ""},
	{"good", "delay 10ms"},
	{"thin", "delay 5ms rate 256kbit limit 100"},
	{"typical", "delay 25ms 5ms loss 0.5%"},
	{"poor", "delay 60ms 15ms loss 2%"},
	{"poor-slow", "delay 60ms 15ms loss 2% rate 1mbit limit 100"},
	{"slow", "delay 30ms rate 512kbit limit 100"},
}

// ProfileByName looks up a profile.
func ProfileByName(name string) (Profile, error) {
	for _, p := range Profiles {
		if p.Name == name {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("unknown profile %q", name)
}

var (
	rttRe  = regexp.MustCompile(`= ([\d.]+)/([\d.]+)/([\d.]+)/([\d.]+) ms`)
	lossRe = regexp.MustCompile(`([\d.]+)% packet loss`)
)

// Ping measures the round trip of the loopback device with ping(8) and returns
// the average in ms and the packet loss in percent.
func Ping(count int) (avgMs, lossPct float64, err error) {
	out, _ := exec.Command("ping", "-c", strconv.Itoa(count), "-i", "0.1", "-W", "2", "-q", "127.0.0.1").CombinedOutput()
	s := string(out)
	m := rttRe.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, fmt.Errorf("ping: no round trip in output: %s", strings.TrimSpace(s))
	}
	avgMs, _ = strconv.ParseFloat(m[2], 64)
	if l := lossRe.FindStringSubmatch(s); l != nil {
		lossPct, _ = strconv.ParseFloat(l[1], 64)
	}
	return avgMs, lossPct, nil
}
