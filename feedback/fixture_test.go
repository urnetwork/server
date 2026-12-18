package feedback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
)

// The fixtures the service's tests share: tokens a fake Authenticator honors, a recording Push, attachments in
// memory, a fake clock and Redis, and the device's own wire types (sidecar.SupportBody, sidecar.SupportReportBody,
// sidecar.SupportServiceEvent) for every body sent and every event read.

// Honors the tokens a test registered, each for its own audience, and refuses every other as the host's would.
type testFeedbackAuthenticator struct {
	stateLock  sync.Mutex
	principals map[string]*sidecar.Principal
}

func (self *testFeedbackAuthenticator) Authenticate(ctx context.Context, audience string, jwt string) (*sidecar.Principal, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	principal, ok := self.principals[jwt]
	if !ok || principal.Audience != audience {
		return nil, fmt.Errorf("%w: unknown token", sidecar.ErrAuthenticationRefused)
	}
	return principal, nil
}

// One HintSidecars call.
type testFeedbackHint struct {
	SidecarIds []connect.Id
	Hint       *sidecar.ClientHint
}

// Records every hint.
type testFeedbackPush struct {
	stateLock sync.Mutex
	hints     []*testFeedbackHint
}

func (self *testFeedbackPush) Hint(ctx context.Context, clientIds []connect.Id, hint *sidecar.ClientHint) error {
	return fmt.Errorf("the service hints sidecars")
}

func (self *testFeedbackPush) HintSidecars(ctx context.Context, sidecarIds []connect.Id, hint *sidecar.ClientHint) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hints = append(self.hints, &testFeedbackHint{SidecarIds: sidecarIds, Hint: hint})
	return nil
}

func (self *testFeedbackPush) taken() []*testFeedbackHint {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hints := self.hints
	self.hints = nil
	return hints
}

// Attachments' bytes in memory.
type testFeedbackBlobs struct {
	stateLock          sync.Mutex
	objects            map[string][]byte
	removalUnavailable bool
}

func (self *testFeedbackBlobs) Put(ctx context.Context, key string, data []byte, contentType string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.objects[key] = bytes.Clone(data)
	return nil
}

// Model a bucket that remains readable but cannot remove objects.
func (self *testFeedbackBlobs) refuseRemovals(refuse bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.removalUnavailable = refuse
}

// Remove an object unless the test has taken deletes offline.
func (self *testFeedbackBlobs) Delete(ctx context.Context, key string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.removalUnavailable {
		return fmt.Errorf("test bucket unavailable")
	}
	delete(self.objects, key)
	return nil
}

func (self *testFeedbackBlobs) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.objects)
}

// One sender: its token and the ids the token names.
type testFeedbackSender struct {
	Token     string
	NetworkId server.Id
	ClientId  server.Id
	SidecarId server.Id
	MemberId  *server.Id
}

// The service on fakes, its routes on an httptest server.
type testFeedbackWorld struct {
	t                testing.TB
	ctx              context.Context
	clock            *sidecartest.FakeClock
	auth             *testFeedbackAuthenticator
	push             *testFeedbackPush
	blobs            *testFeedbackBlobs
	settings         *FeedbackSettings
	service          *FeedbackService
	server           *httptest.Server
	triageCredential string
	restoreHeld      atomic.Bool

	stateLock sync.Mutex
	// each member's sidecars, which the service hints
	members map[server.Id][]server.Id
	// the address the next request comes from
	address netip.Addr
}

// A world on settings, nil for the defaults; withBlobs false leaves the service no bucket.
func newTestFeedbackWorld(t testing.TB, settings *FeedbackSettings, withBlobs bool) *testFeedbackWorld {
	t.Helper()
	if settings == nil {
		settings = DefaultFeedbackSettings()
	}
	ctx := t.Context()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	world := &testFeedbackWorld{
		t:        t,
		ctx:      ctx,
		clock:    clock,
		auth:     &testFeedbackAuthenticator{principals: map[string]*sidecar.Principal{}},
		push:     &testFeedbackPush{},
		blobs:    &testFeedbackBlobs{objects: map[string][]byte{}},
		settings: settings,
		members:  map[server.Id][]server.Id{},
		address:  netip.MustParseAddr("192.0.2.10"),
	}
	deps := &FeedbackServiceDeps{
		Authenticator: world.auth,
		RestoreHeld:   func(context.Context) bool { return world.restoreHeld.Load() },
		Redis:         sidecartest.NewFakeRedis(ctx, clock, nil, nil, nil),
		Push:          world.push,
		Clock:         clock,
		MemberSidecars: func(ctx context.Context, networkId server.Id, memberId server.Id) ([]server.Id, error) {
			world.stateLock.Lock()
			defer world.stateLock.Unlock()
			return append([]server.Id{}, world.members[memberId]...), nil
		},
		SourceAddress: func(request *http.Request) (netip.Addr, bool) {
			world.stateLock.Lock()
			defer world.stateLock.Unlock()
			return world.address, true
		},
	}
	if withBlobs {
		deps.Blobs = world.blobs
	}
	world.triageCredential, deps.TriageDigest = testTriageCredential(t)
	service, err := NewFeedbackService(ctx, settings, deps)
	if err != nil {
		t.Fatal(err)
	}
	world.service = service
	world.server = httptest.NewServer(service.Handler())
	t.Cleanup(func() {
		world.server.Close()
		service.Drain()
		service.Close()
	})
	return world
}

// Registers a token of audience for a sidecar of networkId with scopes; memberId nil names no member's thread. The
// sidecar is one of the member's, whom hints reach, unless tagged.
func (self *testFeedbackWorld) senderOf(audience string, networkId server.Id, memberId *server.Id, tagged bool, scopes ...string) *testFeedbackSender {
	sender := &testFeedbackSender{
		Token:     "token-" + server.NewId().String(),
		NetworkId: networkId,
		ClientId:  server.NewId(),
		SidecarId: server.NewId(),
		MemberId:  memberId,
	}
	sidecarId := connect.Id(sender.SidecarId)
	principal := &sidecar.Principal{
		NetworkId: connect.Id(networkId),
		ClientId:  connect.Id(sender.ClientId),
		SidecarId: &sidecarId,
		Audience:  audience,
		Scopes:    scopes,
	}
	if memberId != nil {
		member := connect.Id(*memberId)
		principal.MemberId = &member
	}
	self.auth.stateLock.Lock()
	self.auth.principals[sender.Token] = principal
	self.auth.stateLock.Unlock()
	if memberId != nil && !tagged {
		self.stateLock.Lock()
		self.members[*memberId] = append(self.members[*memberId], sender.SidecarId)
		self.stateLock.Unlock()
	}
	return sender
}

// A member's device: every scope, in the member's thread.
func (self *testFeedbackWorld) device(networkId server.Id, memberId server.Id) *testFeedbackSender {
	return self.senderOf(FeedbackAudience, networkId, &memberId, false,
		sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember)
}

// A tagged sidecar of the sponsor memberId: send and read:own, in the sponsor's thread.
func (self *testFeedbackWorld) tagged(networkId server.Id, memberId server.Id) *testFeedbackSender {
	return self.senderOf(FeedbackAudience, networkId, &memberId, true, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn)
}

// One answer.
type testFeedbackResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// The answer's JSON as fields.
func (self *testFeedbackResponse) fields(t testing.TB) map[string]any {
	t.Helper()
	fields := map[string]any{}
	if err := json.Unmarshal(self.Body, &fields); err != nil {
		t.Fatalf("answer %d does not parse: %q", self.Status, self.Body)
	}
	return fields
}

// The answer as the device reads a post's (support_service.go's supportEntryAnswer).
type testFeedbackEntryAnswer struct {
	Id       string `json:"id"`
	Status   string `json:"status"`
	Seq      uint32 `json:"seq"`
	Replayed bool   `json:"replayed"`
	FixedIn  string `json:"fixed_in"`
}

func (self *testFeedbackResponse) entry(t testing.TB) *testFeedbackEntryAnswer {
	t.Helper()
	answer := &testFeedbackEntryAnswer{}
	if err := json.Unmarshal(self.Body, answer); err != nil {
		t.Fatalf("answer %d does not parse: %q", self.Status, self.Body)
	}
	return answer
}

// Sends a request as sender, nil for none, and reads the whole answer.
func (self *testFeedbackWorld) call(sender *testFeedbackSender, method string, path string, headers map[string]string, body []byte) *testFeedbackResponse {
	self.t.Helper()
	request, err := http.NewRequestWithContext(self.ctx, method, self.server.URL+path, bytes.NewReader(body))
	if err != nil {
		self.t.Fatal(err)
	}
	if sender != nil {
		request.Header.Set("Authorization", "Bearer "+sender.Token)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := self.server.Client().Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		self.t.Fatal(err)
	}
	return &testFeedbackResponse{Status: response.StatusCode, Header: response.Header, Body: data}
}

// A fresh client_ref, as the device makes one.
func testFeedbackClientRef() string {
	id := server.NewId()
	return hex.EncodeToString(id[:])
}

// A message's body as the device builds it (support_client.go): the person's, human tier, unless agent names one.
func testFeedbackBody(clientRef string, entry string, text string, agent string) *sidecar.SupportBody {
	body := &sidecar.SupportBody{
		V:          1,
		Product:    sidecar.SupportProductUrnetwork,
		ClientRef:  clientRef,
		Entry:      entry,
		Tier:       sidecar.SupportTierHuman,
		Kind:       "bug",
		Text:       text,
		Sender:     &sidecar.SupportBodySender{Person: true},
		Disclosure: 1,
	}
	if agent != "" {
		body.Tier = sidecar.SupportTierAgent
		body.Sender = &sidecar.SupportBodySender{Agent: agent, Where: "this device", Approved: sidecar.SupportApprovedNone}
	}
	return body
}

// Declares data as body's bundle.
func testFeedbackDeclareBundle(body *sidecar.SupportBody, data []byte) {
	sum := sha256.Sum256(data)
	body.Bundle = &sidecar.SupportBodyAttachment{Sha256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))}
}

// Declares data as one more of body's files.
func testFeedbackDeclareFile(body *sidecar.SupportBody, name string, data []byte) {
	sum := sha256.Sum256(data)
	body.Files = append(body.Files, &sidecar.SupportBodyAttachment{Type: "text", Name: name, Sha256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))})
}

// Posts body as the device posts a message: a new item, or with entry a follow-up.
func (self *testFeedbackWorld) postMessage(sender *testFeedbackSender, entry string, body *sidecar.SupportBody) *testFeedbackResponse {
	self.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		self.t.Fatal(err)
	}
	path := "/v1/entries"
	if entry != "" {
		path = "/v1/entries/" + entry + "/followups"
	}
	// the person's and a clean run's go approved by none, as the device's do (support_client.go)
	approved := sidecar.SupportApprovedNone
	if body.Sender != nil && body.Sender.Approved != "" {
		approved = body.Sender.Approved
	}
	return self.call(sender, http.MethodPost, path, map[string]string{
		"Idempotency-Key":      body.ClientRef,
		"Content-Type":         "application/json",
		feedbackHeaderTier:     string(body.Tier),
		feedbackHeaderApproved: approved,
	}, data)
}

// Posts an attachment under <clientRef>-<index>.
func (self *testFeedbackWorld) postAttachment(sender *testFeedbackSender, entry string, clientRef string, index int, contentType string, data []byte) *testFeedbackResponse {
	self.t.Helper()
	return self.call(sender, http.MethodPost, "/v1/entries/"+entry+"/attachments", map[string]string{
		"Idempotency-Key": fmt.Sprintf("%s-%d", clientRef, index),
		"Content-Type":    contentType,
	}, data)
}

// An enumerated report as the device builds it (support_report.go).
func testFeedbackReport(clientRef string, component string, code string) *sidecar.SupportReportBody {
	return &sidecar.SupportReportBody{
		V:         1,
		Product:   sidecar.SupportProductUrnetwork,
		ClientRef: clientRef,
		Tier:      sidecar.SupportTierAuto,
		Report: &sidecar.SupportReportFields{
			Registry:     2,
			Component:    component,
			Code:         code,
			Severity:     "degraded",
			Occurrences:  "2-9",
			FirstSeenDay: "2026-12-01",
		},
		Client:     &sidecar.SupportReportClient{Version: "v1.4.2", Os: "darwin", Arch: "arm64"},
		Sender:     &sidecar.SupportBodySender{Person: true},
		Disclosure: 1,
	}
}

// Posts a report as the device does, or any other JSON under the auto tier.
func (self *testFeedbackWorld) postReport(sender *testFeedbackSender, clientRef string, report any) *testFeedbackResponse {
	self.t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		self.t.Fatal(err)
	}
	return self.call(sender, http.MethodPost, "/v1/entries", map[string]string{
		"Idempotency-Key":      clientRef,
		"Content-Type":         "application/json",
		feedbackHeaderTier:     string(sidecar.SupportTierAuto),
		feedbackHeaderApproved: sidecar.SupportApprovedNone,
	}, data)
}

// One event as read, with its cursor.
type testFeedbackEvent struct {
	Cursor string
	Event  *sidecar.SupportServiceEvent
	Data   string
}

// Reads the caller's events in scope from cursor, as the device's events read parses them; the answer when it is not
// a stream.
func (self *testFeedbackWorld) events(sender *testFeedbackSender, scope string, cursor string, include string) ([]*testFeedbackEvent, *testFeedbackResponse) {
	self.t.Helper()
	path := "/v1/events?scope=" + scope
	if cursor != "" {
		path += "&cursor=" + cursor
	}
	if include != "" {
		path += "&include=" + include
	}
	response := self.call(sender, http.MethodGet, path, map[string]string{"Accept": "text/event-stream"}, nil)
	if response.Status != http.StatusOK {
		return nil, response
	}
	events := []*testFeedbackEvent{}
	current := &testFeedbackEvent{}
	for _, line := range strings.Split(string(response.Body), "\n") {
		switch {
		case line == "":
			if current.Data != "" {
				event := &sidecar.SupportServiceEvent{}
				if err := json.Unmarshal([]byte(current.Data), event); err != nil {
					self.t.Fatalf("an event does not parse as the device's: %q", current.Data)
				}
				current.Event = event
				events = append(events, current)
			}
			current = &testFeedbackEvent{}
		case strings.HasPrefix(line, "id:"):
			current.Cursor = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "data:"):
			current.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	return events, response
}

// The address the next request comes from.
func (self *testFeedbackWorld) setAddress(address netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.address = address
}

// Waits for the hints the requests so far started, then takes them.
func (self *testFeedbackWorld) hints() []*testFeedbackHint {
	self.service.hints.Wait()
	return self.push.taken()
}

// The support hint's fields.
func testFeedbackHintOf(t testing.TB, hint *sidecar.ClientHint) *protocol.SupportHint {
	t.Helper()
	if hint.Topic != sidecar.PushTopicSupport || hint.Kind != uint32(protocol.MessageType_SUPPORT_HINT) {
		t.Fatalf("a hint of topic %q kind %d", hint.Topic, hint.Kind)
	}
	decoded := &protocol.SupportHint{}
	if err := proto.Unmarshal(hint.Body, decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}
