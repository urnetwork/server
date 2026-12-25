//go:build sidecar_pending

package model

// The names certs' order route builds a network's identifier set from
// (tls_cert_names.go; QD-846): no label and nothing written without allocate,
// the label §12.5 gives with it, and the live aliases alone beside it.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

func TestGetNetworkTlsCertNames(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg2Linked() {
			return
		}
		ctx := context.Background()
		const root = "certs-names.example"
		networkId := server.NewId()

		label, aliases, err := GetNetworkTlsCertNames(ctx, networkId, root, false)
		if err != nil || label != "" || len(aliases) != 0 {
			t.Fatalf("a network with no label: %q, %v, %v", label, aliases, err)
		}
		if GetNetworkLabel(ctx, networkId, root) != "" {
			t.Fatal("a read without allocate gave the network a label")
		}

		label, aliases, err = GetNetworkTlsCertNames(ctx, networkId, root, true)
		if err != nil || label == "" || len(aliases) != 0 {
			t.Fatalf("the first allocating read: %q, %v, %v", label, aliases, err)
		}
		if stored := GetNetworkLabel(ctx, networkId, root); stored != label {
			t.Fatalf("the label read back is %q, want %q", stored, label)
		}

		// a live alias is named; a retiring one, another network's and another root's are not
		hold := func(holdRoot string, name string, holder server.Id, state string) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, $6)`,
					dnsLabelRoot(holdRoot),
					name,
					holder,
					DnsLabelKindAlias,
					state,
					server.NowUtc(),
				))
			})
		}
		suffix := networkId.String()[:8]
		hold(root, "live-"+suffix, networkId, DnsLabelStateLive)
		hold(root, "also-"+suffix, networkId, DnsLabelStateLive)
		hold(root, "gone-"+suffix, networkId, DnsLabelStateRetiring)
		hold(root, "theirs-"+suffix, server.NewId(), DnsLabelStateLive)
		hold("other-"+root, "elsewhere-"+suffix, networkId, DnsLabelStateLive)
		for _, allocate := range []bool{false, true} {
			again, aliases, err := GetNetworkTlsCertNames(ctx, networkId, root+".", allocate)
			if err != nil || again != label {
				t.Fatalf("allocate %t: the label is %q, want %q: %v", allocate, again, label, err)
			}
			if !slices.Equal(aliases, []string{"also-" + suffix, "live-" + suffix}) {
				t.Fatalf("allocate %t: the aliases are %v", allocate, aliases)
			}
		}
	})
}

// An order's draw whose zone write is refused, the root set restoring while the draw ran, leaves no label behind: one
// left without its zone would route nowhere, and every later draw would find it and write none. The next order draws
// the label and its zone together, in the map's serial order.
func TestGetNetworkTlsCertNamesRefusedDrawLeavesNoLabel(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg2Linked() || !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, _ := testDnsLabelNetwork(t, ctx)
		restoringCount := 0
		Testing_DnsWriteBarrier = func(name string, barrierRoot string) {
			if name == DnsWriteBarrierBefore && barrierRoot == root && restoringCount == 0 {
				restoringCount += 1
				if err := SetDnsRestoring(ctx, root, true); err != nil {
					t.Error(err)
				}
			}
		}
		defer func() { Testing_DnsWriteBarrier = nil }()

		if label, _, err := GetNetworkTlsCertNames(ctx, networkId, root, true); !errors.Is(err, dnsservice.ErrDnsRestoring) || label != "" {
			t.Fatalf("a draw under a restore: %q, %v", label, err)
		}
		if restoringCount != 1 {
			t.Fatal("the draw never reached its zone's write")
		}
		if label := GetNetworkLabel(ctx, networkId, root); label != "" {
			t.Fatalf("the refused draw left the label %q with no zone", label)
		}

		Testing_DnsWriteBarrier = nil
		if err := SetDnsRestoring(ctx, root, false); err != nil {
			t.Fatal(err)
		}
		label, _, err := GetNetworkTlsCertNames(ctx, networkId, root, true)
		if err != nil || label == "" {
			t.Fatalf("the draw after the restore: %q, %v", label, err)
		}
		labelMap, err := DnsLabelMapSnapshot(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if entries := testDnsLabelMapEntries(labelMap, networkId); len(entries) != 1 || entries[0].Label != label || entries[0].ChangeSerial == 0 {
			t.Fatalf("the label drawn with its zone reads %+v", entries)
		}
	})
}
