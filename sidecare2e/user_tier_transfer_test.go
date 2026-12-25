//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What crosses evs, for the TIER cases that check the transfer balance against it (TIER-21). Three counts of the same
// bytes meet here: the front's, which reads each body on its way between a device and evs once TLS has ended; the
// meter's own, by part (sidecart3.EvsUsageRecorder); and what §20.6's usage batches debited the network, as the
// ledger holds it. A case passes only where the three agree to the byte.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
)

// Bytes by the direction they crossed in.
type userTierTransferCount struct {
	requestHead  int64
	requestBody  int64
	responseHead int64
	responseBody int64
}

// Every byte of the calls together.
func (self *userTierTransferCount) total() int64 {
	return self.requestHead + self.requestBody + self.responseHead + self.responseBody
}

// What was added since earlier.
func (self userTierTransferCount) minus(earlier userTierTransferCount) userTierTransferCount {
	return userTierTransferCount{
		requestHead: self.requestHead - earlier.requestHead, requestBody: self.requestBody - earlier.requestBody,
		responseHead: self.responseHead - earlier.responseHead, responseBody: self.responseBody - earlier.responseBody,
	}
}

// What evs's block told its operator (10.8 item 17), summed by part for one network.
type userTierTransferMeter struct {
	*sidecart3.EvsUsageRecorder
}

// A meter that has recorded nothing yet.
func newUserTierTransferMeter() *userTierTransferMeter {
	return &userTierTransferMeter{EvsUsageRecorder: sidecart3.NewEvsUsageRecorder(nil)}
}

// The network's bytes and requests so far, a re-seed's left out as its balance leaves them out.
func (self *userTierTransferMeter) of(networkId server.Id) (count userTierTransferCount, requests int) {
	for _, record := range self.Transfers(connect.Id(networkId)) {
		if record.Reseed {
			continue
		}
		count.requestHead += record.RequestHeadByteCount
		count.requestBody += record.RequestBodyByteCount
		count.responseHead += record.ResponseHeadByteCount
		count.responseBody += record.ResponseBodyByteCount
		requests++
	}
	return count, requests
}

// The front between the devices and evs. It passes each request on, counts the bodies that cross it by the token's
// network, and holds every head and body to the case's forbidden bytes. Armed, it drops one upload's connection.
type userTierTransferFront struct {
	settings  *userTierTransferSettings
	t         testing.TB
	lb        http.Handler
	stateLock sync.Mutex
	networks  map[server.Id]*userTierTransferCount
	requests  map[server.Id]int
	// Requests still crossing, whose bytes the two sides may not have counted alike yet.
	open map[server.Id]int
	// The accepted segment uploads: what evs was told each is, by its id.
	segments map[string]int64
	forbid   map[string][]byte
	// The bytes of a segment upload to let through before its connection drops; 0 drops none.
	cutAfter int64
	// What crossed of the upload that was cut.
	cutByteCount int64
	left         map[server.Id]*userTierTransferLeft
	// The request bytes that crossed and evs did not count, as the network last settled.
	unread map[server.Id]int64
}

// The requests a device left before their end: the most the two sides' bodies may differ by for them, and how many got
// no reply from evs, which may not have seen them at all.
type userTierTransferLeft struct {
	requestByteCount  int64
	responseByteCount int64
	unanswered        int
}

// How the front waits for evs's meter.
type userTierTransferSettings struct {
	// How long evs may take to meter what the front carried, a watch that waits for news included.
	MeterTimeout time.Duration
	// How often the meter is read meanwhile.
	MeterInterval time.Duration
}

// The values the cases run with.
func defaultUserTierTransferSettings() *userTierTransferSettings {
	return &userTierTransferSettings{MeterTimeout: time.Minute, MeterInterval: 50 * time.Millisecond}
}

// Puts the front in place of the world's own, over the same running evs.
func newUserTierTransferFront(t testing.TB, world *World) *userTierTransferFront {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	front := &userTierTransferFront{
		settings: defaultUserTierTransferSettings(), t: t, lb: &worldLb{block: block}, networks: map[server.Id]*userTierTransferCount{}, requests: map[server.Id]int{},
		open: map[server.Id]int{}, segments: map[string]int64{}, forbid: map[string][]byte{},
		left: map[server.Id]*userTierTransferLeft{}, unread: map[server.Id]int64{},
	}
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, front); err != nil {
		t.Fatal(err)
	}
	return front
}

// The network a service token names.
func userTierTransferNetwork(r *http.Request) server.Id {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return server.Id{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	claims := &struct {
		NetworkId string `json:"network_id"`
	}{}
	if err != nil || json.Unmarshal(payload, claims) != nil {
		return server.Id{}
	}
	networkId, err := server.ParseId(claims.NetworkId)
	if err != nil {
		return server.Id{}
	}
	return networkId
}

// Drops the next segment upload's connection once byteCount of its body has crossed.
func (self *userTierTransferFront) cutNextUpload(byteCount int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cutAfter = byteCount
}

// What crossed of the upload that was cut, 0 while none was.
func (self *userTierTransferFront) cut() int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.cutByteCount
}

// Holds every byte that crosses from now on to not carrying value.
func (self *userTierTransferFront) forbidBytes(name string, value []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.forbid[name] = bytes.Clone(value)
}

// Counts what a request and its answer carry each way, and drops an upload where the case says so.
func (self *userTierTransferFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	networkId := userTierTransferNetwork(r)
	segment := ""
	if _, id, ok := strings.Cut(r.URL.Path, "/segments/"); ok && r.Method == http.MethodPut {
		segment = id
	}
	crossing := &userTierTransferCrossing{front: self, network: networkId, ResponseWriter: w}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.networks[networkId] == nil {
			self.networks[networkId], self.left[networkId] = &userTierTransferCount{}, &userTierTransferLeft{}
		}
		self.open[networkId]++
		self.requests[networkId]++
		if segment != "" && 0 < self.cutAfter && self.cutAfter < r.ContentLength {
			crossing.cutAfter, self.cutAfter = self.cutAfter, 0
		}
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.open[networkId]--
		crossing.endWithLock(r.Context().Err() != nil)
		if crossing.wasCut {
			self.cutByteCount = crossing.requestByteCount
		} else if segment != "" && 200 <= crossing.status && crossing.status < 300 {
			self.segments[segment] = r.ContentLength
		}
	}()
	head := &bytes.Buffer{}
	head.WriteString(r.URL.RequestURI())
	r.Header.Write(head)
	(&userTierTransferScan{front: self, name: r.Method + " " + r.URL.Path + " head"}).check(head.Bytes())
	crossing.response.front, crossing.response.name = self, r.Method+" "+r.URL.Path+" reply"
	if r.Body != nil {
		r.Body = &userTierTransferBody{ReadCloser: r.Body, crossing: crossing, scan: userTierTransferScan{front: self, name: r.Method + " " + r.URL.Path + " body"}}
	}
	self.lb.ServeHTTP(crossing, r)
	if crossing.dropped() {
		// the device sees its connection end, with no answer
		panic(http.ErrAbortHandler)
	}
}

// The front's bodies and requests of the network so far, and whether nothing of it is still crossing.
func (self *userTierTransferFront) of(networkId server.Id) (count userTierTransferCount, requests int, quiet bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if held := self.networks[networkId]; held != nil {
		count = *held
	}
	return count, self.requests[networkId], self.open[networkId] == 0
}

// The bytes of the segments the store accepted, each once.
func (self *userTierTransferFront) segmentByteCount() (total int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, byteCount := range self.segments {
		total += byteCount
	}
	return
}

// One request on its way across, and its reply's writer.
type userTierTransferCrossing struct {
	http.ResponseWriter
	front    *userTierTransferFront
	network  server.Id
	status   int
	response userTierTransferScan
	cutAfter int64
	// The reply's bytes the balancer handed on, and whether the device had closed it by then.
	responseByteCount int64
	closed            bool

	// The request body's own goroutine writes these, under the front's lock; the handler reads them too.
	requestByteCount int64
	wasCut           bool
}

// Counts a request that ended before its reply was read whole, its connection dropped or the device gone: the front
// saw bytes leave that evs may never have read, and evs may have written what reached no one.
func (self *userTierTransferCrossing) endWithLock(gone bool) {
	replied := !self.wasCut && self.status != 0 && self.status != http.StatusBadGateway
	replyByteCount, err := strconv.ParseInt(self.Header().Get("Content-Length"), 10, 64)
	if whole := replied && err == nil && replyByteCount == self.responseByteCount; whole || !self.wasCut && !self.closed && !gone {
		return
	}
	left := self.front.left[self.network]
	left.requestByteCount += self.requestByteCount
	switch {
	case !replied:
		// no reply came from evs: these are the balancer's own words for its lost upstream
		self.front.networks[self.network].responseBody -= self.responseByteCount
		left.responseByteCount += userTierTransferUnseenByteCount
		left.unanswered++
	case err != nil:
		left.responseByteCount += userTierTransferUnseenByteCount
	default:
		left.responseByteCount += max(0, replyByteCount-self.responseByteCount)
	}
}

// Whether the device's connection dropped on the way.
func (self *userTierTransferCrossing) dropped() bool {
	self.front.stateLock.Lock()
	defer self.front.stateLock.Unlock()
	return self.wasCut
}

// Keeps the status, and searches the head for what must not cross.
func (self *userTierTransferCrossing) WriteHeader(status int) {
	self.status = status
	head := &bytes.Buffer{}
	self.Header().Write(head)
	(&userTierTransferScan{front: self.front, name: self.response.name + " head"}).check(head.Bytes())
	self.ResponseWriter.WriteHeader(status)
}

// Counts the body, and searches it for what must not cross.
func (self *userTierTransferCrossing) Write(body []byte) (int, error) {
	n, err := self.ResponseWriter.Write(body)
	self.response.check(body)
	self.front.stateLock.Lock()
	defer self.front.stateLock.Unlock()
	// evs wrote all of it, whether or not the device still took it
	self.closed = self.closed || err != nil
	self.responseByteCount += int64(len(body))
	self.front.networks[self.network].responseBody += int64(len(body))
	return n, err
}

// See http.ResponseController.
func (self *userTierTransferCrossing) Unwrap() http.ResponseWriter {
	return self.ResponseWriter
}

// See http.Flusher.
func (self *userTierTransferCrossing) Flush() {
	if flusher, ok := self.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// The request's body as it crosses.
type userTierTransferBody struct {
	io.ReadCloser
	crossing *userTierTransferCrossing
	scan     userTierTransferScan
}

// Reads on, up to the byte the connection drops at.
func (self *userTierTransferBody) Read(body []byte) (int, error) {
	crossing := self.crossing
	if 0 < crossing.cutAfter {
		left := crossing.cutAfter - crossing.requestByteCount
		if left <= 0 {
			crossing.front.stateLock.Lock()
			defer crossing.front.stateLock.Unlock()
			crossing.wasCut = true
			return 0, io.ErrUnexpectedEOF
		}
		body = body[:min(int64(len(body)), left)]
	}
	n, err := self.ReadCloser.Read(body)
	if 0 < n {
		self.scan.check(body[:n])
		crossing.front.stateLock.Lock()
		defer crossing.front.stateLock.Unlock()
		crossing.requestByteCount += int64(n)
		crossing.front.networks[crossing.network].requestBody += int64(n)
	}
	return n, err
}

// Looks for the forbidden bytes in a stream, across its reads.
type userTierTransferScan struct {
	front *userTierTransferFront
	name  string
	tail  []byte
}

// Fails on a forbidden value in what crosses, also where two chunks share it.
func (self *userTierTransferScan) check(chunk []byte) {
	self.front.stateLock.Lock()
	defer self.front.stateLock.Unlock()
	longest := 0
	window := append(self.tail, chunk...)
	for name, value := range self.front.forbid {
		if bytes.Contains(window, value) {
			self.front.t.Errorf("%s reached evs in %s", name, self.name)
		}
		longest = max(longest, len(value))
	}
	self.tail = bytes.Clone(window[max(0, len(window)-max(0, longest-1)):])
}

// Waits until evs metered every request the devices sent the network's way, then returns the meter's count. The bodies
// agree to the byte, but for the requests a device left before their end.
func (self *userTierTransferFront) settled(ctx context.Context, meter *userTierTransferMeter, networkId server.Id) userTierTransferCount {
	self.t.Helper()
	settleCtx, cancel := context.WithTimeout(ctx, self.settings.MeterTimeout)
	defer cancel()
	tick := time.NewTicker(self.settings.MeterInterval)
	defer tick.Stop()
	for {
		// read last, so a request that ends meanwhile can only leave the front behind
		metered, meteredRequests := meter.of(networkId)
		front, requests, quiet := self.of(networkId)
		left := self.leftOf(networkId)
		unread, unseen := front.requestBody-metered.requestBody, metered.responseBody-front.responseBody
		if quiet && requests-left.unanswered <= meteredRequests && meteredRequests <= requests &&
			0 <= unread && unread <= left.requestByteCount && 0 <= unseen && unseen <= left.responseByteCount {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.unread[networkId] = unread
			return metered
		}
		select {
		case <-tick.C:
		case <-settleCtx.Done():
			self.t.Fatalf("the front carried %+v in %d requests, evs metered %+v in %d, and the requests a device left account for %+v",
				front, requests, metered, meteredRequests, left)
		}
	}
}

// The bytes of the network's requests that crossed the front and evs had not counted when settled last returned: of
// uploads whose connection dropped with their end still on its way.
func (self *userTierTransferFront) unreadOf(networkId server.Id) int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.unread[networkId]
}

// What the network's requests that a device left may make the two sides differ by.
func (self *userTierTransferFront) leftOf(networkId server.Id) userTierTransferLeft {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if left := self.left[networkId]; left != nil {
		return *left
	}
	return userTierTransferLeft{}
}

// The most evs may have written for a request whose reply never reached the front: a refusal, or a page of a log.
const userTierTransferUnseenByteCount = 64 * 1024

// How long the usage batches may take to land, one window of evs's producer and its report, and how often it is read.
const (
	userTierTransferSettleTimeout  = 2 * time.Minute
	userTierTransferSettleInterval = 500 * time.Millisecond
)

// A network's transfer once the usage batches caught up with the meter.
type userTierTransferPaid struct {
	// what crossed evs, all of it debited
	count userTierTransferCount
	// what every meter debited, evs's among them
	debited int64
	// what the network's live balances are down by, what its open contracts only hold reserved left out
	fell int64
}

// Waits as settledTransfer does, and checks the transfer balance fell by exactly the debits. Returns the bytes that
// crossed evs and were paid.
func (self *userTierStorageWorld) settleTransfer(ctx context.Context, meter *userTierTransferMeter, networkId server.Id) int64 {
	self.t.Helper()
	paid := self.settledTransfer(ctx, meter, networkId)
	if paid.fell != paid.debited {
		self.t.Fatalf("the transfer balance fell by %d bytes for debits of %d", paid.fell, paid.debited)
	}
	return paid.count.total()
}

// Waits until §20.6's usage batches have debited the network for every byte the meter counted, flushed as taskworker
// flushes them. The devices go on asking evs for news meanwhile, so the two meet at whatever the meter reads then,
// never past it.
func (self *userTierStorageWorld) settledTransfer(ctx context.Context, meter *userTierTransferMeter, networkId server.Id) *userTierTransferPaid {
	self.t.Helper()
	settleCtx, cancel := context.WithTimeout(ctx, userTierTransferSettleTimeout)
	defer cancel()
	tick := time.NewTicker(userTierTransferSettleInterval)
	defer tick.Stop()
	for {
		if err := worldFlushServiceDebits(settleCtx); err != nil {
			self.t.Fatal(err)
		}
		debited, err := worldAppliedServiceUsage(settleCtx, networkId)
		if err != nil {
			self.t.Fatal(err)
		}
		waiting, err := worldJournaledServiceDebits(settleCtx, networkId)
		if err != nil {
			self.t.Fatal(err)
		}
		fell, err := userTierBalanceFall(settleCtx, networkId)
		if err != nil {
			self.t.Fatal(err)
		}
		// read last, so a request that ends meanwhile can only leave the debits behind
		count, _ := meter.of(networkId)
		evs := debited[sidecar.QuotaMeterEvs]
		if count.total() < evs {
			self.t.Fatalf("evs debited the network %d bytes for the %d that crossed", evs, count.total())
		}
		if reported, _ := meter.Reported(connect.Id(networkId)); evs == count.total() && evs == reported && len(waiting) == 0 {
			if err := meter.Complete(); err != nil {
				self.t.Fatal(err)
			}
			total := int64(0)
			for _, byteCount := range debited {
				total += byteCount
			}
			return &userTierTransferPaid{count: count, debited: total, fell: fell}
		}
		select {
		case <-tick.C:
		case <-settleCtx.Done():
			self.t.Fatalf("the usage batches debited %d of the %d bytes that crossed, %v waiting: %v", evs, count.total(), waiting, settleCtx.Err())
		}
	}
}

// What the debits took from networkId's in-window balances, as the rows hold them. worldNetworkLedger reads what the
// network may still spend, which a contract between two of its devices lowers by all it reserves for as long as it is
// open, and which pays only what crossed, by a debit of its own (§20.6's relay meter).
func userTierBalanceFall(ctx context.Context, networkId server.Id) (fell int64, returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT COALESCE(SUM(start_balance_byte_count - balance_byte_count), 0)::bigint
				FROM transfer_balance
				WHERE network_id = $1 AND active = true AND start_time <= $2 AND $2 < end_time
			`, networkId, server.NowUtc())
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&fell))
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return fell, returnErr
}

// A file the team shares, and the member's device that may read it.
type userTierTeamFile struct {
	repoId sidecar.Id
	path   string
	body   []byte
	// the member's
	phone *userSdkPhone
}

// The Owner invites a member, whose laptop joins and admits their phone, and shares a repo holding one file with them.
func newUserTierTeamFile(ctx context.Context, t testing.TB, world *userTierStorageWorld, team *WorldTeam, byteCount int) *userTierTeamFile {
	t.Helper()
	owner := team.Owner.Devices()[0]
	member, laptop := addUserTeam5Member(ctx, t, world.World, team, owner, "cleo")
	repo, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create the team's repo: %v", err)
	}
	file := &userTierTeamFile{repoId: repo.RepoId(), path: "reports/quarter.bin", body: make([]byte, byteCount)}
	// seeded, so a run repeats byte for byte, and no compression shrinks it
	if _, err := rand.NewChaCha8([32]byte{21, 0xff}).Read(file.body); err != nil {
		t.Fatal(err)
	}
	if written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: file.path, Content: bytes.NewReader(file.body), Size: int64(byteCount)}); err != nil || written == nil {
		t.Fatalf("write the team's file: %+v, %v", written, err)
	}
	if _, err := team.Grant(ctx, owner, file.repoId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatalf("share the team's repo with the member: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, laptop, file.repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the member's laptop receives the repo's key: %v", err)
	}
	file.phone = openUserSdkPhoneWithRoot(ctx, t, world.space, strings.TrimPrefix(member.Root, "Bearer "), sdk.SidecarComponentEvs)
	received := false
	defer func() {
		if !received {
			file.phone.close(t)
		}
	}()
	userFindAdmitPhone(ctx, t, laptop, file.phone.app)
	userStoreCatchUp(ctx, t, file.phone)
	awaitPassiveVaultT3(t, ctx, "the team repo's key on the member's phone", func(context.Context) (bool, error) {
		return file.phone.app.Core().GkmHeldKey(file.repoId, 1) != nil, nil
	})
	received = true
	return file
}

// The app's charges and spend view, and ur's, show one hour of storage for amount and no other charge: what crossed
// evs is the transfer balance's, never credits.
func (self *userTierStorageWorld) checkStorageSpend(ctx context.Context, owner *userTierStorageOwner, amount int64) {
	self.t.Helper()
	raw, err := owner.phone.app.Compute().Charges("")
	view := &sidecar.ComputeChargesView{}
	if err != nil || json.Unmarshal([]byte(raw), view) != nil || len(view.Charges) != 1 || view.NextCursor != "" || view.Charges[0].Charge == nil ||
		view.Charges[0].Charge.Kind != sidecar.ComputeChargeKindStorage || view.Charges[0].Charge.AmountNanoUsd != amount {
		self.t.Fatalf("the app's charges are not the hour's %d nano-USD of storage: %v, %s", amount, err, raw)
	}
	raw, err = owner.phone.app.Compute().Spend("")
	self.checkStorageSpendView([]byte(raw), err, amount)
	printed, err := owner.cli.command(ctx, owner.cli.executable, "compute", "spend", "--json").CombinedOutput()
	self.checkStorageSpendView(printed, err, amount)
	text, err := owner.cli.command(ctx, owner.cli.executable, "compute", "spend").CombinedOutput()
	shown := sidecar.ComputeMoneyText(amount) + " in all"
	if err != nil || !strings.Contains(string(text), "all        "+shown) || !strings.Contains(string(text), "storage (storage)  "+shown) {
		self.t.Fatalf("ur compute spend: %v, %s", err, text)
	}
}

// `ur compute spend` for a person whose network is on Community: api knows none of its devices, so ur reads the spend
// with its owner's own sign-in, which Dana allows for that one read (DESIGN-COMPUTE 14). It shows amount of storage and
// no other charge.
func (self *userTierStorageWorld) checkSignedInStorageSpend(ctx context.Context, owner *userVariantWorld, amount int64) {
	self.t.Helper()
	// the plan sheet, which says that the network is on Community, is read with the price list
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	published := self.clock.Now()
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: published, ExposureTime: published,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: published.UnixMilli()},
	}); err != nil {
		self.t.Fatalf("publish the price list's catalog: %v", err)
	}
	words := owner.RunConsented(ctx, self.t, owner.Laptop, "/compute/spend", map[string]string{"days": "30"}, "compute", "spend")
	shown := sidecar.ComputeMoneyText(amount) + " in all"
	if !strings.Contains(words, "all        "+shown) || !strings.Contains(words, "storage (storage)  "+shown) || strings.Count(words, " in all") != 2 {
		self.t.Fatalf("ur compute spend with Dana's sign-in does not show %s of storage alone: %q", shown, words)
	}
}

// Holds the view of what was spent to one line of storage, of amount.
func (self *userTierStorageWorld) checkStorageSpendView(raw []byte, err error, amount int64) {
	self.t.Helper()
	view := &sidecar.ComputeSpendView{}
	if err != nil || json.Unmarshal(raw, view) != nil || len(view.Lines) != 1 || view.Lines[0].Kind != sidecar.ComputeChargeKindStorage ||
		view.Lines[0].Total == nil || view.Lines[0].Total.AmountNanoUsd != amount || view.AllTotal == nil || view.AllTotal.AmountNanoUsd != amount || view.HeldNanoUsd != 0 {
		self.t.Fatalf("the spend view is not the hour's %d nano-USD of storage: %v, %s", amount, err, raw)
	}
}
