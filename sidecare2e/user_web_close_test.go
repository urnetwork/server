//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The shared close (INTEGRATION.md 10.3) of the cases in user_web1_world_test.go's world: what each step says of the
// publishes it made and the pages a visitor saw, and at the end the network's devices, its signed log and who paid for
// the bytes the edge carried.

package sidecare2e

import (
	"context"
	"maps"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// A close with what its case has said so far. The case is one goroutine, and only it says anything.
type userWebClose struct {
	*caseClose
	// Dana's devices beyond the laptop, the phone and the first, by sidecar id
	deviceNames map[sidecar.Id]string
	// what her network's log says of its opening, after a store's indexer_set, and then of each step, in order
	statements []string
	// the visitors' own networks, and what each is to pay the edge once the case has settled; nil where Dana pays all
	visitors []*WorldNetwork
	paid     map[server.Id]int64
}

// Call it on the case's own *testing.T, after its run and before its world.
func newUserWebClose(t *testing.T, run *userVariantRun) *userWebClose {
	t.Helper()
	return &userWebClose{caseClose: newCaseClose(t, run.Case, defaultPebbleCaseCloseSettings(run.Case)), deviceNames: map[sidecar.Id]string{}}
}

// Another device of Dana's own joined her network, which its first device admits.
func (self *userWebClose) joined(world *userWeb1World, native *userVariantNative) {
	self.deviceNames[native.Binding.SidecarId] = native.Name
	first := userStore1Owner
	if world.Nas != nil {
		first = world.Nas.Name
	}
	self.statements = append(self.statements, "sidecar_admit by "+first)
}

// A publish or a change of one that Dana said yes to stands: the device spent her yes in the network's log.
func (self *userWebClose) published(deviceName string) {
	self.statements = append(self.statements, "grant_activate by "+deviceName)
}

// The device's end of a publish revoked its grant.
func (self *userWebClose) withdrew(deviceName string) {
	self.statements = append(self.statements, "grant_revoke by "+deviceName)
}

// The app's page as visitor's browser showed it. The file is no page.
func (self *userWebClose) showedPage(visitor string, app *userWeb1App, body []byte) {
	if string(body) != string(app.page) {
		return
	}
	const view = "Dana's app"
	self.Screens().Showed(visitor, view, string(body))
	self.Screens().Says(visitor, view, app.canary)
}

// The case's last step, while its devices are open.
func (self *userWebClose) finish(ctx context.Context, t testing.TB, world *userWeb1World) {
	t.Helper()
	phone := world.Phone.app.Core()
	dana := &caseNetwork{
		network: world.Network, client: phone.ConfigFollower().Client(), community: world.run.Variant == userVariantStore, reached: true,
		deviceNames: map[sidecar.Id]string{phone.Identity().SidecarId: "phone", world.Laptop.Binding.SidecarId: world.Laptop.Name},
		// the least the edge carried for her is what the visitors have by now
		draws: map[string]int64{sidecar.QuotaMeterTls: self.carriedFor(world, world.Network)},
	}
	if world.run.Variant == userVariantHosted {
		// her record's streams are on evs
		dana.draws[sidecar.QuotaMeterEvs] = 1
	}
	maps.Copy(dana.deviceNames, self.deviceNames)
	first := userStore1Owner
	if world.Nas != nil {
		first = world.Nas.Name
		dana.deviceNames[world.Nas.Binding.SidecarId] = first
		dana.statements = append(dana.statements, "indexer_set by "+first)
	} else {
		dana.deviceNames[world.Owner.Sidecar().Identity().SidecarId] = first
		// her Team: the directory of its members, and its other member
		dana.statements = append(dana.statements, "repo_create(directory) by "+first, "member_admit by "+first)
	}
	dana.statements = append(dana.statements, "sidecar_admit by "+first, "sidecar_admit by "+first)
	dana.statements = append(dana.statements, self.statements...)
	networks := []*caseNetwork{dana}
	for _, visitor := range self.visitors {
		owner := visitor.Owner()
		networks = append(networks, &caseNetwork{
			network: visitor.T3Network, client: owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{owner.Sidecar().Identity().SidecarId: visitor.Name + "'s device"},
			unwritten:   "a visitor of Dana's site changes nothing of their own network's",
			// their device keeps its own network's config on evs
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterTls: self.carriedFor(world, visitor.T3Network)},
		})
	}
	self.expect(networks...)
	self.caseClose.finish(ctx, t)
}

// The bytes the edge carried on network's account: as the case settled them, else all of them on Dana's.
func (self *userWebClose) carriedFor(world *userWeb1World, network *sidecart3.T3Network) int64 {
	if self.paid != nil || network != world.Network {
		return self.paid[network.NetworkId]
	}
	byteCount := 0
	for _, wire := range world.edge.all() {
		up, down := wire.both()
		byteCount += len(up) + len(down)
	}
	return int64(byteCount)
}
