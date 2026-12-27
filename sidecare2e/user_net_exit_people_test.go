//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-7: Dana's laptop leaves for the internet through the exit server of Ana's Team, first as she chooses and then as
// the Team requires.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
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
	ana    *userNetPerson
	dana   *userNetPerson
	exit   *userVariantNative
	laptop *userVariantNative
	rule   string
}

// Makes the Team, with a policy that sends its members' egress through Ana's server, and turns that server into an
// exit. Returns once Dana's laptop lists the exit's rule.
func newNet7Home(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose) *net7Home {
	t.Helper()
	acme := newUserNetTeam(ctx, t, world, closing, "acme")
	ana := acme.owner(ctx, t, "ana")
	dana := acme.join(ctx, t, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	self := &net7Home{team: acme, ana: ana, dana: dana, exit: ana.computer(ctx, t, "exit"), laptop: dana.computer(ctx, t, userVariantLaptop)}
	acme.nameDevices(ctx, t, self.exit, self.laptop)
	acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{
		`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`,
		fmt.Sprintf(`{ "src": ["autogroup:member"], "dst": ["autogroup:internet"], "via": ["sidecar:%s"], "allow": ["route"] }`, self.exit.Binding.SidecarId),
	}), self.exit, self.laptop)
	for _, native := range []*userVariantNative{self.exit, self.laptop} {
		self.awaitListing(ctx, t, native, "(enforcing_doc)", "  block      100.")
	}
	self.showPolicy(ctx, t)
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

// The Owner's desk reads the policy its Team keeps, with what the admin notes in it, which no service may read.
func (self *net7Home) showPolicy(ctx context.Context, t testing.TB) {
	t.Helper()
	follower := self.team.desk().Follower()
	base := follower.Client().State().Base()
	head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
	if err != nil {
		t.Fatalf("read the Team's configuration: %v", err)
	}
	policy, err := head.ReadFile(sidecar.ConfigHeadPolicyPath)
	if err != nil {
		t.Fatalf("read the Team's policy: %v", err)
	}
	showUserNet(self.team.closing, "desk", "policy", string(policy), self.exit.Binding.SidecarId.String())
}

// Waits until `ur bridge` on native says every part, for a step's time and not the case's.
func (self *net7Home) awaitListing(ctx context.Context, t testing.TB, native *userVariantNative, parts ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.team.settings.StepTimeout)
	defer cancel()
	awaitUserNetListing(ctx, t, native, parts)
}

// Dana sets her laptop's egress on its terminal and approves it on her phone, whose card says what changes.
func (self *net7Home) setEgress(ctx context.Context, t testing.TB, spec string, reads ...string) string {
	t.Helper()
	return self.askEgress(ctx, t, self.dana, "dana's phone", self.laptop,
		fmt.Sprintf("Set this device's default route to %s? [y/N] ", spec), []string{"bridge", "egress", spec}, reads).Finish()
}

// Ana, who administers the Team, sets the egress of Dana's laptop from her own server, by its name, and approves it on
// her phone, whose card names the laptop.
func (self *net7Home) setLaptopEgress(ctx context.Context, t testing.TB, spec string, required bool, reads ...string) string {
	t.Helper()
	return self.askLaptopEgress(ctx, t, spec, required, reads...).Finish()
}

// setLaptopEgress up to Ana's yes, for a caller who reads how the command ends.
func (self *net7Home) askLaptopEgress(ctx context.Context, t testing.TB, spec string, required bool, reads ...string) *userVariantTerminal {
	t.Helper()
	arguments := []string{"bridge", "egress", spec, "--device=" + self.laptop.Name}
	question := fmt.Sprintf("Set %s's default route to %s? [y/N] ", self.laptop.Name, spec)
	if required {
		arguments = append(arguments, "--require-default-egress")
		question = fmt.Sprintf("Set %s's default route to %s, and require its devices to keep default egress on? [y/N] ", self.laptop.Name, spec)
	}
	laptopId := self.laptop.Binding.SidecarId
	return self.askEgress(ctx, t, self.ana, "ana's phone", self.exit, question, arguments, append(reads, hex.EncodeToString(laptopId.Bytes())))
}

// person answers what native's terminal asks about the egress and approves the change on their phone.
func (self *net7Home) askEgress(ctx context.Context, t testing.TB, person *userNetPerson, phone string, native *userVariantNative,
	question string, arguments []string, reads []string) *userVariantTerminal {
	t.Helper()
	terminal := native.Terminal(ctx, t, arguments...)
	terminal.Await(question)
	terminal.Answer("yes")
	awaitUserNetPending(t, terminal)
	reads = append(reads, "asked by sidecar "+native.Binding.SidecarId.String())
	person.approve(ctx, t, phone, person.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "egress_change", Reads: reads})
	self.team.closing.Screens().Says(phone, "approval", reads...)
	return terminal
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

// Waits until Dana's laptop has taken Ana's requirement from the network's log.
func (self *net7Home) awaitLocked(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.team.settings.StepTimeout)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		if words, err := self.laptop.run(ctx, "tun", "--default-egress=off"); err == nil || !strings.Contains(words, net7Lock) {
			return fmt.Errorf("ur tun --default-egress=off answers %v %q", err, words)
		}
		return nil
	}); err != nil {
		t.Fatalf("the laptop never took the requirement: %v\n%s", err, self.laptop.recentLogs())
	}
}

// NET-7, stack leg: Ana's server becomes the Team's exit, Dana's laptop leaves through it, and Ana, who administers the
// Team, requires that it does. The laptop holds the requirement whatever becomes of the exit or its own network, until
// Ana lifts it. What crosses the exit, and what is refused when it is gone, is TestE2eUserNet7Traffic's.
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
		if words, err := laptop.run(ctx, "bridge", "egress", "exit"); err == nil || strings.Contains(words, "approval pending") {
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
		words := home.setEgress(ctx, t, "exit", "sidecar:"+hex.EncodeToString(exitId.Bytes()))
		if !strings.Contains(words, "egress     exit") || strings.Contains(words, "required") {
			t.Fatalf("the laptop's egress: %q", words)
		}
		showUserNet(closing, laptop.Name, "egress", words, "egress     exit")
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the laptop's met the fault")
			}
			run.AddFaults(acted)
		}
		home.awaitListing(ctx, t, laptop, "  egress     exits")

		// Ana requires it of Dana's laptop, by its name. From then on it refuses to leave another way.
		if words, err := laptop.run(ctx, "tun", "--default-egress=off"); strings.Contains(words, net7Lock) {
			t.Fatalf("before Ana requires it ur tun --default-egress=off answers %v %q", err, words)
		}
		words = home.setLaptopEgress(ctx, t, "exit", true, "sidecar:"+hex.EncodeToString(exitId.Bytes()), "and require its devices to keep default egress on")
		if !strings.Contains(words, "device     "+laptop.Name) || !strings.Contains(words, "required   default egress stays on for the subject's devices") {
			t.Fatalf("the egress Ana requires: %q", words)
		}
		showUserNet(closing, home.exit.Name, "the laptop's egress", words, "device     "+laptop.Name, "required   default egress stays on")
		home.awaitLocked(ctx, t)
		showUserNet(closing, laptop.Name, "tun", home.requireLocked(ctx, t, "with the exit up"), net7Lock)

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

		// Ana lifts it, by the same two acts, and `ur tun` takes Dana's choice again.
		words = home.setLaptopEgress(ctx, t, "auto", false, "reach the internet through public egress again")
		if !strings.Contains(words, "egress     auto") || strings.Contains(words, "required") {
			t.Fatalf("the laptop's egress: %q", words)
		}
		home.awaitListing(ctx, t, laptop, "  egress     auto")
		words, err := laptop.run(ctx, "tun", "--default-egress=off")
		if strings.Contains(words, net7Lock) || err != nil && !strings.Contains(words, net7NoTun) {
			t.Fatalf("once the requirement is lifted ur tun --default-egress=off answers %v %q", err, words)
		}

		closing.expect(home.team.expected("bridge_route by exit", "bridge_egress by laptop", "bridge_egress by exit", "bridge_egress by exit"))
		closing.finish(ctx, t)
	})
	run.Complete()
}

// The one line `ur tun` shows a person whose network holds default egress on.
const net7LockLine = "  required   default egress stays on: network "

// NET-7 on a computer that can make a tun: `ur tun` shows the lock and keeps default egress on.
func TestE2eUserNet7Tun(t *testing.T) {
	runNet7Tun(t, false, func(ctx context.Context, t testing.TB, home *net7Home) {
		if words, err := home.laptop.run(ctx, "tun"); err != nil || !strings.Contains(words, net7LockLine) {
			t.Fatalf("ur tun: %v %q\n%s", err, words, home.laptop.recentLogs())
		}
		home.requireLocked(ctx, t, "with a tun up")
		if words, err := home.laptop.run(ctx, "tun", "down"); err != nil {
			t.Fatalf("ur tun down: %v %q", err, words)
		}
	})
}

// NET-7's Also: with the host's reverse path filter strict, `ur tun` says how to loosen it and takes nothing (owner
// decision 479). No container may write the filter, so one that starts strict runs it (`e2e run`'s UR_E2E_TUN=strict).
func TestE2eUserNet7TunStrict(t *testing.T) {
	runNet7Tun(t, true, func(ctx context.Context, t testing.TB, home *net7Home) {
		// the laptop reaches the internet by an interface of its own, whose way back the host filters
		const uplink = "net7-uplink"
		ip := func(arguments ...string) string {
			t.Helper()
			output, err := exec.CommandContext(ctx, "ip", arguments...).CombinedOutput()
			if err != nil {
				t.Fatalf("ip %s: %v %s", strings.Join(arguments, " "), err, output)
			}
			return string(output)
		}
		ip("tuntap", "add", "dev", uplink, "mode", "tun")
		defer func() {
			if output, err := exec.Command("ip", "link", "del", uplink).CombinedOutput(); err != nil {
				t.Errorf("ip link del %s: %v %s", uplink, err, output)
			}
		}()
		ip("addr", "add", "192.0.2.10/24", "dev", uplink)
		ip("link", "set", uplink, "up")
		ip("route", "add", "default", "via", "192.0.2.1", "dev", uplink)
		rules := ip("rule", "show")
		words, err := home.laptop.run(ctx, "tun")
		if err != nil || !strings.Contains(words, "exits      held: the reverse path filter is strict (rp_filter 1)") || !strings.Contains(words, uplink) ||
			!strings.Contains(words, "to 2, loose") {
			t.Fatalf("under a strict reverse path filter ur tun says %v %q", err, words)
		}
		showUserNet(home.team.closing, home.laptop.Name, "tun", words, "exits      held", "rp_filter")
		if route := ip("route", "get", "198.51.100.7"); !strings.Contains(route, uplink) {
			t.Errorf("under a strict reverse path filter the internet's route is %q, not the laptop's own", route)
		}
		if after := ip("rule", "show"); after != rules {
			t.Errorf("under a strict reverse path filter ur tun left the policy rules %q, and they were %q", after, rules)
		}
		if words, err := home.laptop.run(ctx, "tun", "down"); err != nil {
			t.Fatalf("ur tun down: %v %q", err, words)
		}
	})
}

// Runs steps on Dana's laptop, whose network requires it to leave by the exit, where the worker can make a tun and the
// host's reverse path filter is strict or not.
func runNet7Tun(t *testing.T, strict bool, steps func(ctx context.Context, t testing.TB, home *net7Home)) {
	t.Helper()
	const missing = "NET-7's `ur tun` leg needs /dev/net/tun and CAP_NET_ADMIN of its worker (container/needs.tsv's tun): "
	tun, err := os.OpenFile(net7NoTun, os.O_RDWR, 0)
	if err != nil {
		t.Skip(missing + err.Error())
	}
	tun.Close()
	filter, err := os.ReadFile(filepath.Join("/proc/sys/net/ipv4/conf", "all", "rp_filter"))
	if err != nil {
		t.Fatal(err)
	}
	if held := strings.TrimSpace(string(filter)) == "1"; held != strict {
		t.Skipf("the host's reverse path filter is %q, and this leg runs where strict is %t", strings.TrimSpace(string(filter)), strict)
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
		// api refuses the statement that the server on which Ana asks for it files, or its answer is lost
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: home.exit.Name, Service: "api", Method: http.MethodPost, PathPrefix: "/network/config/delta"})
		words, err := home.askLaptopEgress(ctx, t, "exit", true, "and require its devices to keep default egress on").End()
		says := []string{"device     " + home.laptop.Name, "required   default egress stays on"}
		if run.Chaos {
			// the command says that its statement is signed and goes again, and the server's daemon files it by itself:
			// nobody asks, approves or runs anything more
			says = []string{"their post goes again"}
		}
		if (err != nil) != run.Chaos {
			t.Fatalf("Ana sets the laptop's egress: %v %q\n%s", err, words, home.exit.recentLogs())
		}
		showUserNet(closing, home.exit.Name, "the laptop's egress", words, says...)
		home.awaitListing(ctx, t, home.laptop, "  egress     exits")
		disturbed()
		steps(ctx, t, home)
		closing.expect(home.team.expected("bridge_route by exit", "bridge_egress by exit"))
		closing.finish(ctx, t)
	})
	run.Complete()
}
