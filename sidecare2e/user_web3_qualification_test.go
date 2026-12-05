//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/socketsservice"
)

type userWeb3Qualification struct {
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

func readUserWeb3Qualification(t testing.TB) *userWeb3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("WEB-3 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userWeb3Qualification{seed: seed, chaos: chaos == "1"}
}

func (qualification *userWeb3Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.completed || qualification.faults != wantFaults {
		t.Fatalf("WEB-3 completed=%t and verified %d extra publisher outages (want %d)",
			qualification.completed, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(qualification.seed, 10), qualification.chaos, qualification.faults)
}

// Interrupt one already-serving synthetic publisher and leave its peers and
// the shared stack alone. The visitor's verified leaf identifies the target.
func (qualification *userWeb3Qualification) recoverAt(ctx context.Context, t testing.TB, position uint64,
	checkpoint string, active []*bloggerWriter, clientTLS *tls.Config, article *bloggerArticle, content []byte) {
	if qualification == nil || !qualification.chaos || qualification.seed%3 != position {
		return
	}
	t.Helper()
	blog := article.blog
	servers := make(map[*bloggerWriter]*bloggerServer, len(active))
	for _, publisher := range active {
		current := publisher.currentServer()
		if current == nil || publisher == article.writer || publisher.blog != blog {
			t.Fatal("WEB-3 recovery requires a serving publisher enrolled in the fixture blog")
		}
		servers[publisher] = current
	}
	firstReader := int(qualification.seed % uint64(len(blog.readers)))
	interrupted := dialWeb3Visitor(ctx, t, blog.readers[firstReader], clientTLS)
	defer interrupted.Close()
	publisher := interrupted.publisher
	oldServer := servers[publisher]
	if oldServer == nil {
		t.Fatal("the interruption target is outside the active fixture publisher set")
	}
	oldLease := userWeb3ServingLease(ctx, t, publisher)
	before := readUserWeb3SignedArticle(ctx, t, publisher, article, content)
	checkUserWeb3Response(ctx, t, interrupted, article, content, oldServer, "")
	checkUserWeb3Response(ctx, t, interrupted, article, content, oldServer, bloggerSourceCache)
	peer := findUserWeb3Visitor(ctx, t, blog, clientTLS, firstReader+1, func(candidate *bloggerWriter) bool {
		return candidate != publisher && servers[candidate] != nil
	})
	defer peer.Close()
	peerServer := servers[peer.publisher]
	checkUserWeb3Response(ctx, t, peer, article, content, peerServer, "")
	checkUserWeb3Response(ctx, t, peer, article, content, peerServer, bloggerSourceCache)

	evs := blog.world.Block(WorldBlockEvs)
	edge := blog.world.Block(WorldBlockTlsedge)
	sockets := blog.world.Block(WorldBlockSockets)
	evsRuns, edgeRuns, socketRuns := evs.RunCount(), edge.RunCount(), sockets.RunCount()
	// Stop the app and its real listener with a live visitor and no drain.
	publisher.stop()
	if publisher.currentServer() != nil || oldServer.stopTime().IsZero() {
		t.Fatal("the selected publisher's prior app run did not stop")
	}
	checkUserWeb3StreamEnded(ctx, t, interrupted)
	removedCtx, cancelRemoved := context.WithTimeout(ctx, blog.settings.VisitTimeout)
	defer cancelRemoved()
	waitForWeb3PublisherLease(removedCtx, t, blog, publisher, "removed after app stop", func(lease *socketsservice.SocketStoreListener) bool {
		return lease == nil
	})
	checkUserWeb3Response(ctx, t, peer, article, content, peerServer, bloggerSourceCache)
	seen := make(map[*bloggerWriter]bool, len(active)-1)
	for index := range 3 * len(blog.readers) {
		visitor := dialWeb3Visitor(ctx, t, blog.readers[(firstReader+index)%len(blog.readers)], clientTLS)
		func() {
			defer visitor.Close()
			server := servers[visitor.publisher]
			if visitor.publisher == publisher || server == nil {
				t.Fatal("a fresh TLS visit went outside the surviving publisher set during the outage")
			}
			checkUserWeb3Response(ctx, t, visitor, article, content, server, "")
			seen[visitor.publisher] = true
		}()
		if len(seen) == len(active)-1 {
			break
		}
	}
	if len(seen) != len(active)-1 {
		t.Fatalf("fresh visitors reached %d of %d surviving publishers", len(seen), len(active)-1)
	}
	t.Logf("WEB-3 publisher outage checkpoint=%s publisher=%s stream=closed lease=removed peer_stream=exact fresh_peers=%d",
		checkpoint, publisher.device.Name, len(seen))

	server, err := publisher.start(ctx)
	if err != nil {
		t.Fatalf("restart the interrupted publisher's own app: %v", err)
	}
	if server.run != oldServer.run+1 || len(server.entrySnapshot()) != 0 || !server.listener.GrantExpires().IsZero() {
		t.Fatal("the interrupted publisher did not reopen one cold app run under its standing publication")
	}
	newLease := userWeb3ServingLease(ctx, t, publisher)
	if newLease.Candidate.ListenId == oldLease.Candidate.ListenId {
		t.Fatal("the returning publisher reused the stopped app's listen ID")
	}
	after := readUserWeb3SignedArticle(ctx, t, publisher, article, content)
	if after.Version != before.Version || after.CommitVersion != before.CommitVersion || after.HeadVersion != before.HeadVersion ||
		after.PushId != before.PushId || after.GitOid != before.GitOid {
		t.Fatal("the returning publisher verified a different signed article version")
	}
	recovered := findUserWeb3Visitor(ctx, t, blog, clientTLS, firstReader, func(candidate *bloggerWriter) bool {
		return candidate == publisher
	})
	defer recovered.Close()
	checkUserWeb3Response(ctx, t, recovered, article, content, server, bloggerSourceEvs)
	checkUserWeb3Response(ctx, t, recovered, article, content, server, bloggerSourceCache)
	checkUserWeb3Response(ctx, t, peer, article, content, peerServer, bloggerSourceCache)
	for candidate, previous := range servers {
		if candidate != publisher && (candidate.currentServer() != previous || !previous.stopTime().IsZero()) {
			t.Fatal("a surviving publisher's app run changed during the scoped outage")
		}
	}
	if evs.RunCount() != evsRuns || edge.RunCount() != edgeRuns || sockets.RunCount() != socketRuns {
		t.Fatal("the scoped publisher outage changed the shared service runs")
	}
	qualification.faults++
	t.Logf("WEB-3 publisher recovery checkpoint=%s publisher=%s signed_version=%d fresh_lease=true sources=evs,cache peer_stream=exact shared_runs=unchanged",
		checkpoint, publisher.device.Name, after.Version)
}

func findUserWeb3Visitor(ctx context.Context, t testing.TB, blog *bloggerBlog, clientTLS *tls.Config,
	firstReader int, matches func(*bloggerWriter) bool) *web3Visitor {
	t.Helper()
	for index := range 3 * len(blog.readers) {
		visitor := dialWeb3Visitor(ctx, t, blog.readers[(firstReader+index)%len(blog.readers)], clientTLS)
		if matches(visitor.publisher) {
			return visitor
		}
		visitor.Close()
	}
	t.Fatal("fresh verified TLS visits did not reach the selected fixture publisher")
	return nil
}

func checkUserWeb3Response(ctx context.Context, t testing.TB, visitor *web3Visitor, article *bloggerArticle,
	content []byte, server *bloggerServer, wantSource string) {
	t.Helper()
	source, run := visitor.get(ctx, t, article.id, http.StatusOK, content)
	if run != strconv.Itoa(server.run) || (wantSource != "" && source != wantSource) {
		t.Fatalf("%s served the article from run %q and source %q, want run %d and source %q",
			visitor.publisher.device.Name, run, source, server.run, wantSource)
	}
}

func checkUserWeb3StreamEnded(ctx context.Context, t testing.TB, visitor *web3Visitor) {
	t.Helper()
	stopCtx, cancel := context.WithTimeout(ctx, visitor.visitTimeout)
	defer cancel()
	deadline, _ := stopCtx.Deadline()
	if err := visitor.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	count, err := visitor.buffered.Read(buf[:])
	closed := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET)
	if count != 0 || !closed {
		t.Fatalf("the stopped publisher did not end its existing HTTPS stream: got %d bytes (%v)", count, err)
	}
}

func userWeb3ServingLease(ctx context.Context, t testing.TB, publisher *bloggerWriter) *socketsservice.SocketStoreListener {
	t.Helper()
	blog := publisher.blog
	identity := publisher.device.Sidecar().Identity()
	leaseCtx, cancel := context.WithTimeout(ctx, blog.settings.VisitTimeout)
	defer cancel()
	return waitForWeb3PublisherLease(leaseCtx, t, blog, publisher, "serving its own lease", func(lease *socketsservice.SocketStoreListener) bool {
		if lease == nil || !lease.Candidate.Serving || lease.Candidate.Draining || lease.Candidate.LeaseExpireMillis <= time.Now().UnixMilli() {
			return false
		}
		if lease.SidecarId == nil || *lease.SidecarId != connect.Id(identity.SidecarId) || lease.Candidate.ListenId == (connect.Id{}) {
			t.Fatal("the serving lease does not identify the fixture publisher's enrolled device")
		}
		return true
	})
}

func readUserWeb3SignedArticle(ctx context.Context, t testing.TB, publisher *bloggerWriter, article *bloggerArticle,
	want []byte) *sidecar.EvsFileInfo {
	t.Helper()
	blog := article.blog
	author := article.writer.device.Sidecar().Identity()
	args := &sidecar.EvsReadArgs{RefId: &blog.refId, Path: article.path, Fresh: true, MaxByteCount: int64(blog.settings.BodyMaxByteCount)}
	var body bytes.Buffer
	file, err := publisher.client.Repo(blog.repoId).ReadHead(ctx, args, &body)
	if err != nil || file == nil || file.RefId != blog.refId || file.Path != article.path || file.Version == 0 ||
		file.SignerSidecarId != author.SidecarId || file.ClientId != author.ClientId || file.PushId == (sidecar.Id{}) ||
		file.GitOid == (sidecar.EvsGitOid{}) || !bytes.Equal(body.Bytes(), want) {
		t.Fatalf("%s did not independently read the editor's exact signed article: %v", publisher.device.Name, err)
	}
	return file
}
