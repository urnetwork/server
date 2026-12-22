//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// A device's page leaves through a volunteer's exit that the world's own
// discovery named: the exit looks the name up and dials the site, and the
// device's own stack dials neither.
func TestE2eUserPublicNetCarriesAPage(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		public := newUserPublicNet(t, nil)
		world, space := newUserSdkWorld(t, public.configureWorld)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		public.start(ctx, world)
		defer public.close()
		network, err := world.AddNetwork(ctx, "dana-exit", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		public.awaitPolicy(ctx, network.Owner().Sidecar())
		// the fixture's site also names an IPv6 documentation address, which connect's rule judges non-public
		public.setAnswer("site.example", netip.MustParseAddr("203.0.113.10"))
		page, err := network.Owner().Sidecar().FetchPage(ctx, "https://site.example/corpus/docs.html")
		if err != nil {
			t.Fatalf("fetch through the exit: %v (exits dialed %+v)", err, public.exitDials())
		}
		if page.Status != 200 || strings.TrimSpace(page.Text) == "" {
			t.Fatalf("the page came back as status %d with %d characters", page.Status, len(page.Text))
		}
		if !slices.Contains(public.asked(), "site.example") {
			t.Fatal("no public resolver was asked for the site through the exit")
		}
		dials := public.siteDials()
		if len(dials) == 0 || len(public.web.Requests()) == 0 {
			t.Fatal("the site was not reached through the exit")
		}
		for _, dial := range dials {
			if dial.ExitClientId != sidecar.Id(public.exits[0].clientId) || !dial.Served {
				t.Fatalf("a dial left another way: %+v", dial)
			}
		}
	})
}
