//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What `ur tun` says when a person turns default egress off and the network requires it, and on a computer that can make
// no tun once it no longer does.
const (
	net7Lock  = "the network requires its devices to keep default egress on"
	net7NoTun = "/dev/net/tun"
)

var net7ExitLine = regexp.MustCompile(`exposed    this host as an exit, rule ([0-9a-f]+)`)

// NET-7's people: Ana, whose Team it is and whose exit server its members leave through, and Dana with her laptop.
type net7Home struct {
	team   *userNetTeam
	dana   *userNetPerson
	exit   *userVariantNative
	laptop *userVariantNative
	rule   string
}

func newNet7Home(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose) *net7Home {
	t.Helper()
	acme := newUserNetTeam(ctx, t, world, closing, "acme")
	ana := acme.owner(ctx, t, "ana")
	dana := acme.join(ctx, t, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	self := &net7Home{team: acme, dana: dana, exit: ana.computer(ctx, t, "exit"), laptop: dana.computer(ctx, t, userVariantLaptop)}
	acme.nameDevices(ctx, t, self.exit, self.laptop)
	acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{
		`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`,
		fmt.Sprintf(`{ "src": ["autogroup:member"], "dst": ["autogroup:internet"], "via": ["sidecar:%s"], "allow": ["route"] }`, self.exit.Binding.SidecarId),
	}), self.exit, self.laptop)
	for _, native := range []*userVariantNative{self.exit, self.laptop} {
		self.awaitListing(ctx, t, native, "(enforcing_doc)", "  block      100.")
	}
	// The Team's policy names the exit, so Ana's server becomes one by her command alone.
	words, err := self.exit.run(ctx, "bridge", "expose", "0.0.0.0/0")
	exposed := net7ExitLine.FindStringSubmatch(words)
	if err != nil || exposed == nil || strings.Contains(words, "approval pending") {
		t.Fatalf("make Ana's server an exit: %v %q\n%s", err, words, self.exit.recentLogs())
	}
	self.rule = exposed[1]
	self.awaitListing(ctx, t, self.laptop, self.rule)
	return self
}

// Waits until `ur bridge` on native says every part, for a step's time and not the case's.
func (self *net7Home) awaitListing(ctx context.Context, t testing.TB, native *userVariantNative, parts ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.team.settings.StepTimeout)
	defer cancel()
	awaitUserNetListing(ctx, t, native, parts)
}

// Dana sets her laptop's egress on its terminal and approves it on her phone, whose card says what changes.
func (self *net7Home) setEgress(ctx context.Context, t testing.TB, spec string, required bool, reads ...string) string {
	t.Helper()
	arguments, question := []string{"bridge", "egress", spec}, fmt.Sprintf("Set this device's default route to %s? [y/N] ", spec)
	if required {
		arguments = append(arguments, "--require-default-egress")
		question = fmt.Sprintf("Set this device's default route to %s, and require its devices to keep default egress on? [y/N] ", spec)
	}
	terminal := self.laptop.Terminal(ctx, t, arguments...)
	terminal.Await(question)
	terminal.Answer("yes")
	awaitUserNetPending(t, terminal)
	self.dana.approve(ctx, t, "phone", self.dana.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "egress_change", Reads: append(
		reads, "asked by sidecar "+self.laptop.Binding.SidecarId.String())})
	return terminal.Finish()
}

// `ur tun` turning default egress off while the network requires it, which it refuses before it looks for a tun.
func (self *net7Home) requireLocked(ctx context.Context, t testing.TB, when string) string {
	t.Helper()
	words, err := self.laptop.run(ctx, "tun", "--default-egress=off")
	if err == nil || !strings.Contains(words, net7Lock) || strings.Contains(words, net7NoTun) {
		t.Fatalf("%s ur tun --default-egress=off answers %v %q\n%s", when, err, words, self.laptop.recentLogs())
	}
	return words
}

// NET-7, stack leg: Ana's server becomes the Team's exit, and Dana's laptop leaves through it and must. Her laptop holds
// that requirement whatever becomes of the exit or its own network, until she lifts it. What crosses the exit, and what
// is refused when it is gone, is TestE2eUserNet7Traffic's.
func TestE2eUserNet7(t *testing.T) {
	run := newUserVariantRun(t, "NET-7", userVariantHosted)
	closing := newCaseClose(t, "NET-7", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-7"))
		defer cancel()
		home := newNet7Home(ctx, t, world, closing)
		laptop := home.laptop

		// Only a person at a terminal changes how a device leaves: an agent's shell has none.
		if words, err := laptop.run(ctx, "bridge", "egress", "exit", "--require-default-egress"); err == nil || strings.Contains(words, "approval pending") {
			t.Fatalf("a shell with no person set the egress: %v %q", err, words)
		}
		home.awaitListing(ctx, t, laptop, "  egress     auto")

		// 1. Dana turns it on through the exit. The services lose one call of her laptop's.
		var fault *userVariantFaultRun
		if run.Chaos {
			disturbed := userVariantFault{Device: laptop.Name, Method: "POST", Count: 1}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		exitId := home.exit.Binding.SidecarId
		words := home.setEgress(ctx, t, "exit", true, "sidecar:"+hex.EncodeToString(exitId.Bytes()), "and require its devices to keep default egress on")
		if !strings.Contains(words, "egress     exit") || !strings.Contains(words, "required   default egress stays on for the subject's devices") {
			t.Fatalf("the laptop's egress: %q", words)
		}
		closing.Screens().Showed("laptop", "egress", words)
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the laptop's met the fault")
			}
			run.AddFaults(acted)
		}
		home.awaitListing(ctx, t, laptop, "  egress     exits")
		closing.Screens().Showed("laptop", "tun", home.requireLocked(ctx, t, "with the exit up"))

		// The exit stops and returns, and the laptop changes networks. The lock is the network's word, not the exit's.
		home.exit.Stop()
		home.requireLocked(ctx, t, "with the exit down")
		home.exit.Start(ctx, t)
		home.awaitListing(ctx, t, home.exit, home.rule)
		world.Ingress.SetOffline(laptop.Name, true)
		home.requireLocked(ctx, t, "with the laptop off its network")
		world.Ingress.SetOffline(laptop.Name, false)
		home.requireLocked(ctx, t, "with the laptop on another network")
		home.awaitListing(ctx, t, laptop, "  egress     exits", home.rule)

		// Dana lifts it, by the same two acts, and `ur tun` takes her choice again.
		words = home.setEgress(ctx, t, "auto", false, "reach the internet through public egress again")
		if !strings.Contains(words, "egress     auto") || strings.Contains(words, "required") {
			t.Fatalf("the laptop's egress: %q", words)
		}
		home.awaitListing(ctx, t, laptop, "  egress     auto")
		words, err := laptop.run(ctx, "tun", "--default-egress=off")
		if strings.Contains(words, net7Lock) || err != nil && !strings.Contains(words, net7NoTun) {
			t.Fatalf("once the requirement is lifted ur tun --default-egress=off answers %v %q", err, words)
		}

		closing.expect(home.team.expected("bridge_route by exit", "bridge_egress by laptop", "bridge_egress by laptop"))
		closing.finish(ctx, t)
	})
	run.Complete()
}

// The one line `ur tun` shows a person whose network holds default egress on.
const net7LockLine = "  required   default egress stays on: network "

// NET-7 on a computer that can make a tun: `ur tun` shows the lock and keeps default egress on, and with the host's
// reverse path filter strict it says how to loosen it and takes nothing (owner decision 479).
func TestE2eUserNet7Tun(t *testing.T) {
	const missing = "NET-7's `ur tun` leg needs container/entry.sh to make /dev/net/tun and to leave the worker CAP_NET_ADMIN and a writable rp_filter: "
	tun, err := os.OpenFile(net7NoTun, os.O_RDWR, 0)
	if err != nil {
		t.Skip(missing + err.Error())
	}
	tun.Close()
	strictPath := filepath.Join("/proc/sys/net/ipv4/conf", "all", "rp_filter")
	filter, err := os.ReadFile(strictPath)
	if err != nil {
		t.Skip(missing + err.Error())
	}
	if err := os.WriteFile(strictPath, filter, 0o644); err != nil {
		t.Skip(missing + err.Error())
	}
	run := newUserVariantRun(t, "NET-7", userVariantHosted)
	closing := newCaseClose(t, "NET-7", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-7"))
		defer cancel()
		home := newNet7Home(ctx, t, world, closing)
		home.setEgress(ctx, t, "exit", true, "and require its devices to keep default egress on")
		home.awaitListing(ctx, t, home.laptop, "  egress     exits")
		if words, err := home.laptop.run(ctx, "tun"); err != nil || !strings.Contains(words, net7LockLine) {
			t.Fatalf("ur tun: %v %q\n%s", err, words, home.laptop.recentLogs())
		}
		home.requireLocked(ctx, t, "with a tun up")
		if words, err := home.laptop.run(ctx, "tun", "down"); err != nil {
			t.Fatalf("ur tun down: %v %q", err, words)
		}

		// Also: the host filters strictly by the way back.
		if err := os.WriteFile(strictPath, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.WriteFile(strictPath, filter, 0o644)
		if words, _ := home.laptop.run(ctx, "tun"); !strings.Contains(words, "rp_filter") {
			t.Fatalf("under a strict reverse path filter ur tun says %q", words)
		}
		closing.expect(home.team.expected("bridge_route by exit", "bridge_egress by laptop"))
		closing.finish(ctx, t)
	})
	run.Complete()
}
