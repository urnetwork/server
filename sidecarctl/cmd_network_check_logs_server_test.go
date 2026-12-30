//go:build sidecar_pending

// `sidecarctl network check-logs` on the env's rows and T2's fake clusters: each log that a reader would refuse is named
// with the entry and the signer, one this build can't judge and one that doesn't read are told apart from it, and
// nothing is written. The rows are MG2's, so this builds under sidecar_pending and needs the private test stack.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
)

// The command names the logs whose replay is refused, and leaves every object and row as it was.
func TestNetworkCheckLogsNamesWhatWouldBeRefusedAndWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		host := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil)
		first, err := host.Blobs.FirstCluster()
		if err != nil {
			tb.Fatal(err)
		}
		put := func(key string, body []byte) {
			if _, err := first.PutIfNoneMatch(ctx, key, body, nil); err != nil {
				tb.Fatal(err)
			}
		}
		account := func(name string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name+networkId.String()[28:], server.NewId())
			return networkId
		}
		// a log of base 1 and a member's admission
		logOf := func(networkId server.Id) *sidecartest.ConfigLogSuiteWorld {
			world := sidecartest.NewConfigLogSuiteWorldFor(ctx, first, sidecar.Id(networkId), sidecar.NewId(), sidecar.NewId())
			settings := model.DefaultConfigLogSettings()
			settings.Clock = world.Clock()
			sequencer := deletedStorageTestSequencer{sequencer: model.NewConfigLogSequencer(first, settings, nil)}
			if err := world.Start(sequencer); err != nil {
				tb.Fatal(err)
			}
			if _, err := world.PostMemberAdmit(sequencer); err != nil {
				tb.Fatal(err)
			}
			return world
		}
		// a base the owner's device signed over the log's rows as change leaves them, put in the store past api, as one
		// from before api compared them; answers its position
		storeBase := func(world *sidecartest.ConfigLogSuiteWorld, change func(rows *bridge.ProjectionRows)) uint64 {
			folded, err := world.FoldRows()
			if err != nil {
				tb.Fatal(err)
			}
			rowsMessage := &bridge.ProjectionRows{}
			if err := proto.Unmarshal(folded, rowsMessage); err != nil {
				tb.Fatal(err)
			}
			change(rowsMessage)
			rows, err := proto.MarshalOptions{Deterministic: true}.Marshal(rowsMessage)
			if err != nil {
				tb.Fatal(err)
			}
			signedOne, _, _, _ := world.BaseOne()
			signed, headerOne := &bridge.Signed{}, &bridge.ProjectionHeader{}
			if err := errors.Join(proto.Unmarshal(signedOne, signed), proto.Unmarshal(signed.GetBody(), headerOne)); err != nil {
				tb.Fatal(err)
			}
			tip := world.Header().GetAt()
			rowsSha256 := sha256.Sum256(rows)
			n := tip.GetVersion() + 1
			entry, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.AuthEntry{
				NetworkId: world.NetworkId().Bytes(), N: n, PrevChain: tip.GetChain(), Kind: bridge.AuthEntryKindBase,
				TimeMs: world.Clock().Now().UnixMilli(),
				Body: world.SignAsOwner(bridge.SignedType_SIGNED_PROJECTION_HEADER, &bridge.ProjectionHeader{
					NetworkId: world.NetworkId().Bytes(), Version: n, PrevChain: tip.GetChain(), FoldedThrough: tip.GetVersion(),
					ConfigVersion: headerOne.GetConfigVersion(), ConfigHeadSha256: headerOne.GetConfigHeadSha256(),
					RowsSha256: rowsSha256[:], RowsByteCount: uint32(len(rows)),
				}),
			})
			if err != nil {
				tb.Fatal(err)
			}
			put(sidecar.ConfigRowsKey(world.NetworkId(), rowsSha256[:]), rows)
			put(sidecar.ConfigEntryKey(world.NetworkId(), n), entry)
			return n
		}
		honest := func(rows *bridge.ProjectionRows) {}

		wholeId, cutId, forgedId, heldId, brokenId := account("whole"), account("cut"), account("forged"), account("held"), account("broken")
		// the same base with the log's own rows passes, so what is refused below is the row and not how the base is made
		storeBase(logOf(wholeId), honest)
		cut := logOf(cutId)
		cutAt := storeBase(cut, honest)
		for n := uint64(1); n < cutAt; n += 1 {
			if err := first.Delete(ctx, sidecar.ConfigEntryKey(cut.NetworkId(), n)); err != nil {
				tb.Fatal(err)
			}
		}
		// the member just admitted as a Member is an Owner in the base's rows
		forged := logOf(forgedId)
		forgedAt := storeBase(forged, func(rows *bridge.ProjectionRows) {
			for _, row := range rows.GetMembers() {
				row.Role = bridge.MemberRole_MEMBER_ROLE_OWNER
			}
		})
		held := logOf(heldId)
		heldAt := storeBase(held, func(rows *bridge.ProjectionRows) {
			rows.Settings = &bridge.ProjectionSettings{AuthFeatures: 1 << 31}
		})
		broken := logOf(brokenId)
		put(sidecar.ConfigEntryKey(broken.NetworkId(), 3), []byte("no entry"))
		// a forged base in the log of an account that is gone stops nobody
		goneId := server.NewId()
		storeBase(logOf(goneId), func(rows *bridge.ProjectionRows) { rows.Members = rows.Members[:1] })

		openCount := 0
		settings := defaultNetworkCheckLogsSettings()
		settings.openDeps = func(ctx context.Context, env string) (*sidecarrestore.CheckLogsDeps, func(), error) {
			if env != "test-env" {
				return nil, nil, errors.New("another env")
			}
			openCount += 1
			// a page of one key, so that the listing pages
			return &sidecarrestore.CheckLogsDeps{FirstCluster: first, ListPageCount: 1}, func() { openCount -= 1 }, nil
		}
		commands := newSidecarctlCommandSet()
		commands.add(&sidecarctlCommand{
			words: "network check-logs", usage: "<env>", summary: "the command under test",
			run: func(args []string, out io.Writer) error {
				return runNetworkCheckLogsWithSettings(ctx, args, settings, out)
			},
		})
		run := func(args ...string) (int, string, string) {
			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			code := commands.run(append([]string{"network", "check-logs"}, args...), stdout, stderr)
			return code, stdout.String(), stderr.String()
		}

		before := host.Blobs.Dump()
		code, stdout, stderr := run("test-env")
		if code == 0 || !strings.Contains(stderr, "4 logs did not pass") {
			tb.Fatalf("logs that did not pass exited %d: %s", code, stderr)
		}
		for _, want := range []string{
			"6 hosted logs, 1 of them of accounts that are gone",
			"1 replayed whole",
			"1 replayed only from a later base, taken as found: the entries before it are gone\n  " + fmt.Sprintf("%s  from %d to %d\n", cutId, cutAt, cutAt),
			"1 would be refused\n  " + fmt.Sprintf("%s  at %d: base: ", forgedId, forgedAt),
			", a base signed by " + forged.OwnerSidecarId().String(),
			"1 not judged: they use a feature this build lacks\n  " + fmt.Sprintf("%s  at %d: ", heldId, heldAt),
			"1 did not read\n  " + brokenId.String(),
			"nothing was changed",
		} {
			if !strings.Contains(stdout, want) {
				tb.Fatalf("the check does not say %q:\n%s", want, stdout)
			}
		}
		for _, passedId := range []server.Id{wholeId, goneId} {
			if strings.Contains(stdout, passedId.String()) {
				tb.Fatalf("the check names %s, which it has nothing to say of:\n%s", passedId, stdout)
			}
		}

		// a run that ends early says so and clears nothing it did not look at
		if code, _, stderr := run("test-env", "--timeout=0s"); code == 0 || !strings.Contains(stderr, "did not finish") {
			tb.Fatalf("a run out of time exited %d: %s", code, stderr)
		}
		for _, args := range [][]string{{"other-env"}, {}, {"test-env", "more"}} {
			if code, _, _ := run(args...); code == 0 {
				tb.Fatalf("%q exited 0", args)
			}
		}
		if !maps.EqualFunc(before, host.Blobs.Dump(), bytes.Equal) {
			tb.Fatal("the check changed the clusters")
		}
		if requests := host.Tasks.AllRequests(); len(requests) != 0 {
			tb.Fatalf("the check queued %d requests", len(requests))
		}

		// with the four gone it passes
		remove := func(networkId server.Id) {
			for n := uint64(0); n <= 3; n += 1 {
				if err := first.Delete(ctx, sidecar.ConfigEntryKey(sidecar.Id(networkId), n)); err != nil {
					tb.Fatal(err)
				}
			}
		}
		for _, networkId := range []server.Id{cutId, forgedId, heldId, brokenId} {
			remove(networkId)
		}
		if code, stdout, stderr := run("test-env"); code != 0 || !strings.Contains(stdout, "0 would be refused") {
			tb.Fatalf("logs that all replay exited %d: %s\n%s", code, stderr, stdout)
		}
		// and a storage with no log in it is no pass
		remove(wholeId)
		remove(goneId)
		if code, _, stderr := run("test-env"); code == 0 || !strings.Contains(stderr, "no log was found") {
			tb.Fatalf("a storage with no log exited %d: %s", code, stderr)
		}
		if openCount != 0 {
			tb.Fatalf("%d opens of the env were not closed", openCount)
		}
	})
}
