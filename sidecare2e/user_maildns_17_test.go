//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-17: ur mail records at the terminal, for a key that the zone lost and the laptop could not post again.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	maildns17Laptop = "sam-laptop"
	// What ur status and ur doctor say while one fix waits for Sam.
	maildns17Status = "Mail records: 1 fix · ur mail records fix"
	maildns17Doctor = "data, not doctor's: ur mail records fix"
	maildns17Ask    = "Apply this fix?"
)

// Api's refusal of the laptop's keys while the fault stands: the laptop puts a missing key back by itself, so a missing
// key waits for a person only where its posts failed. The fault ends as a person approves the fix.
type maildns17Outage struct {
	stateLock sync.Mutex
	standing  bool
	// the laptop's posts that were refused, and those that were taken
	refused int
	taken   int
	// the fixes a person approved
	approved int
}

// Refuses the laptop's keys while the fault stands, and ends it at the repair a person approved.
func (self *maildns17Outage) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	if request.Method != http.MethodPost || request.URL.Path != "/smtp/dkim-keys" && request.URL.Path != "/mail/records/repair" {
		return serve()
	}
	refuse := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if request.URL.Path == "/mail/records/repair" {
			self.approved++
			self.standing = false
			return false
		}
		if self.standing {
			self.refused++
			return true
		}
		self.taken++
		return false
	}()
	if refuse {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{}, Body: http.NoBody, Request: request,
		}, nil
	}
	return serve()
}

// Starts the outage.
func (self *maildns17Outage) begin() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.standing = true
}

// What the outage refused, what it took, and what was approved.
func (self *maildns17Outage) counts() (refused, taken, approved int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refused, self.taken, self.approved
}

// One domain of ur mail records: its prompt, and each record's state by type and owner.
type maildns17Section struct {
	prompt string
	states map[string]string
}

// What ur mail records printed, by domain.
func maildns17Listing(output string) map[string]*maildns17Section {
	sections := map[string]*maildns17Section{}
	var section *maildns17Section
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, "  ") {
			if name, state, _, ok := userMailRecordLine(line); section != nil && ok {
				owner, kind, _ := strings.Cut(name, " ")
				section.states[kind+" "+owner] = state
			}
		} else if domain, prompt, ok := strings.Cut(strings.TrimRight(line, "\n"), "  "); ok {
			section = &maildns17Section{prompt: prompt, states: map[string]string{}}
			sections[domain] = section
		}
	}
	return sections
}

// Sam's laptop as its terminal sees it: the real ur, and a daemon over the laptop's own mail that answers what
// `ur daemon` answers.
type maildns17Terminal struct {
	*maildnsFixNetwork
	cli    *userGatewayCli
	outage *maildns17Outage
	key    *maildnsFixSelector
	// what the name servers answer where the key is gone
	wildcard string
}

// Sam's terminal on his laptop, whose daemon takes a change of a record from a person alone.
func newMaildns17Terminal(ctx context.Context, t testing.TB, sam *maildnsFixNetwork, executable string) *maildns17Terminal {
	t.Helper()
	running := sam.laptop.Sidecar()
	records := func(changes bool) func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		return func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			request := &sidecar.MailRecordsRequest{}
			if err := json.Unmarshal(call.Params, request); err != nil {
				return nil, err
			}
			if request.Action == "" {
				request.Action = "read"
			}
			if changes != (request.Action == "apply" || request.Action == "replace") {
				return nil, sidecar.ErrMailRecordsApproval
			}
			if changes && (!call.Confirmed || call.Hello == nil || call.Hello.PeerPid <= 0 || running.HarnessAncestor(ctx, int(call.Hello.PeerPid))) {
				return nil, sidecar.ErrMailRecordsApproval
			}
			return sam.client.MailRecords(ctx, request)
		}
	}
	cli := newUserPay2Cli(t, ctx, executable, running)
	for _, method := range []*sidecar.DaemonMethod{
		{Name: "mail.records", Handler: records(false)},
		{Name: "mail.records.fix", Confirm: true, Handler: records(true)},
		{Name: "mail.status", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
			status, err := sam.client.Status(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"enabled": status.Enabled, "network_known": status.Network != nil, "receiving": status.Receiver.Running,
				"listening": status.Receiver.Listening, "serving": status.Receiver.Serving,
				"sender": map[string]any{"running": status.Sender.Running, "problem": status.Sender.Problem},
			}, nil
		}},
		{Name: "update.caller", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			if call.Hello == nil || call.Hello.PeerPid <= 0 {
				return map[string]bool{"harness_ancestor": true}, nil
			}
			under, err := running.HarnessAncestorKnown(ctx, int(call.Hello.PeerPid))
			return map[string]bool{"harness_ancestor": err != nil || under}, nil
		}},
	} {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &maildns17Terminal{maildnsFixNetwork: sam, cli: cli}
}

// Runs ur as a script does, with no terminal to ask on, and returns all it printed and its exit code.
func (self *maildns17Terminal) run(ctx context.Context, t testing.TB, args ...string) (string, int) {
	t.Helper()
	command := self.cli.command(ctx, self.cli.executable, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	output, err := command.CombinedOutput()
	if command.ProcessState == nil {
		t.Fatalf("ur %v did not run: %v", args, err)
	}
	casePrinted(command, string(output))
	self.fix.closing.Screens().Showed(maildns17Laptop, "ur "+strings.Join(args, " "), string(output))
	return string(output), command.ProcessState.ExitCode()
}

// Runs ur at Sam's terminal, where he types reply to its one question.
func (self *maildns17Terminal) answer(ctx context.Context, t testing.TB, reply string, args ...string) string {
	t.Helper()
	ended := self.cli.converse(ctx, []userFlAnswer{{question: maildns17Ask, reply: reply}}, args...)
	self.fix.closing.Screens().Showed(maildns17Laptop, "ur "+strings.Join(args, " "), ended.output)
	if ended.err != nil {
		t.Errorf("ur %v answered with %q: %v\n%s", args, reply, ended.err, ended.output)
	}
	return ended.output
}

// Takes the laptop's key from the zone while the laptop's posts fail, until two checks an hour apart found it missing.
func (self *maildns17Terminal) lose(ctx context.Context, t testing.TB) {
	t.Helper()
	self.outage.begin()
	self.fault(ctx, t, self.key.Owner, dns.TypeTXT)
	self.fix.awaitServed(ctx, t, self.key.Owner, self.wildcard)
	for range 2 {
		if alarms := self.fix.checkAfter(ctx, t, maildnsFixRetry, self.network.NetworkId); len(alarms) != 0 {
			t.Errorf("the laptop's missing key raised %+v for the rota", alarms)
		}
	}
}

// The first checks of the case, which find every record of Sam's label and alias as it should be.
func (self *maildns17Terminal) beginHealthy(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.fix.hosts.RunCheck(ctx, self.fix.lastCheck); err != nil {
		t.Fatalf("the first pass: %v", err)
	}
	alarms := self.fix.checkAfter(ctx, t, time.Minute, self.network.NetworkId)
	if len(alarms) == 0 {
		return
	}
	faults := []string{}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT kind, owner, rrtype, state, reason, want, have FROM mail_dns_check
				WHERE network_id = $1 AND state NOT IN ('ok', 'by_design', 'note') ORDER BY owner, rrtype
			`, self.network.NetworkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var kind, owner, rrtype, state, reason, want, have string
					server.Raise(result.Scan(&kind, &owner, &rrtype, &state, &reason, &want, &have))
					faults = append(faults, fmt.Sprintf("%s %s %s %s %s: wants %q, has %q", kind, owner, rrtype, state, reason, want, have))
				}
			})
		})
	}, func(err error) { t.Errorf("read the check's findings: %v", err) })
	t.Fatalf("a check of healthy zones raised %+v:\n%s", alarms, strings.Join(faults, "\n"))
}

// Fails unless the zone is as it was at version, with the key still gone.
func (self *maildns17Terminal) unchanged(ctx context.Context, t testing.TB, what string, version uint64) {
	t.Helper()
	if got := self.version(ctx, t); got != version {
		t.Errorf("%s wrote the zone, from version %d to %d", what, version, got)
	}
	if values, _ := maildnsFixRow(ctx, t, self.network.NetworkId, self.key.Owner, dns.TypeTXT); values != nil {
		t.Errorf("%s put the key back: %q", what, values)
	}
	if _, _, approved := self.outage.counts(); approved != 0 {
		t.Errorf("%s approved %d fixes", what, approved)
	}
}

// Gives Sam's network the alias that is its name, once a certificate names it. The world runs neither the certificate
// worker nor the pass that tells the routers of a changed name, so the case says for the one that the certificate was
// issued, and runs the other.
func (self *maildnsFixNetwork) openAlias(ctx context.Context, t testing.TB) string {
	t.Helper()
	if self.fix.run.Variant == "store" {
		if err := self.fix.world.VerifyNetwork(ctx, self.network, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	name := maildnsFixRead[string](ctx, t, `SELECT network_name FROM network WHERE network_id = $1`, self.network.NetworkId)
	claimed := userTeamDomainCall[sidecar.DnsAliasAnswer](t, ctx, self.fix.world, http.MethodPost, "/network/dns/alias-claim", self.root,
		&sidecar.DnsAliasClaimRequest{Name: name})
	if claimed.State != sidecar.DnsAliasStateLive {
		t.Fatalf("Sam's claim of his alias answered %+v", claimed)
	}
	if _, err := model.DnsAliasCertified(ctx, self.zone.Root, self.network.NetworkId, name, time.Now()); err != nil {
		t.Fatalf("the alias's certificate: %v", err)
	}
	if pass, err := model.ProjectMailRoutesPass(ctx, self.zone.Root, nil); err != nil || !pass.RoundDone {
		t.Fatalf("the routers' pass over the names: %+v, %v", pass, err)
	}
	alias := name + "." + strings.TrimSuffix(self.zone.Root, ".")
	self.fix.awaitServed(ctx, t, alias, maildns7TextOf(ctx, t, self.network.NetworkId, self.domain))
	return alias
}

// Every DNS query that reached a name server or a resolver of the world so far, whoever asked it.
func (self *maildns17Terminal) queries() []sidecartest.FakeDnsQuery {
	internet := self.fix.hosts.Internet()
	asked := slices.Concat(internet.Relay("ns1").Queries(), internet.Relay("ns2").Queries())
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver, worldDnsDeviceResolver} {
		asked = append(asked, internet.Resolver(name).Queries()...)
	}
	return asked
}

// MAILDNS-17 (INTEGRATION.md section 7.14; DESIGN §15.9.1, D-MAILDNS-15). Sam's laptop lost its signing key from the
// zone and could not post it again. `ur mail records` names it, `ur status` and `ur doctor` point at the fix, and
// `ur mail records fix` shows one preview and asks once, where Enter alone is No. An agent may not approve it, with or
// without --yes, and no tool of an agent's changes a mail record. Sam's phone shows the same states, asks no name server
// itself, and posts no key it does not hold.
func TestE2eUserMaildns17(t *testing.T) {
	closing := newCaseClose(t, "MAILDNS-17", nil)
	executable := buildUserGatewayUr(t)
	run := newUserVariantRun(t, "MAILDNS-17", "hosted", "store")
	requireUserSdkFixture(t)
	closing.leaveOut("the case counts each write of the zone and each approved fix in the step that makes them", sidecartest.CaseCheckOnce)
	closing.leaveOut("posting a key again moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("a posted key is the zone's record, which no device signs", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockMxedge, WorldBlockSmtpedge)
		world := fix.world
		defer world.Close()
		defer fix.space.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		opened := fix.open(ctx, t, "sam", false, nil)
		samId := opened.network.NetworkId
		closing.tierNote(ctx, t, opened.network)
		opened.nameLaptop(ctx, t, maildns17Laptop)
		phone := opened.openPhone(ctx, t, nil)
		defer phone.close(t)
		alias := opened.openAlias(ctx, t)
		// the laptop makes its signing key with the first message it signs
		opened.send(ctx, t, "Rehearsal on Thursday")

		sam := newMaildns17Terminal(ctx, t, opened, executable)
		sam.outage, sam.key = &maildns17Outage{}, opened.selector(ctx, t, opened.domain)
		sam.wildcard = maildns7TextOf(ctx, t, samId, "*."+sam.domain)
		fix.awaitServed(ctx, t, sam.key.Owner, sam.key.Value)
		sam.beginHealthy(ctx, t)
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Fatalf("Sam's records before any fault: %v", err)
		}
		owes := func(when string, want bool) {
			t.Helper()
			status, code := sam.run(ctx, t, "status")
			if says := strings.Contains(status, "\n"+maildns17Status+"\n"); says != want || strings.Contains(status, "Mail records:") != want {
				t.Errorf("%s ur status (exit %d) names a fix %t:\n%s", when, code, says, status)
			}
			// doctor has findings of its own on a laptop with no service installed, which Sam leaves for another day
			doctor := sam.cli.converse(ctx, nil, "doctor").output
			closing.Screens().Showed(maildns17Laptop, "ur doctor", doctor)
			if says := strings.Contains(doctor, "\n  · "+maildns17Doctor+"\n"); says != want || !strings.Contains(doctor, "\nInstance "+sam.cli.instance+"\n") {
				t.Errorf("%s ur doctor names the fix %t:\n%s", when, says, doctor)
			}
		}
		owes("before any fault", false)
		if output, code := sam.run(ctx, t, "mail", "records", "fix"); code != 0 || output != "No fixes are available on this device.\n" {
			t.Errorf("with nothing to fix ur mail records fix (exit %d) says %q", code, output)
		}

		// 1. The key is gone and the laptop's posts fail. Sam's terminal lists every record of his label and his alias.
		world.T3().Api().SetApiHook(sam.outage.hook)
		defer world.T3().Api().SetApiHook(nil)
		sam.lose(ctx, t)
		version := sam.version(ctx, t)
		listed, code := sam.run(ctx, t, "mail", "records")
		sections := maildns17Listing(listed)
		keyRecord := "TXT " + sam.key.Owner
		if label := sections[sam.domain]; code != 0 || label == nil || sections[alias] == nil || len(sections[alias].states) == 0 {
			t.Fatalf("ur mail records (exit %d) does not list Sam's label and alias:\n%s", code, listed)
		} else if label.prompt != userMailPromptSaid("fix", "") || label.states[keyRecord] != "missing" || sections[alias].prompt != userMailPromptSaid("hidden", "") {
			t.Errorf("ur mail records does not name the missing key:\n%s", listed)
		}
		owes("with the key gone", true)
		if refused, _, _ := sam.outage.counts(); refused == 0 {
			t.Error("the laptop never tried to post its key itself")
		}

		// 3 and the Also. --dry-run shows the preview, and so does a script's run, which asks nobody and changes nothing.
		preview := fmt.Sprintf("%s TXT   → %s\n", sam.key.Owner, sam.key.Value)
		if output, code := sam.run(ctx, t, "mail", "records", "fix", "--dry-run"); code != 0 || output != preview {
			t.Errorf("--dry-run (exit %d) shows %q, not %q", code, output, preview)
		}
		sam.unchanged(ctx, t, "--dry-run", version)
		if output, code := sam.run(ctx, t, "mail", "records", "fix"); code != 1 || !strings.HasPrefix(output, preview) || !strings.Contains(output, "--yes") {
			t.Errorf("with no terminal and no --yes ur mail records fix (exit %d) says %q", code, output)
		}
		sam.unchanged(ctx, t, "a run without a terminal", version)

		// 2. At his terminal Sam reads the same preview, and Enter alone is No.
		if output := sam.answer(ctx, t, "", "mail", "records", "fix"); !strings.HasPrefix(output, preview) ||
			!strings.Contains(output, maildns17Ask+" [y/N] ") || !strings.Contains(output, "Nothing changed.\n") {
			t.Errorf("ur mail records fix answered with Enter shows %q", output)
		}
		sam.unchanged(ctx, t, "Enter alone", version)

		// 4. An agent on the laptop runs it with --yes, from a shell its harness started.
		maildns17Agent(ctx, t, sam)
		sam.unchanged(ctx, t, "an agent's --yes", version)
		maildns17Tools(ctx, t, sam)
		sam.unchanged(ctx, t, "an agent's tools", version)

		// 6. His phone shows the same states and whose key it is, and asks no name server. It has nothing it could post.
		before := time.Now()
		records := fix.screen(ctx, t, "phone", phone.app)
		maildns17SameStates(t, sections, records)
		label := maildnsFixDomain(t, records, sam.domain)
		if label.Prompt != "another_device" || label.Device != maildns17Laptop || records.Fixes.Len() != 0 || records.CanApply {
			t.Errorf("Sam's phone shows prompt %q for %q, with %d fixes of its own", label.Prompt, label.Device, records.Fixes.Len())
		}
		mail := phone.app.GetMail()
		if offered := maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { mail.FixMailRecords(true, callback) }); offered.CanApply || offered.Fixes.Len() != 0 {
			t.Errorf("the phone offers to post the laptop's key: %+v", offered)
		}
		if applied := maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { mail.FixMailRecords(false, callback) }); applied.Ok {
			t.Errorf("the phone applied a fix it never showed: %+v", applied)
		}
		for _, query := range sam.queries() {
			if before.Before(query.At) && query.From != sam.laptop.Name {
				t.Errorf("while the phone showed the records %q asked %s for %s %s", query.From, query.Server, query.Name, query.Type)
			}
		}
		sam.unchanged(ctx, t, "the phone", version)

		// 2 again. Sam says yes: the laptop posts its own key, in one write of the zone.
		if output := sam.answer(ctx, t, "y", "mail", "records", "fix"); !strings.HasPrefix(output, preview) || !strings.Contains(output, "Checking your mail records.") {
			t.Errorf("the approved fix shows %q", output)
		}
		fix.awaitServed(ctx, t, sam.key.Owner, sam.key.Value)
		if got := sam.version(ctx, t); got != version+1 {
			t.Errorf("the approved fix took %d writes of the zone", got-version)
		}
		if _, taken, approved := sam.outage.counts(); taken == 0 || approved != 1 {
			t.Errorf("one yes approved %d fixes and posted %d keys", approved, taken)
		}
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId); len(alarms) != 0 {
			t.Errorf("the check after the fix raised %+v", alarms)
		}
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Errorf("Sam's records after the fix: %v", err)
		}
		owes("after the fix", false)

		if run.Chaos {
			// the name servers restart, and the next fault finds them serving the zone from their snapshots
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, sam.key.Owner, sam.key.Value)
		}

		// Without a terminal --yes is Sam's approval, where no harness runs it.
		sam.lose(ctx, t)
		if output, code := sam.run(ctx, t, "mail", "records", "fix", "--yes"); code != 0 || !strings.HasPrefix(output, preview) || strings.Contains(output, "[y/N]") {
			t.Errorf("Sam's own --yes (exit %d) says %q", code, output)
		}
		fix.awaitServed(ctx, t, sam.key.Owner, sam.key.Value)
		if _, _, approved := sam.outage.counts(); approved != 2 {
			t.Errorf("Sam's two approvals count %d", approved)
		}

		closing.Screens().Says(maildns17Laptop, "ur status", maildns17Status)
		closing.Screens().Says(maildns17Laptop, "ur doctor", maildns17Doctor)
		closing.Screens().Says("phone", "Burner settings' mail records", sam.domain, alias, "another_device", maildns17Laptop)
		run.Complete()
		closing.finish(ctx, t)
	})
}

// Claude Code on the laptop is a run bound to its process, and this shell is that process.
func maildns17Agent(ctx context.Context, t testing.TB, sam *maildns17Terminal) {
	t.Helper()
	runs, err := sam.laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := newUserSafeRun(ctx, t, runs)
	shell := sam.cli.command(ctx, "/bin/sh", "-c", `echo ready; read go; ur mail records fix --yes; echo "ur ended $?"`)
	shown, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err == nil && !process.Identity.Known() {
			err = errors.New("no identity")
		}
		if err == nil {
			err = runs.SetProcess(ctx, runId, process.Identity)
		}
		if err != nil {
			t.Fatalf("the agent's process: %v", err)
		}
	}, userHumanPrompt{prompt: "ready", answer: "go"})
	if err != nil {
		t.Fatalf("the agent's shell: %v\n%s", err, shown)
	}
	if !strings.Contains(shown, "--yes is yours alone: run it yourself at a terminal") || !strings.Contains(shown, "ur ended 1") {
		t.Errorf("an agent's ur mail records fix --yes says:\n%s", shown)
	}
}

// The tools an agent has on the laptop: it may read the zone, no tool is about fixing mail records, and the one that
// writes a record of the person's own asks the person first and reaches no name of the platform's.
func maildns17Tools(ctx context.Context, t testing.TB, sam *maildns17Terminal) {
	t.Helper()
	session, closeSession, err := openAgentsMcp(ctx, sam.laptop, "claude-code")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	named := []string{}
	for tool, err := range session.Tools(ctx, &mcpclient.ListToolsParams{}) {
		if err != nil {
			t.Fatalf("list the agent's tools: %v", err)
		}
		if strings.HasPrefix(tool.Name, "dns_") || strings.Contains(tool.Name, "record") && strings.Contains(tool.Name, "mail") {
			named = append(named, tool.Name)
		}
	}
	slices.Sort(named)
	if want := []string{"dns_delete", "dns_records", "dns_set"}; !slices.Equal(named, want) {
		t.Errorf("the agent's tools for DNS and mail records are %q, not %q", named, want)
	}
	if read, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "dns_records", Arguments: map[string]string{}}); err != nil || read.IsError {
		t.Errorf("the agent's dns_records: %v %+v", err, read)
	}
	// writing a record of Sam's own asks Sam first and writes nothing, and api refuses the key's name to Sam himself
	name, value := sam.key.Owner, fmt.Sprintf("%q", sam.key.Value[:200])
	before := maildns7TextOf(ctx, t, sam.network.NetworkId, strings.TrimSuffix(name, "."))
	written, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "dns_set", Arguments: map[string]string{"name": name, "type": "TXT", "value": value}})
	if err != nil {
		t.Errorf("the agent's dns_set of the laptop's key: %v", err)
	} else if answer, err := json.Marshal(written.StructuredContent); err != nil || !written.IsError && !strings.Contains(string(answer), `"approval_pending"`) {
		t.Errorf("the agent's dns_set of the laptop's key answered %s, %v", answer, err)
	}
	answer, err := sam.fix.world.SetDnsRecord(ctx, sam.laptop, &sidecar.DnsRecordUpsert{Name: name, Type: "TXT", Values: []string{value}}, nil)
	var refusal *sidecar.DnsApiError
	if !errors.As(err, &refusal) || refusal.Code != sidecar.DnsApiCodeRefused {
		t.Errorf("Sam's own write of the laptop's key as a record of his answered %+v, %v", answer, err)
	}
	if after := maildns7TextOf(ctx, t, sam.network.NetworkId, strings.TrimSuffix(name, ".")); after != before {
		t.Errorf("the agent's tool changed the laptop's key from %q to %q", before, after)
	}
}

// Fails unless the phone shows the domains and states the laptop's terminal printed, in its words.
func maildns17SameStates(t testing.TB, sections map[string]*maildns17Section, records *sdk.SidecarMailRecords) {
	t.Helper()
	if records.Domains.Len() != len(sections) {
		t.Errorf("the phone lists %d domains and the terminal %d", records.Domains.Len(), len(sections))
	}
	for index := range records.Domains.Len() {
		domain := records.Domains.Get(index)
		section := sections[domain.Domain]
		if section == nil || domain.Records.Len() != len(section.states) {
			t.Errorf("the phone lists %d records of %s, and the terminal %+v", domain.Records.Len(), domain.Domain, section)
			continue
		}
		for row := range domain.Records.Len() {
			record := domain.Records.Get(row)
			if state := section.states[record.Type+" "+record.Owner]; state != userMailRecordStateSaid(record.State) {
				t.Errorf("%s %s is %q on the phone and %q at the terminal", record.Type, record.Owner, record.State, state)
			}
		}
	}
}
