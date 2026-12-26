//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// A private companion, not the stock hosted variant. The existing weak CNAME
// branch does not prove strong CAA or independent splitter readiness.
func TestE2eUserTeam7HostedMailSignInLapse(t *testing.T) {
	runUserTeamDomainLifecycle(t, true, true)
}

// Interrupts the one private TXT question without changing any record value,
// progressing the shipped ownership pass at its usual explicit timestamps.
// The web visitor still uses the original response and exact Pebble leaf.
func checkUserTeamDomainDnsAvailability(t testing.TB, ctx context.Context, stack *dnsCertsStack,
	proof *userTeamDomainProof, claim *userTeamDomainClaim, incumbent *userTeamDomainSite, value string,
) {
	t.Helper()
	name := dns.CanonicalName(model.NetworkDomainChallengeName(claim.domain))
	checkWire := func(rcode int) {
		t.Helper()
		query := new(dns.Msg)
		query.SetQuestion(name, dns.TypeTXT)
		client := &dns.Client{Net: "udp4"}
		answer, _, err := client.ExchangeContext(ctx, query, proof.address)
		if err != nil || answer == nil || !answer.Authoritative || answer.Rcode != rcode {
			t.Fatalf("the local TXT resolver did not answer with %s: %v", dns.RcodeToString[rcode], err)
		}
		if rcode == dns.RcodeServerFailure && len(answer.Answer) != 0 {
			t.Fatal("the unavailable TXT name disclosed an answer")
		}
		if rcode == dns.RcodeSuccess {
			if len(answer.Answer) != 1 {
				t.Fatal("the available TXT name did not return exactly one proof")
			}
			txt, ok := answer.Answer[0].(*dns.TXT)
			if !ok || txt.Hdr.Name != name || !slices.Equal(txt.Txt, []string{value}) {
				t.Fatal("the available TXT name did not return the original proof")
			}
		}
	}
	row := model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
	if row == nil || row.VerifyTime == nil || row.FailTime != nil || row.CheckTime == nil || !row.CheckTime.Equal(claim.checkedAt) {
		t.Fatal("the TXT availability check did not begin with the same healthy verified claim")
	}
	verifiedAt := *row.VerifyTime
	checkWire(dns.RcodeSuccess)
	incumbent.visit(t, ctx, stack)
	settings := model.DefaultNetworkDomainSettings()
	failedAt := claim.checkedAt.Add(settings.RecheckInterval)
	proof.setUnavailable(true)
	defer proof.setUnavailable(false)
	checkWire(dns.RcodeServerFailure)
	failure := model.RecheckNetworkDomains(ctx, failedAt, nil, settings)
	row = model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
	if failure.After != nil || failure.CheckedCount != 1 || failure.FailedCount != 1 || failure.DroppedCount != 0 ||
		row == nil || row.VerifyTime == nil || !row.VerifyTime.Equal(verifiedAt) ||
		row.FailTime == nil || !row.FailTime.Equal(failedAt) || row.CheckTime == nil || !row.CheckTime.Equal(failedAt) {
		t.Fatal("the TXT availability failure did not start one retained-claim failing day")
	}
	incumbent.visit(t, ctx, stack)
	proof.setUnavailable(false)
	checkWire(dns.RcodeSuccess)
	restoredAt := failedAt.Add(settings.RecheckInterval)
	restored := model.RecheckNetworkDomains(ctx, restoredAt, nil, settings)
	row = model.GetNetworkDomain(ctx, claim.team.NetworkId, claim.domain)
	if restored.After != nil || restored.CheckedCount != 1 || restored.FailedCount != 0 || restored.DroppedCount != 0 ||
		row == nil || row.VerifyTime == nil || !row.VerifyTime.Equal(verifiedAt) || row.FailTime != nil ||
		row.CheckTime == nil || !row.CheckTime.Equal(restoredAt) {
		t.Fatal("the restored resolver did not clear the same claim's failing day")
	}
	incumbent.visit(t, ctx, stack)
	claim.checkedAt = restoredAt
	t.Log("The certified app kept serving through one private TXT outage interval with observed SERVFAIL, then the original proof and ownership recovered.")
}

type userTeamDomainAuditCursor struct {
	seq  int64
	hash string
}

// Reads the actual authenticated owner feed, preserving its pre-drop cursor
// and chain hash. The event is deliberately generic and is not app UI proof.
func userTeamDomainAuditSequence(t testing.TB, ctx context.Context, world *World, team *WorldTeam,
	after userTeamDomainAuditCursor, expectDrop bool,
) userTeamDomainAuditCursor {
	t.Helper()
	drops := 0
	readThrough := after
	for {
		path := fmt.Sprintf("/network/admin-events?after=%d&limit=20", readThrough.seq)
		result := userTeamDomainCall[model.GetNetworkAdminEventsResult](t, ctx, world, http.MethodGet, path, team.Owner.Root, nil)
		if len(result.Events) == 0 && result.More {
			t.Fatal("the Owner audit feed returned an empty continuation")
		}
		for _, e := range result.Events {
			if e == nil || e.Seq <= readThrough.seq ||
				(readThrough.seq != 0 && (e.Seq != readThrough.seq+1 || e.PrevSha256 != readThrough.hash)) {
				t.Fatal("the Owner audit feed did not extend its previously verified chain")
			}
			readThrough = userTeamDomainAuditCursor{e.Seq, e.ChainSha256}
			if e.Action == model.AdminEventActionDomainDrop {
				if e.ActorKind != model.AdminEventActorSystem || e.ActorId != nil || e.TargetKind != model.AdminEventTargetDomain ||
					e.TargetId != nil || e.Result != model.AdminEventResultOk || e.EventTime.IsZero() {
					t.Fatal("the Owner audit feed did not report the expected system domain drop")
				}
				drops++
			}
		}
		if err := model.VerifyNetworkAdminEventResults(team.NetworkId, result.Events); err != nil {
			t.Fatalf("the returned admin audit chain did not verify: %v", err)
		}
		if !result.More {
			break
		}
	}
	if expectDrop && drops != 1 || !expectDrop && (drops != 0 || readThrough.seq == 0) {
		t.Fatalf("the Owner audit feed reported %d domain drops before/after drop = %t", drops, expectDrop)
	}
	return readThrough
}

func checkUserTeamDomainLapseConsequences(t testing.TB, ctx context.Context, world *World, claim *userTeamDomainClaim,
	mail *userTeamDomainMailWitness, before userTeamDomainAuditCursor,
) {
	t.Helper()
	if mail == nil || before.seq == 0 {
		t.Fatal("the domain lapse has no positive mail and owner audit witnesses")
	}
	after := userTeamDomainAuditSequence(t, ctx, world, claim.team, before, true)
	if after.seq <= before.seq {
		t.Fatal("the new system drop did not advance the Owner's audit cursor")
	}
	discovery := userTeamDomainCall[controller.NetworkSsoDiscoverResult](t, ctx, world, http.MethodPost,
		"/auth/sso-discover", "", &controller.NetworkSsoDiscoverArgs{
			Email: mail.delivery.To[0], State: base64.RawURLEncoding.EncodeToString([]byte(`{"platform":"android"}`)),
			CodeChallenge: controller.NetworkSsoCodeChallenge(server.NewId().String()),
		})
	if discovery.AuthorizationUrl != "" {
		t.Fatal("the company address still routed to the expired Team's IdP")
	}
	mail.checkLapse(t, ctx, world, claim.domain)
	t.Log("Cleo's new discovery no longer routed to the Team IdP, and the Owner verified one system domain.drop in the authenticated audit feed.")
}
