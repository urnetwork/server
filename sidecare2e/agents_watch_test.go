//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

func checkAgentsIdleWatch(t testing.TB, parent context.Context, world *World, network *WorldNetwork, person, writer *sidecar.AgentsClient, inboxRepoId sidecar.Id) {
	t.Helper()
	ctx, cancel := world.StepContext(parent, 45*time.Second)
	defer cancel()
	owner := network.Owner()
	ownerId := owner.Sidecar().Identity().SidecarId
	host := world.T3().Host()
	readLeases := func() []*evsservice.EvsLease {
		t.Helper()
		leases, err := evsservice.ReadLeases(ctx, host.Redis, inboxRepoId)
		if err != nil {
			world.FailProgress(t, "read the lease store for the person's inbox", err, nil)
		}
		return slices.DeleteFunc(leases, func(lease *evsservice.EvsLease) bool { return lease.SidecarId != ownerId })
	}
	waitForLeases := func(want int) []*evsservice.EvsLease {
		t.Helper()
		poll := time.NewTicker(50 * time.Millisecond)
		defer poll.Stop()
		for {
			leases := readLeases()
			if len(leases) == want {
				return leases
			}
			select {
			case <-ctx.Done():
				world.FailProgress(t, "the owner's stored inbox leases", fmt.Errorf("have %d, want %d: %w", len(leases), want, ctx.Err()), nil)
			case <-poll.C:
			}
		}
	}
	// The old watch persists its baseline, then releases its lease while its EVS client still runs.
	baselineAgentsWatch(t, ctx, person)
	waitForLeases(0)
	// The enrolled device's restart accepts its retained settings. Give the watching peer a clock anchored to the
	// running stack's time, leaving its old generation's settings and the writer's settings alone.
	settings := *owner.Settings
	skill := *settings.Skill
	skill.DaemonWatchWait = 7*time.Second + time.Microsecond
	idle := 2 * max(skill.DaemonWatchWait, skill.WatchPassMinInterval)
	clock := newAgentsWatchClock(idle)
	settings.Clock, settings.Skill = clock, &skill
	owner.Settings = &settings
	if err := owner.Restart(ctx); err != nil {
		world.FailProgress(t, "restart the agents' watching peer", err, nil)
	}
	if _, err := owner.EvsClient(); err != nil {
		world.FailProgress(t, "the restarted peer's EVS client", err, nil)
	}
	running := owner.Sidecar()
	identity := running.Identity()
	if identity == nil || identity.SidecarId != ownerId || identity.ClientId == (sidecar.Id{}) {
		t.Fatal("the restarted watching peer is missing its enrolled identity")
	}
	checkLease := func(leases []*evsservice.EvsLease, expected *evsservice.EvsLease) {
		t.Helper()
		if len(leases) != 1 {
			t.Fatalf("the watching peer has %d inbox leases, want one", len(leases))
		}
		lease := leases[0]
		if lease.ClientId != identity.ClientId || !lease.EveryRef || lease.RefId != (sidecar.Id{}) ||
			lease.PathEpoch == 0 || len(lease.Prefix) != 1 || !host.Clock.Now().Before(lease.ExpiresAt) {
			t.Fatal("the stored inbox lease does not belong to the enrolled client's live inbox watch")
		}
		if expected != nil && (lease.PathEpoch != expected.PathEpoch || !lease.Prefix.Equal(expected.Prefix)) {
			t.Fatal("the watch stored a lease for a different inbox prefix or path epoch")
		}
	}
	var handler *sidecar.DaemonMethod
	for _, method := range sidecar.DaemonAgentsMethods(nil) {
		if method.Name == sidecar.DaemonMethodAgentsWatch {
			handler = method
			break
		}
	}
	if handler == nil {
		t.Fatal("the daemon did not register agents.watch")
	}
	readWatch := func(cursor string) *sidecar.DaemonAgentsWatchReply {
		params, err := json.Marshal(&sidecar.DaemonAgentsWatchParams{Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		reply, err := handler.Handler(ctx, &sidecar.DaemonCall{Sidecar: running, Params: params})
		if err != nil {
			world.FailProgress(t, "the agents.watch long poll", err, nil)
		}
		return reply.(*sidecar.DaemonAgentsWatchReply)
	}
	readMessage := func(cursor, body string) string {
		sent, err := writer.Send(ctx, &sidecar.AgentSendArgs{From: "reviewer", To: sidecar.AgentNameMe, Body: body})
		if err != nil {
			world.FailProgress(t, "the other device's watched message", err, nil)
		}
		for {
			reply := readWatch(cursor)
			if reply.Gap || reply.Withheld != 0 {
				t.Fatalf("the watch skipped or withheld a trusted message: %+v", reply)
			}
			if len(reply.Messages) == 0 {
				cursor = reply.Cursor
				continue
			}
			if len(reply.Messages) != 1 || reply.Cursor == cursor {
				t.Fatalf("the watch returned %d messages from cursor %s to %s", len(reply.Messages), cursor, reply.Cursor)
			}
			message := reply.Messages[0]
			if message.Message.IdHex != sent.Message.Id.String() || message.Message.Body != body ||
				message.Message.Trust != sidecar.AgentMessageTrustMemberRun || message.Notification == nil ||
				message.Notification.Sender != "reviewer" || !message.Notification.ToPerson {
				t.Fatalf("the watch delivered message %+v and notification %+v", message.Message, message.Notification)
			}
			return reply.Cursor
		}
	}
	// WatchPerson detaches from the call context. Let the final watch close before the world's stores are released.
	defer clock.idle.Advance(idle)
	if leases := readLeases(); len(leases) != 0 {
		t.Fatalf("the owner's inbox holds %d leases before the daemon watch starts", len(leases))
	}
	first := readWatch("")
	if first.Cursor == "" || len(first.Messages) != 0 {
		t.Fatalf("the initial watch cursor was %+v", first)
	}
	initialLeases := waitForLeases(1)
	checkLease(initialLeases, nil)
	initialLease := initialLeases[0]
	seen := readMessage(first.Cursor, "The result is ready.")
	clock.idle.Advance(idle - time.Nanosecond)
	if before := readWatch(""); before.Cursor != seen || len(before.Messages) != 0 {
		t.Fatalf("the watch closed before its idle deadline: %+v, prior cursor %s", before, seen)
	}
	checkLease(readLeases(), initialLease)
	// The preceding read was a new caller, so it starts a new idle interval. At that interval's deadline the next
	// read opens a new watch with a cursor of its own. Its next notification is only the new message, using persisted
	// marks.
	clock.idle.Advance(idle)
	waitForLeases(0)
	after := readWatch("")
	if after.Cursor == "" || after.Cursor == seen || len(after.Messages) != 0 {
		t.Fatalf("the watch did not reopen after the idle deadline: %+v, prior cursor %s", after, seen)
	}
	checkLease(waitForLeases(1), initialLease)
	// An app that slept past the deadline holds the closed watch's cursor: it is told at once to read its views again.
	if stale := readWatch(seen); !stale.Gap || !stale.Changed || len(stale.Messages) != 0 {
		t.Fatalf("the closed watch's cursor %s reads as the new watch's: %+v", seen, stale)
	}
	readMessage(after.Cursor, "The result has been checked.")
	clock.idle.Advance(idle)
	waitForLeases(0)
}

// The daemon's idle timer can be advanced without advancing EVS or the connectivity timers that let the
// watch receive messages. The nonstandard duration is specific to this device's agents.watch idle period.
type agentsWatchClock struct {
	sidecar.RealClock
	start time.Time
	wait  time.Duration
	idle  *sidecartest.FakeClock
}

func newAgentsWatchClock(wait time.Duration) *agentsWatchClock {
	start := time.Now()
	return &agentsWatchClock{start: start, wait: wait, idle: sidecartest.NewFakeClock(start)}
}

func (self *agentsWatchClock) Now() time.Time {
	return self.RealClock.Now().Add(self.idle.Now().Sub(self.start))
}

func (self *agentsWatchClock) AfterFunc(timeout time.Duration, f func()) func() bool {
	if timeout == self.wait {
		return self.idle.AfterFunc(timeout, f)
	}
	return self.RealClock.AfterFunc(timeout, f)
}

func baselineAgentsWatch(t testing.TB, ctx context.Context, client *sidecar.AgentsClient) {
	t.Helper()
	passed := make(chan error, 1)
	watch, err := client.WatchPerson(ctx, &sidecar.AgentPersonWatchArgs{Passed: func(err error) {
		select {
		case passed <- err:
		default:
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	select {
	case err := <-passed:
		if err != nil {
			t.Fatalf("baseline the person's watch: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("baseline the person's watch: %v", ctx.Err())
	}
}
