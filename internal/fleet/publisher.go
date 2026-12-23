package fleet

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"runtime"
	"sync"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/wire"
)

const (
	// inventoryGap is the shortest time between two inventories sent to one
	// subscriber.
	inventoryGap = 200 * time.Millisecond
	// maxPending bounds the file changes queued for one subscriber. A
	// subscriber that falls further behind is dropped and resyncs on
	// reconnect.
	maxPending = 4096
)

var errSlowSubscriber = errors.New("fleet: subscriber too slow, dropping it")

// PublisherOptions configures a Publisher.
type PublisherOptions struct {
	Host    string
	Version string
	Target  tmuxctl.Target
	// Options lists tmux user options to include per pane.
	Options []string
	Mirrors []config.Mirror
	// Interval is the inventory poll interval; default 1 s.
	Interval time.Duration
	// Logger receives warnings and debug diagnostics; nil uses slog.Default().
	Logger *slog.Logger
}

type fileKey struct{ channel, path string }

// Publisher publishes this host's pane inventory and mirrored files.
type Publisher struct {
	o PublisherOptions

	// listClients is replaceable by tests, which cannot choose the time a
	// real client's input happens at.
	listClients func(context.Context, tmuxctl.Target) ([]Client, error)

	// rescan is how often mirror directories are rescanned; tests shorten it.
	rescan time.Duration

	mu     sync.Mutex
	inv    wire.Inventory
	polled bool // the first poll has happened
	// pollErr is the last pane listing error that was logged.
	pollErr string
	files   map[fileKey]*wire.StateFile
	subs    map[*subscriber]struct{}
}

// subscriber is the per-connection state: the latest inventory wins and file
// changes are coalesced by path, so a slow reader costs bounded memory and
// never blocks the poller or other subscribers.
type subscriber struct {
	wake    chan struct{}
	pending map[fileKey]*wire.StateFile
	order   []fileKey
	dropped bool
}

// NewPublisher returns a Publisher; call Run to start polling.
func NewPublisher(o PublisherOptions) *Publisher {
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Publisher{
		o:           o,
		rescan:      3 * time.Second,
		listClients: ListClients,
		inv: wire.Inventory{
			Host: o.Host, Seq: 1, Time: time.Now().Unix(), Version: o.Version,
			OS: runtime.GOOS, Arch: runtime.GOARCH,
		},
		files: map[fileKey]*wire.StateFile{},
		subs:  map[*subscriber]struct{}{},
	}
}

// Inventory returns the latest snapshot.
func (p *Publisher) Inventory() wire.Inventory {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inv
}

// Run polls tmux and watches the mirror directories until ctx ends.
func (p *Publisher) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, m := range p.o.Mirrors {
		w := newMirrorWatcher(m, p.rescan, p.o.Logger, p.publishFile)
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.run(ctx)
		}()
	}

	if v, err := p.o.Target.Version(ctx); err == nil {
		p.mu.Lock()
		p.inv.TmuxVersion = v.String()
		p.mu.Unlock()
	}
	p.poll(ctx)
	t := time.NewTicker(p.o.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.poll(ctx)
		}
	}
}

func (p *Publisher) poll(ctx context.Context) {
	panes, err := ListPanes(ctx, p.o.Target, p.o.Options)
	running := true
	switch {
	case errors.Is(err, ErrNoServer):
		running = false
	case err != nil:
		// Keep the last snapshot, but say why once: a daemon that silently
		// publishes nothing is hard to diagnose.
		p.mu.Lock()
		if msg := err.Error(); msg != p.pollErr {
			p.pollErr = msg
			p.o.Logger.Warn("fleet: listing tmux panes failed", "err", err)
		}
		p.mu.Unlock()
		return
	}
	var activeAt int64
	if running {
		// A failure here is not worth losing the pane list over: the user
		// then simply looks idle until the next poll.
		if clients, err := p.listClients(ctx, p.o.Target); err == nil {
			activeAt = LatestActivity(clients)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pollErr = ""
	if p.polled && p.inv.TmuxRunning == running && p.inv.ActiveAt == activeAt && reflect.DeepEqual(p.inv.Panes, panes) {
		return
	}
	p.polled = true
	p.inv.Seq++
	p.inv.Time = time.Now().Unix()
	p.inv.TmuxRunning = running
	p.inv.Panes = panes
	p.inv.ActiveAt = activeAt
	p.wakeAll()
}

// publishFile records a mirrored file change and queues it for subscribers.
func (p *Publisher) publishFile(f *wire.StateFile) {
	k := fileKey{f.Channel, f.Path}
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.Deleted {
		delete(p.files, k)
	} else {
		p.files[k] = f
	}
	for s := range p.subs {
		if s.dropped {
			continue
		}
		if _, queued := s.pending[k]; !queued {
			if len(s.pending) >= maxPending {
				s.dropped = true
				s.pending, s.order = nil, nil
				continue
			}
			s.order = append(s.order, k)
		}
		s.pending[k] = f
	}
	p.wakeAll()
}

func (p *Publisher) wakeAll() {
	for s := range p.subs {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// Serve handles one fleet subscriber on a connection whose handshake is done:
// it sends the current Inventory, every current mirrored file and then
// Event{synced}; afterwards an Inventory whenever it changes (at most every
// 200 ms) and a StateFile for each mirrored file change or removal. It answers
// Ping with Pong. Serve returns when the connection fails or ctx ends. Closing
// the connection is the caller's job; a write stuck on a dead peer only ends
// once it is closed.
func (p *Publisher) Serve(ctx context.Context, conn *wire.Conn) error {
	sub := &subscriber{wake: make(chan struct{}, 1), pending: map[fileKey]*wire.StateFile{}}
	p.mu.Lock()
	snapshot := make([]*wire.StateFile, 0, len(p.files))
	for _, f := range p.files {
		snapshot = append(snapshot, f)
	}
	p.subs[sub] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.subs, sub)
		p.mu.Unlock()
	}()

	errc := make(chan error, 2)
	stop := make(chan struct{})
	readDone := make(chan struct{})
	writeDone := make(chan struct{})
	go func() {
		defer close(readDone)
		errc <- p.readLoop(conn)
	}()
	go func() {
		defer close(writeDone)
		errc <- p.writeLoop(conn, sub, snapshot, stop)
	}()

	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-errc:
	}
	close(stop)
	if conn.CancelRead() {
		<-readDone
	}
	if conn.CancelWrite() {
		<-writeDone
	}
	return err
}

func (p *Publisher) readLoop(conn *wire.Conn) error {
	for {
		m, err := conn.Read()
		if err != nil {
			return err
		}
		if ping, ok := m.(*wire.Ping); ok {
			if err := conn.Write(&wire.Pong{T: ping.T}); err != nil {
				return err
			}
		}
	}
}

func (p *Publisher) writeLoop(conn *wire.Conn, sub *subscriber, snapshot []*wire.StateFile, stop <-chan struct{}) error {
	var sentSeq uint64
	var lastInv time.Time
	sendInv := func() error {
		inv := p.Inventory()
		if err := conn.Write(&inv); err != nil {
			return err
		}
		sentSeq, lastInv = inv.Seq, time.Now()
		return nil
	}
	if err := sendInv(); err != nil {
		return err
	}
	for _, f := range snapshot {
		if err := conn.Write(f); err != nil {
			return err
		}
	}
	if err := conn.Write(&wire.Event{Kind: wire.EventSynced}); err != nil {
		return err
	}

	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-stop:
			return nil
		case <-sub.wake:
		case <-timerC:
			timerC = nil
		}
		// File changes go out at once, in the order they first changed.
		p.mu.Lock()
		dropped := sub.dropped
		batch := make([]*wire.StateFile, 0, len(sub.order))
		for _, k := range sub.order {
			batch = append(batch, sub.pending[k])
		}
		sub.order = sub.order[:0]
		clear(sub.pending)
		seq := p.inv.Seq
		p.mu.Unlock()
		if dropped {
			return errSlowSubscriber
		}
		for _, f := range batch {
			if err := conn.Write(f); err != nil {
				return err
			}
		}
		if seq != sentSeq {
			if wait := inventoryGap - time.Since(lastInv); wait > 0 {
				if timerC == nil {
					if timer == nil {
						timer = time.NewTimer(wait)
					} else {
						timer.Reset(wait)
					}
					timerC = timer.C
				}
				continue
			}
			if err := sendInv(); err != nil {
				return err
			}
		}
	}
}
