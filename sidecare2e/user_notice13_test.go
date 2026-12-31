//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-13 (QD-1696, QD-1701, QD-1702): two of Dana's messages sign her in, one with a code and one with a link. No
// search finds either by its secret, on the desk's agent, on her phone or at the laptop her phone asks, whether or not
// she lets models read sign-in mail. Where the desk's agent does find one by its ordinary words, and those words do not
// give it away, the entry the desk's own list left behind does, and nothing is read from the store because of a search.
// With mail kept from agents a search shows them none, and her own view of her codes still works.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What Dana's two sign-in messages keep secret, and the words of all she has saved.
const (
	notice13Code       = "482913"
	notice13LinkSecret = "9fk2Lq81zXw3"
	notice13Link       = "https://desk.example/sign-in/" + notice13LinkSecret
	notice13Number     = "31415"
	notice13Ordinary   = "harbour"
	notice13NotePath   = "plans/harbour-day.txt"
	notice13NoteText   = "The harbour day needs two more helpers."
)

// Each thing a person or an agent might type to find a sign-in message by its secret.
func notice13SecretQueries() []string {
	return []string{notice13Code, notice13LinkSecret, "sign-in code " + notice13Code, "sign-in/" + notice13LinkSecret, notice13Code[:5]}
}

// How the store's requests from one device for the messages of one mailbox are counted. A search may read the mailbox's
// table again, whole and whatever it asks (I-19), and its index, whose own files lie as deep (.ur-index/i2/a/m). So only a
// message counts, m/<month>/<h>/<id>: the store sees a token for each part of its path, and messages is the first's.
type notice13Reads struct {
	next     http.Handler
	path     string
	deviceId string
	messages []byte
	count    atomic.Int64
}

// Counts a read and passes every request on.
func (self *notice13Reads) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method == http.MethodPost && request.URL.Path == self.path {
		if claims := evsConcurrencyBearerClaims(request); claims != nil && claims.SidecarId == self.deviceId {
			body, err := io.ReadAll(request.Body)
			request.Body.Close()
			request.Body = io.NopCloser(bytes.NewReader(body))
			asked := &protocol.EvsReadRequest{}
			if err != nil || proto.Unmarshal(body, asked) != nil || slices.ContainsFunc(asked.GetPaths(), func(path *protocol.EvsReadPath) bool {
				return slices.ContainsFunc(path.GetTokenPaths(), func(tokens *protocol.EvsSourcePath) bool {
					return len(tokens.GetTokenPath()) == 4 && bytes.Equal(tokens.GetTokenPath()[0], self.messages)
				})
			}) {
				self.count.Add(1)
			}
		}
	}
	self.next.ServeHTTP(writer, request)
}

// Counts device's reads of a message in repoId from now on.
func countNotice13Reads(t testing.TB, world *World, device *sidecart3.T3Device, repoId sidecar.Id) *notice13Reads {
	t.Helper()
	repoKey := device.Sidecar().GkmHeldKey(repoId, 1)
	if repoKey == nil {
		t.Fatal("the desk holds no key of the mailbox")
	}
	pathKey, err := sidecar.NewEvsPathKey(repoKey)
	if err != nil {
		t.Fatal(err)
	}
	folder, _, _ := strings.Cut(sidecar.MailMessagePath(sidecar.MailYearMonthOf(uint64(time.Now().UnixMilli())), sidecar.NewId()), "/")
	messages, err := sidecar.EvsPathTokens(pathKey, [][]byte{[]byte(folder)})
	if err != nil {
		t.Fatal(err)
	}
	block, api := world.Block(WorldBlockEvs), world.T3().Api()
	self := &notice13Reads{
		next: &worldLb{block: block}, path: "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/read",
		deviceId: device.Sidecar().Identity().SidecarId.String(), messages: messages[0].Bytes(),
	}
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, self); err != nil {
		t.Fatal(err)
	}
	return self
}

// Text a result fences as somebody else's, without its fence.
func notice13Unfenced(text string) string {
	return strings.TrimSuffix(strings.TrimPrefix(text, mcp.McpUntrustedBegin+"\n"), "\n"+mcp.McpUntrustedEnd)
}

// Holds text to neither secret.
func checkNotice13NoSecret(t testing.TB, what string, text string) {
	t.Helper()
	for _, secret := range []string{notice13Code, notice13LinkSecret} {
		if strings.Contains(text, secret) {
			t.Errorf("%s shows the secret %s: %s", what, secret, text)
		}
	}
}

// An agent on Dana's desk: its MCP tools, and the daemon its shell's ur commands ask.
type notice13Agent struct {
	session   *mcpclient.ClientSession
	control   *sidecar.DaemonClient
	networkId sidecar.Id
	// Dana lets models read her sign-in mail, so a message found by its own words may show its link.
	linkShown bool
	leave     func()
}

// An agent on the desk, with a session over MCP and a line to the daemon.
func openNotice13Agent(ctx context.Context, t testing.TB, desk *sidecart3.T3Device) *notice13Agent {
	t.Helper()
	networkId := desk.Sidecar().Identity().NetworkId
	control, closeDaemon := dialPassiveVaultT3(t, ctx, networkId, desk.Sidecar())
	session, _, _, leaveMcp := userCalendarMcpSession(ctx, t, desk, false)
	return &notice13Agent{session: session, control: control, networkId: networkId, leave: func() {
		leaveMcp()
		closeDaemon()
	}}
}

// One page of a search asked with args into answer. Answers the whole reply as the agent has it.
type notice13Ask func(ctx context.Context, t testing.TB, args map[string]any, answer *sidecar.SearchToolResult) string

// Asks with the search tool.
func (self *notice13Agent) askMcp(ctx context.Context, t testing.TB, args map[string]any, answer *sidecar.SearchToolResult) string {
	t.Helper()
	return self.call(ctx, t, "search", args, answer)
}

// Asks as `ur search` does in the agent's shell.
func (self *notice13Agent) askShell(ctx context.Context, t testing.TB, args map[string]any, answer *sidecar.SearchToolResult) string {
	t.Helper()
	params := map[string]any{"network": self.networkId.String()}
	for name, value := range args {
		params[name] = value
	}
	var reply json.RawMessage
	if err := self.control.Call(ctx, sidecar.DaemonMethodSearch, params, false, &reply); err != nil {
		t.Fatalf("the agent's ur search with %v: %v", args, err)
	}
	if err := json.Unmarshal(reply, answer); err != nil {
		t.Fatalf("the agent's ur search answered %s: %v", reply, err)
	}
	return string(reply)
}

// Calls a tool and decodes its data into out. Answers the whole reply as the agent has it.
func (self *notice13Agent) call(ctx context.Context, t testing.TB, name string, args map[string]any, out any) string {
	t.Helper()
	reply, err := self.session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	if err != nil || reply == nil || reply.IsError {
		t.Fatalf("the agent's %s with %v: %+v, %v", name, args, reply, err)
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	structured, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	envelope := &struct {
		Data json.RawMessage `json:"data"`
	}{}
	if err := json.Unmarshal(structured, envelope); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		t.Fatalf("the agent's %s answered %s: %v", name, structured, err)
	}
	return string(encoded)
}

// What a search showed the agent.
type notice13Found struct {
	// Each message's snippet by its subject.
	SubjectSnippets map[string]string
	// The paths of the files.
	Paths []string
}

// Searches for query, outside mail included, and reads every page.
func (self *notice13Agent) search(ctx context.Context, t testing.TB, ask notice13Ask, query string) *notice13Found {
	t.Helper()
	found := &notice13Found{SubjectSnippets: map[string]string{}}
	args := map[string]any{"query": query, "untrusted": "include", "wait_ms": 20_000}
	for range 20 {
		answer := &sidecar.SearchToolResult{}
		shown := strings.ReplaceAll(ask(ctx, t, args, answer), query, "")
		if self.linkShown {
			shown = strings.ReplaceAll(shown, notice13Link, "")
		}
		checkNotice13NoSecret(t, "a search for "+query, shown)
		for _, hit := range answer.Hits {
			if hit.Stub || hit.Indexer != "" || hit.Open == nil {
				t.Errorf("a search for %s shows a hit without its text: %+v", query, hit)
				continue
			}
			if path, _ := hit.Open.Arguments["path"].(string); path != "" {
				found.Paths = append(found.Paths, path)
				continue
			}
			found.SubjectSnippets[notice13Unfenced(hit.Fields["subject"])] = notice13Unfenced(hit.Snippet)
		}
		if answer.Status.Complete {
			return found
		}
		if answer.Status.NextCursor == "" {
			t.Fatalf("a search for %s stopped short with no cursor: %+v", query, answer.Status)
		}
		args = map[string]any{"cursor": answer.Status.NextCursor, "untrusted": "include", "wait_ms": 20_000}
	}
	t.Fatalf("a search for %s never ended", query)
	return nil
}

// One message as mail_list shows it to an agent.
type notice13Listed struct {
	Subject string `json:"subject"`
	Snippet string `json:"snippet"`
	SignIn  string `json:"sign_in"`
}

// Lists the inbox, by subject, and answers the whole reply too.
func (self *notice13Agent) list(ctx context.Context, t testing.TB) (map[string]*notice13Listed, string) {
	t.Helper()
	answer := &struct {
		Messages []*notice13Listed `json:"messages"`
	}{}
	reply := self.call(ctx, t, "mail_list", map[string]any{}, answer)
	subjectMessages := map[string]*notice13Listed{}
	for _, message := range answer.Messages {
		message.Subject, message.Snippet = notice13Unfenced(message.Subject), notice13Unfenced(message.Snippet)
		subjectMessages[message.Subject] = message
	}
	return subjectMessages, reply
}

// Dana's desk, her phone, and what each search of them should show.
type notice13World struct {
	home    *notice11Home
	screens *sidecartest.CaseScreens
	desk    *sidecart3.T3Device
	reads   *notice13Reads
	// Her mailbox and the folder, which her phone searches.
	repoIds  *sdk.IdList
	folderId sidecar.Id
	// The laptop, as the phone names the one it asked.
	indexerName string
	// Each message's subject and the start of its own words.
	subjectWords map[string]string
	codeSubject  string
	linkSubject  string
	walkSubject  string
	domain       string
}

// Brings the desk's index and its view of her flags up to date, until a search there finds all it should.
func (self *notice13World) settleDesk(ctx context.Context, t testing.TB) {
	t.Helper()
	running := self.desk.Sidecar()
	userRecoveryWait(ctx, t, "the desk's index", func() (bool, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := running.RunSearchBackgroundSync(window); err != nil {
			return false, err
		}
		stream, err := running.Search(window, &sidecar.SearchRequest{Text: notice13Ordinary})
		if err != nil {
			return false, err
		}
		defer stream.Close()
		count := 0
		for {
			hits, progress, done, err := stream.Next()
			if err != nil {
				return false, err
			}
			count += len(hits)
			if done {
				if count != len(self.subjectWords)+1 {
					return false, fmt.Errorf("%d hits, excluded %+v", count, progress.Excluded)
				}
				return true, nil
			}
		}
	})
}

// Waits until the desk owes the mailbox no first index build. Its mail component makes that build by itself once it
// administers the mailbox, reading every message, so one that still ran would be counted against the searches. The
// call here is the component's own: it answers nothing once a whole build stands, which it makes where none does, and
// it is refused while the component holds the index's lock.
func (self *notice13World) awaitDeskMailIndex(ctx context.Context, t testing.TB) {
	t.Helper()
	evs, err := self.desk.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the desk's first build of the mail index", func() (bool, error) {
		built, err := sidecar.MailIndexBuildOnce(ctx, &sidecar.MailIndexBuildArgs{Repo: evs.Repo(self.home.mailboxId)})
		return err == nil && built == nil, err
	})
}

// What an agent may see at one time.
type notice13Sight struct {
	// Her mcp_mail switch, which the search tool follows.
	Mail bool
	// The desk keeps the entries of a list, which hold the start of each message.
	Listed bool
	// Her sign_in_mail switch lets models read sign-in mail.
	SignInAllowed bool
}

// A new session of the desk's agent searches for the ordinary words, for each secret and for a plain number. Meanwhile
// the desk reads no message from the store.
//
// It is asked both ways: with the search tool, and as ur search on the desk. A hit is shaped alike in both. Her mcp_mail
// switch is the tool's alone, since ur search is a command of her own (DESIGN-COMPUTE 23.4).
func (self *notice13World) checkAgent(ctx context.Context, t testing.TB, when string, sight *notice13Sight) {
	t.Helper()
	self.settleDesk(ctx, t)
	self.awaitDeskMailIndex(ctx, t)
	agent := openNotice13Agent(ctx, t, self.desk)
	defer agent.leave()
	agent.linkShown = sight.SignInAllowed
	before := self.reads.count.Load()
	wants := map[string]string{}
	for subject, words := range self.subjectWords {
		wants[subject] = ""
		if sight.Listed {
			wants[subject] = words
		}
	}
	switch {
	case !sight.Listed:
	case sight.SignInAllowed:
		wants[self.linkSubject] += " " + notice13Link
	default:
		wants[self.codeSubject] = "a sign-in code from " + self.domain + " (withheld)"
		wants[self.linkSubject] = "a sign-in link from " + self.domain + " (withheld)"
	}
	// which search read messages, for the reads' own finding below
	readers, counted := []string{}, before
	note := func(way string, query string) {
		if now := self.reads.count.Load(); now != counted {
			readers = append(readers, fmt.Sprintf("%d by %s for %q", now-counted, way, query))
			counted = now
		}
	}
	for way, ask := range map[string]notice13Ask{"the search tool": agent.askMcp, "ur search": agent.askShell} {
		want, mail := wants, true
		if way == "the search tool" && !sight.Mail {
			want, mail = map[string]string{}, false
		}
		// the tool opens a file by its path under the repo's name, `ur search` by its path in the repo
		path := notice13NotePath
		if way == "the search tool" {
			path = "/evs/id:" + self.folderId.String() + "/" + notice13NotePath
		}
		found := agent.search(ctx, t, ask, notice13Ordinary)
		note(way, notice13Ordinary)
		if len(found.SubjectSnippets) != len(want) || !slices.Equal(found.Paths, []string{path}) {
			t.Errorf("%s, %s for %s shows %q and the files %q", when, way, notice13Ordinary, found.SubjectSnippets, found.Paths)
		}
		for subject, words := range want {
			if snippet, shown := found.SubjectSnippets[subject]; !shown || !strings.HasPrefix(snippet, words) || words == "" && snippet != "" {
				t.Errorf("%s, the hit of %q by %s reads %q, want %q", when, subject, way, snippet, words)
			}
		}
		for _, query := range notice13SecretQueries() {
			if found := agent.search(ctx, t, ask, query); len(found.SubjectSnippets) != 0 || len(found.Paths) != 0 {
				t.Errorf("%s, %s for %s finds %q and %q", when, way, query, found.SubjectSnippets, found.Paths)
			}
			note(way, query)
		}
		numbered := agent.search(ctx, t, ask, notice13Number)
		note(way, notice13Number)
		if _, shown := numbered.SubjectSnippets[self.walkSubject]; shown != mail || (mail && len(numbered.SubjectSnippets) != 1) {
			t.Errorf("%s, %s for %s shows %q", when, way, notice13Number, numbered.SubjectSnippets)
		}
	}
	if read := self.reads.count.Load() - before; read != 0 {
		t.Errorf("%s, the desk read messages from the store %d times while its agent only searched: %q", when, read, readers)
	}
}

// Dana searches her mailbox and the folder on her phone, by itself and asking the laptop: her words find her mail, and
// no secret finds any. The laptop answers for both repos each time, so neither secret matches there either.
func (self *notice13World) checkPhone(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	search := self.home.phone.app.GetSearch()
	ask := func(ctx context.Context, query string, served bool) ([]*sdk.SidecarSearchHit, string) {
		t.Helper()
		request := &sdk.SidecarSearchQuery{Text: query, RepoIds: self.repoIds, Scope: sdk.SidecarSearchScopeCached, Remote: sdk.SidecarSearchRemoteOff}
		if served {
			request.Scope, request.Remote = sdk.SidecarSearchScopeAll, ""
		}
		self.screens.Showed("phone", "search field", query)
		pages, handle := startUserFindSearch(ctx, search, request)
		defer handle.Cancel()
		hits := []*sdk.SidecarSearchHit{}
		for {
			page := awaitUserFindPage(ctx, t, pages, 50)
			for index := range page.hits.Len() {
				hits = append(hits, page.hits.Get(index))
			}
			if page.progress.Code != "" || page.progress.Waiting != "" {
				return hits, fmt.Sprintf("it stopped: %+v", page.progress)
			}
			if !page.done {
				continue
			}
			if served && (page.progress.Remote != sdk.SidecarSearchRemoteStateAnswered || page.progress.FallbackReason != "") {
				return hits, fmt.Sprintf("the laptop did not answer: %+v", page.progress)
			}
			return hits, ""
		}
	}
	for _, served := range []bool{false, true} {
		where := when + ", on the phone"
		if served {
			where = when + ", at the laptop"
		}
		userRecoveryWait(ctx, t, "a whole search "+where, func() (bool, error) {
			s12SdkResult(ctx, t, "sync the phone's index", func(callback sdk.SidecarResultCallback) { search.RunBackgroundSync(5_000, callback) })
			hits, problem := ask(ctx, notice13Ordinary, served)
			titles, laptopCount := []string{}, 0
			for _, hit := range hits {
				titles = append(titles, hit.Title+" by "+hit.By)
				if hit.By == self.indexerName {
					laptopCount++
				}
			}
			// a hit the phone knows as well as the laptop does keeps the phone's own name
			if problem != "" || len(hits) != len(self.subjectWords)+1 || served != (0 < laptopCount) {
				return false, fmt.Errorf("it shows %q: %s", titles, problem)
			}
			for _, hit := range hits {
				self.screens.Showed("phone", "search", hit.Title+"\n"+hit.Snippet)
				if _, mail := self.subjectWords[hit.Title]; !mail && hit.Path != notice13NotePath {
					return false, fmt.Errorf("it shows %q of %s", hit.Title, hit.Path)
				}
			}
			return true, nil
		})
		// the phone asks another device only so often, and a search past that is one the laptop has not answered
		for _, query := range notice13SecretQueries() {
			userRecoveryWait(ctx, t, "an answer "+where+" to a search for "+query, func() (bool, error) {
				hits, problem := ask(ctx, query, served)
				if problem != "" {
					return false, fmt.Errorf("%s", problem)
				}
				if len(hits) != 0 {
					t.Errorf("%s, a search for %s finds %d", where, query, len(hits))
				}
				return true, nil
			})
		}
	}
}

// The switch as Dana's app sets it, once the desk reads it.
func (self *notice13World) set(ctx context.Context, t testing.TB, change string, took func(*sidecar.HarnessModelsKey) bool) {
	t.Helper()
	if err := self.home.phone.app.Models().SetSettings(change); err != nil {
		t.Fatalf("set %s in the app: %v", change, err)
	}
	userRecoveryWait(ctx, t, "the desk to read "+change, func() (bool, error) {
		read, err := self.desk.Sidecar().ModelsKey(ctx)
		if err != nil {
			return false, err
		}
		return read != nil && !read.Unreadable && read.Key != nil && took(read.Key), nil
	})
}

// Withheld mail cannot be found by searching for the secret.
func TestE2eUserNotice13(t *testing.T) {
	run := newUserVariantRun(t, "NOTICE-13", "default")
	closing := newCaseClose(t, "NOTICE-13", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = userMailWorldBlocks()
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute+30*time.Second)
		defer cancel()

		// Dana's laptop receives her mail and answers her phone's searches, and her agent works on the desk's computer,
		// whose copy of the mail nobody has listed yet.
		homeSettings := defaultNotice11HomeSettings()
		homeSettings.DeviceCount, homeSettings.Searchable = 2, true
		home := openNotice11Home(ctx, t, world, space, homeSettings)
		defer home.phone.close(t)
		laptop, desk, app := home.laptop, home.team.Owner.Devices()[1], home.phone.app
		deskMail, err := world.StartMail(ctx, desk, false, homeSettings.Mail)
		if err != nil {
			t.Fatalf("start the desk's mail: %v", err)
		}
		deskId, laptopId, phoneId := desk.Sidecar().Identity().SidecarId, laptop.Sidecar().Identity().SidecarId, app.Core().Identity().SidecarId
		folder, err := home.team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		for name, deviceId := range map[string]sidecar.Id{"desk": deskId, "phone": phoneId} {
			if _, err := home.team.Grant(ctx, laptop, folder.RepoId(), deviceId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
				t.Fatalf("let the %s read the folder: %v", name, err)
			}
		}
		if _, err := folder.Write(ctx, &sidecar.EvsWriteArgs{Path: notice13NotePath, Content: strings.NewReader(notice13NoteText), Size: int64(len(notice13NoteText))}); err != nil {
			t.Fatalf("save the folder's file: %v", err)
		}
		// She opens the file on both, which is how a device learns what a folder holds.
		deskEvs, err := desk.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitNoticeRepoKey(ctx, t, "desk", desk.Sidecar(), folder.RepoId())
		awaitNoticeRepoKey(ctx, t, "phone", app.Core(), folder.RepoId())
		var opened bytes.Buffer
		if _, err := deskEvs.Repo(folder.RepoId()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: notice13NotePath, Fresh: true}, &opened); err != nil || opened.String() != notice13NoteText {
			t.Fatalf("the desk opens the folder's file as %q: %v", opened.String(), err)
		}
		sdkFolderId, err := sdk.IdFromBytes(folder.RepoId().Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if file := userFindRead(ctx, t, app.GetEvs(), sdkFolderId, notice13NotePath, 0); string(file.Data) != notice13NoteText {
			t.Fatalf("the phone opens the folder's file as %q", file.Data)
		}

		// The code comes far below the words a hit shows, and the link's secret is what the index leaves out, so neither
		// message gives itself away. The link keeps its secret in its path: an answer that holds "token=" and such a
		// value is refused whole, as a credential's, even where Dana lets models read the link.
		const codeSubject, linkSubject, walkSubject = "Your harbour desk account", "Your harbour desk page", "Sunday along the harbour"
		const codeWords, linkWords, walkWords = "Welcome to the harbour desk.", "The harbour desk opened a page for you:", "We meet at the harbour wall"
		domain := world.dnssec.sender.Domain()
		padding := strings.Repeat("The desk answers from nine until five on weekdays. ", 12)
		stored := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%3), home.mailboxId))
		home.deliverText(ctx, t, "accounts", codeSubject, codeWords+" "+padding+"\r\nYour sign-in code is "+notice13Code+". It ends in ten minutes.")
		home.deliverText(ctx, t, "accounts", linkSubject, linkWords+" "+notice13Link+" is yours alone.")
		home.deliverText(ctx, t, "walks", walkSubject, walkWords+", table "+notice13Number+", at ten.")
		stored()

		stopIndexer := hostTierIndexer(ctx, t, home.team.WorldNetwork, laptop)
		defer stopIndexer()
		running := desk.Sidecar()
		running.BindMemberSearch(ctx, desk.EvsClient)
		running.SetSearchConditions(true, true, false)
		running.SetSearchForeground(true)
		userRecoveryWait(ctx, t, "the laptop's index", func() (bool, error) {
			window, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return true, laptop.Sidecar().RunSearchBackgroundSync(window)
		})
		search := app.GetSearch()
		search.SetConditions(true, true, false)
		search.SetForeground(true)
		s12SdkResult(ctx, t, "let the phone ask Dana's own computers", func(callback sdk.SidecarResultCallback) {
			search.SetRemote(sdk.SidecarSearchRemoteOwn, callback)
		})
		indexerName := ""
		userRecoveryWait(ctx, t, "the phone to list the laptop", func() (bool, error) {
			indexers := search.GetIndexers()
			if indexers == nil || indexers.Len() != 1 || indexers.Get(0).SidecarId == nil || indexers.Get(0).SidecarId.String() != laptopId.String() {
				return false, nil
			}
			indexerName = indexers.Get(0).Name
			return indexerName != "", nil
		})
		repoIds := sdk.NewIdList()
		for _, repoId := range []sidecar.Id{home.mailboxId, folder.RepoId()} {
			id, err := sdk.IdFromBytes(repoId.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			repoIds.Add(id)
		}
		dana := &notice13World{
			home: home, screens: closing.Screens(), desk: desk, reads: countNotice13Reads(t, world, desk, home.mailboxId), repoIds: repoIds, folderId: folder.RepoId(), indexerName: indexerName, domain: domain,
			subjectWords: map[string]string{codeSubject: codeWords, linkSubject: linkWords, walkSubject: walkWords},
			codeSubject:  codeSubject, linkSubject: linkSubject, walkSubject: walkSubject,
		}

		// 1. Nobody has listed the mail on the desk, so a hit is its subject alone and goes by that. Then the agent lists
		// it, and the entries that leaves name what the hits do not, and show how each message starts.
		dana.checkAgent(ctx, t, "before a list", &notice13Sight{Mail: true})
		agent := openNotice13Agent(ctx, t, desk)
		listed, reply := agent.list(ctx, t)
		agent.leave()
		checkNotice13NoSecret(t, "the agent's list", reply)
		for subject, class := range map[string]string{codeSubject: "code", linkSubject: "link", walkSubject: ""} {
			if message := listed[subject]; message == nil || message.SignIn != class {
				t.Errorf("the agent's list holds %q as %+v, want its sign-in %q", subject, message, class)
			}
		}
		dana.checkAgent(ctx, t, "after a list", &notice13Sight{Mail: true, Listed: true})
		dana.checkPhone(ctx, t, "with sign-in mail withheld")

		// 2. She lets models read her sign-in mail: an agent's list then shows the link whole, and still no search finds
		// it by its secret.
		dana.set(ctx, t, `{"sign_in_mail":"allow"}`, func(key *sidecar.HarnessModelsKey) bool {
			return key.SignInMailMode() == sidecar.HarnessSignInMailAllow
		})
		allowed := openNotice13Agent(ctx, t, desk)
		if _, reply := allowed.list(ctx, t); !strings.Contains(reply, notice13Link) {
			t.Errorf("the agent's list still withholds the link Dana allowed: %s", reply)
		}
		allowed.leave()
		dana.checkAgent(ctx, t, "with sign-in mail allowed", &notice13Sight{Mail: true, Listed: true, SignInAllowed: true})
		dana.checkPhone(ctx, t, "with sign-in mail allowed")

		// She keeps her mail from every agent. Files are still found, and her own codes are still hers to see.
		dana.set(ctx, t, `{"mcp_mail":false}`, func(key *sidecar.HarnessModelsKey) bool { return !key.McpMailOn() })
		dana.checkAgent(ctx, t, "with mail kept from agents", &notice13Sight{Listed: true, SignInAllowed: true})
		refused := openNotice13Agent(ctx, t, desk)
		if reply, err := refused.session.CallTool(ctx, &mcpclient.CallToolParams{Name: "mail_list", Arguments: map[string]any{}}); err == nil && !reply.IsError {
			t.Errorf("the agent still lists mail Dana keeps from it: %+v", reply)
		}
		refused.leave()
		codes := make(chan *sdk.SidecarOneTimeCodes, 1)
		app.GetMail().GetOneTimeCodes(0, notice13Codes(func(answer *sdk.SidecarOneTimeCodes, err error) {
			if err != nil {
				answer = &sdk.SidecarOneTimeCodes{Message: err.Error()}
			}
			codes <- answer
		}))
		select {
		case answer := <-codes:
			if answer == nil || !answer.Ok || answer.Codes.Len() != 1 || answer.Codes.Get(0).Code != notice13Code || answer.Codes.Get(0).Address != home.address {
				t.Errorf("Dana's codes on her phone: %+v", answer)
			} else {
				closing.Screens().Showed("phone", "codes", answer.Codes.Get(0).Code+" for "+answer.Codes.Get(0).Address)
				closing.Screens().Says("phone", "codes", notice13Code, home.address)
			}
		case <-ctx.Done():
			t.Fatalf("Dana's codes on her phone: %v", ctx.Err())
		}

		// She opens a message at the desk, which does read it from the store, so no search did
		page, err := deskMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 50})
		if err != nil || len(page.Entries) == 0 {
			t.Fatalf("the desk lists Dana's inbox as %+v: %v", page, err)
		}
		messageId, err := sidecar.IdFromBytes(page.Entries[0].Entry.GetId())
		if err != nil {
			t.Fatal(err)
		}
		before := dana.reads.count.Load()
		if _, err := deskMail.Read(ctx, &sidecar.MailReadArgs{Id: messageId, Month: sidecar.MailYearMonthOf(page.Entries[0].Entry.GetTime())}); err != nil {
			t.Fatalf("open a message at the desk: %v", err)
		}
		if dana.reads.count.Load() == before {
			t.Error("the desk opened a message and no read of it was counted, so the searches' reads would not be either")
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "sign-in link", notice13LinkSecret)
		closing.Plant(capture, "message", padding[:51])
		closing.Plant(capture, "file", notice13NoteText)
		closing.Plant(capture, "search", "sign-in code "+notice13Code)
		closing.expect(&caseNetwork{
			network: home.team.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptopId: "laptop", deskId: "desk", phoneId: "phone"},
			// the phone asks the laptop on a stream of theirs
			draws: map[string]int64{sidecar.QuotaMeterMx: int64(len(padding))}, reached: true,
			files: []*caseRepoFile{{
				repo: folder, path: notice13NotePath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(notice13NoteText)}},
			}},
			statements: []string{
				"sidecar_admit by laptop", "repo_create(directory) by laptop", "repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop",
				"sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop", "repo_grant by laptop", "indexer_set by laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Answers a GetOneTimeCodes call.
type notice13Codes func(*sdk.SidecarOneTimeCodes, error)

// Hands the app's answer on.
func (self notice13Codes) Result(answer *sdk.SidecarOneTimeCodes, err error) {
	self(answer, err)
}
