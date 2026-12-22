//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAR-11 where Sam's NAS holds the store: a Community network whose stock `ur`
// device keeps everything, a phone that reads from it, and a laptop whose own
// process reaches it over a link the case can cut or slow.
package sidecare2e

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The address of this machine where the laptop's process finds every service the
// store is reached through. The case's own devices use the front's.
const userPar11HomeAddress = "127.0.0.2"

// Opens Sam's NAS, laptop and phone, runs PAR-11 on them and checks that no
// service of the network's own holds any of it.
func runUserPar11Home(t *testing.T, qualification *userParQualification) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		home := newUserVariantWorld(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		// the laptop is enrolled and joined by its own app, and then runs apart
		settings.OpenApp = func(t testing.TB, laptop *userSdkPhone) *sdk.Sidecar {
			laptop.settings.HostClass = sdk.SidecarHostClassDesktop
			return openUserSdkApp(t, laptop)
		}
		laptop := home.AddPhone(ctx, t)
		phone := home.Phone.app.Core()
		memberId := home.Network.MemberId()
		repo, err := phone.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true})
		if err != nil {
			t.Fatalf("make Sam's vault on the NAS: %v", err)
		}
		vaultId := repo.RepoId()
		var key *sidecar.EvsRepoKey
		awaitPassiveVaultT3(t, ctx, "the vault's key on the phone", func(context.Context) (bool, error) {
			key = phone.GkmHeldKey(vaultId, 1)
			return key != nil, nil
		})
		core := laptop.app.Core()
		// the vault is newer than the laptop's join, so the policy that names it is still on its way there
		awaitPassiveVaultT3(t, ctx, "the policy that names the vault on the laptop", func(ctx context.Context) (bool, error) {
			_, err := core.EvsClient().Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
			return !errors.Is(err, sidecar.ErrGkmNoRepo), nil
		})
		userBot4AwaitVaultGeneration(ctx, t, core, core.Identity().SidecarId, vaultId, key)

		rig := newUserPar11Rig(ctx, t, home.World, laptop, home.Phone, vaultId)
		// a device looks for a holder it did not find again after half a minute and then a minute (§9.9)
		rig.landing = par15StoreRedial
		relay := newUserPar11Relay(t, home.Ingress.address)
		rig.link, rig.input.Hosts, rig.input.StoreAtHome = relay, map[string]string{}, true
		for host, service := range home.Ingress.services {
			// signing in and the network's policy are no part of the store
			rig.input.Hosts[host] = userPar11HomeAddress
			if service == "api" || service == "auth" {
				rig.input.Hosts[host] = "127.0.0.1"
			}
		}
		rig.checkPrivate = func(t testing.TB, private []string) {
			for _, text := range private {
				privacy.Capture.AddSecret(text, []byte(text))
			}
			privacy.Check(ctx, t)
			held := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...)
			if tip := home.HostedTip(ctx, t); tip != 0 || len(held) != 0 {
				t.Errorf("api holds a log to %d, and the hosted store took %d requests of a network its NAS keeps", tip, len(held))
			}
		}
		qualification.outage = func(t testing.TB) {
			home.Nas.Stop()
			home.Nas.Start(ctx, t)
			home.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		runUserPar11(ctx, t, rig, qualification)
	})
}

// userPar11Relay carries the laptop's connections to the front. Cut, it drops
// those it has and every new one; slowed, it holds each part of what comes back
// for the delay, in order.
type userPar11Relay struct {
	front string

	stateLock sync.Mutex
	conns     map[net.Conn]bool
	cut       bool
	delay     time.Duration
	restored  chan struct{}
	refused   int
	slowed    int
}

func newUserPar11Relay(t testing.TB, front string) *userPar11Relay {
	t.Helper()
	_, port, err := net.SplitHostPort(front)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(userPar11HomeAddress, port))
	if err != nil {
		t.Fatalf("open the laptop's link: %v", err)
	}
	relay := &userPar11Relay{front: front, conns: map[net.Conn]bool{}, restored: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var running sync.WaitGroup
		defer running.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			running.Go(func() { relay.carry(conn) })
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		relay.set(true, 0)
		<-done
	})
	return relay
}

// Takes a connection unless the laptop is cut off.
func (self *userPar11Relay) admit(conns ...net.Conn) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.cut {
		self.refused += 1
		return false
	}
	for _, conn := range conns {
		self.conns[conn] = true
	}
	return true
}

func (self *userPar11Relay) carry(laptop net.Conn) {
	defer laptop.Close()
	front, err := net.Dial("tcp4", self.front)
	if err != nil {
		return
	}
	defer front.Close()
	if !self.admit(laptop, front) {
		return
	}
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.conns, laptop)
		delete(self.conns, front)
	}()
	var sending sync.WaitGroup
	sending.Go(func() {
		io.Copy(front, laptop)
		front.Close()
	})
	self.answer(laptop, front)
	laptop.Close()
	sending.Wait()
}

// userPar11Part is one part of an answer and when it came.
type userPar11Part struct {
	data []byte
	at   time.Time
}

// Carries what comes back, each part held for the delay from when it came, so a
// long answer is late and not slower by the part.
func (self *userPar11Relay) answer(laptop, front net.Conn) {
	parts := make(chan *userPar11Part, 4096)
	go func() {
		defer close(parts)
		for {
			buffer := make([]byte, 16*1024)
			count, err := front.Read(buffer)
			if 0 < count {
				parts <- &userPar11Part{data: buffer[:count], at: time.Now()}
			}
			if err != nil {
				return
			}
		}
	}()
	for part := range parts {
		self.hold(part)
		if _, err := laptop.Write(part.data); err != nil {
			front.Close()
		}
	}
}

func (self *userPar11Relay) hold(part *userPar11Part) {
	self.stateLock.Lock()
	delay, restored := self.delay, self.restored
	if 0 < delay {
		self.slowed += 1
	}
	self.stateLock.Unlock()
	if delay <= 0 {
		return
	}
	timer := time.NewTimer(time.Until(part.at.Add(delay)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-restored:
	}
}

func (self *userPar11Relay) set(cut bool, delay time.Duration) (refused, slowed int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refused, slowed = self.refused, self.slowed
	self.refused, self.slowed, self.cut, self.delay = 0, 0, cut, delay
	close(self.restored)
	self.restored = make(chan struct{})
	if cut {
		for conn := range self.conns {
			conn.Close()
		}
	}
	return refused, slowed
}
