//go:build sidecar_localstack && sidecar_pending

// The sidecar tier (sidecar_tier.go) on the private stores and the local stack's MinIO, with server's schema: a row's
// sidecars enroll through server's api from keys its owner mints there and come Online on server's exchange, from the
// builder that runs the row on T2's FakeApi, and server refuses a key whose lifetime the schedule's clock passed. The
// world under it needs the log's tables, so these run with -tags 'sidecar_localstack sidecar_pending'.

package sidecart3

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// How long the lapsing key lives, which the schedule's clock passes: 10 minutes, inside §7.8's bounds on server.
const tierLapseKeyLifetime = 10 * time.Minute

// A row with sidecars, one builder on both tiers: two sidecars enroll in the Net's default network from one-use keys
// and stand Online in it, each a sidecar of its own; then a key minted for a third lapses as the schedule's clock moves
// past its lifetime, and the third's enrollment with it is refused while the sidecar stays Unenrolled.
func tierSidecarsBuilder(net *sidecartest.Net) *fault.Schedule {
	var lapsingKey string
	var late *sidecartest.TestSidecar
	return &fault.Schedule{
		Id:    "tier-sidecars",
		Tiers: []fault.Tier{fault.TierT2, fault.TierT3},
		Steps: []*fault.Step{
			{Actor: "owner", Action: func(ctx context.Context, net *sidecartest.Net) error {
				networkId := net.DefaultNetworkId()
				a, err := net.AddSidecar("a", nil)
				if err != nil {
					return err
				}
				b, err := net.AddSidecar("b", nil)
				if err != nil {
					return err
				}
				for _, enrolled := range []*sidecartest.TestSidecar{a, b} {
					if enrolled.NetworkId() != networkId {
						return fmt.Errorf("%s enrolled in %s, not the Net's network %s", enrolled.Name, enrolled.NetworkId(), networkId)
					}
					identity := enrolled.Sidecar().Identity()
					if identity == nil || identity.NetworkId != networkId {
						return fmt.Errorf("%s holds identity %+v", enrolled.Name, identity)
					}
					if status := enrolled.Sidecar().Status(); status.State != sidecar.SidecarStateOnline {
						return fmt.Errorf("%s is %s (%s)", enrolled.Name, status.State, status.Reason)
					}
				}
				if a.Sidecar().Identity().SidecarId == b.Sidecar().Identity().SidecarId {
					return errors.New("the two sidecars share a sidecar_id")
				}
				lapsingKey, err = net.NewAuthKey(ctx, &sidecartest.FakeApiAuthKeyArgs{NetworkId: networkId, Timeout: tierLapseKeyLifetime})
				if err != nil {
					return err
				}
				late, err = net.StartSidecar("late", nil)
				if err != nil {
					return err
				}
				return late.AwaitState(ctx, sidecar.SidecarStateUnenrolled)
			}},
			{Actor: "owner", Advance: tierLapseKeyLifetime + time.Minute, Action: func(ctx context.Context, net *sidecartest.Net) error {
				// api's refusal of the key, which real time alone, seconds on, would not have lapsed
				err := late.EnrollWith(ctx, &sidecar.SidecarEnrollCredential{AuthKey: lapsingKey})
				if err == nil {
					return errors.New("a sidecar enrolled with a key whose lifetime the clock passed")
				}
				enrollErr := &sidecar.SidecarEnrollError{}
				if !errors.As(err, &enrollErr) {
					return fmt.Errorf("the lapsed key's enrollment failed with no refusal of api's: %w", err)
				}
				if identity := late.Sidecar().Identity(); identity != nil {
					return fmt.Errorf("the refused sidecar holds identity %+v", identity)
				}
				if status := late.Sidecar().Status(); status.State != sidecar.SidecarStateUnenrolled {
					return fmt.Errorf("the refused sidecar is %s (%s)", status.State, status.Reason)
				}
				return nil
			}},
		},
	}
}

// Q-TEST-1's check on a row with sidecars: it passes on T2's FakeApi and fake platform, and on server's api, exchange
// and stores through the sidecar tier, from one builder, with no client on the fake issuer at T3.
func TestT3SidecarTierRowPassesOnBothTiers(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		divergence := Diverge(t, tierSidecarsBuilder, nil)
		if divergence.Diverged() || divergence.Err() != nil {
			t.Errorf("%v", divergence.Err())
		}
	})
}

// A T3 Net's sidecars are server's: each enrolled as a network client of server's in the Net's network, which the tier
// made in the world bound to the Net, its identity bound there, and Online on server's exchange; none touched the
// FakeApi or the fake platform, and the Net's close ends the world and puts server's auth key clock back.
func TestT3SidecarTierEnrollsThroughServersApi(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		closed := false
		defer func() {
			if !closed {
				net.Close()
			}
		}()
		ctx := t.Context()
		if !net.OnSidecarTier() {
			t.Fatal("a T3 Net runs its sidecars on no tier")
		}
		a, err := net.AddSidecar("a", nil)
		if err != nil {
			t.Fatal(err)
		}
		world := SidecarTierWorld(net)
		if world == nil {
			t.Fatal("the Net's sidecar tier holds no world")
		}
		if world.Net() != net {
			t.Error("the tier's world is on another Net")
		}
		if a.Api != nil || a.Client() != nil {
			t.Error("a tier's sidecar reached the FakeApi or the exchange's fake platform")
		}
		if a.Settings.ApiUrl != world.Api().Settings().ApiOrigin {
			t.Errorf("the sidecar's api is %q", a.Settings.ApiUrl)
		}
		if a.Settings.Clock != net.Clock() {
			t.Error("the sidecar runs on another clock than the Net's")
		}
		identity := a.Sidecar().Identity()
		networkId := server.Id(net.DefaultNetworkId())
		client := model.GetNetworkClient(ctx, server.Id(identity.ClientId))
		if client == nil || client.NetworkId != networkId {
			t.Fatalf("the sidecar's client is not server's in the Net's network: %+v", client)
		}
		binding := model.GetSidecarIdentityByClient(ctx, networkId, server.Id(identity.ClientId))
		if binding == nil || binding.SidecarId != server.Id(identity.SidecarId) {
			t.Fatalf("server binds %+v to the sidecar's client", binding)
		}
		networks := world.Networks()
		if len(networks) != 1 || networks[0].NetworkId != networkId {
			t.Fatalf("the world holds networks %+v", networks)
		}
		if net.UsesPlatformFakes() {
			t.Error("a tier's sidecar ran on the fake issuer")
		}
		if unapplied := net.Unapplied(); len(unapplied) != 0 {
			t.Errorf("the tier left unapplied %v", unapplied)
		}
		// a fake platform's seams are refused on the tier, never faked
		a.SetPlatformReachable(false)
		if unapplied := net.Unapplied(); len(unapplied) != 1 {
			t.Errorf("a platform cut on the tier was kept as %v", unapplied)
		}

		closed = true
		net.Close()
		if SidecarTierWorld(net) != nil {
			t.Error("the Net's close left its tier's world open")
		}
	})
}

// Whether err is api's refusal of a DPoP proof: the exchange's invalid_dpop_proof, or the strict_exp proof gate's
// plain 403 (the sidecar's own reading, api_client.go).
func tierDpopRefusal(err error) bool {
	apiErr := &sidecar.SidecarApiError{}
	return errors.As(err, &apiErr) && (apiErr.Code == "invalid_dpop_proof" || apiErr.Status == 403 && apiErr.Code == "")
}

// A tier sidecar dates its DPoP proofs on the Net's clock, and server judges them there while the tier is open: its
// service token's exchange at api's oauth route is not refused for its proof, and with server's own time put back
// for one exchange, a year and more from the Net's clock, the same exchange is refused for its proof.
func TestT3SidecarTierJudgesProofsOnTheNetsClock(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		ctx := t.Context()
		a, err := net.AddSidecar("a", nil)
		if err != nil {
			t.Fatal(err)
		}
		resource := SidecarTierWorld(net).Api().ServiceOrigin("evs")
		_, err = a.Sidecar().ServiceToken(ctx, resource, nil)
		if tierDpopRefusal(err) {
			t.Fatalf("the exchange refused a proof dated on the Net's clock: %v", err)
		}
		t.Logf("the exchange on the Net's clock answered %v", err)
		restore := session.Testing_SetDpopClock(nil)
		a.Sidecar().ForgetServiceToken(resource, nil)
		_, err = a.Sidecar().ServiceToken(ctx, resource, nil)
		restore()
		if !tierDpopRefusal(err) {
			t.Fatalf("on server's own time a proof dated on the Net's clock was not refused: %v", err)
		}
	})
}
