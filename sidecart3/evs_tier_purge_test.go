package sidecart3

// The T3 tier's evs block runs its versionless purge on the context the evs world gives it for that (evs_tier.go;
// fault.EvsTierDeps.PurgeContext, QD-1889), so the store history marks the purge's DELETEs as the instance's own work
// and FI-2 does not read them as an answer's, which FS-69's T3 run once did in the seed where the purge deleted
// before a check. The tier is this package's own, on a T2 Net's fakes, so the run needs no store: one instance, evs1,
// whose admin writes p.bin twice versionless at format 2 with the purge on, and the purge deleting the replaced
// version's kind-5 segment once the readers' allowance has passed. The world's devices present its own tokens, since a
// T2 host verifies no token of server's oauth.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server/evshost"
)

func TestEvsTierPurgesAsTheInstancesWork(t *testing.T) {
	net := sidecartest.NewNet(t.Context(), nil)
	t.Cleanup(net.Close)
	tier, removeTier := newEvsTier(nil)
	t.Cleanup(removeTier)
	// the tier's block, with the world's own tokens, which the fakes' Authenticator verifies as server's oauth tokens
	// it would not
	fault.SetEvsTier(net, &fault.EvsTier{NewHost: tier.NewHost})
	settings := fault.DefaultEvsWorldSettings()
	settings.Instances = []string{"evs1"}
	settings.Devices = []*fault.EvsWorldDeviceSettings{
		{Name: "admin", Instances: []string{"evs1"}, Writer: true, Admin: true, Format2: true},
	}
	settings.Format2 = &fault.EvsWorldFormat2Settings{Purge: "on", Drop: "observe"}
	settings.InstanceFormats = map[string]uint32{"evs1": sidecar.EvsRepoFormat2}
	world := fault.NewEvsWorld(net, settings)
	write := func(ordinal int, versioning string) *fault.Step {
		content := fault.EvsWorldContent(fmt.Sprintf("evs tier purge p.bin %d", ordinal), 20*1024)
		return &fault.Step{Actor: "admin", Action: world.WriteVersioning("admin", "p.bin", content, versioning)}
	}
	steps := []*fault.Step{
		{Actor: "admin", Action: world.Setup},
		write(1, sidecar.EvsVersioningOff),
		write(2, ""),
		{Advance: evsservice.DefaultPurgerSettings().Allowance},
		{Actor: "check", Action: func(ctx context.Context, net *sidecartest.Net) error {
			evsHost, ok := net.Process("evs1").(*evshost.Host)
			if !ok {
				return errors.New("evs1 does not run evshost's block")
			}
			purger := evsHost.Purger()
			if purger == nil {
				return fmt.Errorf("the block built no purge: missing %v", evsHost.Missing())
			}
			// the block's own drain has the purge delete what has fallen due
			evsHost.Drain()
			if stats := purger.Stats(); stats.DeletedCount == 0 {
				return fmt.Errorf("the purge deleted nothing: %+v", stats)
			}
			return nil
		}},
	}
	schedule := &fault.Schedule{
		Id:    "evs tier: the purge's work",
		Steps: steps,
		Check: []fault.Invariant{fault.FI(2), world.Outcomes()},
		Tiers: []fault.Tier{fault.TierT2},
	}
	if result := fault.Run(t.Context(), schedule, net); result.Err != nil {
		t.Fatalf("%s", result)
	}
	deletes := 0
	for _, entry := range net.BlobHistory() {
		if entry.Op != sidecartest.BlobHistoryDelete || !strings.HasPrefix(entry.Key, "seg/") {
			continue
		}
		deletes += 1
		if entry.Actor != "evs1" || entry.Work != fault.EvsInstanceWorkPurge {
			t.Fatalf("the purge's DELETE was made as %q: %s", entry.Who(), entry)
		}
	}
	if deletes == 0 {
		t.Fatal("the store history holds no DELETE of a segment")
	}
}
