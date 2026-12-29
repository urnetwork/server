//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An enclave's egress as its sponsor's device changes it and its own daemon applies it (DESIGN-COMPUTE §11.8; ENC-1,
// IMP-10, IMP-11, PAR-15; QD-1991), over the world of compute_world_enclaves_test.go: the shipped source's choices on
// the device, the phone's approvals, the signed rows and the sponsor's settings file between them, and in the room the
// daemon's own follower, plan, packet filter and watch of its input. The machine's tun and packet filter are the
// fixture's, which keep what the daemon sets.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The egress side of one room's daemon, as sidecar/cli/cmd_enclave_daemon.go composes it.
type enclaveRoomEgress struct {
	edge     *userEncEdge
	firewall *sidecar.EnclaveHostFirewall
	input    *sidecar.EnclaveInputWatch
}

// The mode the room's packet filter holds now.
func (self *enclaveRoomEgress) mode() (sidecar.EnclaveEgressMode, error) {
	installed, err := self.firewall.Installed()
	if err != nil {
		return "", err
	}
	return installed.Mode, nil
}

// Opens the machine's edge at none and has the room's daemon follow its mode from the join on.
func newEnclaveRoomEgress(ctx context.Context, room *enclaveRoom, enclaveId sidecar.Id, args *sidecar.EnclaveDaemonArgs) (*enclaveRoomEgress, error) {
	running := room.guest.Sidecar()
	self := &enclaveRoomEgress{edge: &userEncEdge{par15RoomEdge: &par15RoomEdge{}}}
	self.firewall = sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: self.edge})
	if err := self.firewall.Install(ctx, &sidecar.EnclaveFirewallPlan{TunInterface: enclaveWorldTun, Mode: sidecar.EnclaveEgressNone}); err != nil {
		return nil, err
	}
	plan, err := sidecar.NewEnclaveEgressPlan(&sidecar.EnclaveEgressPlanArgs{Tun: self.edge, Firewall: self.firewall})
	if err != nil {
		return nil, err
	}
	self.edge.plan, self.input = plan, sidecar.NewEnclaveInputWatch(self.mode)
	args.Input, args.SponsorPeer = self.input, running.EnclaveSponsorPeer
	incarnationId, join := args.Joined.SidecarId, args.JoinNetwork
	read, err := running.EnclaveDaemonSponsorReader(enclaveId, incarnationId)
	if err != nil {
		return nil, err
	}
	args.JoinNetwork = func(joining context.Context) (netip.Addr, error) {
		address, err := join(joining)
		if err != nil {
			return netip.Addr{}, err
		}
		follower := running.ConfigFollower()
		filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
			Sidecar: running, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal,
		})
		if err != nil {
			return netip.Addr{}, err
		}
		// this world's loops run on real time, so the daemon looks again every second
		settings := sidecar.DefaultEnclaveEgressSettings()
		settings.FollowInterval, settings.RetryInterval = time.Second, time.Second
		egress, err := sidecar.NewEnclaveEgressFollower(&sidecar.EnclaveEgressFollowerArgs{
			Settings: settings, EnclaveId: enclaveId, IncarnationId: incarnationId, Specs: filer.EgressSpecs, Plan: plan, Input: self.input,
			File: func(ctx context.Context) (*sidecar.EnclaveSettingsFile, error) {
				settings, err := read(ctx)
				if err != nil {
					return nil, err
				}
				return settings.Enclave, nil
			},
		})
		if err != nil {
			return netip.Addr{}, err
		}
		go egress.Run(ctx)
		return address, nil
	}
	return self, nil
}

// How many requests the person has approved so far.
func (self *enclaveSourceApprover) answered() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.approved)
}

// Dana moves her room off the internet, straight to the provider's own network, and off it again. She opens the
// provider's network once more, stops the room and starts it: the new machine is back at none, as her phone approved it
// before. Then a command runs in it while it has no internet: her device will no longer open the provider's network to
// it, and opens URnetwork's only with a warning she signs; and back to none, which her phone approves anew. Her device
// asks the room itself, and its daemon applies each mode and nothing before it.
func TestComputeEnclaveShippedEgress(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		rooms := make(chan *enclaveRoomEgress, 1)
		world.extension = &enclaveWorldExtension{
			daemon: func(ctx context.Context, room *enclaveRoom, enclaveId sidecar.Id, args *sidecar.EnclaveDaemonArgs) error {
				egress, err := newEnclaveRoomEgress(ctx, room, enclaveId, args)
				if err == nil {
					rooms <- egress
				}
				return err
			},
		}
		world.runPriceJob(ctx)
		laptop := world.addShippedSponsor(ctx, "enclave-egress")
		person := newEnclaveSourceApprover(ctx, laptop)
		defer person.close()
		world.publishRoomImage()
		if err := laptop.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		core := laptop.device.Sidecar()
		par15RegisterSsh(t, ctx, core)
		laptop.installRoomDial()
		laptop.acknowledge(ctx)
		spec := laptop.newSpec("orchid-egress")
		target := laptop.mustLaunch(ctx, spec)
		laptop.openShipped()
		room := <-rooms

		applied := func(want sidecar.EnclaveEgressMode, routed bool, open bool) {
			t.Helper()
			awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the room to apply "+string(want), func(step context.Context) (bool, error) {
				mode, err := room.mode()
				return err == nil && mode == want, step.Err()
			})
			if gotRouted, gotOpen := room.edge.passes(t); gotRouted != routed || gotOpen != open {
				t.Errorf("under %s the machine routes by its overlay %t and lets its host out %t, want %t and %t", want, gotRouted, gotOpen, routed, open)
			}
		}
		applied(sidecar.EnclaveEgressAuto, true, false)

		choices, err := core.EnclaveEgressChoices()
		if err != nil {
			t.Fatalf("the shipped source offers no egress choices: %v", err)
		}
		// the desk's own read may answer from evs's cache, which its last change has not reached yet
		change := func(from sidecar.EnclaveEgressMode, choice sidecar.EnclaveEgressMode, warned string, asks bool) {
			t.Helper()
			var review *sidecar.EnclaveEgressReview
			awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the desk to read %s before %s", from, choice), func(step context.Context) (bool, error) {
				planned, err := choices.Plan(step, target.EnclaveId, string(choice))
				if err != nil {
					return false, err
				}
				review = planned
				return review.Current == from, step.Err()
			})
			if (warned == "") != (review.Warning == "") || !strings.Contains(review.Warning, warned) {
				t.Errorf("the review of %s warns %q, want %q", choice, review.Warning, warned)
			}
			answered := person.answered()
			var pending *sidecar.ApprovalPendingError
			if err := choices.Confirm(ctx, *review, sidecar.SidecarActConfirmed); errors.As(err, &pending) != asks || err != nil && !asks {
				t.Fatalf("change from %s to %s, which asks the phone %t: %v", from, choice, asks, err)
			}
			if !asks {
				return
			}
			awaitPassiveVaultT3(t, ctx, "the phone to answer", func(step context.Context) (bool, error) {
				return answered < person.answered(), step.Err()
			})
			// once the phone has answered, the person's command run again, with a review of its own, spends the answer
			awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the approved change to %s", choice), func(step context.Context) (bool, error) {
				again, err := choices.Plan(step, target.EnclaveId, string(choice))
				if err != nil {
					return false, err
				}
				if err := choices.Confirm(step, *again, sidecar.SidecarActConfirmed); errors.As(err, &pending) {
					return false, step.Err()
				} else if err != nil {
					return false, err
				}
				return true, nil
			})
		}
		if _, err := choices.Plan(ctx, target.EnclaveId, "a-stranger"); !errors.Is(err, sidecar.ErrEnclaveEgressRefused) {
			t.Errorf("an exit no device of the network is: %v", err)
		}

		change(sidecar.EnclaveEgressAuto, sidecar.EnclaveEgressNone, "", true)
		applied(sidecar.EnclaveEgressNone, false, false)
		// nothing ran there meanwhile, and the room says so
		change(sidecar.EnclaveEgressNone, sidecar.EnclaveEgressDirect, "Direct reaches the internet from this computer's own address. The provider can observe connection metadata.", true)
		applied(sidecar.EnclaveEgressDirect, false, true)
		// the network's statement still says none, as the phone approved it: the desk only takes the direct back
		change(sidecar.EnclaveEgressDirect, sidecar.EnclaveEgressNone, "", false)
		applied(sidecar.EnclaveEgressNone, false, false)

		// a direct ends with the machine its approval named: the start is signed at auto, and the statement still says none
		change(sidecar.EnclaveEgressNone, sidecar.EnclaveEgressDirect, "Direct reaches the internet from this computer's own address. The provider can observe connection metadata.", true)
		applied(sidecar.EnclaveEgressDirect, false, true)
		laptop.change(ctx, target, false)
		laptop.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		started := laptop.mustLaunch(ctx, sidecar.EnclaveLaunchSpec{Name: spec.Name, StartId: target.EnclaveId})
		if started.EnclaveId != target.EnclaveId || started.Incarnation != 2 || started.SidecarId == target.SidecarId {
			t.Fatalf("the start gave %+v after %+v", started, target)
		}
		target, room = started, <-rooms
		if review, err := choices.Plan(ctx, target.EnclaveId, string(sidecar.EnclaveEgressDirect)); err != nil || review.Current != sidecar.EnclaveEgressNone {
			t.Fatalf("the started room's review: %+v, %v", review, err)
		}
		applied(sidecar.EnclaveEgressNone, false, false)

		// a command begins in the room, as its container and its SSH server tell its daemon
		room.input.Mark()
		if _, err := choices.Plan(ctx, target.EnclaveId, string(sidecar.EnclaveEgressDirect)); !errors.Is(err, sidecar.ErrEnclaveEgressRefused) ||
			!strings.Contains(err.Error(), "took untrusted input while offline") {
			t.Errorf("the provider's network after an input taken offline: %v", err)
		}
		change(sidecar.EnclaveEgressNone, sidecar.EnclaveEgressAuto, "untrusted input while internet access was off", true)
		applied(sidecar.EnclaveEgressAuto, true, false)
		// auto took the first none's place, so none again is a change of its own, not the first one's outcome
		change(sidecar.EnclaveEgressAuto, sidecar.EnclaveEgressNone, "", true)
		applied(sidecar.EnclaveEgressNone, false, false)
		person.require(t, sidecar.SidecarActionEnclaveCreate, sidecar.SidecarActionEgressChange, sidecar.SidecarActionEnclaveEgressDirect,
			sidecar.SidecarActionEnclaveEgressDirect, sidecar.SidecarActionEnclaveCreate,
			sidecar.SidecarActionEgressChange, sidecar.SidecarActionEgressChange)
		laptop.change(ctx, target, true)
	})
}
