//go:build sidecar_pending

package model

// BOUNCE-1's part on the server (mail_burned_model.go; DESIGN-THIRD-PASS.md entry 5, part G) on a private database:
// a device's signed labels each answer the null MX through the edge's own answer path, whatever * answers, with every
// device off; a repeat, mail turned off and on, and a replying burner's selector going leave it as it is; the labels
// count against no quota and leave no event; the caller, the statement and the shape are checked; and the pace holds.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// §8's answer for the test's devices: every one but refused.
type testMailBurnedGate struct {
	refused server.Id
	err     error
}

func (self *testMailBurnedGate) MayBurnMailAddress(ctx context.Context, networkId server.Id, sidecarId server.Id, now time.Time) (bool, error) {
	return sidecarId != self.refused, self.err
}

// The device's statement that the network's labels are burned.
func (self *testDnsReceiver) burned(t testing.TB, networkId server.Id, labels ...string) []byte {
	t.Helper()
	statement, err := sidecar.SignMailBurned(sidecar.Id(networkId), sidecar.Id(self.sidecarId), labels, func(purpose string, signedType bridge.SignedType, body []byte) (*bridge.Signed, error) {
		return &bridge.Signed{
			Body:      body,
			SignerId:  self.sidecarId.Bytes(),
			Signature: self.identityKey.Sign(purpose, signedType, body),
			Type:      uint32(signedType),
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return statement
}

func testMailBurnedRefusal(t testing.TB, err error) *MailBurnedError {
	t.Helper()
	var refusal *MailBurnedError
	if !errors.As(err, &refusal) {
		t.Fatalf("no refusal: %v", err)
	}
	return refusal
}

// A burned label bounces from the write on, by DNS alone, and for good. The live labels beside it receive as before.
func TestMailBurnedLabelAnswersTheNullMxForGood(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		device := newTestDnsReceiver(t, ctx, world.networkId)
		gate := &testMailBurnedGate{}
		settings := DefaultMailBurnedSettings()
		if _, err := EnableMail(ctx, world.networkId, world.root); err != nil {
			t.Fatal(err)
		}
		if _, err := testDkimWrite(ctx, DnsPutBurnerSelectorInTx, &DnsDkimSelector{
			Root: world.root, NetworkId: world.networkId, Selector: "s1", BurnerLabel: "maple-1234", Value: testDkimValue(64),
		}); err != nil {
			t.Fatal(err)
		}
		healthy := dnsservice.NewHealthySet([]dnsservice.DnsLbInterface{
			{Name: "lb-1", Ipv4: netip.MustParseAddr("192.0.2.1"), Router: true},
		}, []dnsservice.DnsLbInterface{{Name: "lb-1", Ipv4: netip.MustParseAddr("192.0.2.1"), Router: true}})
		answers := func(label string, want string) {
			t.Helper()
			view, _ := world.view(t, ctx)
			requireDnsViewAnswer(t, view, healthy, label+"."+world.apex, dns.TypeMX, dns.RcodeSuccess, want)
		}
		live := "10 mx." + world.apex
		answers("maple-1234", live)
		answers("otter-4821", live)

		events := len(GetNetworkAdminEvents(ctx, world.networkId, 0, 0))
		before := world.serial(t, ctx)
		caller := &MailBurnedCaller{NetworkId: world.networkId, SidecarId: device.sidecarId}
		statement := device.burned(t, world.networkId, "otter-4821", "maple-1234")
		result, err := PublishMailBurned(ctx, caller, statement, gate, world.root, server.NowUtc(), settings)
		if err != nil || !slices.Equal(result.Published, []string{"maple-1234", "otter-4821"}) {
			t.Fatalf("published %+v: %v", result, err)
		}
		if after := world.serial(t, ctx); after != before+1 {
			t.Errorf("the call took %d writes", after-before)
		}
		answers("maple-1234", "0 .")
		answers("otter-4821", "0 .")
		answers("cedar-0042", live)
		row := testDnsSnapshotRows(t, ctx, world.root)[dnsservice.DnsRecordKey{Owner: "otter-4821." + world.apex, Type: dns.TypeMX}]
		if row.Kind != dnsservice.DnsRecordKindSystem || row.Ttl != dnsZoneTtl().Mx || row.Validate(world.root) != nil {
			t.Errorf("the row %+v", row)
		}
		if count := DnsEntryCount(ctx, world.networkId); count != 0 {
			t.Errorf("the labels count %d entries", count)
		}
		if count := len(GetNetworkAdminEvents(ctx, world.networkId, 0, 0)); count != events {
			t.Errorf("%d events tell who burned", count-events)
		}

		// again, from another of the network's devices: the same answer, and no write
		other := newTestDnsReceiver(t, ctx, world.networkId)
		before = world.serial(t, ctx)
		result, err = PublishMailBurned(ctx, &MailBurnedCaller{NetworkId: world.networkId, SidecarId: other.sidecarId},
			other.burned(t, world.networkId, "otter-4821"), gate, world.root, server.NowUtc(), settings)
		if err != nil || !slices.Equal(result.Published, []string{"otter-4821"}) || world.serial(t, ctx) != before {
			t.Fatalf("a repeat answered %+v: %v", result, err)
		}

		// the replying burner's selector leaves, and mail goes off and on again
		if _, err := testDkimWrite(ctx, DnsDeleteBurnerSelectorInTx, &DnsDkimSelector{
			Root: world.root, NetworkId: world.networkId, Selector: "s1", BurnerLabel: "maple-1234",
		}); err != nil {
			t.Fatal(err)
		}
		answers("maple-1234", "0 .")
		owner := testMailOwnerSession(t, ctx, world.networkId)
		if disabled, err := DisableMail(owner, world.root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		answers("maple-1234", "0 .")
		if _, err := EnableMailAgain(owner, world.root); err != nil {
			t.Fatal(err)
		}
		answers("maple-1234", "0 .")
		answers("otter-4821", "0 .")
		answers("cedar-0042", live)

		// the network can't take it back through the record API
		if _, err := world.write(ctx, &sidecar.DnsRecordsRequest{Deletes: []sidecar.DnsRecordDelete{{Name: "otter-4821." + world.apex, Type: "MX"}}}); err == nil {
			t.Error("a user deleted a burned label's record")
		}
		answers("otter-4821", "0 .")
	})
}

// Who may, and what of: a device §8 refuses, one of no network, another's statement or another network's, a statement no
// one signed, and a check that doesn't answer write nothing. A network with no zone has no address to delete.
func TestMailBurnedRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		device, agent := newTestDnsReceiver(t, ctx, world.networkId), newTestDnsReceiver(t, ctx, world.networkId)
		stranger := newTestDnsReceiver(t, ctx, server.NewId())
		gate := &testMailBurnedGate{refused: agent.sidecarId}
		now, settings := server.NowUtc(), DefaultMailBurnedSettings()
		before := world.serial(t, ctx)
		statement := device.burned(t, world.networkId, "otter-4821")
		for _, c := range []struct {
			name      string
			sidecarId server.Id
			statement []byte
			status    int
			code      string
		}{
			{"a device that may not", agent.sidecarId, agent.burned(t, world.networkId, "otter-4821"), http.StatusForbidden, MailBurnedCodeRefused},
			{"a device of another network", stranger.sidecarId, stranger.burned(t, world.networkId, "otter-4821"), http.StatusForbidden, MailBurnedCodeNoSidecar},
			{"another device's statement", newTestDnsReceiver(t, ctx, world.networkId).sidecarId, statement, http.StatusBadRequest, MailBurnedCodeStatement},
			{"a statement for another network", device.sidecarId, device.burned(t, server.NewId(), "otter-4821"), http.StatusBadRequest, MailBurnedCodeStatement},
			{"a statement cut short", device.sidecarId, statement[:len(statement)-8], http.StatusBadRequest, MailBurnedCodeStatement},
			{"no statement", device.sidecarId, nil, http.StatusBadRequest, MailBurnedCodeStatement},
		} {
			caller := &MailBurnedCaller{NetworkId: world.networkId, SidecarId: c.sidecarId}
			_, err := PublishMailBurned(ctx, caller, c.statement, gate, world.root, now, settings)
			if refusal := testMailBurnedRefusal(t, err); refusal.Status != c.status || refusal.Code != c.code || strings.Contains(refusal.Message, "otter") {
				t.Errorf("%s: %+v", c.name, refusal)
			}
		}
		caller := &MailBurnedCaller{NetworkId: world.networkId, SidecarId: device.sidecarId}
		if _, err := PublishMailBurned(ctx, caller, statement, &testMailBurnedGate{err: errors.New("not loaded")}, world.root, now, settings); !errors.Is(err, ErrMailBurnedUnavailable) {
			t.Errorf("a check that did not answer: %v", err)
		}
		if _, err := PublishMailBurned(ctx, caller, statement, nil, world.root, now, settings); !errors.Is(err, ErrMailBurnedUnavailable) {
			t.Errorf("no check installed: %v", err)
		}
		if after := world.serial(t, ctx); after != before {
			t.Errorf("the refusals wrote %d times", after-before)
		}
		homeless := server.NewId()
		homelessDevice := newTestDnsReceiver(t, ctx, homeless)
		_, err := PublishMailBurned(ctx, &MailBurnedCaller{NetworkId: homeless, SidecarId: homelessDevice.sidecarId}, homelessDevice.burned(t, homeless, "otter-4821"), gate, world.root, now, settings)
		if refusal := testMailBurnedRefusal(t, err); refusal.Code != MailBurnedCodeStatement {
			t.Errorf("a network with no zone: %+v", refusal)
		}
		if label := GetNetworkLabel(ctx, homeless, world.root); label != "" {
			t.Error("the refusal gave the network a label")
		}

		// a suspended zone takes no write, and the device's next call publishes once it is restored
		if err := SuspendZone(ctx, world.networkId, "case", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := PublishMailBurned(ctx, caller, statement, gate, world.root, now, settings); !IsDnsZoneWaiting(err) {
			t.Errorf("a suspended zone: %v", err)
		}
		if err := Restore(ctx, world.networkId, ""); err != nil {
			t.Fatal(err)
		}
		if result, err := PublishMailBurned(ctx, caller, statement, gate, world.root, now, settings); err != nil || len(result.Published) != 1 {
			t.Errorf("a restored zone answered %+v: %v", result, err)
		}
	})
}

// The pace: as many new labels as there is room for, then 429 with how long until the oldest leaves the window, while a
// label already published is answered whatever the room; and the bound on what one zone holds. The rows take the
// database's time, a moment after now, so the moments compared stand minutes apart.
func TestMailBurnedPace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		device := newTestDnsReceiver(t, ctx, world.networkId)
		settings := &MailBurnedSettings{LabelsPerWindowMaxCount: 3, LabelsWindow: time.Hour, LabelsMaxCount: 5}
		now := server.NowUtc()
		publish := func(at time.Time, labels ...string) ([]string, error) {
			result, err := PublishMailBurned(ctx, &MailBurnedCaller{NetworkId: world.networkId, SidecarId: device.sidecarId},
				device.burned(t, world.networkId, labels...), &testMailBurnedGate{}, world.root, at, settings)
			if err != nil {
				return nil, err
			}
			return result.Published, nil
		}
		label := func(index int) string { return fmt.Sprintf("otter-%04d", index) }
		if published, err := publish(now, label(1), label(2)); err != nil || len(published) != 2 {
			t.Fatalf("%v: %v", published, err)
		}
		if published, err := publish(now.Add(10*time.Minute), label(2), label(3), label(4)); err != nil || !slices.Equal(published, []string{label(2), label(3)}) {
			t.Fatalf("past the room %v: %v", published, err)
		}
		_, err := publish(now.Add(20*time.Minute), label(4))
		refusal := testMailBurnedRefusal(t, err)
		if refusal.Status != http.StatusTooManyRequests || refusal.Code != MailBurnedCodePace || refusal.RetryAfter < 35*time.Minute || 45*time.Minute < refusal.RetryAfter {
			t.Fatalf("the pace %+v", refusal)
		}
		if published, err := publish(now.Add(20*time.Minute), label(1)); err != nil || len(published) != 1 {
			t.Fatalf("a published label within the pace %v: %v", published, err)
		}
		if published, err := publish(now.Add(time.Hour+10*time.Minute), label(4), label(5), label(6)); err != nil || !slices.Equal(published, []string{label(4), label(5)}) {
			t.Fatalf("an hour later %v: %v", published, err)
		}
		if _, err := publish(now.Add(3*time.Hour), label(6)); testMailBurnedRefusal(t, err).Code != MailBurnedCodeFull {
			t.Fatalf("a full zone: %v", err)
		}
	})
}
