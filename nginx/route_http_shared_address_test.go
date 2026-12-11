package nginx

// Through the front, with main's route file values (vault services.yml:
// 450 requests a minute, a burst of 150 and 50 in flight per address; the
// identity limit at 120 a minute and a burst of 60, the address ceiling 20
// addresses; /connect/control's zone 12000 a minute and a burst of 6000):
// many phones behind one carrier address starting post-quantum sessions at
// once, a client hogging /connect/control behind a shared address, a
// device's own start on its credential, and a scraper of the key lookups,
// which the front's own zone charges at the address ceiling.

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Sets main's limits on an interface, with the identity limit on.
func setTestMainIdentityRateLimit(t *testing.T, routeTable *RouteTable, interfaceName string) {
	t.Helper()
	setTestIdentityRateLimit(t, routeTable, interfaceName, 450, 150, 50, 120, 60, 20)
}

// An IdentifyRequest that verifies "Bearer id-<n>" as client n, for n from 1
// to 65535, and nothing else, counting its calls.
type testNumberedIdentifier struct {
	callCount atomic.Int64
}

// See LimitSettings.IdentifyRequest.
func (self *testNumberedIdentifier) identify(r *http.Request, upstream NameClass) (LimitIdentity, bool) {
	self.callCount.Add(1)
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer id-")
	if !ok {
		return LimitIdentity{}, false
	}
	n, err := strconv.Atoi(token)
	if err != nil || n < 1 || 65535 < n {
		return LimitIdentity{}, false
	}
	identity := LimitIdentity{}
	identity.Id[0] = byte(n >> 8)
	identity.Id[1] = byte(n)
	identity.Id[15] = 2
	return identity, true
}

// The header that names the held set a request belongs to.
const testHoldHeader = "X-Test-Hold"

// Requests a test keeps in flight through the front. Each is served on its
// own goroutine; one that reaches its upstream waits there until finish, or
// the test's end. The test goroutine alone calls send, settle and finish.
type testHeldRequests struct {
	t           *testing.T
	handler     http.Handler
	name        string
	release     chan struct{}
	releaseOnce sync.Once
	// a held request's arrival at its upstream
	entered chan struct{}
	// each request's answer
	answered     chan int
	sentCount    int
	enteredCount int
	answers      []int
}

// A held set of at most capacity requests through handler. The test's end
// releases what a failure left held.
func newTestHeldRequests(t *testing.T, handler http.Handler, name string, capacity int) *testHeldRequests {
	held := &testHeldRequests{
		t:        t,
		handler:  handler,
		name:     name,
		release:  make(chan struct{}),
		entered:  make(chan struct{}, capacity),
		answered: make(chan int, capacity),
	}
	t.Cleanup(held.releaseHeld)
	return held
}

// Lets every held request go on, once.
func (self *testHeldRequests) releaseHeld() {
	self.releaseOnce.Do(func() {
		close(self.release)
	})
}

// For an upstream: a request of this set waits for finish; any other
// returns at once.
func (self *testHeldRequests) hold(r *http.Request) {
	if r.Header.Get(testHoldHeader) != self.name {
		return
	}
	self.entered <- struct{}{}
	<-self.release
}

// Serves r on a goroutine of its own, held at its upstream.
func (self *testHeldRequests) send(r *http.Request) {
	r.Header.Set(testHoldHeader, self.name)
	self.sentCount += 1
	go func() {
		self.answered <- serveTestRequest(self.handler, r).Code
	}()
}

// Waits until every request sent has reached its upstream or been answered,
// so the front's counts in flight are final.
func (self *testHeldRequests) settle() {
	self.t.Helper()
	for self.enteredCount+len(self.answers) < self.sentCount {
		select {
		case <-self.entered:
			self.enteredCount += 1
		case code := <-self.answered:
			self.answers = append(self.answers, code)
		case <-time.After(10 * time.Second):
			self.t.Fatalf("%s: %d of %d requests settled", self.name, self.enteredCount+len(self.answers), self.sentCount)
		}
	}
}

// Releases the held requests and returns every answer's status.
func (self *testHeldRequests) finish() []int {
	self.t.Helper()
	self.settle()
	self.releaseHeld()
	for len(self.answers) < self.sentCount {
		select {
		case code := <-self.answered:
			self.answers = append(self.answers, code)
		case <-time.After(10 * time.Second):
			self.t.Fatalf("%s: %d of %d requests answered after release", self.name, len(self.answers), self.sentCount)
		}
	}
	return self.answers
}

// How many statuses aren't 200.
func testRefusedCount(codes []int) int {
	refused := 0
	for _, code := range codes {
		if code != http.StatusOK {
			refused += 1
		}
	}
	return refused
}

// Fifteen phones behind one carrier address start post-quantum sessions at
// once, at a 1.5 s round trip, and the front refuses none of their requests:
//   - at the start, each phone's device transport, held open as an upgrade
//     is, and the device's own calls on its credential: a mint for each of
//     its 16 window clients and two listings for each of its 3 windows (a
//     post-quantum start confirms its restored providers beside the
//     discovery);
//   - a round trip later, each window client's transport, held open, and its
//     key registration on /connect/control, which the api holds for its
//     registration cohort, a second or more: 240 registrations in flight
//     from the one address;
//   - a second into that hold, each window client's two contracts, also on
//     /connect/control, and its peer's key lookups, GET /key/<peer> and
//     /key/<peer>/history, which carry no credential: 480 from the address.
//
// Before, every /connect/control request of the address shared its 50 in
// flight, with no identity, so past the 50th registration every registration
// and contract was refused with 429. Now each window client's past that cap
// are held under its own identity, under the address's ceiling of 1000.
//
// Before the front's key lookup zone, every key lookup of the address was
// charged to its shared zone, a burst of 150, and held under its 50 in flight,
// which the held registrations filled, so every lookup was refused. Now they
// have the zone's own bucket and cap, the address ceiling's: a burst of 3000
// and 1000 in flight.
func TestRouteHttpPostQuantumStartsOfFifteenPhonesBehindOneAddressAreNotRefused(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestMainIdentityRateLimit(t, routeTable, "eth1")
	identifier := &testNumberedIdentifier{}
	settings := testFrontSettings()
	settings.Limit.IdentifyRequest = identifier.identify
	testFront := newTestFront(t, routeTable, settings)
	https := testFront.front.HttpsHandler("eth1")

	const phoneCount = 15
	const windowClientCount = 16
	const windowCount = 3
	// every phone's requests leave the carrier's NAT from one address
	const carrierAddr = "203.0.113.70"
	deviceId := func(phone int) int {
		return phone*64 + 1
	}
	windowClientId := func(phone int, windowClient int) int {
		return phone*64 + 2 + windowClient
	}
	port := 10000
	newRequest := func(method string, host string, target string, clientId int) *http.Request {
		port += 1
		return newTestAuthorizedRequest(fmt.Sprintf("%s:%d", carrierAddr, port), method, host, target, fmt.Sprintf("Bearer id-%d", clientId))
	}

	transports := newTestHeldRequests(t, https, "transport", phoneCount*(1+windowClientCount))
	registrations := newTestHeldRequests(t, https, "registration", phoneCount*windowClientCount)
	testFront.connectHandler.serve = func(w http.ResponseWriter, r *http.Request) {
		transports.hold(r)
		io.WriteString(w, "connect")
	}
	testFront.forwarders["api"].respond = func(w http.ResponseWriter, r *http.Request, options forwardOptions) {
		registrations.hold(r)
		io.WriteString(w, "forwarded")
	}
	codes := []int{}
	serve := func(r *http.Request) {
		codes = append(codes, serveTestRequest(https, r).Code)
	}
	keyLookupCodes := []int{}
	lookUpKey := func(target string) {
		port += 1
		r := newTestAuthorizedRequest(fmt.Sprintf("%s:%d", carrierAddr, port), "GET", "api.service.example", target, "")
		keyLookupCodes = append(keyLookupCodes, serveTestRequest(https, r).Code)
	}

	for phone := range phoneCount {
		transports.send(newRequest("GET", "connect.service.example", "/", deviceId(phone)))
		for range windowClientCount {
			serve(newRequest("POST", "api.service.example", "/network/auth-client", deviceId(phone)))
		}
		for range windowCount * 2 {
			serve(newRequest("POST", "api.service.example", "/network/find-providers2", deviceId(phone)))
		}
	}
	transports.settle()

	testFront.clock.advance(1500 * time.Millisecond)
	for phone := range phoneCount {
		for windowClient := range windowClientCount {
			transports.send(newRequest("GET", "connect.service.example", "/", windowClientId(phone, windowClient)))
			registrations.send(newRequest("POST", "api.service.example", "/connect/control", windowClientId(phone, windowClient)))
		}
	}
	transports.settle()
	registrations.settle()

	testFront.clock.advance(time.Second)
	for phone := range phoneCount {
		for windowClient := range windowClientCount {
			for range 2 {
				serve(newRequest("POST", "api.service.example", "/connect/control", windowClientId(phone, windowClient)))
			}
			// the window's provider, whose key the client checks
			peer := fmt.Sprintf("%016x%016x", 1000+phone, windowClient)
			lookUpKey("/key/" + peer)
			lookUpKey("/key/" + peer + "/history")
		}
	}
	registrationCodes := registrations.finish()
	testFront.clock.advance(1500 * time.Millisecond)
	transportCodes := transports.finish()

	if refused := testRefusedCount(registrationCodes); refused != 0 {
		t.Errorf("%d of %d key registrations refused, want none", refused, len(registrationCodes))
	}
	if refused := testRefusedCount(transportCodes); refused != 0 {
		t.Errorf("%d of %d transports refused, want none", refused, len(transportCodes))
	}
	if refused := testRefusedCount(codes); refused != 0 {
		t.Errorf("%d of %d api calls and contracts refused, want none", refused, len(codes))
	}
	if refused := testRefusedCount(keyLookupCodes); refused != 0 {
		t.Errorf("%d of %d key lookups refused, want none", refused, len(keyLookupCodes))
	}
	if series := testLimitRefusalSeries(t, testFront.metrics); len(series) != 0 {
		t.Errorf("refusals %v, want none", series)
	}
	// the first 50 registrations had room under the address's cap and were
	// held there with no token check; every later /connect/control request
	// was identified once to be held under its client
	if calls := identifier.callCount.Load(); calls != int64(phoneCount*(1+windowClientCount)+phoneCount*windowClientCount*(1+2)+phoneCount*(windowClientCount+windowCount*2)-50) {
		t.Errorf("%d identifications, want one for each request but the 50 held under the address's cap", calls)
	}
}

// A client that hogs /connect/control behind a shared address is still held
// to the address's cap and then to its own net_connections, 100 in flight,
// and its next request is refused with 429, Retry-After 1, counted as
// identity_concurrency in the route's zone. Before, the address's 50 were
// all the address had, so it took them from every other client behind the
// address; now another client's request is held under its own identity
// beside it. A request with no credential, or one that doesn't verify, has
// no identity to be held under and is refused by the full cap, as before.
func TestRouteHttpRouteZoneHogBehindASharedAddressLeavesOthersTheirOwn(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestMainIdentityRateLimit(t, routeTable, "eth1")
	identifier := &testNumberedIdentifier{}
	settings := testFrontSettings()
	settings.Limit.IdentifyRequest = identifier.identify
	testFront := newTestFront(t, routeTable, settings)
	https := testFront.front.HttpsHandler("eth1")

	const sharedAddr = "203.0.113.80"
	port := 20000
	newControl := func(authorization string) *http.Request {
		port += 1
		return newTestAuthorizedRequest(fmt.Sprintf("%s:%d", sharedAddr, port), "POST", "api.service.example", "/connect/control", authorization)
	}
	hog := newTestHeldRequests(t, https, "hog", 100)
	other := newTestHeldRequests(t, https, "other", 1)
	testFront.forwarders["api"].respond = func(w http.ResponseWriter, r *http.Request, options forwardOptions) {
		hog.hold(r)
		other.hold(r)
		io.WriteString(w, "forwarded")
	}

	// the hog fills the address's cap
	for range 50 {
		hog.send(newControl("Bearer id-1"))
	}
	hog.settle()
	if hog.enteredCount != 50 {
		t.Fatalf("%d of the hog's first 50 requests held, want all under the address's cap", hog.enteredCount)
	}
	// another client behind the address still has its own
	other.send(newControl("Bearer id-2"))
	other.settle()
	if other.enteredCount != 1 {
		t.Fatalf("another client behind the address was refused with %v while one client held the address's 50, want it held under its own identity", other.answers)
	}
	// and the hog has its own 50, then no more
	for range 50 {
		hog.send(newControl("Bearer id-1"))
	}
	hog.settle()
	if hog.enteredCount != 100 {
		t.Fatalf("%d of the hog's 100 requests held, want the address's 50 and its own 50", hog.enteredCount)
	}
	response := serveTestRequest(https, newControl("Bearer id-1"))
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" {
		t.Fatalf("the hog's 101st = %d, Retry-After %q, want 429 and 1", response.Code, response.Header().Get("Retry-After"))
	}
	for _, authorization := range []string{"", "Bearer forged"} {
		if response := serveTestRequest(https, newControl(authorization)); response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" {
			t.Fatalf("%q at the full cap = %d, Retry-After %q, want 429 and 1", authorization, response.Code, response.Header().Get("Retry-After"))
		}
	}

	if refused := testRefusedCount(hog.finish()); refused != 0 {
		t.Fatalf("%d of the hog's held requests answered other than 200", refused)
	}
	if refused := testRefusedCount(other.finish()); refused != 0 {
		t.Fatal("the other client's held request answered other than 200")
	}
	want := map[[3]string]float64{
		{"identity_concurrency", "route_api_connect_control", "api"}: 1,
		{"concurrency", "route_api_connect_control", "api"}:          2,
	}
	if series := testLimitRefusalSeries(t, testFront.metrics); !maps.Equal(series, want) {
		t.Fatalf("refusals %v, want %v", series, want)
	}
	// with nothing in flight the address takes requests again
	if response := serveTestRequest(https, newControl("")); response.Code != http.StatusOK {
		t.Fatalf("after the hog's requests ended = %d", response.Code)
	}
}

// A device's own start on its credential is admitted whole, on a phone's own
// address, where the identity limit holds no neighbor: the app's start calls
// before its first window listing, 64 (a post-quantum Android start's log
// shows that listing refused 1.4 s in, past the 61 an identity was admitted
// at once and the 2.8 refilled), then a mint for each of its 22 window
// clients (64 MiB Android: quality 10, speed 2, limited 10) and two listings
// for each of its 3 windows. Before, an identity was admitted 61 at once,
// fewer than its address had been before the identity limit, and the 62nd
// was refused with 429; each window refused waits 2.5 to 5 s, doubling,
// before it asks again. The identity's rate still holds it: past an
// address's burst of 150 it is refused, and it refills 2 requests a second.
func TestRouteHttpIdentityBurstAdmitsADeviceStart(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestMainIdentityRateLimit(t, routeTable, "eth1")
	identifier := &testNumberedIdentifier{}
	settings := testFrontSettings()
	settings.Limit.IdentifyRequest = identifier.identify
	testFront := newTestFront(t, routeTable, settings)
	https := testFront.front.HttpsHandler("eth1")

	port := 30000
	send := func(target string) *httpTestAnswer {
		port += 1
		response := serveTestRequest(https, newTestAuthorizedRequest(fmt.Sprintf("[2001:db8::7]:%d", port), "POST", "api.service.example", target, "Bearer id-1"))
		return &httpTestAnswer{code: response.Code, retryAfter: response.Header().Get("Retry-After")}
	}
	// the app's start calls, one path standing for the paths they use
	start := []string{}
	for range 64 {
		start = append(start, "/network/start-call")
	}
	for range 22 {
		start = append(start, "/network/auth-client")
	}
	for range 3 * 2 {
		start = append(start, "/network/find-providers2")
	}
	for i, target := range start {
		if answer := send(target); answer.code != http.StatusOK {
			t.Fatalf("start request %d of %d (%s) = %d, Retry-After %q, want the start admitted whole", i+1, len(start), target, answer.code, answer.retryAfter)
		}
	}

	// the rest of an address's burst, then the rate
	for i := len(start); i < 151; i += 1 {
		if answer := send("/network/find-providers2"); answer.code != http.StatusOK {
			t.Fatalf("request %d = %d, want admitted within an address's burst", i+1, answer.code)
		}
	}
	if answer := send("/network/find-providers2"); answer.code != http.StatusTooManyRequests || answer.retryAfter != "1" {
		t.Fatalf("request 152 = %d, Retry-After %q, want 429 and 1", answer.code, answer.retryAfter)
	}
	testFront.clock.advance(30 * time.Second)
	for i := range 60 {
		if answer := send("/network/find-providers2"); answer.code != http.StatusOK {
			t.Fatalf("30 s later, request %d = %d, want 60 refilled", i+1, answer.code)
		}
	}
	if answer := send("/network/find-providers2"); answer.code != http.StatusTooManyRequests {
		t.Fatalf("30 s later, request 61 = %d, want 429: the rate is 120 a minute", answer.code)
	}
	want := map[[3]string]float64{
		{"identity", "identity", "api"}: 2,
	}
	if series := testLimitRefusalSeries(t, testFront.metrics); !maps.Equal(series, want) {
		t.Fatalf("refusals %v, want %v", series, want)
	}
}

// A status and its Retry-After.
type httpTestAnswer struct {
	code       int
	retryAfter string
}

// A scraper of the key lookups from one address, at ten times the rate the
// key lookup zone admits, the address ceiling's 9000 a minute (150 a
// second), for ten seconds: the zone admits its burst and then its rate, and
// refuses the rest with 429 and Retry-After 1, counted as route refusals in
// the zone. Its lookups spend nothing of the address's shared zone, so a
// request of the address outside the zone is still admitted.
func TestRouteHttpKeyLookupScraperIsHeldToTheAddressCeiling(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestMainIdentityRateLimit(t, routeTable, "eth1")
	testFront := newTestFront(t, routeTable, testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")

	const scraperAddr = "198.51.100.40"
	port := 20000
	newRequest := func(method string, target string) *http.Request {
		port += 1
		return newTestAuthorizedRequest(fmt.Sprintf("%s:%d", scraperAddr, port), method, "api.service.example", target, "")
	}

	// 1500 a second, 150 every 100 ms, for 10 s
	admittedCount := 0
	refusedCount := 0
	for step := range 100 {
		for i := range 150 {
			target := fmt.Sprintf("/key/%016x%016x", step, i)
			if i%2 == 1 {
				target += "/history"
			}
			response := serveTestRequest(https, newRequest("GET", target))
			switch response.Code {
			case http.StatusOK:
				admittedCount += 1
			case http.StatusTooManyRequests:
				refusedCount += 1
				if retryAfter := response.Header().Get("Retry-After"); retryAfter != "1" {
					t.Fatalf("a refused lookup's Retry-After = %q, want 1", retryAfter)
				}
			default:
				t.Fatalf("a lookup = %d, want 200 or 429", response.Code)
			}
		}
		testFront.clock.advance(100 * time.Millisecond)
	}
	// the burst's 3001 tokens, then 15 for each of the 99 steps after the first
	if admittedCount < 3000+1485 || 3001+1500 < admittedCount {
		t.Errorf("%d of 15000 lookups admitted, want the zone's burst and 150 a second, about 4486", admittedCount)
	}
	if refusedCount != 15000-admittedCount {
		t.Errorf("%d refused, want the other %d", refusedCount, 15000-admittedCount)
	}
	wantSeries := map[[3]string]float64{
		{"route", "route_api_key", "api"}: float64(refusedCount),
	}
	if series := testLimitRefusalSeries(t, testFront.metrics); !maps.Equal(series, wantSeries) {
		t.Errorf("refusals %v, want %v", series, wantSeries)
	}
	if response := serveTestRequest(https, newRequest("POST", "/network/find-providers2")); response.Code != http.StatusOK {
		t.Errorf("the address's request outside the zone = %d, want its shared zone untouched", response.Code)
	}
}

// With the identity limit off on an interface, a key lookup is charged to
// the address's shared zone and held under its cap, as before the key lookup
// zone: its burst of 150 and then 429.
func TestRouteHttpKeyLookupsWithoutTheIdentityLimitAreChargedAsBefore(t *testing.T) {
	routeTable := loadTestRouteTable(t)
	setTestIdentityRateLimit(t, routeTable, "eth1", 450, 150, 50, 0, 0, 0)
	testFront := newTestFront(t, routeTable, testFrontSettings())
	https := testFront.front.HttpsHandler("eth1")

	for i := range 151 {
		r := newTestAuthorizedRequest(fmt.Sprintf("198.51.100.41:%d", 20000+i), "GET", "api.service.example", fmt.Sprintf("/key/%032x", i), "")
		if response := serveTestRequest(https, r); response.Code != http.StatusOK {
			t.Fatalf("lookup %d = %d, want admitted within the shared zone's burst", i+1, response.Code)
		}
	}
	r := newTestAuthorizedRequest("198.51.100.41:30000", "GET", "api.service.example", "/key/00/history", "")
	if response := serveTestRequest(https, r); response.Code != http.StatusTooManyRequests {
		t.Fatalf("lookup 152 = %d, want 429 from the shared zone", response.Code)
	}
	wantSeries := map[[3]string]float64{
		{"request", "default", "api"}: 1,
	}
	if series := testLimitRefusalSeries(t, testFront.metrics); !maps.Equal(series, wantSeries) {
		t.Errorf("refusals %v, want %v", series, wantSeries)
	}
}
