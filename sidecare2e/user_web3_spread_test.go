//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-3's Holds that TestE2eUserWeb3 leaves open, on the same blog: new streams go to its servers by weight and by the
// streams each holds, the network's transfer balance is debited for exactly the bytes tlsedge carried, and a server
// whose clock is ten minutes wrong serves as the others do.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"
)

// A published blog of three servers and an editor, none serving yet.
type userWeb3Blog struct {
	*bloggerBlog
	servers []*bloggerWriter
	// what a visitor's browser is set to: the servers' own certificates among its roots
	tls *tls.Config
	// what the edge passed on
	edge       *userWeb1EdgeTap
	visitCount int
}

// device adjusts each sidecar's settings, nil for none. The context is the case's.
func openUserWeb3Blog(t testing.TB, closing *caseClose, device func(name string, settings *sidecar.SidecarSettings)) (*userWeb3Blog, context.Context) {
	t.Helper()
	requireLoopbackOnly(t, "the hosted blog fixture")
	settings := defaultBloggerSettings()
	settings.ArticlesPerWriter = 1
	edge := newUserWeb1EdgeTap()
	worldSettings := DefaultWorldSettings()
	worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns, WorldBlockDnsedge, WorldBlockTlsedge}
	worldSettings.TlsEdgeStream = edge.wrap
	worldSettings.CaseClose = closing
	worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
	// a device whose clock is wrong learns the time from api's answers, as it does from any server's (QD-757)
	worldSettings.T3.Sidecar.DateAnswers = true
	world := NewWorld(t, worldSettings)
	userVariantCleanup(t, world.Close)
	ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
	userVariantCleanup(t, cancel)
	socketCalls, err := installBloggerSocketCalls(world, settings.SocketCalls)
	if err != nil {
		t.Fatal(err)
	}
	network, err := world.AddNetwork(ctx, "harbor", 4, device)
	if err != nil {
		world.FailProgress(t, "enroll the editor and the servers", err, nil)
	}
	blog, err := newBloggerBlog(ctx, world, settings, network, 0, 20, socketCalls)
	if err != nil {
		world.FailProgress(t, "prepare the shared blog", err, nil)
	}
	roots := x509.NewCertPool()
	for _, writer := range blog.writers {
		userVariantCleanup(t, func() {
			writer.stop()
			writer.subscription.Close()
		})
		leaf, err := x509.ParseCertificate(writer.certificate.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		roots.AddCert(leaf)
	}
	if err := blog.publish(ctx); err != nil {
		world.FailProgress(t, "publish the blog's name", err, nil)
	}
	return &userWeb3Blog{
		bloggerBlog: blog, servers: blog.writers[1:], edge: edge,
		tls: &tls.Config{ServerName: blog.serverName, RootCAs: roots, MinVersion: tls.VersionTLS13, NextProtos: settings.Alpns},
	}, ctx
}

// One visitor's connection, held until they leave.
type userWeb3Visit struct {
	*tls.Conn
	conn     *userWeb1Conn
	buffered *bufio.Reader
	server   *bloggerWriter
	// how long the connection took to stand: an open the edge gave up on before this one shows here
	took time.Duration
}

// A new visitor, of a network no other has, connects.
func (self *userWeb3Blog) visit(ctx context.Context) (*userWeb3Visit, error) {
	source := netip.AddrPortFrom(netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0x05, byte(self.visitCount), 15: 1}), 50443)
	self.visitCount++
	ctx, cancel := context.WithTimeout(ctx, self.settings.VisitTimeout)
	defer cancel()
	start := time.Now()
	dialed, err := self.world.DialLb(ctx, source, netip.AddrPortFrom(self.world.settings.LbIpv6Address, worldTlsPort))
	if err != nil {
		return nil, err
	}
	conn := &userWeb1Conn{Conn: dialed, wire: &userWeb1Wire{}}
	client := tls.Client(conn, self.tls)
	if err := client.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	spki := sha256.Sum256(client.ConnectionState().PeerCertificates[0].RawSubjectPublicKeyInfo)
	server := self.writerOfSpki(spki[:])
	if server == nil {
		conn.Close()
		return nil, errors.New("the blog showed a certificate of no server of its own")
	}
	return &userWeb3Visit{Conn: client, conn: conn, buffered: bufio.NewReader(client), server: server, took: time.Since(start)}, nil
}

// Asks for the article, as the visit's last request where last, and reads the answer whole.
func (self *userWeb3Visit) read(ctx context.Context, article *bloggerArticle, last bool) ([]byte, error) {
	blog := article.blog
	if err := self.SetDeadline(time.Now().Add(blog.settings.VisitTimeout)); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+blog.serverName+bloggerArticlePathPrefix+article.id, nil)
	if err != nil {
		return nil, err
	}
	request.Close = last
	if err := request.Write(self.Conn); err != nil {
		return nil, err
	}
	response, err := http.ReadResponse(self.buffered, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK || response.Header.Get(bloggerHeaderWriter) != self.server.device.Name {
		return nil, fmt.Errorf("%s answered %d", self.server.device.Name, response.StatusCode)
	}
	return body, nil
}

// count visitors come and stay with the article open. Answers them by server. Whoever is still there as the case ends
// leaves before the servers and the world do: tlsedge's block waits out a visitor who does not, for longer than its stop
// is given.
func (self *userWeb3Blog) stay(ctx context.Context, t testing.TB, article *bloggerArticle, content []byte, count int) map[*bloggerWriter][]*userWeb3Visit {
	t.Helper()
	held := map[*bloggerWriter][]*userWeb3Visit{}
	for index := range count {
		visit, err := self.visit(ctx)
		if err != nil {
			t.Fatalf("visitor %d of %d: %v", index+1, count, err)
		}
		userVariantCleanup(t, func() { visit.conn.Close() })
		if body, err := visit.read(ctx, article, false); err != nil || !bytes.Equal(body, content) {
			t.Fatalf("visitor %d of %d did not get the article: %v", index+1, count, err)
		}
		held[visit.server] = append(held[visit.server], visit)
	}
	return held
}

// The visitors read the article once more and leave: each reads its connection to the end the server gives it, so
// nothing is on the way when it closes. Holds the edge's two sides of each to the same bytes.
func (self *userWeb3Blog) leave(ctx context.Context, t testing.TB, article *bloggerArticle, content []byte, visits []*userWeb3Visit) {
	t.Helper()
	for _, visit := range visits {
		body, err := visit.read(ctx, article, true)
		if err != nil || !bytes.Equal(body, content) {
			t.Fatalf("a visitor of %s did not get the article before leaving: %v", visit.server.device.Name, err)
		}
		if _, err := io.Copy(io.Discard, visit.buffered); err != nil {
			t.Fatalf("%s did not end a visitor's stream: %v", visit.server.device.Name, err)
		}
		if _, err := io.Copy(io.Discard, visit.conn); err != nil {
			t.Fatalf("the edge did not end a visitor's connection: %v", err)
		}
		visit.conn.Close()
		up, down := visit.conn.wire.both()
		carried := self.edge.find(up)
		if carried == nil {
			t.Fatal("the edge opened no stream for a visitor's connection")
		}
		if carriedUp, carriedDown := carried.both(); !bytes.Equal(up, carriedUp) || !bytes.Equal(down, carriedDown) {
			t.Fatalf("the edge changed a connection: %d bytes sent and %d passed on, %d answered and %d passed back", len(up), len(carriedUp), len(carriedDown), len(down))
		}
	}
}

// The article as its writer committed it, once a visitor gets it through the edge.
func (self *userWeb3Blog) awaitSite(ctx context.Context, t testing.TB, article *bloggerArticle) []byte {
	t.Helper()
	var content bytes.Buffer
	if _, err := article.writer.client.Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: article.path, Fresh: true}, &content); err != nil {
		t.Fatal(err)
	}
	var visit *userWeb3Visit
	if err := s5Wait(ctx, func() error {
		var err error
		visit, err = self.visit(ctx)
		return err
	}); err != nil {
		self.world.FailProgress(t, "reach the blog through the edge", err, nil)
	}
	self.leave(ctx, t, article, content.Bytes(), []*userWeb3Visit{visit})
	return content.Bytes()
}

// How many of the visits server has only as the backup of their Find: sockets picked the other of two servers, the open to
// it failed, and the edge opened the backup's before the visitor's first byte, which §9.6 allows. A visit on a primary
// ticket is where the pick itself sent it, and is not counted.
func (self *userWeb3Blog) failedOver(t testing.TB, visits map[*bloggerWriter][]*userWeb3Visit, server *bloggerWriter) int {
	t.Helper()
	count := 0
	for _, visit := range visits[server] {
		up, _ := visit.conn.wire.both()
		carried := self.edge.find(up)
		if carried == nil {
			t.Fatal("the edge opened no stream for a visitor's connection")
		}
		if carried.backup {
			count++
		}
	}
	return count
}

// What the picks went by, for a spread that is not as it should be: each server's lease as sockets holds it now, the
// primary tickets given for it since its last report, and how long each of the visits took to stand. A server that reported
// none and has a ticket for each new visitor, but not each visitor, was picked every time and an open to it failed: that
// visitor took the backup. With fewer tickets the pick itself chose another server.
func (self *userWeb3Blog) describePicks(ctx context.Context, visits map[*bloggerWriter][]*userWeb3Visit) string {
	leases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(self.network.NetworkId), []byte(self.settings.socketName()))
	if err != nil {
		return fmt.Sprintf("the leases could not be read: %v", err)
	}
	lines := []string{}
	for _, server := range self.servers {
		clientId := connect.Id(server.device.Sidecar().Identity().ClientId)
		index := slices.IndexFunc(leases, func(lease *socketsservice.SocketStoreListener) bool {
			return lease.Candidate.ListenerClientId == clientId
		})
		if index < 0 {
			lines = append(lines, server.device.Name+" holds no lease")
			continue
		}
		lease := leases[index].Candidate
		issued, excluded := []string{}, 0
		for _, share := range lease.DialerClientIdShares {
			for _, issueMillis := range share.PrimaryIssueMillis {
				if lease.ReportMillis <= issueMillis {
					issued = append(issued, time.UnixMilli(issueMillis).Format("15:04:05.000"))
				}
			}
			excluded += share.Exclusion.ConsecutiveCount
		}
		took := []string{}
		for _, visit := range visits[server] {
			took = append(took, visit.took.Round(time.Millisecond).String())
		}
		lines = append(lines, fmt.Sprintf("%s serving %t reported %d at %s, primary tickets since %q, excluded %d times, ejected %d times, visits took %q",
			server.device.Name, lease.Serving, lease.ReportedInflight, time.UnixMilli(lease.ReportMillis).Format("15:04:05.000"),
			issued, excluded, lease.Ejection.ConsecutiveCount, took))
	}
	return strings.Join(lines, " | ")
}

// The server's lease once it is as ready says.
func (self *userWeb3Blog) awaitLease(ctx context.Context, t testing.TB, server *bloggerWriter, state string, ready func(lease *socketsservice.SocketCandidate) bool) *socketsservice.SocketCandidate {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return waitForWeb3PublisherLease(waitCtx, t, self.bloggerBlog, server, state, func(lease *socketsservice.SocketStoreListener) bool {
		return lease != nil && lease.Candidate.Serving && ready(lease.Candidate)
	}).Candidate
}

// See the file's comment.
func TestE2eUserWeb3Spread(t *testing.T) {
	run := newUserVariantRun(t, "WEB-3", userVariantHosted)
	closing := newCaseClose(t, "WEB-3", defaultPebbleCaseCloseSettings("WEB-3"))
	e2eTestEnv().Run(t, func(t testing.TB) {
		blog, ctx := openUserWeb3Blog(t, closing, nil)
		article := blog.writers[0].articles[0]
		first, second, large := blog.servers[0], blog.servers[1], blog.servers[2]
		large.weight = 200 // twice the default share
		for _, server := range []*bloggerWriter{first, second} {
			if _, err := server.start(ctx); err != nil {
				t.Fatal(err)
			}
		}
		content := blog.awaitSite(ctx, t, article)

		// by load: two servers of one weight are each compared for every stream, so the one that holds fewer gets it
		held := blog.stay(ctx, t, article, content, 10)
		stayed := time.Now()
		if len(held[first]) < 3 || len(held[second]) < 3 {
			t.Fatalf("ten visitors went %d and %d to two servers of one weight", len(held[first]), len(held[second]))
		}
		blog.leave(ctx, t, article, content, held[first])
		left := time.Now()
		blog.awaitLease(ctx, t, first, "reported empty", func(lease *socketsservice.SocketCandidate) bool {
			return left.UnixMilli() < lease.ReportMillis && lease.ReportedInflight == 0
		})
		// a pick adds to a server's report the tickets given since, so a visitor who came while the report was on its way is
		// in neither: the other server's own count is waited for too, and each pick then compares none with all it holds
		blog.awaitLease(ctx, t, second, "reported its visitors", func(lease *socketsservice.SocketCandidate) bool {
			return stayed.UnixMilli() < lease.ReportMillis && lease.ReportedInflight == len(held[second])
		})
		next := blog.stay(ctx, t, article, content, 3)
		failedOverCount := blog.failedOver(t, next, second)
		if len(next[first])+failedOverCount != 3 || 1 < failedOverCount {
			t.Fatalf("%d of three new visitors went to the server that held none and %d to the other, holding %d, after an open to the first failed: %s",
				len(next[first]), failedOverCount, len(held[second]), blog.describePicks(ctx, next))
		}
		if 0 < failedOverCount {
			t.Logf("sockets picked the server that held none for each new visitor, and an open to it failed: %s", blog.describePicks(ctx, next))
		}

		// by weight: a server of twice the share joins
		if _, err := large.start(ctx); err != nil {
			t.Fatal(err)
		}
		blog.awaitLease(ctx, t, large, "serving at its weight", func(lease *socketsservice.SocketCandidate) bool { return lease.Weight == 200 })
		joined := blog.stay(ctx, t, article, content, 24)
		counts := map[*bloggerWriter]int{first: len(next[first]) + len(joined[first]), second: len(held[second]) + len(next[second]) + len(joined[second]), large: len(joined[large])}
		t.Logf("streams held at weights 100, 100 and 200: %d, %d and %d", counts[first], counts[second], counts[large])
		if counts[large] <= counts[first] || counts[large] <= counts[second] || counts[large] < 10 {
			t.Fatalf("the server of twice the weight holds %d streams, the others %d and %d", counts[large], counts[first], counts[second])
		}
		blog.leave(ctx, t, article, content, held[second])
		for _, visits := range []map[*bloggerWriter][]*userWeb3Visit{next, joined} {
			for _, server := range blog.servers {
				blog.leave(ctx, t, article, content, visits[server])
			}
		}
		if run.Chaos {
			if err := blog.world.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			blog.awaitSite(ctx, t, article)
			run.AddFaults(1)
		}

		// every connection has ended: what the edge carried is what the network pays
		carriedByteCount := int64(0)
		for _, wire := range blog.edge.all() {
			up, down := wire.both()
			carriedByteCount += int64(len(up) + len(down))
		}
		for _, server := range blog.servers {
			server.stop()
		}
		for _, name := range blog.settings.FinalDrainBlocks {
			if err := blog.world.Restart(name); err != nil {
				blog.world.FailProgress(t, name+"'s restart for its drain", err, nil)
			}
		}
		ledgers, err := blog.world.ReadLedgers(ctx, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		ledger := ledgers.Networks[blog.network.NetworkId]
		if ledger == nil || ledger.Spent || ledger.BalanceByteCount < 0 {
			t.Fatalf("the network's balance at the end: %+v", ledger)
		}
		if metered := ledgers.Meters.ByteCount(blog.network.NetworkId, sidecar.QuotaMeterTls); carriedByteCount == 0 || metered != carriedByteCount {
			t.Fatalf("the edge carried %d bytes and metered %d: %s", carriedByteCount, metered, ledgers.Meters.Describe(blog.network.NetworkId))
		}
		if total := ledgers.Meters.TotalByteCount(blog.network.NetworkId); total != ledger.DebitedByteCount() {
			t.Fatalf("the balance was debited %d bytes and the meters hold %d: %s", ledger.DebitedByteCount(), total, ledgers.Meters.Describe(blog.network.NetworkId))
		}
		finishUserWeb3Blog(ctx, t, closing, blog.bloggerBlog, content, nil, carriedByteCount)
		run.Complete()
	})
}

// One server's clock is ten minutes ahead from its first start, §22.8's bound on a clock. It enrolls, and the server
// admitted after it gets its keys at once though this one may deliver them; it listens, takes the edge's tickets, renews
// its lease and hears the editor as the others do.
func TestE2eUserWeb3WrongClock(t *testing.T) {
	run := newUserVariantRun(t, "WEB-3", userVariantHosted)
	closing := newCaseClose(t, "WEB-3", defaultPebbleCaseCloseSettings("WEB-3"))
	e2eTestEnv().Run(t, func(t testing.TB) {
		clock := sidecartest.NewCaseClock(nil, nil)
		const wrongName = "harbor-2"
		blog, ctx := openUserWeb3Blog(t, closing, func(name string, settings *sidecar.SidecarSettings) {
			if name == wrongName {
				settings.Clock = clock.Skewed(name, sidecar.GkmClockSkew)
			}
		})
		var wrong *bloggerWriter
		for _, server := range blog.servers {
			if server.device.Name == wrongName {
				wrong = server
			}
			if _, err := server.start(ctx); err != nil {
				blog.world.FailProgress(t, server.device.Name+" listens", err, nil)
			}
		}
		if wrong == nil {
			t.Fatalf("no server is %s, whose clock is wrong", wrongName)
		}
		editor := blog.writers[0]
		article := editor.articles[0]
		content := blog.awaitSite(ctx, t, article)
		visitWeb3Publishers(ctx, t, blog.bloggerBlog, blog.tls, article.id, content, bloggerSourceCache, len(blog.servers))

		// a visitor stays with it over two renewals of its lease
		var visit *userWeb3Visit
		for range 64 {
			visitor, err := blog.visit(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if visitor.server == wrong {
				visit = visitor
				break
			}
			visitor.conn.Close()
		}
		if visit == nil {
			t.Fatal("no visitor reached the server whose clock is wrong")
		}
		defer visit.conn.Close()
		if body, err := visit.read(ctx, article, false); err != nil || !bytes.Equal(body, content) {
			t.Fatalf("a visitor came to the server whose clock is wrong: %v", err)
		}
		lease := blog.awaitLease(ctx, t, wrong, "serving", func(*socketsservice.SocketCandidate) bool { return true })
		blog.awaitLease(ctx, t, wrong, "renewed twice", func(renewed *socketsservice.SocketCandidate) bool {
			return renewed.ListenId == lease.ListenId && lease.LeaseExpireMillis+(20*time.Second).Milliseconds() < renewed.LeaseExpireMillis
		})
		if body, err := visit.read(ctx, article, false); err != nil || !bytes.Equal(body, content) {
			t.Fatalf("the visitor of the server whose clock is wrong: %v", err)
		}

		const editedText = "The harbor's reading room opens at noon."
		edit, err := editor.write(ctx, article, editedText)
		if err != nil {
			t.Fatal(err)
		}
		waitForWeb3Edit(ctx, t, blog.servers, edit)
		edited := bloggerArticleBody(article, edit.version, editedText)
		visitWeb3Publishers(ctx, t, blog.bloggerBlog, blog.tls, article.id, edited, bloggerSourceEvs, len(blog.servers))
		blog.leave(ctx, t, article, edited, []*userWeb3Visit{visit})
		if run.Chaos {
			if err := blog.world.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			blog.awaitSite(ctx, t, article)
			visitWeb3Publishers(ctx, t, blog.bloggerBlog, blog.tls, article.id, edited, bloggerSourceCache, len(blog.servers))
			run.AddFaults(1)
		}
		finishUserWeb3Blog(ctx, t, closing, blog.bloggerBlog, content, nil, int64(len(blog.servers)*len(edited)))
		run.Complete()
	})
}
