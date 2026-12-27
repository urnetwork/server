//go:build sidecar_pending

package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// A reader whose every draw gives the same label, so two allocations collide.
type repeatingDnsLabelReader struct {
	draw []byte
}

func (self *repeatingDnsLabelReader) Read(p []byte) (int, error) {
	for index := range p {
		p[index] = self.draw[index%len(self.draw)]
	}
	return len(p), nil
}

// Draws one fixed label first, then fresh ones from crypto/rand.
type firstDnsLabelReader struct {
	stateLock sync.Mutex
	first     io.Reader
	rest      io.Reader
}

func (self *firstDnsLabelReader) Read(p []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.first != nil {
		n, err := io.ReadFull(self.first, p)
		self.first = nil
		return n, err
	}
	return self.rest.Read(p)
}

// The bytes NewDnsLabel reads to draw label: each byte indexes its alphabet directly.
func testDnsLabelDrawBytes(t testing.TB, label string) []byte {
	t.Helper()
	draw := []byte{}
	for index, character := range []byte(label) {
		switch {
		case index == 0:
			draw = append(draw, character-'a')
		case 'a' <= character && character <= 'z':
			draw = append(draw, character-'a')
		default:
			draw = append(draw, 26+character-'0')
		}
	}
	got, err := sidecar.NewDnsLabel(bytes.NewReader(append(draw, bytes.Repeat([]byte{0}, 64)...)))
	if err != nil || got != label {
		t.Fatalf("the draw bytes give %q, %v", got, err)
	}
	return draw
}

// Two networks whose first draws collide: the second redraws and gets a label of its own, and a
// network's second need returns its first label.
func TestDnsLabelCollisionRedraws(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "labels-" + server.NewId().String()[28:] + ".example."
		collide := testDnsLabelDrawBytes(t, "kcollided0")
		restore := Testing_SetDnsLabelRandom(&firstDnsLabelReader{first: bytes.NewReader(append(collide, bytes.Repeat([]byte{0}, 64)...)), rest: &repeatingDnsLabelReader{draw: collide}})
		firstNetworkId := server.NewId()
		first, err := EnsureNetworkLabel(ctx, firstNetworkId, root)
		restore()
		if err != nil || first != "kcollided0" {
			t.Fatalf("first %q, %v", first, err)
		}
		// every draw now collides until the reader changes
		restore = Testing_SetDnsLabelRandom(&repeatingDnsLabelReader{draw: collide})
		if _, err := EnsureNetworkLabel(ctx, server.NewId(), root); !errors.Is(err, ErrDnsLabelDrawsSpent) {
			restore()
			t.Fatalf("a run of collisions answered %v", err)
		}
		restore()
		restore = Testing_SetDnsLabelRandom(&firstDnsLabelReader{first: bytes.NewReader(append(collide, bytes.Repeat([]byte{0}, 64)...)), rest: randReader()})
		defer restore()
		second, err := EnsureNetworkLabel(ctx, server.NewId(), root)
		if err != nil || second == first || len(second) != 10 {
			t.Fatalf("second %q, %v", second, err)
		}
		again, err := EnsureNetworkLabel(ctx, firstNetworkId, root)
		if err != nil || again != first {
			t.Fatalf("a second need gave %q, %v", again, err)
		}
	})
}

// A draw the screen refuses is drawn again (owner decision 97).
func TestDnsLabelScreenRedraws(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "screen-" + server.NewId().String()[28:] + ".example."
		refused := map[string]bool{}
		var stateLock sync.Mutex
		restore := SetDnsNameScreen(func(label string) bool {
			stateLock.Lock()
			defer stateLock.Unlock()
			if len(refused) == 0 {
				refused[label] = true
				return false
			}
			return true
		})
		defer restore()
		label, err := EnsureNetworkLabel(ctx, server.NewId(), root)
		if err != nil {
			t.Fatal(err)
		}
		if refused[label] || len(refused) != 1 {
			t.Fatalf("label %q after refusing %v", label, refused)
		}
	})
}

// D-DNS-2's order: label, live alias, retiring alias, and a legacy name only when interactive. A
// tombstone and an ownerless row resolve to nothing.
func TestResolveNetworkLabelOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "resolve-" + server.NewId().String()[28:] + ".example."
		networkId := server.NewId()
		legacyName := "legacy-" + server.NewId().String()[28:]
		Testing_CreateNetwork(ctx, networkId, legacyName, server.NewId())
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		otherNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, row := range []struct {
				label     string
				networkId *server.Id
				kind      string
				state     string
			}{
				{label: "live-alias", networkId: &networkId, kind: DnsLabelKindAlias, state: DnsLabelStateLive},
				{label: "old-alias", networkId: &networkId, kind: DnsLabelKindAlias, state: DnsLabelStateRetiring},
				{label: "gone-alias", networkId: &otherNetworkId, kind: DnsLabelKindAlias, state: DnsLabelStateTombstoned},
				{label: "ownerless", networkId: nil, kind: DnsLabelKindAlias, state: DnsLabelStateRetiring},
			} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, now())
				`, root, row.label, row.networkId, row.kind, row.state))
			}
		})
		cases := []struct {
			text        string
			interactive bool
			kind        sidecar.NetworkLabelKind
		}{
			{text: label, kind: sidecar.NetworkLabelKindLabel},
			{text: label + "." + root, kind: sidecar.NetworkLabelKindLabel},
			{text: "LIVE-ALIAS", kind: sidecar.NetworkLabelKindAlias},
			{text: "old-alias", kind: sidecar.NetworkLabelKindRetiringAlias},
			{text: legacyName, interactive: true, kind: sidecar.NetworkLabelKindLegacyName},
		}
		for _, c := range cases {
			resolvedId, kind, err := ResolveNetworkLabel(ctx, root, c.text, c.interactive)
			if err != nil || resolvedId != networkId || kind != c.kind {
				t.Errorf("%q: %v %s %v", c.text, resolvedId, kind, err)
			}
		}
		for _, c := range []struct {
			text        string
			interactive bool
		}{
			{text: legacyName},
			{text: "gone-alias", interactive: true},
			{text: "ownerless", interactive: true},
			{text: "nothing-here", interactive: true},
		} {
			if _, _, err := ResolveNetworkLabel(ctx, root, c.text, c.interactive); !errors.Is(err, sidecar.ErrNetworkLabelUnknown) {
				t.Errorf("%q resolved: %v", c.text, err)
			}
		}
	})
}

// A tombstoned alias still names the network that held it while that network has its label, and no other state or kind
// of row answers.
func TestTombstonedDnsAliasNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "tombstoned-" + server.NewId().String()[28:] + ".example."
		networkId, goneNetworkId := server.NewId(), server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, row := range []struct {
				label     string
				networkId *server.Id
				kind      string
				state     string
			}{
				{label: "abcdefghij", networkId: &networkId, kind: DnsLabelKindLabel, state: DnsLabelStateLive},
				{label: "past-alias", networkId: &networkId, kind: DnsLabelKindAlias, state: DnsLabelStateTombstoned},
				{label: "live-alias", networkId: &networkId, kind: DnsLabelKindAlias, state: DnsLabelStateLive},
				// a deleted network's names, and one no network claimed after a restore
				{label: "klmnopqrst", networkId: &goneNetworkId, kind: DnsLabelKindLabel, state: DnsLabelStateTombstoned},
				{label: "gone-alias", networkId: &goneNetworkId, kind: DnsLabelKindAlias, state: DnsLabelStateTombstoned},
				{label: "ownerless", networkId: nil, kind: DnsLabelKindAlias, state: DnsLabelStateTombstoned},
			} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, now())
				`, root, row.label, row.networkId, row.kind, row.state))
			}
		})
		for _, text := range []string{"past-alias", "PAST-ALIAS", "past-alias." + root} {
			if holderId, found := TombstonedDnsAliasNetwork(ctx, root, text); !found || holderId != networkId {
				t.Errorf("%q: %s, %t", text, holderId, found)
			}
		}
		for _, text := range []string{"abcdefghij", "live-alias", "klmnopqrst", "gone-alias", "ownerless", "nothing-here"} {
			if holderId, found := TombstonedDnsAliasNetwork(ctx, root, text); found {
				t.Errorf("%q names %s", text, holderId)
			}
		}
	})
}

// A name dns_label holds in any state is held, and an alias cannot take a label's name, nor the
// reverse, live or not.
func TestDnsNameHeldAcrossStates(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "held-" + server.NewId().String()[28:] + ".example."
		networkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for index, state := range []string{DnsLabelStateLive, DnsLabelStateRetiring, DnsLabelStateTombstoned} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, now())
				`, root, "held-"+string(rune('a'+index)), networkId, DnsLabelKindLabel, state))
			}
		})
		server.Tx(ctx, func(tx server.PgTx) {
			for index := range 3 {
				name := "held-" + string(rune('a'+index))
				if !DnsNameHeldInTx(ctx, tx, name) || !(dnsLabelHolder{}).HoldsNameInTx(ctx, tx, name) {
					t.Errorf("%s is not held", name)
				}
				tag := server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, now())
					ON CONFLICT (root, label) DO NOTHING
				`, root, name, server.NewId(), DnsLabelKindAlias, DnsLabelStateLive))
				if tag.RowsAffected() != 0 {
					t.Errorf("an alias took %s", name)
				}
			}
			if DnsNameHeldInTx(ctx, tx, "held-z") {
				t.Error("a name no row holds is held")
			}
		})
	})
}

// Deleting a network withdraws its records in the deletion's commit, through one journal row, and
// tombstones its label without freeing it.
func TestDeletingANetworkWithdrawsItsRecords(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId := server.NewId()
		userId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "withdraw-"+server.NewId().String()[28:], userId)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		written, err := DnsWrite(ctx, &DnsWriteArgs{Root: root, NetworkId: networkId, Upserts: []dnsservice.DnsRecordSet{testDnsTxt("a."+apex, "one"), testDnsTxt("b."+apex, "two")}})
		if err != nil {
			t.Fatal(err)
		}
		// the zone the label was drawn with holds its system set beside the two records
		heldCount := 0
		server.Db(ctx, func(conn server.PgConn) {
			heldCount = len(getDnsZoneRowsInTx(ctx, conn, root, networkId))
		})
		if heldCount <= 2 {
			t.Fatalf("the zone holds %d rows", heldCount)
		}
		if success, _ := RemoveNetwork(ctx, networkId, &userId); !success {
			t.Fatal("the network was not removed")
		}
		rows := testDnsJournal(t, ctx, root, written.Serial)
		if len(rows) != 1 || len(rows[0].Deletes) != heldCount || len(rows[0].Upserts) != 0 {
			t.Fatalf("the withdrawal's journal %+v", rows)
		}
		snapshot, err := OpenDnsSnapshot(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		defer snapshot.Close()
		if set, err := snapshot.Next(); err != io.EOF {
			t.Fatalf("a withdrawn record is still served: %+v %v", set, err)
		}
		if _, _, err := ResolveNetworkLabel(ctx, root, label, true); !errors.Is(err, sidecar.ErrNetworkLabelUnknown) {
			t.Fatalf("a deleted network's label resolves: %v", err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			if !DnsNameHeldInTx(ctx, conn, label) {
				t.Fatal("the deletion freed the label")
			}
		})
	})
}

// A writer that waited on the zone, or that read its list of networks before the deletion, writes nothing into a
// deleted network's zone: nothing would ever withdraw it again, and the name would go on answering for a network that
// is gone. The zone's set, its edge rows, a record and a suspension each leave the root at the withdrawal's serial,
// with no zone row and no record.
func TestADeletedNetworksZoneNeverComesBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, userId := testDnsLabelNetwork(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		if _, err := EnsureNetworkZone(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		if success, _ := RemoveNetwork(ctx, networkId, &userId); !success {
			t.Fatal("the network was not removed")
		}
		withdrawn, err := GetDnsRootState(ctx, root)
		if err != nil {
			t.Fatal(err)
		}

		writes := []struct {
			name  string
			write func() error
		}{
			{name: "the zone's set", write: func() error {
				_, err := EnsureNetworkZone(ctx, networkId, root)
				return err
			}},
			{name: "its edge rows", write: func() error {
				_, err := DnsSyncEdgeRecords(ctx, networkId, root, true, true)
				return err
			}},
			{name: "its mail rows", write: func() error {
				_, err := DnsSetMailRecords(ctx, networkId, root, true)
				return err
			}},
			{name: "a record", write: func() error {
				_, err := DnsWrite(ctx, &DnsWriteArgs{Root: root, NetworkId: networkId, Upserts: []dnsservice.DnsRecordSet{testDnsTxt("late."+apex, "late")}})
				return err
			}},
		}
		for _, write := range writes {
			if err := write.write(); !errors.Is(err, ErrDnsZoneUnlabeled) {
				t.Errorf("%s: %v", write.name, err)
			}
		}
		// a suspension of what is gone has nothing to withhold and succeeds, as a second one does
		if err := SuspendZone(ctx, networkId, "case", nil); err != nil {
			t.Errorf("a suspension: %v", err)
		}
		if err := SuspendHost(ctx, networkId, "shop"); err != nil {
			t.Errorf("a host's suspension: %v", err)
		}
		// a delete finds nothing, which every pass that only removes takes as done
		late := dnsservice.DnsRecordKey{Owner: "late." + apex, Type: dns.TypeTXT}
		if _, err := DnsWrite(ctx, &DnsWriteArgs{Root: root, NetworkId: networkId, Deletes: []dnsservice.DnsRecordKey{late}}); !errors.Is(err, dnsservice.ErrDnsWriteEmpty) {
			t.Errorf("a delete: %v", err)
		}

		for _, row := range testDnsJournal(t, ctx, root, withdrawn.Serial) {
			if len(row.Upserts) != 0 || len(row.Deletes) != 0 {
				t.Errorf("a write after the withdrawal: %+v", row)
			}
		}
		if rows := testDnsSnapshotRows(t, ctx, root); len(rows) != 0 {
			t.Errorf("a deleted network's zone serves %+v", rows)
		}
		server.Db(ctx, func(conn server.PgConn) {
			if state := getDnsZoneStateInTx(ctx, conn, root, networkId); state != nil {
				t.Errorf("a deleted network holds a zone row: %+v", state)
			}
			if rows := getDnsZoneRowsInTx(ctx, conn, root, networkId); len(rows) != 0 {
				t.Errorf("a deleted network holds %d records", len(rows))
			}
		})
	})
}

// Every caller takes a network's roots in one order, name order, so two that lock them all, a deletion and a mail
// route's read say, never wait on each other in a ring.
func TestNetworkDnsRootsComeInNameOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, _ := testDnsLabelNetwork(t, ctx)
		roots := []string{}
		for range 8 {
			root := testDnsRoot(t, ctx)
			if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
			roots = append(roots, root)
		}
		slices.Sort(roots)
		// a map's order moves from one read to the next, so eight roots in name order twice are no chance
		for range 2 {
			var got []string
			server.Db(ctx, func(conn server.PgConn) {
				got = getNetworkDnsRootsInTx(ctx, conn, networkId)
			})
			if !slices.Equal(got, roots) {
				t.Fatalf("the network's roots %v, want %v", got, roots)
			}
		}
	})
}

// The label map's deltas come in change serial order, each change at the serial of the write that made
// it, with the zone's suspension beside each name.
func TestDnsLabelMapDeltasInSerialOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		firstNetworkId, firstApex := testDnsNetwork(t, ctx, root)
		secondNetworkId, secondApex := testDnsNetwork(t, ctx, root)
		labelMap, err := DnsLabelMapSnapshot(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		// each label at the serial of the zone it was drawn with, the second's the newest
		if len(labelMap.Entries) != 2 || labelMap.Serial != 2 || labelMap.Entries[0].ChangeSerial != 1 || labelMap.Entries[1].ChangeSerial != 2 {
			t.Fatalf("snapshot %+v", labelMap)
		}
		var serials []uint64
		for _, change := range []struct {
			networkId server.Id
			apex      string
		}{{firstNetworkId, firstApex}, {secondNetworkId, secondApex}, {firstNetworkId, firstApex}} {
			var serial uint64
			server.Tx(ctx, func(tx server.PgTx) {
				result, err := DnsWriteInTx(ctx, tx, &DnsWriteArgs{Root: root, NetworkId: change.networkId, Upserts: []dnsservice.DnsRecordSet{testDnsTxt("a."+change.apex, "x")}})
				if err != nil {
					t.Fatal(err)
				}
				serial = result.Serial
				touchDnsLabelMapInTx(ctx, tx, root, change.networkId, serial)
			}, server.TxReadCommitted)
			serials = append(serials, serial)
		}
		since, err := DnsLabelMapSince(ctx, root, serials[0])
		if err != nil {
			t.Fatal(err)
		}
		if len(since.Entries) != 2 || since.Serial != serials[2] {
			t.Fatalf("since %d: %+v", serials[0], since)
		}
		if since.Entries[0].ChangeSerial != serials[1] || since.Entries[1].ChangeSerial != serials[2] {
			t.Fatalf("out of order: %+v %+v", since.Entries[0], since.Entries[1])
		}
		nothing, err := DnsLabelMapSince(ctx, root, since.Serial)
		if err != nil || len(nothing.Entries) != 0 || nothing.Serial != since.Serial {
			t.Fatalf("an empty read: %+v %v", nothing, err)
		}
	})
}

func randReader() io.Reader {
	_, random := currentDnsLabelDeps()
	return random
}
