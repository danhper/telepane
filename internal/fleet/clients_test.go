package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/danhper/telepane/internal/tmuxctl"
	"github.com/danhper/telepane/internal/tmuxtest"
)

func TestLatestActivityRoundsDown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		clients []Client
		want    int64
	}{
		{"none", nil, 0},
		{"one", []Client{{Activity: 1003}}, 1000},
		{"on the boundary", []Client{{Activity: 1005}}, 1005},
		{"latest wins", []Client{{Activity: 1001}, {Activity: 1009}, {Activity: 1002}}, 1005},
	} {
		if got := LatestActivity(tc.clients); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestParseClientsSkipsControlClients(t *testing.T) {
	out := "1" + sep + "900" + sep + "%1" + sep + "\n" +
		"0" + sep + "1000" + sep + "%2" + sep + "bravo:%7\n" +
		"garbage\n"
	got := parseClients(out)
	if len(got) != 1 || got[0] != (Client{Activity: 1000, Pane: "%2", Target: "bravo:%7"}) {
		t.Fatalf("clients = %+v", got)
	}
}

// fakeClients serves a settable activity time.
type fakeClients struct{ at int64 }

func (f *fakeClients) list(context.Context, tmuxctl.Target) ([]Client, error) {
	if f.at == 0 {
		return nil, nil
	}
	return []Client{{Activity: f.at}}, nil
}

func TestPublisherActivityRepublishesOnlyOnBucketChange(t *testing.T) {
	srv := tmuxtest.Start(t)
	pub := newTestPublisher(t, srv.Target)
	fc := &fakeClients{}
	pub.listClients = fc.list
	ctx := context.Background()

	pub.poll(ctx)
	first := pub.Inventory()
	if first.ActiveAt != 0 {
		t.Fatalf("ActiveAt = %d with no clients", first.ActiveAt)
	}

	fc.at = 1003
	pub.poll(ctx)
	got := pub.Inventory()
	if got.ActiveAt != 1000 || got.Seq != first.Seq+1 {
		t.Fatalf("after first activity: ActiveAt %d, seq %d -> %d", got.ActiveAt, first.Seq, got.Seq)
	}
	// Keystrokes within the same 5 s bucket must not resend the inventory.
	for _, at := range []int64{1003, 1004, 1004} {
		fc.at = at
		pub.poll(ctx)
		if now := pub.Inventory(); now.Seq != got.Seq {
			t.Fatalf("seq %d -> %d for activity %d in the same bucket", got.Seq, now.Seq, at)
		}
	}
	fc.at = 1007
	pub.poll(ctx)
	if now := pub.Inventory(); now.ActiveAt != 1005 || now.Seq != got.Seq+1 {
		t.Fatalf("next bucket: ActiveAt %d, seq %d -> %d", now.ActiveAt, got.Seq, now.Seq)
	}
	// The last client detaching clears it.
	fc.at = 0
	pub.poll(ctx)
	if now := pub.Inventory(); now.ActiveAt != 0 {
		t.Fatalf("ActiveAt = %d after detach", now.ActiveAt)
	}
}

func TestListClientsActivityMovesWhenClientTypes(t *testing.T) {
	srv := tmuxtest.Start(t)
	ctx := context.Background()
	if clients, err := ListClients(ctx, srv.Target); err != nil || len(clients) != 0 {
		t.Fatalf("before attach: %v %v", clients, err)
	}
	pane := srv.Display("main:", "#{pane_id}")
	client := srv.AttachClient("main", 80, 24)
	clients, err := ListClients(ctx, srv.Target)
	if err != nil || len(clients) != 1 {
		t.Fatalf("clients = %+v, %v", clients, err)
	}
	if clients[0].Pane != pane || clients[0].Activity == 0 {
		t.Errorf("client = %+v, want pane %s", clients[0], pane)
	}
	before := clients[0].Activity

	// tmux keeps activity to the second.
	time.Sleep(1100 * time.Millisecond)
	client.Type("x")
	srv.Eventually("client activity to move", func() bool {
		c, err := ListClients(ctx, srv.Target)
		return err == nil && len(c) == 1 && c[0].Activity > before
	})

	// The viewer marker of the window the client shows comes with it.
	srv.Run("set-option", "-w", "-t", "main:", "@telepane_target", "bravo:%9")
	c, _ := ListClients(ctx, srv.Target)
	if c[0].Target != "bravo:%9" {
		t.Errorf("window option not visible through the client: %+v", c[0])
	}
}

func TestListClientsNoServer(t *testing.T) {
	clients, err := ListClients(context.Background(), noTmux(t))
	if err != nil || len(clients) != 0 {
		t.Fatalf("clients = %v, err = %v", clients, err)
	}
}
