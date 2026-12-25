//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The faults a chaos run puts on what an agent or a person buys, reads and writes with a tool: the act was done and the
// answer to it is lost, or a service or a site refuses while the person waits. Each says what must hold when the act is
// asked again. A search is paid for once, a clause is accepted once, a calendar holds an event once, and a page that did
// not come whole is not shown as one.
package sidecare2e

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The next point of the case, where a chaos run loses the broker's answer to one payment authorization that it gave. over
// says that the same search asked for it again and was given the same one.
func (self *userReviewQualification) losesAuthorization(t testing.TB, search *userToolSearch) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	from := len(search.wire.authorizations())
	search.wire.lose(1)
	return func() {
		t.Helper()
		exchanges := search.wire.authorizations()[from:]
		lost := slices.IndexFunc(exchanges, func(exchange *userToolSearchExchange) bool { return exchange.lost })
		if lost < 0 {
			t.Fatal("no authorization's answer was lost")
		}
		ask := exchanges[lost].authorize(t)
		again := 0
		for _, exchange := range exchanges[lost+1:] {
			if next := exchange.authorize(t); slices.Equal(next.GetRequestId(), ask.GetRequestId()) && next.GetAttempt() == ask.GetAttempt() {
				if exchange.lost || exchange.status != exchanges[lost].status {
					t.Fatalf("the lost authorization was answered %d, and %d when asked again", exchanges[lost].status, exchange.status)
				}
				again += 1
			}
		}
		if again != 1 {
			t.Fatalf("the search whose authorization was lost asked for it %d times more", again)
		}
		self.faults++
	}
}

// Runs one terminal search. At the next point of the case a chaos run has the gateway settle its payment and lose the
// answer: the terminal says that it was paid for and not answered, and nothing pays again. Answers whether it was lost.
func (self *userReviewQualification) losesSearch(ctx context.Context, t testing.TB, desk *userToolDesk, search *userToolSearch) bool {
	t.Helper()
	if !self.falls() {
		search.parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		return false
	}
	settled, asked := len(search.parallel.Settlements()), len(search.wire.authorizations())
	search.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelLostAnswer})
	userTool1RefusedTerminal(ctx, t, desk, sidecar.WebSearchCodeProviderError)
	if settled, asked := len(search.parallel.Settlements())-settled, len(search.wire.authorizations())-asked; settled != 1 || asked != 1 {
		t.Fatalf("a search whose answer was lost asked for %d payments and made %d", asked, settled)
	}
	self.faults++
	return true
}

// The next point of the case, where a chaos run has the compute services take the Owner's acceptance of a clause and
// loses the answer, or, for refuses, turn it away with a 503. The app shows the failure. accept runs once more in any
// case, and check says what the services hold between the two.
func (self *userReviewQualification) losesAcceptance(t testing.TB, world *World, refuses bool, first func() error, check func()) {
	t.Helper()
	if !self.falls() {
		return
	}
	fault := sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/compute/terms", Count: 1}
	if refuses {
		fault.Status = http.StatusServiceUnavailable
	}
	over := self.put(t, world, fault)
	if err := first(); err == nil {
		t.Fatal("the app showed an acceptance the services did not confirm")
	}
	over()
	check()
}

// The next point of the case, where a chaos run loses the provider's answer to one write to Sam's calendar that it made.
func (self *userReviewQualification) losesWrite(ctx context.Context, sam *userTool3, match *computetest.FakeCalendarStopMatch) (over func()) {
	if !self.falls() {
		return func() {}
	}
	lost := sam.loseAnswer(ctx, match, nil)
	return func() {
		sam.t.Helper()
		lost()
		self.faults++
	}
}

// The next point of TOOL-3's saved links, where a chaos run loses evs' answer to the push that puts the first link in its
// repo, the device's first to a secret repo of its person's.
func (self *userReviewQualification) losesLink(t testing.TB, world *World, device *sidecart3.T3Device) (over func()) {
	t.Helper()
	engine := device.Follower().AclEngine()
	fault := userLostPush(1)
	fault.Match = func(request *http.Request) bool {
		state := engine.State()
		return slices.ContainsFunc(state.RepoIds(), func(repoId sidecar.Id) bool {
			return state.Repo(repoId).GetKind() == protocol.RepoKind_REPO_KIND_SECRET &&
				request.URL.Path == "/evs/v1/repos/"+sidecar.EvsKeyId(repoId)+"/push"
		})
	}
	return self.disturb(t, world, fault)
}

// The next point of the same, where evs' every answer to the app's reading of one link is lost while it lists them, for
// a read whose first answer is lost asks again. The app says that it could not, and shows no list that leaves the link
// out.
func (self *userReviewQualification) losesLinks(t testing.TB, world *World, repoId sidecar.Id, list func() (string, error)) {
	t.Helper()
	if !self.falls() {
		return
	}
	lost := userLostRead(1, repoId)
	lost.Count = 0
	over := self.put(t, world, lost)
	if got, err := list(); err == nil {
		t.Fatalf("one link's answers were lost, and the app listed %s", got)
	}
	over()
}

// Loses a provider's answer to the first request of method, whatever the provider said: it has done or refused it, and
// its client hears nothing.
type userLostCalendarReply struct {
	next   http.RoundTripper
	method string
	status int
}

// See http.RoundTripper.
func (self *userLostCalendarReply) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.next.RoundTrip(request)
	if err != nil || self.status != 0 || request.Method != self.method {
		return response, err
	}
	self.status = response.StatusCode
	response.Body.Close()
	return nil, io.ErrUnexpectedEOF
}

// The next point of TOOL-2's hostile pages, where the site's connection dies under a page once half of it is out. What
// came is no page and none of it is shown, unlike a page the device's own caps cut. The next fetch gets it whole.
func (self *userReviewQualification) seversPage(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	if !self.falls() {
		return
	}
	severed := &userToolSevered{body: userTool2HoursPage}
	world.public.addSite(userToolSeveredHost, userToolSeveredAddr, map[string]*computetest.FakeWebPage{
		"/hours": {ContentType: "text/html; charset=utf-8", Write: severed.write},
	})
	self.severs(ctx, t, world, severed, sidecar.FetchCodeUnreachable, 1)
}

// The next point of TOOL-2's hostile pages, where the connection dies under the site's robots.txt. A rule that did not
// come whole might have closed the page to the device, so it does not ask for the page until it has read one.
func (self *userReviewQualification) seversRobots(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	if !self.falls() {
		return
	}
	severed := &userToolSevered{body: "User-agent: *\nAllow: /\n"}
	world.public.addSite(userToolSeveredHost, userToolSeveredAddr, map[string]*computetest.FakeWebPage{
		"/robots.txt": {ContentType: "text/plain", Write: severed.write},
		"/hours":      userTool2Page(userTool2HoursPage),
	})
	self.severs(ctx, t, world, severed, sidecar.FetchCodeRobotsUnavailable, 0)
}

// Dana's fetch of the site ends with code and shows nothing of the page. The site has been asked for the page reached
// times by then, and once more when the same fetch works.
func (self *userReviewQualification) severs(ctx context.Context, t testing.TB, world *userToolWorld, severed *userToolSevered, code string, reached int) {
	t.Helper()
	const address = "https://" + userToolSeveredHost + "/hours"
	pages := func() int {
		count := 0
		for _, request := range world.public.web.Requests() {
			if request.Host == userToolSeveredHost && request.Path == "/hours" {
				count += 1
			}
		}
		return count
	}
	output, errorOutput, err := world.desk.run(ctx, "fetch", address, "--json")
	if err == nil || !strings.Contains(errorOutput, code) || strings.Contains(output+errorOutput, "information desk") {
		t.Fatalf("a site whose connection died came to %v\n%s\n%s, want %s", err, output, errorOutput, code)
	}
	if severed.writes.Load() != 1 || pages() != reached {
		t.Fatalf("the site wrote %d times and was asked for its page %d times, want %d", severed.writes.Load(), pages(), reached)
	}
	if output := world.desk.mustRun(ctx, "fetch", address); !strings.Contains(output, "opens at noon") || pages() != reached+1 {
		t.Fatalf("the page came after %d requests as\n%s", pages(), output)
	}
	world.closing.plant(map[string]string{"a site whose connection dies": userToolSeveredHost})
	world.closing.terminalSays(code)
	self.faults++
}

const userToolSeveredHost = "severed.example"

var userToolSeveredAddr = netip.MustParseAddr("203.0.113.67")

// A file a site writes until its connection dies, just short of the end. From the second time on it is written whole.
type userToolSevered struct {
	body   string
	writes atomic.Int32
}

// Writes the body, the first time only four fifths of it before the connection is dropped.
func (self *userToolSevered) write(writer io.Writer) error {
	if self.writes.Add(1) != 1 {
		_, err := io.WriteString(writer, self.body)
		return err
	}
	if _, err := io.WriteString(writer, self.body[:len(self.body)*4/5]); err != nil {
		return err
	}
	if flusher, ok := writer.(http.Flusher); ok {
		flusher.Flush()
	}
	panic(http.ErrAbortHandler)
}
