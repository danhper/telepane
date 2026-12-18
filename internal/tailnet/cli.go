package tailnet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

const macAppBinary = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// statusTTL is how long a `status --json` result is reused, so that a burst of
// calls does not spawn a process each.
const statusTTL = 3 * time.Second

// FindBinary returns "tailscale" when it is on PATH, else the macOS app's
// binary if it exists, else "".
func FindBinary() string {
	if _, err := exec.LookPath("tailscale"); err == nil {
		return "tailscale"
	}
	if st, err := os.Stat(macAppBinary); err == nil && !st.IsDir() {
		return macAppBinary
	}
	return ""
}

// runner runs a command and returns its stdout.
type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w (%s)", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

type statusCall struct {
	done  chan struct{}
	self  Peer
	peers []Peer
	err   error
	// cancelled reports that the leader's context ended before status finished,
	// so waiting callers should start a fresh attempt rather than reuse err.
	cancelled bool
}

type cli struct {
	binary string
	run    runner
	now    func() time.Time

	mu       sync.Mutex
	fetched  time.Time
	self     Peer
	peers    []Peer
	inFlight *statusCall
}

// NewCLI returns a Network that runs `<binary> status --json` and
// `<binary> whois --json`.
func NewCLI(binary string) Network {
	return newCLI(binary, execRunner)
}

func newCLI(binary string, run runner) *cli {
	return &cli{binary: binary, run: run, now: time.Now}
}

// The JSON format is not a stable interface, so only the fields we need are
// parsed and all of them may be missing.
type statusJSON struct {
	BackendState string
	Self         *nodeJSON
	Peer         map[string]*nodeJSON
}

type nodeJSON struct {
	HostName     string
	DNSName      string
	OS           string
	UserID       int64
	TailscaleIPs []string
	Online       bool
	Tags         []string
}

func (n *nodeJSON) peer() Peer {
	p := Peer{
		DNSName: strings.TrimSuffix(n.DNSName, "."),
		OS:      n.OS,
		Online:  n.Online,
		Tagged:  len(n.Tags) > 0,
		Tags:    append([]string(nil), n.Tags...),
	}
	if !p.Tagged {
		p.UserID = n.UserID
	}
	p.Name = shortName(p.DNSName, n.HostName)
	for _, s := range n.TailscaleIPs {
		if a, err := netip.ParseAddr(s); err == nil {
			p.Addrs = append(p.Addrs, a.Unmap())
		}
	}
	sort.SliceStable(p.Addrs, func(i, j int) bool { return p.Addrs[i].Is4() && !p.Addrs[j].Is4() })
	return p
}

func shortName(dns, host string) string {
	name := dns
	if name == "" {
		name = host
	}
	label, _, _ := strings.Cut(strings.TrimSuffix(name, "."), ".")
	return strings.ToLower(label)
}

func (c *cli) status(ctx context.Context) (Peer, []Peer, error) {
	for {
		c.mu.Lock()
		if !c.fetched.IsZero() && c.now().Sub(c.fetched) < statusTTL {
			self, peers := c.self, c.peers
			c.mu.Unlock()
			return self, peers, nil
		}
		if call := c.inFlight; call != nil {
			c.mu.Unlock()
			select {
			case <-call.done:
				if call.cancelled {
					continue
				}
				return call.self, call.peers, call.err
			case <-ctx.Done():
				return Peer{}, nil, ctx.Err()
			}
		}
		call := &statusCall{done: make(chan struct{})}
		c.inFlight = call
		c.mu.Unlock()

		self, peers, err := c.fetchStatus(ctx)
		call.self, call.peers, call.err = self, peers, err
		call.cancelled = err != nil && ctx.Err() != nil

		c.mu.Lock()
		if err == nil {
			c.self, c.peers, c.fetched = self, peers, c.now()
		}
		c.inFlight = nil
		c.mu.Unlock()
		close(call.done)
		return self, peers, err
	}
}

func (c *cli) fetchStatus(ctx context.Context) (Peer, []Peer, error) {
	if c.binary == "" {
		return Peer{}, nil, fmt.Errorf("%w: no tailscale binary found", ErrUnavailable)
	}
	out, err := c.run(ctx, c.binary, "status", "--json")
	if err != nil {
		if ctx.Err() != nil {
			return Peer{}, nil, ctx.Err()
		}
		return Peer{}, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var st statusJSON
	if err := json.Unmarshal(out, &st); err != nil {
		return Peer{}, nil, fmt.Errorf("tailnet: cannot parse status: %w", err)
	}
	if st.BackendState != "" && st.BackendState != "Running" {
		return Peer{}, nil, fmt.Errorf("%w: state is %s", ErrUnavailable, st.BackendState)
	}
	if st.Self == nil {
		return Peer{}, nil, fmt.Errorf("%w: status has no self node", ErrUnavailable)
	}
	self := st.Self.peer()
	var peers []Peer
	for _, n := range st.Peer {
		if n != nil {
			peers = append(peers, n.peer())
		}
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].Name < peers[j].Name })
	return self, peers, nil
}

func (c *cli) Self(ctx context.Context) (Peer, error) {
	self, _, err := c.status(ctx)
	return self, err
}

func (c *cli) Peers(ctx context.Context) ([]Peer, error) {
	_, peers, err := c.status(ctx)
	return append([]Peer(nil), peers...), err
}

type whoisJSON struct {
	Node *struct {
		ComputedName string
		Name         string
		User         int64
		Tags         []string
	}
	UserProfile *struct {
		ID        int64
		LoginName string
	}
}

func (c *cli) WhoIs(ctx context.Context, remote netip.AddrPort) (Identity, error) {
	if c.binary == "" {
		return Identity{}, fmt.Errorf("%w: no tailscale binary found", ErrUnavailable)
	}
	out, err := c.run(ctx, c.binary, "whois", "--json", remote.String())
	if err != nil {
		if ctx.Err() != nil {
			return Identity{}, ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return Identity{}, fmt.Errorf("tailnet: whois %s: %v", remote.Addr(), err)
		}
		return Identity{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	var w whoisJSON
	if err := json.Unmarshal(out, &w); err != nil {
		return Identity{}, fmt.Errorf("tailnet: cannot parse whois: %w", err)
	}
	if w.Node == nil {
		return Identity{}, fmt.Errorf("tailnet: whois %s: no node in answer", remote.Addr())
	}
	id := Identity{
		Node:   shortName(w.Node.Name, w.Node.ComputedName),
		Tagged: len(w.Node.Tags) > 0,
		Tags:   append([]string(nil), w.Node.Tags...),
	}
	if !id.Tagged {
		id.UserID = w.Node.User
		if w.UserProfile != nil {
			id.Login = w.UserProfile.LoginName
			if id.UserID == 0 {
				id.UserID = w.UserProfile.ID
			}
		}
	}
	return id, nil
}
