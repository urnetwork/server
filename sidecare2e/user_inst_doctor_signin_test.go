//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-24: ur doctor on a laptop whose instance, keys, folder modes, clock and host are each wrong in their own way.

package sidecare2e

import (
	"context"
	"crypto/x509"
	"fmt"
	"io/fs"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The host of the table that Dana's laptop cannot reach.
const userDocLostHost = "dns.store-five.example"

var userDocLoginPrompt = regexp.MustCompile(`If it does not open, open:\n\n  (\S+)\n\nApprove only if the page shows this code:\n\n  (\S+)\n`)

// Waits until the instance's one network is in state, for reason where that is not empty, as ur status shows it.
func (self *userOffComputer) AwaitState(ctx context.Context, t testing.TB, state sidecar.SidecarState, reason sidecar.SidecarStateReason) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if now, why, err := self.networkState(ctx); err != nil {
			return err
		} else if now != string(state) || reason != "" && why != string(reason) {
			return fmt.Errorf("it is %s %s", now, why)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the network is not %s: %v", self.Name, state, err)
	}
}

// The state and the reason the daemon gives of the computer's one network.
func (self *userOffComputer) networkState(ctx context.Context) (string, string, error) {
	var status struct {
		Networks []struct {
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"networks"`
	}
	if err := self.call(ctx, "status", struct{}{}, &status); err != nil {
		return "", "", err
	}
	if len(status.Networks) != 1 {
		return "", "", fmt.Errorf("it is in %d networks", len(status.Networks))
	}
	return status.Networks[0].State, status.Networks[0].Reason, nil
}

// The environment of the person's programs on on behind a proxy that opens the TLS it carries.
func (self *userDocWorld) openedEnv(t testing.TB, on *userOffComputer) []string {
	t.Helper()
	held, err := os.ReadFile(self.Ingress.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	settings, upstream := sidecartest.DefaultInterceptingProxySettings(), self.Ingress.proxyFor(t, on.Name)
	settings.TargetRoots = x509.NewCertPool()
	if !settings.TargetRoots.AppendCertsFromPEM(held) {
		t.Fatal("the world's certificate authority does not read")
	}
	settings.Dial = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return dialUserStart3Tunnel(ctx, upstream, address)
	}
	proxy, err := sidecartest.NewInterceptingProxy(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Close)
	address, err := proxy.Listen()
	if err != nil {
		t.Fatal(err)
	}
	const name = "HTTPS_PROXY="
	env := slices.DeleteFunc(slices.Clone(on.Env), func(value string) bool { return strings.HasPrefix(value, name) })
	return append(env, name+address)
}

// `ur setup` for an instance whose keys are lost: the person agrees to start over, approves the sign-in in the browser
// and answers what is left. Answers the screen.
func (self *userOffComputer) SetUpAgain(ctx context.Context, t testing.TB) string {
	t.Helper()
	terminal := self.OpenAtScreen(ctx, t, self.urCommand("setup")...)
	self.Expect(ctx, t, terminal, "start over as a new device? [y/N] ")
	self.Type(t, terminal, "y")
	return self.approveLogin(ctx, t, terminal)
}

// `ur keychain start-over` for an instance whose keys are lost, with the person's yes to both of its questions. Answers
// the screen.
func (self *userOffComputer) StartOver(ctx context.Context, t testing.TB) string {
	t.Helper()
	return self.At(ctx, t, 0, self.urCommand("keychain", "start-over"), userOffAnswer{"Is there one that can? [y/N] ", "y"}, userOffAnswer{"Start over? [y/N] ", "y"})
}

// Approves in the browser a sign-in that opens its page there, and answers what is left at terminal. Answers the screen.
func (self *userOffComputer) approveLogin(ctx context.Context, t testing.TB, terminal *computer.Terminal) string {
	t.Helper()
	self.Expect(ctx, t, terminal, "Approve only if the page shows this code:\r\n\r\n")
	self.Expect(ctx, t, terminal, "\r\n")
	prompt := userDocLoginPrompt.FindStringSubmatch(terminal.Screen())
	if prompt == nil {
		t.Fatalf("%s: the sign-in shows no page and code: %q", self.Name, terminal.Screen())
	}
	if page := answerInst7Consent(ctx, t, self.World.userVariantWorld, self.Name, prompt[1], self.World.Credential, true); page != prompt[2] {
		t.Fatalf("%s: the page shows the code %q and the terminal %q", self.Name, page, prompt[2])
	}
	return self.finishLogin(ctx, t, terminal)
}

// Dana's laptop has a locked instance, one whose keys are gone, a state folder others may open, a clock three minutes
// fast and a host out of reach. ur doctor names all of it, narrows the modes on her yes and touches nothing else; the
// commands it names bring both instances back, and so does ur setup where the keys are lost once more.
func TestE2eUserInst24(t *testing.T) {
	const credential = "the older app's credential"
	unshown := map[string]string{credential: "ur doctor may not show it, which the case holds"}
	runUserDoc(t, &userDocCase{Name: "INST-24", Host: 124, Variants: []string{"default"}, Unshown: unshown, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		on := world.NewComputer(ctx, t, "laptop", computetest.FakeInstallByScript, &computer.Args{ClockMoves: true})
		work := *on
		work.Instance = "work"
		for _, instance := range []*userOffComputer{on, &work} {
			instance.SignIn(ctx, t)
			world.Admit(ctx, t, instance, on.Name+"'s "+instance.instance()+" instance")
		}
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		// the second instance's keys went with a file, and the daemon starts without them
		networkId := world.Network.NetworkId.String()
		loseKeys := func() *sidecar.SidecarIdentityBinding {
			binding := *work.Binding
			on.Do(ctx, t, 0, "systemctl", "--user", "stop", "ur@work.service")
			on.Do(ctx, t, 0, "rm", work.State()+"/net/"+networkId+"/keychain.wrap")
			on.Do(ctx, t, 0, "systemctl", "--user", "start", "ur@work.service")
			work.AwaitState(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
			return &binding
		}
		first := loseKeys()
		on.Do(ctx, t, 0, "ur", "lock")
		on.AwaitState(ctx, t, sidecar.SidecarStateLocked, "")
		document := on.State() + "/sidecar.json"
		on.Do(ctx, t, 0, "chmod", "0755", on.State())
		on.Do(ctx, t, 0, "chmod", "0644", document)
		// a little over the three minutes, for the time a command takes
		if err := on.SetClockOffset(3*time.Minute + 20*time.Second); err != nil {
			t.Fatal(err)
		}
		world.Ingress.Reach(false, userDocLostHost)

		// 1. Each problem with what fixes it.
		open := []string{on.State() + " is open to others.", document + " is open to others."}
		named := []string{
			"The clock is 3 minutes ahead of the API's time. Check system time settings.",
			"Cannot reach " + userDocLostHost + ". Check the network or proxy.",
			"This instance is locked. Run ur unlock.",
			"This computer lost its keys to a network. Run ur --instance=work keychain recover with your recovery code, or ur --instance=work keychain start-over without it.",
		}
		fails := []string{named[0], named[1], named[2], open[0], open[1], named[3]}
		var screen string
		requireUserOffIdle(t, on, "ur doctor and a no", func() { screen = on.Doctor(ctx, t, 1, userOffAnswer{"Apply these 2 fixes? [y/N] ", "n"}) })
		requireUserDocFails(t, on, screen, fails...)
		if want := []string{"Narrow " + on.State() + " to 0700", "Narrow " + document + " to 0600", ""}; !strings.Contains(screen, "\n"+userDocProposed+"\n"+strings.Join(want, "\n")) {
			t.Errorf("the preview is not the two modes alone:\n%s", screen)
		}

		// 2. Dana's yes narrows the two, and that is all that changes.
		daemons, writes, execs, tree := on.daemons(t), len(on.Writes()), len(on.Execs()), userOffTree(t, on)
		screen = on.Doctor(ctx, t, 1, userOffAnswer{"Apply these 2 fixes? [y/N] ", "y"})
		requireUserDocSays(t, on, screen, "✓ Fixed "+open[0], "✓ Fixed "+open[1])
		for name, want := range map[string]fs.FileMode{on.State(): 0o700, document: 0o600} {
			if info, err := os.Stat(on.Host(name)); err != nil || info.Mode().Perm() != want {
				t.Errorf("%s is %v, want %v: %v", name, info.Mode().Perm(), want, err)
			}
		}
		for _, write := range on.Writes()[writes:] {
			if !daemons[write.Pid] && !userOffUnitAsked(&write) && (write.Kind != "chmod" || write.Path != on.State() && write.Path != document) {
				t.Errorf("ur doctor asked for %s %s", write.Kind, write.Path)
			}
		}
		for _, change := range userOffChanges(tree, userOffTree(t, on)) {
			if change != "changed "+on.State() {
				t.Errorf("ur doctor changed the computer: %s", change)
			}
		}
		if ran := on.UrRan(execs); !slices.Equal(ran, []string{"ur doctor"}) {
			t.Errorf("ur ran as %q, want ur doctor alone", ran)
		}
		on.AwaitState(ctx, t, sidecar.SidecarStateLocked, "")
		work.AwaitState(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 1), named...)

		// 3. The clock and the network are Dana's own to set right, and the commands ur doctor names do the rest: she has no
		// recovery code, so she gives the lost device up, and ur doctor names the sign-in that is left.
		if err := on.SetClockOffset(0); err != nil {
			t.Fatal(err)
		}
		world.Ingress.Reach(true, userDocLostHost)
		on.Unlock(ctx, t)
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if screen = work.StartOver(ctx, t); !strings.Contains(screen, "ur devices revoke "+first.SidecarId.String()+"\n") {
			t.Errorf("ur keychain start-over does not say how to remove the old device:\n%s", screen)
		}
		// the old device's key file is gone from the disk, so nothing could bring it back, and ur doctor doesn't offer it
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 1), "This computer started over in network "+networkId+" and isn't in it yet. Run ur --instance=work login --network="+
			networkId+".")
		work.approveLogin(ctx, t, work.OpenAtScreen(ctx, t, work.urCommand("login", "--network="+networkId)...))
		work.Binding = awaitUserStartSelectionBinding(ctx, t, work.networks, world.Network.NetworkId, work.Name)
		if work.Binding.SidecarId == first.SidecarId {
			t.Error("the instance that started over came back as the same device")
		}
		world.Admit(ctx, t, &work, on.Name+"'s work instance, started over")
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		// Also: the keys are lost once more, and Dana runs ur setup, which starts the instance over in one go.
		lost := loseKeys()
		screen = work.SetUpAgain(ctx, t)
		if !strings.Contains(screen, "This device lost its keys for network ") || !strings.Contains(screen, "ur devices revoke "+lost.SidecarId.String()+"\n") {
			t.Errorf("ur setup does not say what starting over costs, or how to remove the old device:\n%s", screen)
		}
		work.Binding = awaitUserStartSelectionBinding(ctx, t, work.networks, world.Network.NetworkId, work.Name)
		if work.Binding.SidecarId == lost.SidecarId {
			t.Error("the instance whose keys are lost came back as the same device")
		}
		world.Admit(ctx, t, &work, on.Name+"'s work instance, started over by ur setup")
		screen = on.DoctorIdle(ctx, t, 0)
		requireUserDocFails(t, on, screen)
		passes := userDocLines(screen, "✓")
		for _, check := range []string{"Sign-in and keys", "State permissions"} {
			if count := len(slices.DeleteFunc(slices.Clone(passes), func(line string) bool { return line != check })); count != 2 {
				t.Errorf("ur doctor passes %q for %d of the two instances:\n%s", check, count, screen)
			}
		}
		// Dana's phone shows both, and each old device until she revokes it
		if err := s5Wait(ctx, func() error {
			for _, id := range []sidecar.Id{on.Binding.SidecarId, work.Binding.SidecarId, first.SidecarId, lost.SidecarId} {
				if userStart2Device(world.Phone.app, id) == nil {
					return fmt.Errorf("it does not list %s", id)
				}
			}
			return nil
		}); err != nil {
			t.Errorf("Dana's phone: %v", err)
		}
		if state := world.Phone.app.GetState(); state != string(sidecar.SidecarStateOnline) {
			t.Errorf("Dana's phone is %s", state)
		}

		// Also: a proxy opens the TLS to every host, under an authority her laptop does not trust.
		opened := *on
		opened.Env = world.openedEnv(t, on)
		table, err := sidecar.SidecarHostListV1()
		if err != nil {
			t.Fatal(err)
		}
		interceptions := []string{}
		for _, entry := range table.Hosts {
			interceptions = append(interceptions, "The certificate of "+entry.Host+" is not trusted here: something may open the connection. Check the proxy.")
		}
		requireUserDocFails(t, on, opened.DoctorIdle(ctx, t, 1), interceptions...)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		// Also: an older app on the computer keeps a network credential that any program of Dana's could read.
		secret := privacy.Canary(credential)
		const store = "/.local/state/urnetwork/.by/.auth_state"
		if err := on.WriteFile(on.Home()+store, []byte(`{"version":1,"by_jwt":"`+secret+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		const update = "A URnetwork app on this computer keeps your account's sign-in where other programs can read it. Update the app and open it once while online, or remove the app. " +
			"An account that has no way to sign in yet needs one first: add it in the app's account settings."
		screen = on.DoctorIdle(ctx, t, 1)
		requireUserDocFails(t, on, screen, update, update)
		if strings.Contains(screen, secret) {
			t.Error("ur doctor shows the older app's credential")
		}
		// the updated app keeps it no longer
		if err := os.Remove(on.Host(on.Home() + store)); err != nil {
			t.Fatal(err)
		}
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
	}})
}
