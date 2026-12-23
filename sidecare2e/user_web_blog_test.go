//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The hosted WEB-3 article path, using the Blogger fixture's signed standing publication and encrypted shared repo.
// One editor and three serving sidecars share one DNS name. Twenty visitors read through the actual TLS edge and
// socket listeners across edits, a publisher drain and return, and the EVS and TLS-edge restarts.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/socketsservice"
)

// A returning publisher reads the editor's signed history and serves the exact newest revision over HTTPS.
func TestE2eUserWeb3(t *testing.T) {
	requireLoopbackOnly(t, "the hosted blog fixture")
	qualification := readUserWeb3Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserWeb3Hosted(t, true, qualification)
}

// An edit invalidates every publisher's warm cache. A draining publisher finishes the existing HTTPS stream
// while new streams of the same article reach the remaining publishers. An untouched article remains
// readable from EVS after it restarts, and new visitors still reach publishers after the edge restarts.
func TestE2eUserWeb3HostedEditAndDrain(t *testing.T) {
	runUserWeb3Hosted(t, false, nil)
}

// Runs the hosted edit and drain control, with a signed rejoin witness for the exact case.
func runUserWeb3Hosted(t *testing.T, verifyRejoin bool, qualification *userWeb3Qualification) {
	t.Helper()
	const publisherCount = 3
	const visitorCount = 20
	settings := defaultBloggerSettings()
	settings.ArticlesPerWriter = 2
	worldSettings := DefaultWorldSettings()
	worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns, WorldBlockDnsedge, WorldBlockTlsedge}
	closing := newCaseClose(t, "WEB-3", defaultPebbleCaseCloseSettings("WEB-3"))
	worldSettings.CaseClose = closing
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()
		socketCalls, err := installBloggerSocketCalls(world, settings.SocketCalls)
		if err != nil {
			t.Fatal(err)
		}
		network, err := world.AddNetwork(ctx, "harbor", publisherCount+1, nil)
		if err != nil {
			world.FailProgress(t, "enroll the editor and publishers", err, nil)
		}
		blog, err := newBloggerBlog(ctx, world, settings, network, 0, visitorCount, socketCalls)
		if err != nil {
			world.FailProgress(t, "prepare the shared blog", err, nil)
		}
		for _, writer := range blog.writers {
			defer writer.subscription.Close()
			defer writer.stop()
		}
		if err := blog.publish(ctx); err != nil {
			world.FailProgress(t, "publish the blog's name", err, nil)
		}
		editor := blog.writers[0]
		publishers := blog.writers[1:]
		article := editor.articles[0]
		coldArticle := editor.articles[1]
		roots := x509.NewCertPool()
		for _, publisher := range publishers {
			server, err := publisher.start(ctx)
			if err != nil {
				world.FailProgress(t, "open a publisher's HTTPS listener", err, nil)
			}
			leaf, err := x509.ParseCertificate(publisher.certificate.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			roots.AddCert(leaf)
			if expires := server.listener.GrantExpires(); !expires.IsZero() {
				t.Fatalf("a standing publish returned a per-decision expiry of %v", expires)
			}
		}
		if err := blog.awaitRoute(ctx); err != nil {
			world.FailProgress(t, "reach the blog through TLS edge", err, nil)
		}
		clientTls := &tls.Config{
			ServerName: blog.serverName,
			RootCAs:    roots,
			MinVersion: tls.VersionTLS13,
			NextProtos: settings.Alpns,
		}
		var firstBody bytes.Buffer
		if _, err := editor.client.Repo(blog.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: article.path, Fresh: true}, &firstBody); err != nil {
			t.Fatalf("read the committed first article: %v", err)
		}
		var coldBody bytes.Buffer
		if _, err := editor.client.Repo(blog.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: coldArticle.path, Fresh: true}, &coldBody); err != nil {
			t.Fatalf("read the second committed article before the restart: %v", err)
		}
		visitWeb3Publishers(ctx, t, blog, clientTls, article.id, firstBody.Bytes(), bloggerSourceCache, publisherCount)

		const editedText = "The harbor's reading room opens at noon."
		edit, err := editor.write(ctx, article, editedText)
		if err != nil {
			t.Fatal(err)
		}
		waitForWeb3Edit(ctx, t, publishers, edit)
		editedBody := bloggerArticleBody(article, edit.version, editedText)
		visitWeb3Publishers(ctx, t, blog, clientTls, article.id, editedBody, bloggerSourceEvs, publisherCount)
		t.Log("All three publishers served the editor's signed change after their caches cleared.")
		qualification.recoverAt(ctx, t, 2, "editor_change", publishers, clientTls, article, editedBody)

		missing := dialWeb3Visitor(ctx, t, blog.readers[0], clientTls)
		missing.get(ctx, t, "article-never-published", http.StatusNotFound, nil)
		missing.Close()

		held := dialWeb3Visitor(ctx, t, blog.readers[1], clientTls)
		defer held.Close()
		held.get(ctx, t, article.id, http.StatusOK, editedBody)
		drainCtx, cancelDrain := context.WithTimeout(ctx, 2*settings.SettleTimeout)
		drained := make(chan struct{})
		var drainErr error
		go func() {
			defer close(drained)
			drainErr = held.publisher.currentServer().listener.Drain(drainCtx)
		}()
		defer func() {
			cancelDrain()
			<-drained
		}()
		drainingLease := waitForWeb3PublisherLease(drainCtx, t, blog, held.publisher, "draining", func(lease *socketsservice.SocketStoreListener) bool {
			return lease != nil && lease.Candidate.Draining
		})
		for _, reader := range blog.readers {
			visit := dialWeb3Visitor(drainCtx, t, reader, clientTls)
			func() {
				defer visit.Close()
				if visit.publisher == held.publisher {
					t.Fatal("a new stream reached the draining publisher")
				}
				visit.get(drainCtx, t, article.id, http.StatusOK, editedBody)
			}()
		}
		held.get(drainCtx, t, article.id, http.StatusOK, editedBody)
		select {
		case <-drained:
			t.Fatalf("the listener finished draining with its visitor still connected: %v", drainErr)
		default:
		}
		held.Close()
		select {
		case <-drained:
			if drainErr != nil {
				t.Fatalf("finish the listener's drain: %v", drainErr)
			}
		case <-drainCtx.Done():
			t.Fatalf("the listener stayed in drain after its last visitor left: %v", drainCtx.Err())
		}
		waitForWeb3PublisherLease(drainCtx, t, blog, held.publisher, "removed", func(lease *socketsservice.SocketStoreListener) bool {
			return lease == nil
		})
		t.Logf("%s finished its existing stream while %d fresh visitors read from the other publishers", held.publisher.device.Name, visitorCount)

		if err := world.Restart(WorldBlockEvs); err != nil {
			world.FailProgress(t, "restart the blog's EVS host", err, nil)
		}
		visitWeb3Publishers(ctx, t, blog, clientTls, coldArticle.id, coldBody.Bytes(), bloggerSourceEvs, publisherCount-1)
		t.Log("Both remaining publishers read the previously unvisited article from EVS after its host restarted.")

		if err := world.Restart(WorldBlockTlsedge); err != nil {
			world.FailProgress(t, "restart the blog's TLS edge", err, nil)
		}
		if err := blog.awaitRoute(ctx); err != nil {
			world.FailProgress(t, "reach the blog after the TLS edge restart", err, nil)
		}
		visitWeb3Publishers(ctx, t, blog, clientTls, coldArticle.id, coldBody.Bytes(), bloggerSourceCache, publisherCount-1)
		t.Log("Fresh sessions reached both publishers through the restarted edge and read the complete article.")
		carriedByteCount := int64(visitorCount * len(editedBody))
		if !verifyRejoin {
			finishUserWeb3Blog(ctx, t, closing, blog, firstBody.Bytes(), nil, carriedByteCount)
			return
		}

		// The editor writes while the drained app is stopped and the returning device verifies both versions.
		publisher := held.publisher
		active := make([]*bloggerWriter, 0, publisherCount-1)
		for _, candidate := range publishers {
			if candidate != publisher {
				active = append(active, candidate)
			}
		}
		qualification.recoverAt(ctx, t, 0, "tls_edge_return", active, clientTls, coldArticle, coldBody.Bytes())
		oldListenId := drainingLease.Candidate.ListenId
		author := article.writer.device.Sidecar().Identity()
		reader := publisher.device.Sidecar().Identity()
		if reader.SidecarId == author.SidecarId || reader.ClientId == author.ClientId || oldListenId == (connect.Id{}) {
			t.Fatal("the rejoin requires a real prior listener on a separate enrolled device")
		}
		oldServer := publisher.currentServer()
		publisher.stop()
		if oldServer == nil || publisher.currentServer() != nil || oldServer.stopTime().IsZero() {
			t.Fatal("the drained publisher's previous application run did not stop")
		}
		peer := dialWeb3Visitor(ctx, t, blog.readers[0], clientTls)
		defer peer.Close()
		if peer.publisher == publisher {
			t.Fatal("a new visitor reached the stopped publisher")
		}
		peer.get(ctx, t, article.id, http.StatusOK, editedBody)

		want := bloggerArticleBody(article, edit.version+1, "The harbor's reading room opens at ten.")
		write, err := article.writer.client.Repo(blog.repoId).Write(ctx, &sidecar.EvsWriteArgs{
			Path:    article.path,
			Content: bytes.NewReader(want),
			Size:    int64(len(want)),
		})
		answeredAt := time.Now()
		if err != nil {
			t.Fatalf("write the latest revision while %s is away: %v", publisher.device.Name, err)
		}
		if write.PathVersion <= edit.pathVersion || write.Version <= edit.refVersion || write.PushId == (sidecar.Id{}) {
			t.Fatal("the editor's write did not commit a new article revision")
		}
		waitForWeb3Edit(ctx, t, active, &bloggerCommit{article: article, refVersion: write.Version, answeredAt: answeredAt})

		repo := publisher.client.Repo(blog.repoId)
		readArgs := sidecar.EvsReadArgs{RefId: &blog.refId, Path: article.path, Fresh: true, MaxByteCount: int64(blog.settings.BodyMaxByteCount)}
		historyArgs := readArgs
		historyArgs.Version = edit.pathVersion
		var historyBody bytes.Buffer
		history, err := repo.ReadVersion(ctx, &historyArgs, &historyBody)
		if err != nil {
			t.Fatalf("verify %s's historical revision: %v", publisher.device.Name, err)
		}
		var latestBody bytes.Buffer
		latest, err := repo.ReadHead(ctx, &readArgs, &latestBody)
		if err != nil {
			t.Fatalf("verify %s's newest revision: %v", publisher.device.Name, err)
		}
		for _, version := range []*sidecar.EvsFileInfo{history, latest} {
			if version.RefId != blog.refId || version.Path != article.path || version.SignerSidecarId != author.SidecarId || version.ClientId != author.ClientId {
				t.Fatalf("%s read a revision outside the editor's signed path and ref", publisher.device.Name)
			}
		}
		if history.Version != edit.pathVersion || history.CommitVersion != edit.refVersion || history.PushId == (sidecar.Id{}) ||
			history.PushId == write.PushId || !bytes.Equal(historyBody.Bytes(), editedBody) {
			t.Fatalf("%s's historical read disagreed with the previous edit at ref version %d", publisher.device.Name, edit.refVersion)
		}
		if latest.Version != write.PathVersion || latest.CommitVersion != write.Version || latest.HeadVersion != write.Version ||
			latest.PushId != write.PushId || !bytes.Equal(latestBody.Bytes(), want) {
			t.Fatalf("%s's current read disagreed with the editor's exact signed push at ref version %d", publisher.device.Name, write.Version)
		}

		server, err := publisher.start(ctx)
		if err != nil {
			t.Fatalf("rejoin %s to the public name: %v", publisher.device.Name, err)
		}
		if server.run != oldServer.run+1 || len(server.entrySnapshot()) != 0 || !server.listener.GrantExpires().IsZero() {
			t.Fatal("the returning publisher did not open a cold run under its standing publication")
		}
		func() {
			leaseCtx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
			defer cancel()
			waitForWeb3PublisherLease(leaseCtx, t, blog, publisher, "serving", func(lease *socketsservice.SocketStoreListener) bool {
				if lease == nil || !lease.Candidate.Serving || lease.Candidate.Draining || lease.Candidate.LeaseExpireMillis <= time.Now().UnixMilli() {
					return false
				}
				if lease.SidecarId == nil || *lease.SidecarId != connect.Id(reader.SidecarId) ||
					lease.Candidate.ListenId == oldListenId || lease.Candidate.ListenId == (connect.Id{}) {
					t.Fatal("the registrar's serving lease does not name a fresh listen by the returning device")
				}
				return true
			})
		}()

		visited := map[*bloggerWriter]bool{}
		for index := range 3 * len(blog.readers) {
			visit := dialWeb3Visitor(ctx, t, blog.readers[index%len(blog.readers)], clientTls)
			func() {
				defer visit.Close()
				source, run := visit.get(ctx, t, article.id, http.StatusOK, latestBody.Bytes())
				if visit.publisher == publisher {
					if run != strconv.Itoa(server.run) {
						t.Fatalf("the returning publisher answered from run %q, want %d", run, server.run)
					}
					if !visited[publisher] && source != bloggerSourceEvs {
						t.Fatal("the returning publisher's first visit did not read the verified current revision from EVS")
					}
				}
				visited[visit.publisher] = true
			}()
			if len(blog.readers) <= index+1 && len(visited) == len(blog.writers)-1 {
				break
			}
		}
		if !visited[publisher] || len(visited) != len(blog.writers)-1 {
			t.Fatalf("the current revision reached %d of %d publishers, including the returning publisher: %t", len(visited), len(blog.writers)-1, visited[publisher])
		}
		peer.get(ctx, t, article.id, http.StatusOK, latestBody.Bytes())
		peer.Close()
		t.Logf("%s rejoined under a fresh lease and served signed revision %d. All %d visitors and the held peer stream read that revision.", publisher.device.Name, write.Version, len(blog.readers))
		qualification.recoverAt(ctx, t, 1, "signed_publisher_return", publishers, clientTls, article, latestBody.Bytes())
		// the write while the server was away went past the editor's own count
		finishUserWeb3Blog(ctx, t, closing, blog, firstBody.Bytes(), map[*bloggerArticle]int{article: 1}, carriedByteCount)
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// One HTTPS connection via the real load balancer and TLS edge, pinned to the fixture's listener certificates.
type web3Visitor struct {
	*tls.Conn
	publisher    *bloggerWriter
	buffered     *bufio.Reader
	visitTimeout time.Duration
}

// Opens a real listener stream and identifies the publisher from its verified certificate.
func dialWeb3Visitor(ctx context.Context, t testing.TB, reader *bloggerReader, clientTls *tls.Config) *web3Visitor {
	t.Helper()
	blog := reader.blog
	dialCtx, cancel := context.WithTimeout(ctx, blog.settings.VisitTimeout)
	defer cancel()
	conn, err := blog.world.DialLb(dialCtx, reader.nextSource(), netip.AddrPortFrom(blog.world.Settings().LbAddress, worldTlsPort))
	if err != nil {
		t.Fatalf("dial the blog's public name: %v", err)
	}
	client := tls.Client(conn, clientTls)
	if err := client.HandshakeContext(dialCtx); err != nil {
		conn.Close()
		t.Fatalf("complete the blog's HTTPS handshake: %v", err)
	}
	leaf := client.ConnectionState().PeerCertificates[0]
	digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	publisher := blog.writerOfSpki(digest[:])
	if publisher == nil {
		client.Close()
		t.Fatal("the HTTPS stream reached an unrecognized publisher")
	}
	return &web3Visitor{Conn: client, publisher: publisher, buffered: bufio.NewReader(client), visitTimeout: blog.settings.VisitTimeout}
}

// Makes a normal request on this stream. Each request leaves the connection available for another HTTP request.
func (self *web3Visitor) get(ctx context.Context, t testing.TB, articleId string, status int, content []byte) (source string, run string) {
	t.Helper()
	requestCtx, cancel := context.WithTimeout(ctx, self.visitTimeout)
	defer cancel()
	deadline, _ := requestCtx.Deadline()
	if err := self.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "https://"+self.publisher.blog.serverName+bloggerArticlePathPrefix+articleId, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := request.Write(self.Conn); err != nil {
		t.Fatalf("request the article from %s: %v", self.publisher.device.Name, err)
	}
	response, err := http.ReadResponse(self.buffered, request)
	if err != nil {
		t.Fatalf("read the response from %s: %v", self.publisher.device.Name, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(self.publisher.blog.settings.BodyMaxByteCount)+1))
	if err != nil || response.StatusCode != status || response.Header.Get(bloggerHeaderWriter) != self.publisher.device.Name {
		t.Fatalf("read the article from %s: status %d, want %d (%v)", self.publisher.device.Name, response.StatusCode, status, err)
	}
	if status == http.StatusOK && !bytes.Equal(body, content) {
		t.Fatalf("%s returned a different article body than the committed content", self.publisher.device.Name)
	}
	return response.Header.Get(bloggerHeaderSource), response.Header.Get(bloggerHeaderRun)
}

// Exercises all twenty visitors and allows extra routes to observe every publisher in the requested cache state.
func visitWeb3Publishers(ctx context.Context, t testing.TB, blog *bloggerBlog, clientTls *tls.Config, articleId string, content []byte, source string, publisherCount int) {
	t.Helper()
	publishers := map[*bloggerWriter]bool{}
	for index := range 3 * len(blog.readers) {
		visit := dialWeb3Visitor(ctx, t, blog.readers[index%len(blog.readers)], clientTls)
		func() {
			defer visit.Close()
			if actual, _ := visit.get(ctx, t, articleId, http.StatusOK, content); actual == source {
				publishers[visit.publisher] = true
			}
		}()
		if len(blog.readers) <= index+1 && len(publishers) == publisherCount {
			return
		}
	}
	t.Fatalf("%d of %d publishers served the article from %s", len(publishers), publisherCount, source)
}

// All publishers must observe the editor's exact signed change within the existing blogger hint bound.
func waitForWeb3Edit(ctx context.Context, t testing.TB, publishers []*bloggerWriter, edit *bloggerCommit) {
	t.Helper()
	hintCtx, cancel := context.WithDeadline(ctx, edit.answeredAt.Add(edit.article.blog.settings.SettleTimeout))
	defer cancel()
	signer := edit.article.writer.device.Sidecar().Identity().SidecarId
	for _, publisher := range publishers {
		server := publisher.currentServer()
		for {
			_, changed := server.changeCount.Get()
			var observed *bloggerClear
			for _, clear := range server.clearList() {
				if clear.cause == bloggerClearChange && !clear.gap && clear.version == edit.refVersion && clear.signerSidecarId == signer {
					observed = clear
					break
				}
			}
			if observed != nil && !observed.at.After(edit.answeredAt.Add(edit.article.blog.settings.SettleTimeout)) {
				t.Logf("%s received the editor's EVS change at ref version %d within the hint bound", publisher.device.Name, edit.refVersion)
				break
			}
			select {
			case <-hintCtx.Done():
				t.Fatalf("%s did not receive the editor's EVS change at ref version %d within the hint bound", publisher.device.Name, edit.refVersion)
			case <-changed:
			}
		}
	}
}

// Waits for the requested state of this publisher's lease in the registrar's projection.
func waitForWeb3PublisherLease(ctx context.Context, t testing.TB, blog *bloggerBlog, publisher *bloggerWriter, state string, ready func(*socketsservice.SocketStoreListener) bool) *socketsservice.SocketStoreListener {
	t.Helper()
	store := model.NewSocketStore(nil, nil)
	clientId := connect.Id(publisher.device.Sidecar().Identity().ClientId)
	ticker := time.NewTicker(blog.settings.ReadRetryInterval)
	defer ticker.Stop()
	for {
		leases, err := store.ListListeners(ctx, connect.Id(blog.network.NetworkId), []byte(blog.settings.socketName()))
		if err != nil {
			t.Fatalf("read %s's socket lease: %v", publisher.device.Name, err)
		}
		var current *socketsservice.SocketStoreListener
		for _, lease := range leases {
			if lease.Candidate.ListenerClientId == clientId {
				current = lease
				break
			}
		}
		if ready(current) {
			return current
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the socket lease for %s did not reach %s: %v", publisher.device.Name, state, ctx.Err())
		case <-ticker.C:
		}
	}
}
