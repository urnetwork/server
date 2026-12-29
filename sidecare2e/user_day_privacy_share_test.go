//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-3's native file share serves the phone's notebook to a separate enrolled device in the same private world.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// shareUserDay3Cores between two devices of the world.
func shareUserDay3File(ctx context.Context, t testing.TB, world *World, phone, laptop *sidecart3.T3Device, name string, content []byte) {
	t.Helper()
	shareUserDay3Cores(ctx, t, world, phone.Sidecar(), laptop.Sidecar(), name, content)
}

// Waits until the core's sockets answer a name, whatever they answer.
func awaitUserDay3Sockets(ctx context.Context, core *sidecar.Sidecar, settings *WorldTlsSettings) error {
	return s5Wait(ctx, func() error {
		conn, err := core.Dial(ctx, settings.ProbeName, nil)
		if err == nil {
			conn.Close()
		}
		if errors.Is(err, sidecar.ErrSocketUnavailable) {
			return err
		}
		return nil
	})
}

// Publishes one real file link and redeems it via another device's native daemon and verified socket stream.
func shareUserDay3Cores(ctx context.Context, t testing.TB, world *World, phone, laptop *sidecar.Sidecar, name string, content []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	publisher, recipient := phone.Identity(), laptop.Identity()
	if publisher == nil || recipient == nil || publisher.NetworkId != recipient.NetworkId ||
		publisher.SidecarId == recipient.SidecarId || publisher.ClientId == recipient.ClientId {
		t.Fatal("the share needs two independently enrolled devices on Sam's network")
	}
	ready := DefaultWorldTlsSettings()
	ready.ProbeName = "day3-share-readiness"
	for _, core := range []*sidecar.Sidecar{phone, laptop} {
		if err := awaitUserDay3Sockets(ctx, core, ready); err != nil {
			t.Fatalf("wait for the native file share's socket path: %v", err)
		}
	}
	dnsClient, err := phone.Dns()
	if err != nil {
		t.Fatal(err)
	}
	zone, err := dnsClient.Zone(ctx)
	if err != nil || zone.Apex() == "" {
		t.Fatalf("the publisher's zone: %+v, %v", zone, err)
	}
	clock := sidecartest.NewFakeClock(time.Now().Truncate(time.Millisecond))
	phoneDaemon, closePhone := startUserShareDaemonOver(ctx, t, phone, world.HostsSettings().DnsRoot, clock, false)
	defer closePhone()
	laptopDaemon, closeLaptop := startUserShareDaemonOver(ctx, t, laptop, world.HostsSettings().DnsRoot, nil, false)
	defer closeLaptop()
	path := filepath.Join(phoneDaemon.dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	control, err := phoneDaemon.dial(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl})
	if err != nil {
		t.Fatalf("open the phone's native file share control session: %v", err)
	}
	defer control.Close()
	token, secret := sidecar.NewShareCredentials()
	defer clear(secret)
	digest := sha256.Sum256(content)
	added := &sidecar.DaemonShareAddReply{}
	if err := control.Call(ctx, sidecar.DaemonMethodShareAdd, &sidecar.DaemonShareAddParams{
		Path: path, Size: file.Size(), MtimeNanos: file.ModTime().UnixNano(), Sha256: digest[:],
		Uses: 1, Token: token, Secret: secret,
	}, true, added); err != nil { // with the person's own yes, as ur share add gives it (DESIGN 5.8, owner decision 1171)
		t.Fatalf("publish the notebook through the daemon's share method: %v", err)
	}
	if added.Token != token || added.NetworkLabel != zone.Label || added.SidecarId != publisher.SidecarId ||
		added.Uses != 1 || added.ExpireMillis != clock.Now().Add(24*time.Hour).UnixMilli() {
		t.Fatal("the issued share did not name Sam's phone and the one-use policy")
	}
	listing := &sidecar.DaemonShareListReply{}
	if err := control.Call(ctx, sidecar.DaemonMethodShareList, nil, false, listing); err != nil ||
		len(listing.FailedTokens) != 0 || len(listing.Shares) != 1 || listing.Shares[0] == nil {
		t.Fatalf("the publisher did not list its one healthy share: %v", err)
	}
	share := listing.Shares[0]
	if share.Token != token || share.Path != path || share.NetworkId != publisher.NetworkId || !share.Serving ||
		share.Uses != 1 || share.RemainingCount != 1 || share.ReservedCount != 0 || share.DoneCount != 0 {
		t.Fatal("the live share did not hold one unused copy of the phone's notebook")
	}
	text := sidecar.FormatShareLink(added.NetworkLabel, token, added.SidecarId, secret)
	link, err := sidecar.ParseShareLink(text)
	if err != nil {
		t.Fatal("the issued native file link could not be parsed")
	}
	defer clear(link.Secret)
	_, fragment, _ := strings.Cut(text, "#")
	world.T3().Net().Capture().Forbid("file share link fragment", []byte(fragment))

	output := filepath.Join(laptopDaemon.dir, name)
	client, err := laptopDaemon.openShare(ctx, link)
	if err != nil {
		t.Fatalf("the recipient could not open Sam's authorized share: %v", err)
	}
	defer client.Close()
	if err := userShareGet(ctx, client, link, output); err != nil {
		t.Fatalf("receive and verify Sam's notebook through the share: %v", err)
	}
	checkUserShareReport(t, output, content)
	userRecoveryWait(ctx, t, "the consumed file link to unpublish", func() (bool, error) {
		current := &sidecar.DaemonShareListReply{}
		err := control.Call(ctx, sidecar.DaemonMethodShareList, nil, false, current)
		return err == nil && len(current.Shares) == 0 && len(current.FailedTokens) == 0, err
	})
	unspentPath := filepath.Join(laptopDaemon.dir, "another-copy.txt")
	second, err := laptopDaemon.openShare(ctx, link)
	if err == nil {
		defer second.Close()
		err = userShareGet(ctx, second, link, unspentPath)
	}
	if !userShareEnded(err) {
		t.Fatalf("the already used notebook link did not give a share refusal: %v", err)
	}
	if _, err := os.Stat(unspentPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the spent link left a second completed notebook")
	}
	t.Log("Sam's phone issued a one-use link for the notebook it read from the NAS. The enrolled laptop verified the entire file.")
}
