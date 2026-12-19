package model

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestMailPolicyIdHasSecondPrecisionAndDoesNotRepeat(t *testing.T) {
	now := time.Date(2026, time.December, 19, 23, 59, 59, 250000000, time.UTC)
	first := nextMailPolicyChange(nil, now)
	for _, instant := range []time.Time{now, now.Add(-time.Hour), now.Add(2 * time.Hour)} {
		next := nextMailPolicyChange(&first, instant)
		if !next.After(first) || next.Nanosecond() != 0 || next.Location() != time.UTC || next.Format("20060102150405") == first.Format("20060102150405") {
			t.Fatalf("old %v current %v next %v", first, instant, next)
		}
	}
}

func TestMailPolicyAuthorityAndGrace(t *testing.T) {
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	domain := "shop.example"
	snapshot := &mailDnsSnapshot{networkId: server.NewId(), root: "root.example.", apex: "group.root.example.", policy: &DnsZoneMailPolicy{MtaStsId: "20261219120000"}}
	row := &DnsCustomHostRow{Host: "mta-sts." + domain, Owner: "mta-sts." + snapshot.apex, NetworkId: snapshot.networkId, Root: snapshot.root, CreateTime: now.Add(-time.Hour), ReadyTime: &now, State: sidecar.DnsCustomHostStateActive, CaaMode: sidecar.DnsCustomHostModeWeak}
	binding := &mailPolicyBinding{mx: []string{"mx.group.root.example"}, verified: true}
	var absent *mailDnsSnapshot
	if absent.policyFor(row, nil, binding, now) != nil || (&mailDnsSnapshot{}).policyFor(row, nil, binding, now) != nil {
		t.Fatal("missing source yielded policy")
	}
	normal := snapshot.policyFor(row, nil, binding, now)
	if normal == nil || normal.Id != snapshot.policy.MtaStsId || normal.Departed != 0 || !slices.Equal(normal.Mx, binding.mx) {
		t.Fatalf("normal policy %+v", normal)
	}
	if row.answer().MailPolicy != nil {
		t.Fatal("ordinary host exposed policy")
	}
	for _, edit := range []func(*DnsCustomHostRow){
		func(r *DnsCustomHostRow) { r.Host = "shop.example" },
		func(r *DnsCustomHostRow) { r.Owner = "mta-sts.scope." + snapshot.apex },
		func(r *DnsCustomHostRow) { r.NetworkId = server.NewId() },
		func(r *DnsCustomHostRow) { r.Root = "other.example." },
		func(r *DnsCustomHostRow) { r.State = DnsCustomHostStateWithheld },
		func(r *DnsCustomHostRow) { r.ReadyTime = nil },
		func(r *DnsCustomHostRow) { r.CaaMode = sidecar.DnsCustomHostModeStrong },
	} {
		changed := *row
		edit(&changed)
		if snapshot.policyFor(&changed, nil, binding, now) != nil {
			t.Fatalf("accepted wrong mapping %+v", changed)
		}
	}
	if snapshot.policyFor(row, nil, nil, now) != nil || snapshot.policyFor(row, nil, &mailPolicyBinding{mx: binding.mx}, now) != nil {
		t.Fatal("accepted no original authority")
	}
	approval := &sidecar.DnsCustomHostAddRequest{Mode: row.CaaMode}
	if _, ok := snapshot.approvedPolicy(domain, row.CaaMode, approval, false, nil); ok {
		t.Fatal("inferred disclosure acceptance")
	}
	approval.WeakDisclosureAccepted = true
	if _, ok := snapshot.approvedPolicy(domain, row.CaaMode, approval, false, nil); !ok {
		t.Fatal("explicit weak approval refused")
	}
	departure := &mailPolicyBinding{mx: []string{}, departed: &now}
	day := 24 * time.Hour
	for _, elapsed := range []time.Duration{-time.Millisecond, 0, day - time.Millisecond, day, day + time.Minute} {
		answer := snapshot.policyFor(row, nil, departure, now.Add(elapsed))
		if elapsed >= 0 && elapsed < day {
			if answer == nil || len(answer.Mx) != 0 || answer.Departed != now.UnixMilli() {
				t.Fatalf("withdrawal %+v after %v", answer, elapsed)
			}
		} else if answer != nil {
			t.Fatalf("outside window %+v", answer)
		}
	}
	departure.reassigned = true
	if snapshot.policyFor(row, nil, departure, now) != nil {
		t.Fatal("withdrawal survived a new verification")
	}
	departure.reassigned = false
	departure.mx = binding.mx
	if snapshot.policyFor(row, nil, departure, now) != nil {
		t.Fatal("mixed reply")
	}
	strict := *row
	strict.CaaMode = sidecar.DnsCustomHostModeStrong
	strictMx := []*DnsCustomHostRow{}
	for _, host := range []string{"z.shop.example", "a.shop.example", "z.shop.example", "other.example"} {
		mx := *row
		mx.Host = host
		mx.Owner = "mx." + snapshot.apex
		strictMx = append(strictMx, &mx)
	}
	names, ok := snapshot.approvedPolicy(domain, strict.CaaMode, nil, true, strictMx)
	if !ok || strings.Join(names, ",") != "a.shop.example,z.shop.example" {
		t.Fatalf("strict %+v", names)
	}
	if _, ok := snapshot.approvedPolicy(domain, row.CaaMode, approval, false, strictMx); ok {
		t.Fatal("accepted normal policy for strict MX")
	}
	binding.mx = names
	if snapshot.policyFor(&strict, strictMx, binding, now) != nil {
		t.Fatal("missing strict CAA")
	}
	strict.EffectiveCaaChainOk = true
	if snapshot.policyFor(&strict, strictMx, binding, now) == nil {
		t.Fatal("verified strict host denied")
	}
	strictMx[0].Owner = "mx.scope." + snapshot.apex
	if snapshot.policyFor(&strict, strictMx, binding, now) != nil {
		t.Fatal("included a scoped strict MX")
	}
}
