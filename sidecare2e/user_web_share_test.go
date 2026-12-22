//go:build !windows && sidecar_e2e && sidecar_pending && sidecar_localstack

// WEB-5's hosted daemon leg. Enrolled devices pass a file through the local socket IPC
// and the world's sockets and exchange. The exact case resumes an interrupted transfer
// after the publisher restarts. A fixture clock governs the publisher's share expiry.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"
)

const userWeb5CliEnv = "UR_WEB5_CLI"
const userShareDaemonInstance = "share"

// The stock terminal shares and receives the report. A cut transfer resumes on the original reservation after restart.
func TestE2eUserWeb5(t *testing.T) {
	if runUserWeb5Variant(t) {
		return
	}
	binary := os.Getenv(userWeb5CliEnv)
	if binary == "" {
		binary = os.Getenv("UR_START3_CLI")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("WEB-5 needs the absolute path to a locally built ur executable in UR_WEB5_CLI or UR_START3_CLI")
	}
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("the configured WEB-5 ur CLI must be an executable file: %v", err)
	}
	requireLoopbackOnly(t, "the hosted file-share fixture")
	qualification := readUserWeb5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserWeb5HostedShare(t, binary, qualification)
}

// A file link redeems only within its network, by its count and before its expiry or removal.
func TestE2eUserWeb5HostedShare(t *testing.T) {
	runUserWeb5HostedShare(t, "", nil)
}

// Runs the original controls, plus native commands and interrupted redemption in the exact scenario.
func runUserWeb5HostedShare(t *testing.T, binary string, qualification *userWeb5Qualification) {
	t.Helper()
	verifyResume := binary != ""
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		// Keep the test's setup saves from waiting on the production base interval.
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "share", 3, nil)
		if err != nil {
			t.Fatal(err)
		}
		otherNetwork, err := world.AddNetwork(ctx, "visitor", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, configuredNetwork := range []*WorldNetwork{network, otherNetwork} {
			configureUserShareNetwork(ctx, t, world, configuredNetwork)
		}
		// An unqualified application lookup loads each device's authenticated network label.
		ready := DefaultWorldTlsSettings()
		ready.ProbeName = "share-readiness"
		for _, device := range []*sidecart3.T3Device{network.Clients[0], network.Clients[1], network.Clients[2], otherNetwork.Owner()} {
			if err := world.StartSockets(ctx, device); err != nil {
				t.Fatalf("start %s's sockets: %v", device.Name, err)
			}
			if err := world.AwaitSockets(ctx, device, ready); err != nil {
				t.Fatalf("prepare %s's sockets: %v", device.Name, err)
			}
		}

		clock := sidecartest.NewFakeClock(time.Now().Truncate(time.Millisecond))
		labelRoot := world.HostsSettings().DnsRoot
		publisher, closePublisher := startUserShareDaemon(ctx, t, network.Owner(), labelRoot, clock, verifyResume)
		defer func() { closePublisher() }()
		first, closeFirst := startUserShareDaemon(ctx, t, network.Clients[1], labelRoot, nil, verifyResume)
		defer closeFirst()
		second, closeSecond := startUserShareDaemon(ctx, t, network.Clients[2], labelRoot, nil, false)
		defer closeSecond()
		visitor, closeVisitor := startUserShareDaemon(ctx, t, otherNetwork.Owner(), labelRoot, nil, false)
		defer closeVisitor()

		control, err := publisher.dial(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl})
		if err != nil {
			t.Fatalf("open the publisher's control session: %v", err)
		}
		defer func() {
			if control != nil {
				control.Close()
			}
		}()
		content := bytes.Repeat([]byte("An example report for this integration test.\n"), 4096)
		if verifyResume {
			// Distinguish the beginning and end from every interior range.
			content = append([]byte("Start of the original report.\n"), content...)
			content = append(content, "End of the original report.\n"...)
		}
		path := filepath.Join(t.TempDir(), "report.txt")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(content)
		add := func(uses uint32) *sidecar.ShareLink {
			t.Helper()
			token, secret := sidecar.NewShareCredentials()
			defer clear(secret)
			params := &sidecar.DaemonShareAddParams{
				Path: path, Size: info.Size(), MtimeNanos: info.ModTime().UnixNano(), Sha256: hash[:],
				Uses: uses, ExpiresMillis: (24 * time.Hour).Milliseconds(), Token: token, Secret: secret,
			}
			reply := &sidecar.DaemonShareAddReply{}
			if err := control.Call(ctx, sidecar.DaemonMethodShareAdd, params, false, reply); err != nil {
				t.Fatalf("share the report: %v", err)
			}
			if reply.Token != token || reply.SidecarId != network.Owner().Sidecar().Identity().SidecarId ||
				reply.Uses != uses || reply.ExpireMillis != clock.Now().Add(24*time.Hour).UnixMilli() {
				t.Fatal("the publisher returned a different link, count or expiry")
			}
			link, err := sidecar.ParseShareLink(sidecar.FormatShareLink(reply.NetworkLabel, reply.Token, reply.SidecarId, secret))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { clear(link.Secret) })
			return link
		}
		get := func(getter *userShareDaemon, link *sidecar.ShareLink, out string) error {
			client, err := getter.openShare(ctx, link)
			if err != nil {
				return err
			}
			defer client.Close()
			return userShareGet(ctx, client, link, out)
		}
		getReport := func(getter *userShareDaemon, link *sidecar.ShareLink) {
			t.Helper()
			out := filepath.Join(t.TempDir(), "report.txt")
			if err := get(getter, link, out); err != nil {
				t.Fatalf("receive the report: %v", err)
			}
			checkUserShareReport(t, out, content)
		}
		refuseReport := func(getter *userShareDaemon, link *sidecar.ShareLink) {
			t.Helper()
			out := filepath.Join(t.TempDir(), "report.txt")
			if err := get(getter, link, out); !userShareEnded(err) {
				t.Fatalf("the inactive link did not give a share refusal: %v", err)
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused get left a completed report: %v", err)
			}
		}

		var oneUse *sidecar.ShareLink
		var terminalLink []byte
		if verifyResume {
			out := publisher.runCli(ctx, t, binary, nil, "add", path)
			line, _, printed := bytes.Cut(out, []byte{'\n'})
			oneUse, err = sidecar.ParseShareLink(string(line))
			terminalLink = append(bytes.Clone(line), '\n')
			clear(out)
			defer clear(terminalLink)
			identity := network.Owner().Sidecar().Identity()
			if !printed || err != nil || oneUse == nil || oneUse.SidecarId != identity.SidecarId {
				t.Fatal("ur share add did not print the enrolled publisher's link")
			}
			defer clear(oneUse.Secret)
			listing := &sidecar.DaemonShareListReply{}
			if err := control.Call(ctx, sidecar.DaemonMethodShareList, nil, false, listing); err != nil {
				t.Fatalf("read the native command's live share: %v", err)
			}
			if len(listing.Shares) != 1 || listing.Shares[0] == nil {
				t.Fatal("ur share add did not publish one share")
			}
			share := listing.Shares[0]
			if share.Token != oneUse.Token || share.NetworkId != identity.NetworkId || share.Path != path || !share.Serving ||
				share.Uses != 1 || share.RemainingCount != 1 || share.ExpireMillis != clock.Now().Add(24*time.Hour).UnixMilli() {
				t.Fatal("the native share did not carry the report and its default one-use, one-day policy")
			}
		} else {
			oneUse = add(1)
		}
		foreign, err := visitor.openShare(ctx, oneUse)
		if err == nil {
			foreign.Close()
			t.Fatal("the visitor's daemon opened a file-share stream for another network")
		}
		if err.Error() != "the daemon hosts no network by that name" {
			t.Fatalf("the visitor did not reach the network refusal: %v", err)
		}
		if verifyResume {
			out := filepath.Join(t.TempDir(), "terminal-report.txt")
			first.runCli(ctx, t, binary, terminalLink, "get", "-", out)
			checkUserShareReport(t, out, content)
			t.Log("ur share add and ur share get transferred and checked the whole report on the enrolled recipient")
		} else {
			getReport(first, oneUse)
		}
		refuseReport(first, oneUse)

		threeUses := add(3)
		getReport(first, threeUses)
		getReport(second, threeUses)
		// Both devices have reached the listener before either starts the final redemption.
		getters := []*userShareDaemon{first, second}
		start := make(chan struct{})
		type result struct {
			out string
			err error
		}
		results := make(chan result, len(getters))
		clients := make([]*sidecar.DaemonClient, 0, len(getters))
		for _, getter := range getters {
			client, err := getter.openShare(ctx, threeUses)
			if err != nil {
				t.Fatalf("open a session for the remaining share use: %v", err)
			}
			defer client.Close()
			clients = append(clients, client)
		}
		var racers sync.WaitGroup
		defer func() {
			for _, client := range clients {
				client.Close()
			}
			racers.Wait()
		}()
		for _, client := range clients {
			out := filepath.Join(t.TempDir(), "report.txt")
			racers.Go(func() {
				<-start
				results <- result{out: out, err: userShareGet(ctx, client, threeUses, out)}
			})
		}
		close(start)
		successes := 0
		for range clients {
			select {
			case completed := <-results:
				if completed.err == nil {
					successes++
					checkUserShareReport(t, completed.out, content)
				} else if !userShareEnded(completed.err) {
					t.Fatalf("the last-use race returned an unexpected error: %v", completed.err)
				} else if _, err := os.Stat(completed.out); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused racer left a completed report: %v", err)
				}
			case <-ctx.Done():
				t.Fatalf("wait for both share recipients: %v", ctx.Err())
			}
		}
		if successes != 1 {
			t.Fatalf("%d recipients completed the final use, want 1", successes)
		}
		refuseReport(second, threeUses)

		removed := add(1)
		beforeRemove, err := first.openShare(ctx, removed)
		if err != nil {
			t.Fatalf("open the report before removing its link: %v", err)
		}
		beforeRemove.Close()
		if verifyResume {
			publisher.runCli(ctx, t, binary, nil, "rm", removed.Token)
		} else {
			removeReply := &sidecar.DaemonShareRemoveReply{}
			if err := control.Call(ctx, sidecar.DaemonMethodShareRemove, &sidecar.DaemonShareRemoveParams{Token: removed.Token}, false, removeReply); err != nil || !removeReply.Removed {
				t.Fatalf("remove an unused file link: %v (removed %t)", err, removeReply.Removed)
			}
		}
		refuseReport(first, removed)
		if verifyResume {
			t.Log("ur share rm ended the unused link and the enrolled recipient could no longer redeem it")
		}

		if verifyResume {
			const resumeUses = 2
			resuming := add(resumeUses)
			owner := network.Owner().Sidecar()
			ring := owner.SocketKeyRing()
			if ring == nil || ring.Current() == nil {
				t.Fatal("the publisher's verified socket key is missing")
			}
			nameKey, err := ring.Current().TokenPath("share/" + resuming.Token)
			if err != nil {
				t.Fatal(err)
			}
			networkId := connect.Id(network.NetworkId)
			identity := owner.Identity()
			recipient := network.Clients[1]
			recipientIdentity := recipient.Sidecar().Identity()
			if recipientIdentity == nil || recipientIdentity.NetworkId != identity.NetworkId {
				t.Fatal("the report's recipient is outside the enrolled publisher network")
			}
			recipientId, recipientClientId := recipientIdentity.SidecarId, recipientIdentity.ClientId
			var publisherKey []byte
			if qualification != nil {
				state := recipient.Follower().VerifiedState()
				if state == nil {
					t.Fatal("the enrolled recipient has no verified network configuration")
				}
				publisherKey = bytes.Clone(state.IdentityKey(identity.SidecarId))
				if len(publisherKey) == 0 {
					t.Fatal("the enrolled recipient has no verified publisher key")
				}
			}
			store := model.NewSocketStore(nil, nil)
			awaitLease := func(serving bool) *socketsservice.SocketStoreListener {
				t.Helper()
				waitCtx, cancelWait := context.WithTimeout(ctx, ready.VisitTimeout)
				defer cancelWait()
				ticker := time.NewTicker(ready.RetryInterval)
				defer ticker.Stop()
				for {
					leases, err := store.ListListeners(waitCtx, networkId, nameKey)
					if err != nil {
						t.Fatalf("read the report's blinded lease: %v", err)
					}
					if !serving && len(leases) == 0 {
						return nil
					}
					if serving && len(leases) == 1 && leases[0].Candidate.Serving && !leases[0].Candidate.Draining {
						lease := leases[0]
						if lease.SidecarId == nil || *lease.SidecarId != connect.Id(identity.SidecarId) ||
							lease.Candidate.ListenerClientId != connect.Id(identity.ClientId) || lease.Candidate.ListenId == (connect.Id{}) ||
							lease.Registration.Name != "" || !bytes.Equal(lease.Registration.NameToken, nameKey) || len(lease.Registration.SealedName) == 0 {
							t.Fatal("the serving lease does not bind the publisher and its blinded report name")
						}
						if qualification != nil {
							requireUserWeb5SignedLease(t, lease, identity.NetworkId, publisherKey, nameKey)
						}
						return lease
					}
					select {
					case <-waitCtx.Done():
						t.Fatalf("the report's registrar did not reach serving=%t: %v", serving, waitCtx.Err())
					case <-ticker.C:
					}
				}
			}
			readUses := func(readCtx context.Context, reserved, done int) bool {
				t.Helper()
				reply := &sidecar.DaemonShareListReply{}
				if err := control.Call(readCtx, sidecar.DaemonMethodShareList, nil, false, reply); err != nil {
					t.Fatalf("read the publisher's share count: %v", err)
				}
				for _, share := range reply.Shares {
					if share.Token != resuming.Token {
						continue
					}
					if share.NetworkId != identity.NetworkId || share.Path != path ||
						share.Uses != resumeUses || share.ExpireMillis != clock.Now().Add(24*time.Hour).UnixMilli() {
						t.Fatal("the live share's owner, file, allowance or expiry changed")
					}
					if share.ReservedCount != reserved || share.DoneCount != done || share.RemainingCount != resumeUses-reserved {
						t.Fatalf("the publisher recorded %d reserved, %d done and %d remaining uses, want %d, %d and %d",
							share.ReservedCount, share.DoneCount, share.RemainingCount, reserved, done, resumeUses-reserved)
					}
					return share.Serving
				}
				t.Fatal("the publisher did not report the report's live reservation")
				return false
			}
			checkUses := func(reserved, done int) {
				t.Helper()
				if !readUses(ctx, reserved, done) {
					t.Fatal("the publisher's report listener stopped serving")
				}
			}
			oldLease := awaitLease(true)
			checkUses(0, 0)

			// A successful share response begins with status, file size and SHA-256.
			const answerBytes = 1 + 8 + sha256.Size
			prefixBytes := len(content)/2 + 1
			out := filepath.Join(t.TempDir(), "continued-report.txt")
			chunkBytes := sidecar.DefaultSidecarSettings().Sockets.Share.ChunkByteCount
			var getId sidecar.Id
			func() {
				client, err := first.openShare(ctx, resuming)
				if err != nil {
					t.Fatalf("open the report before interruption: %v", err)
				}
				defer client.Close()
				stop := context.AfterFunc(ctx, func() { client.Close() })
				defer stop()
				part, err := sidecar.OpenSharePart(out, resuming.Token, chunkBytes)
				if err != nil {
					t.Fatal(err)
				}
				getId = part.GetId()
				stream := client.Stream()
				limited := &io.LimitedReader{R: stream, N: int64(answerBytes + prefixBytes)}
				if err := part.Get(&userShareReadStream{DaemonSessionStream: stream, reader: limited}, resuming); !errors.Is(err, sidecar.ErrShareStopped) || limited.N != 0 {
					t.Fatalf("the interrupted transfer did not stop after the intended report prefix: %v", err)
				}
			}()
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the interrupted get left a completed report: %v", err)
			}
			prefix, err := os.ReadFile(out + ".part")
			if err != nil || !bytes.Equal(prefix, content[:prefixBytes]) || getId == (sidecar.Id{}) {
				t.Fatalf("the interrupted get did not keep the exact report prefix and its reservation: %v", err)
			}
			checkUses(1, 0)
			if qualification != nil {
				t.Logf("WEB-5 original interrupted read saved the native reservation at %d bytes", prefixBytes)
			}

			restartPublisher := func(previousLease *socketsservice.SocketStoreListener, checkpoint string) *socketsservice.SocketStoreListener {
				t.Helper()
				control.Close()
				control = nil
				closePublisher()
				awaitLease(false)
				if checkpoint != "" {
					t.Logf("WEB-5 publisher outage checkpoint=%s lease=removed saved_bytes=%d", checkpoint, prefixBytes)
				}
				publisher, closePublisher = startUserShareDaemon(ctx, t, network.Owner(), labelRoot, clock, verifyResume)
				publisher.daemon.Sockets().Resume()
				var dialErr error
				control, dialErr = publisher.dial(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl})
				if dialErr != nil {
					t.Fatalf("open the restarted publisher's control session: %v", dialErr)
				}
				lease := awaitLease(true)
				if lease.Candidate.ListenId == previousLease.Candidate.ListenId {
					t.Fatal("the restarted publisher reused the closed registrar listener")
				}
				// The registrar publishes the lease before its first verdict reaches the local daemon.
				waitCtx, cancelWait := context.WithTimeout(ctx, ready.VisitTimeout)
				defer cancelWait()
				for !readUses(waitCtx, 1, 0) {
					select {
					case <-waitCtx.Done():
						t.Fatalf("the restarted publisher did not begin serving the reserved report: %v", waitCtx.Err())
					case <-time.After(ready.RetryInterval):
					}
				}
				return lease
			}
			var selectedCheckpoint string
			if qualification != nil && qualification.chaos {
				selectedCheckpoint = qualification.checkpoint()
			}
			extraRestart := func(lease *socketsservice.SocketStoreListener, checkpoint string) *socketsservice.SocketStoreListener {
				t.Helper()
				if selectedCheckpoint != checkpoint {
					return lease
				}
				checkUses(1, 0)
				evs, gkm, sockets := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(WorldBlockSockets)
				evsRuns, gkmRuns, socketRuns := evs.RunCount(), gkm.RunCount(), sockets.RunCount()
				lease = restartPublisher(lease, checkpoint)
				if evs.RunCount() != evsRuns || gkm.RunCount() != gkmRuns || sockets.RunCount() != socketRuns {
					t.Fatal("the owned publisher outage restarted a shared fixture service")
				}
				current := recipient.Sidecar().Identity()
				if current == nil || current.SidecarId != recipientId || current.ClientId != recipientClientId || current.NetworkId != identity.NetworkId {
					t.Fatal("the original enrolled recipient changed during the publisher outage")
				}
				qualification.faults++
				return lease
			}
			lease := extraRestart(oldLease, userWeb5PrefixSaved)
			lease = restartPublisher(lease, "")
			if qualification != nil {
				t.Log("WEB-5 original restart verified the signed address and unchanged reservation")
			}
			lease = extraRestart(lease, userWeb5PublisherRestored)

			reopenPart := func() *sidecar.SharePart {
				t.Helper()
				part, err := sidecar.OpenSharePart(out, resuming.Token, chunkBytes)
				if err != nil {
					t.Fatal(err)
				}
				if part.GetId() != getId || part.Offset() != int64(prefixBytes) {
					part.Close()
					t.Fatal("the reopened recipient did not retain its get ID and saved offset")
				}
				return part
			}
			if selectedCheckpoint == userWeb5PartReopened {
				// Opening the saved part here is local. The authorized continuation below is the only resumed GET.
				if err := reopenPart().Close(); err != nil {
					t.Fatalf("close the locally reopened share part: %v", err)
				}
				t.Log("WEB-5 recipient reopened the saved reservation and offset locally before resuming")
				extraRestart(lease, userWeb5PartReopened)
			}

			func() {
				client, err := first.openShare(ctx, resuming)
				if err != nil {
					t.Fatalf("reopen the report from the same enrolled recipient: %v", err)
				}
				defer client.Close()
				stop := context.AfterFunc(ctx, func() { client.Close() })
				defer stop()
				part := reopenPart()
				var response bytes.Buffer
				stream := client.Stream()
				recorded := &userShareReadStream{DaemonSessionStream: stream, reader: io.TeeReader(stream, &response)}
				if err := part.Get(recorded, resuming); err != nil {
					t.Fatalf("resume the original report from its saved offset: %v", err)
				}
				if response.Len() != answerBytes+len(content)-prefixBytes ||
					!bytes.Equal(response.Bytes()[answerBytes:], content[prefixBytes:]) {
					t.Fatal("the publisher did not transfer exactly the unsaved report bytes on the resumed stream")
				}
			}()
			checkUserShareReport(t, out, content)
			for _, suffix := range []string{".part", ".part.id"} {
				if _, err := os.Stat(out + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the completed transfer retained its partial file or identity: %v", err)
				}
			}
			checkUses(1, 1)
			getReport(second, resuming)
			awaitLease(false)
			refuseReport(first, resuming)
			if selectedCheckpoint != "" {
				t.Logf("WEB-5 publisher recovery checkpoint=%s signed_address=verified fresh_lease=true recipient=unchanged reservation=unchanged resumed_bytes=%d shared_runs=unchanged",
					selectedCheckpoint, len(content)-prefixBytes)
			}
			t.Logf("The restarted publisher retained one reservation and delivered the report's remaining %d bytes. The other recipient completed the remaining use.", len(content)-prefixBytes)
		}

		expired := add(1)
		clock.Advance(24*time.Hour - time.Millisecond)
		beforeExpiry, err := first.openShare(ctx, expired)
		if err != nil {
			t.Fatalf("open the report before its deadline: %v", err)
		}
		defer beforeExpiry.Close()
		clock.Advance(time.Millisecond)
		publisher.daemon.Sockets().CheckClock()
		if err := userShareGet(ctx, beforeExpiry, expired, filepath.Join(t.TempDir(), "report.txt")); !errors.Is(err, sidecar.ErrShareRefused) {
			t.Fatalf("the open share session was not refused at expiry: %v", err)
		}
		refuseReport(first, expired)
		if qualification != nil {
			t.Log("WEB-5 verified signed share leases, private network scope, use limits, removal and expiry")
			qualification.completed = true
		}
	})
}

// Replaces only reads from the real daemon stream. Writes and the session's half-close still reach the owner.
type userShareReadStream struct {
	sidecar.DaemonSessionStream
	reader io.Reader
}

// Reads through the fixture's cutoff or byte recorder.
func (self *userShareReadStream) Read(buffer []byte) (int, error) {
	return self.reader.Read(buffer)
}

// The test starts with two existing networks whose owners configured blinded application shares.
// The generic World bootstrap starts without a socket key, so publish it through its real config writer.
func configureUserShareNetwork(ctx context.Context, t testing.TB, world *World, network *WorldNetwork) {
	t.Helper()
	owner := network.Owner()
	writer := owner.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the owner's verified configuration has no writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
	})
	if err != nil {
		t.Fatalf("save the network's socket key: %v", err)
	}
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("sync the socket key to the network's devices: %v", err)
	}
	policy := `{"grants":[{"src":["autogroup:member"],"dst":["sock:share/*"],"allow":["listen","dial"]}]}`
	if _, err := world.SaveAclPolicy(ctx, network, owner, policy); err != nil {
		t.Fatalf("save the network's file-sharing policy: %v", err)
	}
}

// One enrolled device's daemon and its Unix socket, with the same share methods ur registers.
type userShareDaemon struct {
	daemon *sidecar.Daemon
	dir    string
	path   string
}

// Hosts the enrolled device until the caller closes the daemon, before the World closes it.
func startUserShareDaemon(ctx context.Context, t testing.TB, device *sidecart3.T3Device, labelRoot string, clock sidecar.Clock, terminal bool) (*userShareDaemon, func()) {
	t.Helper()
	return startUserShareDaemonOver(ctx, t, device.Sidecar(), labelRoot, clock, terminal)
}

// startUserShareDaemon over an open core, an app's or a device's.
func startUserShareDaemonOver(ctx context.Context, t testing.TB, core *sidecar.Sidecar, labelRoot string, clock sidecar.Clock, terminal bool) (*userShareDaemon, func()) {
	t.Helper()
	// Keep the Unix socket path below the platform's limit even for a long test name.
	tempRoot := ""
	if terminal {
		tempRoot = "/tmp"
	}
	dir, err := os.MkdirTemp(tempRoot, "ur-share-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove the share daemon directory: %v", err)
		}
	})
	path := filepath.Join(dir, "s")
	state := dir
	if terminal {
		// Match the stock CLI's socket and instance lock with the private process environment below.
		path = filepath.Join(dir, "ur", userShareDaemonInstance+".sock")
		state = filepath.Join(dir, "ur", userShareDaemonInstance)
		if runtime.GOOS == "darwin" {
			state = filepath.Join(dir, "Library", "Application Support", "ur", userShareDaemonInstance)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: userShareDaemonInstance, StateDirectory: state, SocketPath: path, Version: sidecar.Version,
		Local: sidecar.DefaultSidecarSettings().LocalSettings, Clock: clock, Home: dir, LabelRoot: labelRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	var once sync.Once
	closeDaemon := func() {
		once.Do(func() {
			daemon.Close()
			if err := <-done; err != nil {
				t.Errorf("the share daemon did not close: %v", err)
			}
		})
	}
	for _, method := range daemon.Sockets().Methods() {
		if err := daemon.RegisterMethod(method); err != nil {
			closeDaemon()
			t.Fatal(err)
		}
	}
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		closeDaemon()
		t.Fatal(err)
	}
	return &userShareDaemon{daemon: daemon, dir: dir, path: path}, closeDaemon
}

// Uses the installed command's ordinary instance lookup. A printed link is
// passed as stdin for get and never included in test output or arguments.
func (self *userShareDaemon) runCli(ctx context.Context, t testing.TB, binary string, input []byte, command string, args ...string) []byte {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	control, err := self.dial(step, &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl})
	if err != nil {
		t.Fatalf("the fixture daemon did not answer before ur share %s: %v", command, err)
	}
	control.Close()
	process := exec.CommandContext(step, binary, append([]string{"share", command}, args...)...)
	process.Dir = self.dir
	process.Env = []string{
		"HOME=" + self.dir, "TMPDIR=" + self.dir, "XDG_RUNTIME_DIR=" + self.dir,
		"XDG_STATE_HOME=" + self.dir, "XDG_CONFIG_HOME=" + filepath.Join(self.dir, "config"), "UR_INSTANCE=" + userShareDaemonInstance,
	}
	process.Stdin = bytes.NewReader(input)
	output, err := process.Output()
	if err != nil {
		clear(output)
		t.Fatalf("ur share %s failed against the fixture daemon: %v", command, err)
	}
	return output
}

// Opens a local daemon session using the caller's real UID and the normal hello.
func (self *userShareDaemon) dial(ctx context.Context, hello *sidecar.DaemonHello) (*sidecar.DaemonClient, error) {
	hello.Version = sidecar.Version
	hello.Pid = int64(os.Getpid())
	hello.Cwd = self.dir
	return sidecar.DialDaemon(ctx, self.path, hello)
}

// Dials the link the same way ur share get does and waits for the daemon's socket verdict.
func (self *userShareDaemon) openShare(ctx context.Context, link *sidecar.ShareLink) (*sidecar.DaemonClient, error) {
	client, err := self.dial(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeSocket, Socket: link.Address(), SocketSidecarId: &link.SidecarId})
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	if err := sidecar.ReadDaemonSocketSessionAnswer(client.Stream(), int(sidecar.DefaultDaemonClientSettings().HelloByteCount)); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

// Redeems a ready link with the same file and hash handling as ur share get.
func userShareGet(ctx context.Context, client *sidecar.DaemonClient, link *sidecar.ShareLink, out string) error {
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	part, err := sidecar.OpenSharePart(out, link.Token, sidecar.DefaultSidecarSettings().Sockets.Share.ChunkByteCount)
	if err != nil {
		return fmt.Errorf("open the report destination: %w", err)
	}
	err = part.Get(client.Stream(), link)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// A closed link either has no listener or is refused by its existing connection.
func userShareEnded(err error) bool {
	return errors.Is(err, sidecar.ErrSocketNoListener) || errors.Is(err, sidecar.ErrSocketReset) ||
		errors.Is(err, sidecar.ErrShareSpent) || errors.Is(err, sidecar.ErrShareRefused)
}

// Successful redemptions leave one exact copy at the requested path.
func checkUserShareReport(t testing.TB, out string, content []byte) {
	t.Helper()
	value, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(value, content) {
		t.Fatalf("received report differs from the shared file, got %d bytes, want %d", len(value), len(content))
	}
}
