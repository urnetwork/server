//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-14 (QD-1646, QD-1690, QD-1691, QD-1692): a member's and an agent's messages go through URnetwork's own feedback
// service to one person, with no triage model and no public board. A message waits on the device while the signed policy
// names no host, and then goes to the named one alone. The Team's record says nothing of what was written, and the
// sender's address lives in one salted counter for a day.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userScope14Person   = "The tide board shows yesterday's berths."
	userScope14Agent    = "The berth import stopped at step four. My log is attached."
	userScope14Later    = "One more thing about the tide board."
	userScope14Reply    = "We found the stuck import and are repairing it."
	userScope14Operator = "Synthetic operator"
	// one connection each for Cleo's laptop and phone, and one for Ana, which no store may hold
	userScope14LaptopSource = "198.51.100.23"
	userScope14PhoneSource  = "198.51.100.24"
	userScope14AnaSource    = "203.0.113.90"
	// what the fixture's client says of its own address, which the ingress reads off its socket in production
	userScope14SourceHeader = "Fixture-Source"
	// the messages one source may send in a day here, so that the case's third one meets the limit
	userScope14SourceMaxCount = 2

	userScope14Effect = "a support message"
)

// Stands for the bucket that operations names for the service's attachments.
type userScope14Bucket struct {
	stateLock sync.Mutex
	objects   map[string][]byte
}

// Keeps a copy of the object under its key.
func (self *userScope14Bucket) Put(_ context.Context, key string, data []byte, _ string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.objects[key] = bytes.Clone(data)
	return nil
}

// Takes the object away. One that is not there is no error.
func (self *userScope14Bucket) Delete(_ context.Context, key string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.objects, key)
	return nil
}

// Every object the bucket holds, in no order.
func (self *userScope14Bucket) contents() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Collect(maps.Values(self.objects))
}

// The real feedback service behind one TLS listener, composed as its own process composes it. Its Redis runs on a clock
// that the case moves, for the counter that lives a day.
type userScope14Service struct {
	host       string
	domain     string
	credential string
	service    *feedback.FeedbackService
	bucket     *userScope14Bucket
	redis      *sidecartest.FakeRedis
	redisClock *sidecartest.FakeClock
	listener   *httptest.Server
	transport  *http.Transport

	stateLock sync.Mutex
	// every request that reached the listener, by the host it named
	hostCounts map[string]int
	// What the path of the next POST to be served whole and not heard ends with, empty for none, and how many were.
	unheard      string
	unheardCount int
}

// The next point of the journey, as disturb, where the service takes the next POST whose path ends with suffix and its
// answer is lost.
func (self *userReviewQualification) loseSupportAnswer(t testing.TB, service *userScope14Service, suffix string) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	service.stateLock.Lock()
	defer service.stateLock.Unlock()
	service.unheard = suffix
	return func() {
		t.Helper()
		service.stateLock.Lock()
		defer service.stateLock.Unlock()
		if service.unheardCount != 1 {
			t.Fatalf("%s: the answers to %d posts of %s were lost, want 1", self.name, service.unheardCount, suffix)
		}
		self.faults++
		t.Logf("%s: the answer to a post of %s was lost", self.name, suffix)
	}
}

// Starts the service with its own bucket and Redis, and a credential for the operator that is drawn for this run.
func openUserScope14Service(ctx context.Context, t testing.TB, world *World) *userScope14Service {
	t.Helper()
	host := world.T3().Host()
	domain := world.T3().Settings().Domain
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(key)
	self := &userScope14Service{
		host: "feedback." + domain, domain: domain, credential: base64.RawURLEncoding.EncodeToString(key),
		bucket: &userScope14Bucket{objects: map[string][]byte{}}, redisClock: sidecartest.NewFakeClock(time.Now()), hostCounts: map[string]int{},
	}
	self.redis = sidecartest.NewFakeRedis(ctx, self.redisClock, nil, nil, nil)
	settings := feedback.DefaultFeedbackSettings()
	settings.SourceBucketDayMaxCount = userScope14SourceMaxCount
	settings.SourceRefusalRetryAfter = time.Second
	// the counter of a token's reads lives on the clock that stands still
	settings.TokenReadMinuteMaxCount = 100_000
	service, err := feedback.NewFeedbackService(ctx, settings, &feedback.FeedbackServiceDeps{
		Authenticator: host.Authenticator, TriageDigest: feedback.TriageDigest(hex.EncodeToString(digest[:])),
		Blobs: self.bucket, Redis: self.redis, Push: host.Push, Ready: server.SidecarFeedbackTriageLinked,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !service.Ready() {
		t.Fatal("the feedback service's own tables are not linked")
	}
	self.service = service
	self.listener = httptest.NewTLSServer(self)
	self.transport = self.listener.Client().Transport.(*http.Transport).Clone()
	self.transport.Proxy = nil
	// httptest's certificate names no host of the world's; every name reaches this listener, which counts it
	self.transport.TLSClientConfig.ServerName = "example.com"
	self.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, self.listener.Listener.Addr().String())
	}
	return self
}

// Ends the service as its process does: no new request, then those under way, then its stores.
func (self *userScope14Service) close() {
	self.transport.CloseIdleConnections()
	self.listener.Close()
	self.service.Drain()
	self.service.Close()
	self.redis.Close()
}

// The ingress: it answers for the named host alone, and overwrites the forwarded address with the caller's own.
func (self *userScope14Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	unheard := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.hostCounts[r.Host]++
		if self.unheard == "" || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, self.unheard) {
			return false
		}
		self.unheard = ""
		self.unheardCount++
		return true
	}()
	source := r.Header.Get(userScope14SourceHeader)
	r.Header.Del(userScope14SourceHeader)
	if r.Host != self.host {
		http.NotFound(w, r)
		return
	}
	if source != "" {
		r.Header.Set("X-UR-Forwarded-For", net.JoinHostPort(source, "50123"))
	}
	if unheard {
		self.service.Handler().ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}
	self.service.Handler().ServeHTTP(w, r)
}

// How many requests reached the listener so far, by the host each named.
func (self *userScope14Service) requests() map[string]int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.hostCounts)
}

// Lets a func be a transport.
type userScope14RoundTrip func(*http.Request) (*http.Response, error)

// See http.RoundTripper.
func (self userScope14RoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// An HTTP client whose connection comes from source.
func (self *userScope14Service) clientFrom(source string) *http.Client {
	return &http.Client{Transport: userScope14RoundTrip(func(request *http.Request) (*http.Response, error) {
		request = request.Clone(request.Context())
		request.Header.Set(userScope14SourceHeader, source)
		return self.transport.RoundTrip(request)
	})}
}

// One request to the service, with its answer's status and body.
func (self *userScope14Service) call(ctx context.Context, t testing.TB, method, path, authorization, writeId string, input any) (int, []byte) {
	t.Helper()
	body := []byte{}
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = encoded
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://"+self.host+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	if writeId != "" {
		request.Header.Set("Idempotency-Key", writeId)
	}
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, answer
}

// One operation of the human operator, on the routes and with the header that `sidecarctl support` uses.
func (self *userScope14Service) triage(ctx context.Context, t testing.TB, method, path, writeId string, input any) (int, []byte) {
	t.Helper()
	return self.call(ctx, t, method, "/v1/triage/entries"+path, feedback.TriageAuthorizationPrefix+self.credential, writeId, input)
}

// A new Id for one write of the operator's.
func userScope14WriteId(t testing.TB) string {
	t.Helper()
	id := sidecar.NewId()
	return hex.EncodeToString(id.Bytes())
}

// The entry as the operator's show reads it.
type userScope14Entry struct {
	Id      string          `json:"id"`
	Network string          `json:"network"`
	Tier    string          `json:"tier"`
	Status  string          `json:"status"`
	Seq     int             `json:"seq"`
	Body    json.RawMessage `json:"body"`
	Events  []*struct {
		Seq     int             `json:"seq"`
		Type    string          `json:"type"`
		By      string          `json:"by"`
		Author  string          `json:"author"`
		Body    json.RawMessage `json:"body"`
		Note    string          `json:"note"`
		Status  string          `json:"status"`
		FixedIn string          `json:"fixed_in"`
		Sha256  string          `json:"sha256"`
		Bytes   int64           `json:"bytes"`
	} `json:"events"`
}

// What the operator's show says of an entry.
func (self *userScope14Service) show(ctx context.Context, t testing.TB, entry string) *userScope14Entry {
	t.Helper()
	status, answer := self.triage(ctx, t, http.MethodGet, "/"+entry, "", nil)
	shown := &userScope14Entry{}
	if err := json.Unmarshal(answer, shown); status != http.StatusOK || err != nil {
		t.Fatalf("the operator's show answered %d: %v", status, err)
	}
	return shown
}

// The summaries a list answers, and the list whole.
func (self *userScope14Service) list(ctx context.Context, t testing.TB) ([]*userScope14Entry, []byte) {
	t.Helper()
	status, answer := self.triage(ctx, t, http.MethodGet, "?product="+feedback.FeedbackProductUrnetwork, "", nil)
	listed := &struct {
		Entries []*userScope14Entry `json:"entries"`
	}{}
	if err := json.Unmarshal(answer, listed); status != http.StatusOK || err != nil {
		t.Fatalf("the operator's list answered %d: %v", status, err)
	}
	return listed.Entries, answer
}

// The service token a device's own support client takes: the exchange's, for the host the signed policy names.
type userScope14Token struct {
	core   *sidecar.Sidecar
	domain string
}

// Asks for every scope a device's support client may hold. An exchange that grants none is an error.
func (self *userScope14Token) SupportToken(ctx context.Context) (string, error) {
	token, granted, err := self.core.GrantedServiceToken(ctx, "https://feedback."+self.domain, []string{
		sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember,
	})
	if err == nil && len(granted) == 0 {
		err = errors.New("the exchange granted no feedback scope")
	}
	return token, err
}

// One of a person's devices with its support client on the real service.
type userScope14Device struct {
	userSafetySupportDevice
	log *sidecar.SupportLog
}

// Opens a device's support client, whose requests come from source, and the app over it.
func openUserScope14Device(ctx context.Context, t testing.TB, service *userScope14Service, policy *userFlSupportPolicy, device *sidecart3.T3Device, source string) *userScope14Device {
	t.Helper()
	core := device.Sidecar()
	acks, check := userHelpDisclosure(t, device, policy.registry)
	client, log := openUserHelpClient(t, ctx, core, policy.store, check, service.clientFrom(source), source, func(args *sidecar.SupportClientArgs) {
		args.Sources.Tokens = &userScope14Token{core: core, domain: service.domain}
	})
	app := openUserHelpApp(t, ctx, core, client, policy.registry, acks, check, userScope14LogsMethod(client), userScope14ResendMethod(client))
	return &userScope14Device{userSafetySupportDevice: userSafetySupportDevice{device: device, app: app, client: client, check: check}, log: log}
}

// The log bundle a kept message carries, for the person to read whole, as ur daemon answers it (cli/cmd_support.go).
func userScope14LogsMethod(client *sidecar.SupportClient) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "support.logs", Network: true, Handler: func(_ context.Context, call *sidecar.DaemonCall) (any, error) {
		request := &struct {
			Sent string `json:"sent"`
		}{}
		if err := json.Unmarshal(call.Params, request); err != nil {
			return nil, err
		}
		compressed, err := client.SentBundle(request.Sent)
		if err != nil {
			return nil, err
		}
		document, err := sidecar.SupportLogBundleOpen(compressed, client.Settings().BundleDocumentMaxByteCount)
		return map[string]any{"document": document}, err
	}}
}

// The person's own act on a message not sent, as ur daemon answers it (cli/cmd_support_conversation.go).
func userScope14ResendMethod(client *sidecar.SupportClient) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "support.resend", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		request := &struct {
			ClientRef string `json:"client_ref"`
		}{}
		if err := json.Unmarshal(call.Params, request); err != nil {
			return nil, err
		}
		result, err := client.Resend(ctx, request.ClientRef)
		return client.SendAnswer(sidecar.SupportSurfacePerson, result, err)
	}}
}

// Everything the service's tables hold, as text.
func userScope14Rows(ctx context.Context, t testing.TB) string {
	t.Helper()
	rows := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		tables := []string{}
		result, err := conn.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'feedback\_%' ORDER BY tablename`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		for _, table := range tables {
			result, err := conn.Query(ctx, fmt.Sprintf(`SELECT row_to_json(kept)::text FROM %s kept`, table))
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					rows = append(rows, table+" "+row)
				}
			})
		}
	})
	if len(rows) == 0 {
		t.Fatal("the service's tables hold nothing")
	}
	return strings.Join(rows, "\n")
}

// The one salted counter of source addresses, with its salt: both are there, the counter's name is the address's /24
// under that salt, and no key or value of Redis says the address.
func (self *userScope14Service) requireCounter(t testing.TB, source string, count string) (counterKey string, salt []byte) {
	t.Helper()
	const saltKey, counterPrefix = "{fbsalt}", "{fbsrc_"
	prefix, err := netip.MustParseAddr(source).Prefix(24)
	if err != nil {
		t.Fatal(err)
	}
	network := prefix.Addr().AsSlice()
	kept := self.redis.Dump()
	salt = kept[saltKey]
	if len(salt) != sha256.Size {
		t.Fatalf("the counters' salt holds %d bytes", len(salt))
	}
	sum := hmac.New(sha256.New, salt)
	sum.Write(network)
	want := counterPrefix + hex.EncodeToString(sum.Sum(nil)[:16]) + "}"
	for key, value := range kept {
		if strings.HasPrefix(key, counterPrefix) {
			if counterKey != "" {
				t.Errorf("Cleo's two devices on one network fill more than one counter")
			}
			counterKey = key
		}
		for _, said := range []string{source, prefix.Addr().String(), hex.EncodeToString(network), string(network)} {
			if strings.Contains(key, said) || key != saltKey && strings.Contains(string(value), said) {
				t.Errorf("Redis key %q says where a message came from", key)
			}
		}
	}
	if counterKey != want || string(kept[counterKey]) != count {
		t.Fatalf("the counter is %q at %q, want %s under the day's salt", counterKey, kept[counterKey], count)
	}
	return counterKey, salt
}

// Cleo's conversation as her phone shows it: the texts in order with who wrote each, and the entry's status.
func userScope14Conversation(t testing.TB, app *sdk.Sidecar) (entry, status string, said []string, raw string) {
	t.Helper()
	raw, err := app.Support().Conversation("")
	if err != nil {
		t.Fatal(err)
	}
	view := &struct {
		Items []*struct {
			Stub     *sidecar.SupportItemStub      `json:"stub"`
			Messages []*sidecar.SupportReadMessage `json:"messages"`
		} `json:"items"`
	}{}
	if err := json.Unmarshal([]byte(raw), view); err != nil || len(view.Items) != 1 || view.Items[0].Stub == nil {
		t.Fatalf("the phone does not show one conversation: %v, %s", err, raw)
	}
	for _, message := range view.Items[0].Messages {
		if message != nil && message.Text != "" {
			said = append(said, message.From+": "+message.Text)
		}
	}
	return view.Items[0].Stub.Entry, view.Items[0].Stub.Status, said, raw
}

// Has the agent write to support over MCP with sidecar's log, and answers what the tool said.
func askUserScope14Agent(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, entry string) (*sidecar.SupportToolManifest, string, sidecar.Id) {
	t.Helper()
	queued := &struct {
		Outcome    string                       `json:"outcome"`
		ClientRef  string                       `json:"client_ref"`
		ApprovalId string                       `json:"approval_id"`
		Manifest   *sidecar.SupportToolManifest `json:"manifest"`
	}{}
	result := callUserHelpMcp(t, ctx, session, "support_send", map[string]any{"text": userScope14Agent, "entry": entry, "kind": "bug", "logs": true})
	decodeUserHelpMcp(t, result, queued)
	approvalId, err := sidecar.ParseId(queued.ApprovalId)
	if err != nil || queued.Outcome != sidecar.SupportOutcomeApprovalPending || queued.Manifest == nil || queued.Manifest.Events == 0 {
		t.Fatalf("the agent's message with its log does not wait for Cleo: %+v, %v", queued, err)
	}
	help1ClientRef(t, queued.ClientRef)
	return queued.Manifest, queued.ClientRef, approvalId
}

// SCOPE-14.
func TestE2eUserScope14(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-14", 2)
	closing := newCaseClose(t, "SCOPE-14", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "scope-berths"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		ana := team.Owner.Devices()[0]
		teamRecord, err := team.RecordRepo(ana)
		if err != nil {
			t.Fatal(err)
		}
		teamRecordId := teamRecord.RepoId()
		if _, err := team.Grant(ctx, ana, teamRecordId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("give Ana the Team record's ingester: %v", err)
		}
		person, err := world.NewPerson(ctx, "cleo-berths")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, ana, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddMemberDevices(ctx, member, invite, 2)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.SaveAclPolicy(ctx, ana, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		for _, device := range devices {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		vaultRepo, err := devices[0].Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &devices[0].MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		vault := vaultRepo.RepoId()
		writer := bindUserMailApprovalRecord(ctx, t, devices[0], vault)
		phoneRecord := bindUserMailApprovalRecord(ctx, t, devices[1], vault)
		gate, err := world.InstallApprovalGate(ctx, devices[0])
		if err != nil {
			t.Fatal(err)
		}
		anaRecord, _ := userDayTeamRecord(ctx, t, ana)
		if _, err := worldKeysAwaitGeneration(ctx, ana, teamRecordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}

		service := openUserScope14Service(ctx, t, world)
		defer service.close()
		notice := &userFlSupportRoute{summary: userFlPersonReads, version: 1, hostless: true}
		policy := newUserFlSupportPolicy(t, "user-scope-14", notice)
		laptop := openUserScope14Device(ctx, t, service, policy, devices[0], userScope14LaptopSource)
		defer laptop.client.Close()
		phone := openUserScope14Device(ctx, t, service, policy, devices[1], userScope14PhoneSource)
		defer phone.client.Close()
		screens := closing.Screens()

		// 1. The signed policy names no host yet. Cleo reads and accepts the notice, and her message waits on her phone.
		if answer := userHelpPersonSend(t, phone.app, userScope14Person); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
			t.Fatalf("the phone took a message before Cleo accepted the notice: %+v", answer)
		}
		if shown := safetySupportView(t, phone.app); shown.Summary != userFlPersonReads || shown.Covered {
			t.Fatalf("the phone shows %q, covered %t, want the notice still to accept", shown.Summary, shown.Covered)
		}
		if err := phone.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatal(err)
		}
		awaitUserHelp(t, ctx, "the accepted notice on the laptop", func() bool {
			return laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en") == nil
		})
		first := userHelpPersonSend(t, phone.app, userScope14Person)
		if first.Result == nil || first.Result.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("the phone did not keep Cleo's message: %+v", first)
		}
		for range 2 {
			_ = phone.client.Wake(ctx)
		}
		state, err := phone.client.State()
		if err != nil || state.Open || state.Reason != sidecar.SupportStateNoHost {
			t.Fatalf("the phone says %+v while no host is named: %v", state, err)
		}
		waiting, err := phone.client.Outbox(ctx)
		if err != nil || len(waiting) != 1 || waiting[0].Text != userScope14Person || waiting[0].State != "sending" || waiting[0].Hold != "" {
			t.Fatalf("the waiting message reads %s: %v", userBot4Json(t, waiting), err)
		}
		if requests := service.requests(); len(requests) != 0 {
			t.Fatalf("a message left for a host nobody signed: %v", requests)
		}

		// A policy that names the host is installed, under the notice she accepted. Her message goes there alone.
		policy.publish(t, &userFlSupportRoute{summary: userFlPersonReads, version: 1, host: service.host})
		if shown := safetySupportView(t, phone.app); !shown.Covered || shown.Acknowledged != 1 {
			t.Fatalf("the same notice asks again under the policy that names the host: %+v", shown)
		}
		if line, err := policy.store.SupportLine(); err != nil || line.Host != service.host || len(line.Subprocessors) != 0 {
			t.Fatalf("the signed support line reads %+v: %v", line, err)
		}
		// the service took it and its answer is lost: her phone asks whether it arrived, and it is one entry
		arrived := qualification.loseSupportAnswer(t, service, "/entries")
		awaitUserHelp(t, ctx, "Cleo's waiting message at the named host", func() bool {
			_ = phone.client.Wake(ctx)
			listed, _ := service.list(ctx, t)
			waiting, err := phone.client.Outbox(ctx)
			return len(listed) == 1 && err == nil && len(waiting) == 0
		})
		arrived()
		listed, _ := service.list(ctx, t)
		entry := listed[0].Id
		awaitUserHelp(t, ctx, "the conversation on the laptop", func() bool {
			_ = laptop.client.Wake(ctx)
			items, err := laptop.client.List(&sidecar.SupportListArgs{Scope: "member"})
			return err == nil && len(items) == 1 && items[0].Entry == entry
		})

		// Her agent asks to send a message with sidecar's log. She reads the log whole on the laptop that would send it, and
		// the card on her phone names the same bytes.
		laptop.log.Event(sidecar.SupportLogCodeDaemonStarted, sidecar.SupportLogFieldRelease(sidecar.Version))
		session := openUserHelpMcp(t, ctx, laptop.device, laptop.client, t.TempDir())
		manifest, agentRef, approvalId := askUserScope14Agent(ctx, t, session, entry)
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		preview, err := laptop.app.Support().Logs(fmt.Sprintf(`{"sent":%q}`, agentRef))
		if err != nil {
			t.Fatalf("read the attached log on the laptop: %v", err)
		}
		document := &sidecar.SupportLogBundleDocument{}
		if err := json.Unmarshal([]byte(preview), document); err != nil || len(document.Events) != manifest.Events ||
			!slices.ContainsFunc(document.Events, func(event *sidecar.SupportLogBundleEvent) bool {
				return event.Component == "daemon" && event.Code == "started"
			}) {
			t.Fatalf("the preview does not show the log's %d events: %v, %s", manifest.Events, err, preview)
		}
		screens.Showed("Cleo's laptop", "the log to send", preview)
		screens.Says("Cleo's laptop", "the log to send", "daemon", "started")
		if shown := service.show(ctx, t, entry); shown.Seq != 1 || len(service.bucket.contents()) != 0 {
			t.Fatalf("the agent's message or its log left before Cleo answered: %+v", shown)
		}
		pending := userHelpPendingRequest(t, ctx, writer, vault, approvalId, "the laptop")
		support := pending.Request.Action.Action.GetSupport()
		if support.GetText() != userScope14Agent || support.GetEntry() != entry || hex.EncodeToString(support.GetBundle().GetSha256()) != manifest.Sha256 {
			t.Fatalf("the signed request binds another message: %+v", support)
		}
		if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
			t.Fatal(err)
		}
		if checked, err := phoneRecord.Approvals().CheckNotices(ctx, vault); err != nil || !slices.Contains(checked.Backed, approvalId) {
			t.Fatalf("the phone did not verify the laptop's signed notice: %v", err)
		}
		approvals := phone.app.GetApprovals()
		card := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
		if card.Action != "support_send" || card.Uses != 1 || !strings.Contains(card.Text, userScope14Agent) || !strings.Contains(card.Text, manifest.Sha256) {
			t.Fatalf("the phone's card does not show the message and its log: %+v", card)
		}
		screens.Showed("Cleo's phone", "the agent's request", card.Text)
		screens.Says("Cleo's phone", "the agent's request", userScope14Agent, manifest.Sha256)
		// the service took the log and its answer is lost: the laptop sends it again, and the entry has it once
		taken := qualification.loseSupportAnswer(t, service, "/attachments")
		approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, approvalId, sdk.SidecarDecisionApprove, devices[1].Sidecar().Identity().SidecarId, pending.Request)
		awaitUserHelp(t, ctx, "the approved message and its log", func() bool {
			_ = laptop.client.Wake(ctx)
			waiting, err := laptop.client.Outbox(ctx)
			return service.show(ctx, t, entry).Seq == 3 && err == nil && len(waiting) == 0
		})
		taken()
		if requests := service.requests(); len(requests) != 1 || requests[service.host] == 0 {
			t.Fatalf("support's messages reached %v, want %s alone", requests, service.host)
		}

		// 2. The operator lists, reads, answers and moves the entry, each write under the sequence last read.
		listed, listing := service.list(ctx, t)
		if len(listed) != 1 || listed[0].Id != entry || listed[0].Status != feedback.FeedbackStatusReceived || listed[0].Seq != 3 ||
			bytes.Contains(listing, []byte(userScope14Person)) || bytes.Contains(listing, []byte(userScope14Agent)) {
			t.Fatalf("the operator's list reads %s", listing)
		}
		shown := service.show(ctx, t, entry)
		if shown.Network != team.NetworkId.String() || shown.Tier != string(sidecar.SupportTierHuman) || !bytes.Contains(shown.Body, []byte(userScope14Person)) || len(shown.Events) != 3 {
			t.Fatalf("the operator reads another entry: %s", userBot4Json(t, shown))
		}
		followup, attachment := shown.Events[1], shown.Events[2]
		if followup.Type != feedback.FeedbackEventFollowup || !bytes.Contains(followup.Body, []byte(userScope14Agent)) ||
			attachment.Type != feedback.FeedbackEventAttachment || attachment.Sha256 != manifest.Sha256 || attachment.Bytes != manifest.Size {
			t.Fatalf("the operator reads another follow-up or log than Cleo approved: %s", userBot4Json(t, shown.Events))
		}
		if kept := service.bucket.contents(); len(kept) != 1 || fmt.Sprintf("%x", sha256.Sum256(kept[0])) != manifest.Sha256 {
			t.Fatalf("the service keeps %d attachments, not the one Cleo read", len(kept))
		}
		write := func(path string, input *feedback.TriageWrite, writeId string, want int) *feedback.FeedbackAnswer {
			t.Helper()
			input.Author = userScope14Operator
			status, answer := service.triage(ctx, t, http.MethodPost, "/"+entry+path, writeId, input)
			if status != want {
				t.Fatalf("the operator's write to %s under sequence %d answered %d, want %d: %s", path, input.ExpectedSeq, status, want, answer)
			}
			decoded := &feedback.FeedbackAnswer{}
			if want == http.StatusCreated || want == http.StatusOK {
				if err := json.Unmarshal(answer, decoded); err != nil {
					t.Fatal(err)
				}
			}
			return decoded
		}
		replyId := userScope14WriteId(t)
		if answer := write("/notes", &feedback.TriageWrite{ExpectedSeq: 3, Note: userScope14Reply}, replyId, http.StatusCreated); answer.Seq != 4 {
			t.Errorf("the reply took sequence %d, want 4", answer.Seq)
		}
		if answer := write("/notes", &feedback.TriageWrite{ExpectedSeq: 3, Note: userScope14Reply}, replyId, http.StatusOK); answer.Seq != 4 || !answer.Replayed {
			t.Errorf("the same reply sent again answered %+v", answer)
		}
		write("/notes", &feedback.TriageWrite{ExpectedSeq: 3, Note: "An answer to an entry read too long ago."}, userScope14WriteId(t), http.StatusConflict)
		write("/status", &feedback.TriageWrite{ExpectedSeq: 3, To: feedback.FeedbackStatusInProgress}, userScope14WriteId(t), http.StatusConflict)
		if answer := write("/status", &feedback.TriageWrite{ExpectedSeq: 4, To: feedback.FeedbackStatusInProgress}, userScope14WriteId(t), http.StatusCreated); answer.Seq != 5 {
			t.Errorf("the status took sequence %d, want 5", answer.Seq)
		}
		answered := service.show(ctx, t, entry)
		if answered.Seq != 5 || answered.Status != feedback.FeedbackStatusInProgress || len(answered.Events) != 5 ||
			answered.Events[3].Note != userScope14Reply || answered.Events[3].Author != userScope14Operator {
			t.Fatalf("a refused write changed the entry: %s", userBot4Json(t, answered))
		}

		// Nobody else reads it: a wrong key, a customer's token at the operator's door, another member of the Team, or no one
		// at all. Nothing of it stands on a public board.
		cleoToken, err := (&userScope14Token{core: devices[1].Sidecar(), domain: service.domain}).SupportToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		anaToken, err := (&userScope14Token{core: ana.Sidecar(), domain: service.domain}).SupportToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wrongKey := base64.RawURLEncoding.EncodeToString(make([]byte, sha256.Size))
		for _, refused := range []struct {
			who           string
			path          string
			authorization string
			status        int
		}{
			{who: "a wrong operator key", path: "/v1/triage/entries/" + entry, authorization: feedback.TriageAuthorizationPrefix + wrongKey, status: http.StatusUnauthorized},
			{who: "Cleo's token at the operator's list", path: "/v1/triage/entries", authorization: "Bearer " + cleoToken, status: http.StatusUnauthorized},
			{who: "Ana's token", path: "/v1/entries/" + entry + "/status", authorization: "Bearer " + anaToken, status: http.StatusNotFound},
			{who: "no token", path: "/v1/entries/" + entry + "/status", status: http.StatusUnauthorized},
			{who: "a visitor to a public board", path: "/board/" + entry, status: http.StatusNotFound},
		} {
			status, answer := service.call(ctx, t, http.MethodGet, refused.path, refused.authorization, "", nil)
			if status != refused.status || bytes.Contains(answer, []byte(userScope14Person)) || bytes.Contains(answer, []byte(userScope14Reply)) {
				t.Errorf("%s read %s: %d %s", refused.who, refused.path, status, answer)
			}
		}
		anaDevice := openUserScope14Device(ctx, t, service, policy, ana, userScope14AnaSource)
		defer anaDevice.client.Close()
		if err := anaDevice.client.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		if items, err := anaDevice.client.List(nil); err != nil || len(items) != 0 {
			t.Errorf("Ana's device lists %d of Cleo's conversations: %v", len(items), err)
		}
		if _, err := anaDevice.client.Read(ctx, &sidecar.SupportReadArgs{Entry: entry}); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalNotFound {
			t.Errorf("Ana's device opened Cleo's conversation: %v", err)
		}

		awaitUserHelp(t, ctx, "the reply on Cleo's phone", func() bool {
			_ = phone.client.Wake(ctx)
			_, status, _, _ := userScope14Conversation(t, phone.app)
			return status == feedback.FeedbackStatusInProgress
		})
		shownEntry, _, said, raw := userScope14Conversation(t, phone.app)
		if want := []string{"you: " + userScope14Person, "build-helper: " + userScope14Agent, "support: " + userScope14Reply}; shownEntry != entry || !slices.Equal(said, want) {
			t.Fatalf("the phone shows %q in entry %s, want %q in %s", said, shownEntry, want, entry)
		}
		screens.Showed("Cleo's phone", "the conversation", raw)
		screens.Says("Cleo's phone", "the conversation", userScope14Person, userScope14Agent, userScope14Reply)
		if strings.Contains(raw, userScope14Operator) {
			t.Error("the phone names the operator")
		}
		if err := laptop.client.Wake(ctx); err != nil {
			t.Fatal(err)
		}

		// 3. The Team's record has a row for each message and none of their words.
		for _, record := range []*sidecar.SidecarRecord{writer, phoneRecord} {
			if err := flushCaseRecord(ctx, record); err != nil {
				t.Fatal(err)
			}
		}
		if err := ana.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if err := anaRecord.Ingester().Ingest(ctx, teamRecordId); err != nil {
			t.Fatalf("read the member's deposits: %v", err)
		}
		if err := flushCaseRecord(ctx, anaRecord); err != nil {
			t.Fatal(err)
		}
		rows := userDec7Record(ctx, t, anaRecord, teamRecordId)
		if count, texts := userDec7Texts(t, rows); count == 0 || len(texts) != 0 {
			t.Errorf("the Team's record holds %d rows of the conversation, with the texts %q", count, texts)
		}
		for _, row := range rows {
			for _, text := range []string{userScope14Person, userScope14Agent, userScope14Reply} {
				if bytes.Contains(row.Body, []byte(text)) {
					t.Errorf("a row of the Team's record holds %q", text)
				}
			}
		}

		// Her third message meets the limit of her address. It is never queued past one (DESIGN-COMPUTE §28.14): her phone
		// keeps it as not sent. The counter is the only place that knows the address, under a salt, and both go a day after
		// the first message.
		counterKey, salt := service.requireCounter(t, userScope14PhoneSource, "2")
		later := userHelpPersonSend(t, phone.app, userScope14Later)
		if later.Result == nil || later.Result.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("the phone did not keep Cleo's later message: %+v", later)
		}
		awaitUserHelp(t, ctx, "the refusal at the address's limit", func() bool {
			_ = phone.client.Wake(ctx)
			return string(service.redis.Dump()[counterKey]) == "3"
		})
		requireUnsent := func(when string) {
			t.Helper()
			awaitUserHelp(t, ctx, "the unsent message "+when, func() bool {
				_ = phone.client.Wake(ctx)
				unsent, err := phone.client.Outbox(ctx)
				return err == nil && len(unsent) == 1 && unsent[0].ClientRef == later.Result.ClientRef && unsent[0].Text == userScope14Later && unsent[0].State == "not_sent"
			})
			if listed, _ := service.list(ctx, t); len(listed) != 1 {
				t.Fatalf("the service took a message past the address's limit, %s: %d entries", when, len(listed))
			}
		}
		requireUnsent("at the limit")
		unsent, err := phone.app.Support().Conversation("")
		if err != nil {
			t.Fatal(err)
		}
		screens.Showed("Cleo's phone", "the message not sent", unsent)
		screens.Says("Cleo's phone", "the message not sent", "not_sent", later.Result.ClientRef)
		requireKept := func(when string, want bool) {
			t.Helper()
			for _, key := range []string{counterKey, "{fbsalt}"} {
				if _, kept, err := service.redis.Get(ctx, key); err != nil || kept != want {
					t.Errorf("%s Redis keeps %s: %t, want %t, %v", when, key, kept, want, err)
				}
			}
		}
		service.redisClock.Advance(24*time.Hour - time.Second)
		requireKept("a second before the day ends", true)
		service.redisClock.Advance(time.Second)
		requireKept("once the day has ended", false)
		requireUnsent("on a new day, before she sends it again")
		if answer, err := phone.app.Support().Resend(later.Result.ClientRef); err != nil || !strings.Contains(answer, `"queued"`) {
			t.Fatalf("Cleo sends her message again: %s, %v", answer, err)
		}
		awaitUserHelp(t, ctx, "the later message, sent again", func() bool {
			_ = phone.client.Wake(ctx)
			listed, _ := service.list(ctx, t)
			return len(listed) == 2
		})
		sent := ""
		awaitUserHelp(t, ctx, "the later message on Cleo's phone", func() bool {
			_ = phone.client.Wake(ctx)
			var err error
			sent, err = phone.app.Support().Conversation("")
			return err == nil && strings.Contains(sent, userScope14Later)
		})
		screens.Showed("Cleo's phone", "the message sent again", sent)
		screens.Says("Cleo's phone", "the message sent again", userScope14Later)
		if nextKey, nextSalt := service.requireCounter(t, userScope14PhoneSource, "1"); nextKey == counterKey || bytes.Equal(nextSalt, salt) {
			t.Error("the next day's counter can be joined to the last day's")
		}
		kept := userScope14Rows(ctx, t)
		for _, source := range []string{userScope14LaptopSource, userScope14PhoneSource, userScope14AnaSource, "198.51.100.0"} {
			if strings.Contains(kept, source) {
				t.Errorf("the service's tables hold the address %s", source)
			}
		}
		if !strings.Contains(kept, userScope14Reply) {
			t.Error("the service's tables were not read: they lack the reply")
		}

		capture := world.T3().Net().Capture()
		for _, source := range []string{userScope14LaptopSource, userScope14PhoneSource, userScope14AnaSource} {
			capture.Forbid("a support sender's address", []byte(source))
		}
		for kind, text := range map[string]string{"Cleo's message": userScope14Person, "Cleo's later message": userScope14Later, "the agent's message": userScope14Agent, "support's reply": userScope14Reply} {
			closing.Plant(capture, kind, text)
			// the service reads the conversation whole, which the notice says and support-1 lists
			if err := capture.Declare("support-1", kind, sidecartest.PrivacyClassPostgres); err != nil {
				t.Fatal(err)
			}
		}
		effects := closing.Effects()
		for _, ref := range []string{first.Result.ClientRef, sidecar.ToolIdDigits(agentRef), later.Result.ClientRef} {
			effects.Did(userScope14Effect, ref)
		}
		effects.Read(userScope14Effect, func(ctx context.Context) ([]string, error) { return userScope14ClientRefs(ctx) })
		deviceName := func(device *sidecart3.T3Device) sidecar.Id { return device.Sidecar().Identity().SidecarId }
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(),
			deviceNames: map[sidecar.Id]string{deviceName(ana): "Ana's laptop", deviceName(devices[0]): "Cleo's laptop", deviceName(devices[1]): "Cleo's phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by Ana's laptop", "repo_grant by Ana's laptop",
				"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Cleo's laptop", "repo_create(vault) by Cleo's laptop",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Every message the service filed, by its sender's reference, once for each time it was filed.
func userScope14ClientRefs(ctx context.Context) (refs []string, returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT client_ref FROM feedback_entry WHERE client_ref IS NOT NULL
				UNION ALL
				SELECT client_ref FROM feedback_event WHERE event_type = 'followup' AND client_ref IS NOT NULL
			`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var ref string
					server.Raise(result.Scan(&ref))
					refs = append(refs, ref)
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return refs, returnErr
}
