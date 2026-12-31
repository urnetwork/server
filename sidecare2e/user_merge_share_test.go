//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-14: in a Team, a member's program share is served at the host of their own scope with no listener beside it, no
// endpoint unit and no grant, shows its description to anyone and its graph and file to whom programs.share lets in, and
// falls to the hourly check of published names like any other host.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/socketsservice"
)

const (
	merge14Scope = "design"
	// an effect of the case: a host the check killed, in the edge's own list
	merge14Kill = "killed host"
	// The Team's one ordinary published name, which takes the one endpoint the Team has.
	merge14Shop = "shop"
	// How long past a lapse §20.7 leaves the names over the lower tier's limits up.
	merge14LapseGrace = 14 * 24 * time.Hour
)

// The Team Dana shares in: its admin, who holds its policy, and Dana, a plain member with a scope of her own.
type merge14Team struct {
	*WorldTeam
	dana *WorldTeamMember
	// Follows the Team's log for the jobs a worker runs.
	gate *sidecar.AclGateCache
}

// The Team's policy with programs.share at share.
func merge14Policy(share string) string {
	return fmt.Sprintf(`{"evidenceDefault":["device"],"grants":[{"src":["autogroup:member"],"dst":["dns:%s","sock:tls/443/%s"],"allow":["publish","listen"],"audience":"public","app_mode":"raw"}],"compute":{"programs":{"share":%q}}}`,
		merge14Shop, merge14Shop, share)
}

// The host label of member's shares, by §29.11's rule: the first eight characters of the unpadded lowercase base32 of the
// SHA-256 of their member id.
func merge14Host(member sidecar.Id) string {
	digest := sha256.Sum256(member.Bytes())
	return "programs-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))[:8]
}

// The Team, verified and past its probation, its admin's policy saved, and Dana's two desktops in her scope.
func newMerge14Team(ctx context.Context, t testing.TB, stack *dnsCertsStack, device func(string, *sidecar.SidecarSettings)) *merge14Team {
	t.Helper()
	world := stack.World
	gate, closeGate, err := world.T3().AddGate("merge14-published")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGate)
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme-share", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.SidecarLimits["tls_endpoints"] = 1
	settings.OwnerDeviceSettings = device
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldAgeNetwork(ctx, team.NetworkId, stack.settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, team.WorldNetwork, false, stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
	admin := team.Owner.Devices()[0]
	person, err := world.NewPerson(ctx, "dana-designer")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, admin, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	dana, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, admin, dana); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, dana, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	desktops, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: dana.Root, MemberId: dana.MemberId, Count: 2, Settings: device})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, dana, invite, desktops); err != nil {
		t.Fatal(err)
	}
	// a policy with no grant, which the label is checked against, then the scope, which every reader takes from the next
	// base
	if _, err := team.SaveAclPolicy(ctx, admin, `{"evidenceDefault":["device"],"grants":[]}`); err != nil {
		t.Fatal(err)
	}
	requireMerge14ScopeAsked(ctx, t, world, admin)
	if scope, err := admin.Sidecar().SaveTeamScope(ctx, &sidecar.TeamScopeBinding{Label: merge14Scope, MemberId: dana.MemberId}, sidecar.SidecarActConfirmed); err != nil ||
		scope.Label != merge14Scope || scope.MemberId != dana.MemberId {
		t.Fatalf("give Dana her scope: %+v, %v", scope, err)
	}
	if _, err := team.SaveAclPolicy(ctx, admin, merge14Policy("anyone")); err != nil {
		t.Fatal(err)
	}
	for _, desktop := range desktops {
		if scope, found := desktop.Follower().Client().State().TeamScopeForDevice(desktop.Sidecar().Identity().SidecarId); !found || scope.Label != merge14Scope {
			t.Fatalf("%s is in the scope %+v, %t", desktop.Name, scope, found)
		}
	}
	return &merge14Team{WorldTeam: team, dana: dana, gate: gate}
}

// A member may share, but a device with neither a scope nor a publish grant gets no certificate for it, and certs says
// what an admin gives them (§13.9).
func requireMerge14ScopeAsked(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		token, err := device.Sidecar().ServiceToken(ctx, device.Settings.Tls.CertsResource, nil)
		if err != nil {
			return err
		}
		status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/tls/cert-order", "Bearer "+token, &sidecar.TlsCertOrderArgs{})
		if err != nil || status != http.StatusForbidden || !bytes.Contains(answer, []byte("an admin declares a scope for the member, or grants this device a published host")) {
			// certs reads the Team's newest policy a moment after it is saved
			return fmt.Errorf("an order by a member with neither a scope nor a grant answered %d %s, %v", status, answer, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The Team's admin sets programs.share, and Dana's desktops and phone take it.
func (self *merge14Team) setShare(ctx context.Context, t testing.TB, shares *programShareWorld, share string) {
	t.Helper()
	pin, err := self.SaveAclPolicy(ctx, self.Owner.Devices()[0], merge14Policy(share))
	if err != nil {
		t.Fatalf("set programs.share to %s: %v", share, err)
	}
	self.awaitShare(ctx, t, shares, share, pin.GetVersion())
}

// Waits until Dana's phone and the desktops follow the log to version, where the policy says share.
func (self *merge14Team) awaitShare(ctx context.Context, t testing.TB, shares *programShareWorld, share string, version uint64) {
	t.Helper()
	if _, err := shares.desk.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatal(err)
	}
	want := map[string]protocol.ProgramsShareMode{
		"anyone": protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE,
		"team":   protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM,
		"off":    protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF,
	}[share]
	waitCtx, cancel := context.WithTimeout(ctx, shares.stack.settings.Tls.Timeout)
	defer cancel()
	for _, desktop := range shares.desktops {
		if err := dnsCertsRetry(waitCtx, shares.stack.settings.Tls.RetryInterval, func() error {
			if mode, err := desktop.device.Sidecar().ProgramsShare(); err != nil || mode != want {
				return fmt.Errorf("%s reads programs.share as %s, %v", desktop.device.Name, mode, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Installs what the worker's jobs read of the network's names in this process, which runs no worker: the policy's, from a
// verified gate, and the sockets store's live ones.
func (self *merge14Team) installPublishedNames() func() {
	model.SetTlsPublishedNamesSource(func(ctx context.Context, networkId server.Id, now time.Time) ([]*model.TlsPublishedName, error) {
		snapshot, status := self.gate.State(sidecar.Id(networkId))
		if status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil {
			return nil, fmt.Errorf("network %s's policy is not read", networkId)
		}
		return model.TlsPublishedNamesOf(ctx, networkId, snapshot.Acl.PublishedNames(now)), nil
	})
	store := model.NewSocketStore(nil, nil)
	model.SetTlsLiveNamesSource(func(ctx context.Context, networkId server.Id) ([]string, error) {
		return store.LiveTlsNames(ctx, connect.Id(networkId))
	})
	return func() {
		model.SetTlsLiveNamesSource(nil)
		model.SetTlsPublishedNamesSource(nil)
	}
}

// Runs the downgrade job at now.
func (self *merge14Team) downgrade(ctx context.Context, t testing.TB, now time.Time) {
	t.Helper()
	if result, err := model.ApplyNetworkDowngrades(ctx, now, nil); err != nil || result.ErrorCount != 0 {
		t.Fatalf("the downgrade job: %+v, %v", result, err)
	}
}

// The one live name of the Team is the share's, held by each of desktops on no grant and with no end.
func (self *merge14Team) checkLeases(ctx context.Context, t testing.TB, host string, desktops []*programShareDesktop) {
	t.Helper()
	store, name := model.NewSocketStore(nil, nil), "tls/443/"+host
	if names, err := store.LiveTlsNames(ctx, connect.Id(self.NetworkId)); err != nil || !slices.Equal(names, []string{name}) {
		t.Fatalf("the Team's live names are %v, %v", names, err)
	}
	leases, err := store.ListListeners(ctx, connect.Id(self.NetworkId), []byte(name))
	if err != nil || len(leases) != len(desktops) {
		t.Fatalf("%d leases of the share's host, %v", len(leases), err)
	}
	for _, desktop := range desktops {
		sidecarId := connect.Id(desktop.device.Sidecar().Identity().SidecarId)
		if !slices.ContainsFunc(leases, func(lease *socketsservice.SocketStoreListener) bool {
			return lease.SidecarId != nil && *lease.SidecarId == sidecarId && lease.Registration != nil && lease.Registration.GrantExpireMillis == 0
		}) {
			t.Fatalf("%s holds no lease of its own without an end", desktop.device.Name)
		}
	}
}

// The Team has no live name at all, and a visitor of name is told that nothing listens there.
func (self *merge14Team) checkUnserved(ctx context.Context, t testing.TB, world *World, name string, spki []byte, request []byte, settings *WorldTlsSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	// the edge reads the scope's label a moment after the Team has it
	if err := dnsCertsRetry(ctx, settings.RetryInterval, func() error {
		_, err := world.VisitTls(ctx, name, spki, request, settings)
		var remote *net.OpError
		if !errors.As(err, &remote) || remote.Op != "remote error" || remote.Err.Error() != "tls: internal error" {
			return fmt.Errorf("a visit to %s, which nothing serves: %w", name, cmp.Or(err, errors.New("it was served")))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if names, err := model.NewSocketStore(nil, nil).LiveTlsNames(ctx, connect.Id(self.NetworkId)); err != nil || len(names) != 0 {
		t.Fatalf("the Team's live names are %v, %v, want none", names, err)
	}
}

// DNS holds nothing for a share of the Team: the policy it reads allows none and publishes no host of Dana's scope, and
// name answers as a host there that no member has. Both have the addresses of the scope's wildcard, which stands in a
// verified network for the members' computers that may serve assistants (§12.7).
func (self *merge14Team) checkNoShareInDns(ctx context.Context, t testing.TB, world *World, name string, zone string, settings *WorldDnsSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	if err := dnsCertsRetry(ctx, settings.RetryInterval, func() error {
		snapshot, status := self.gate.State(sidecar.Id(self.NetworkId))
		if status != sidecar.AclGateLoaded || snapshot == nil {
			return errors.New("the Team's policy is not read")
		}
		now := server.NowUtc()
		published := model.DnsEdgePublishedOf(snapshot.Acl, snapshot.Config, now)
		scopeHeld, listed := model.DnsEdgeZoneGrantsOf(published, now, nil).ScopeWildcards[merge14Scope]
		if published.ProgramSharesAllowed || !listed || scopeHeld {
			return fmt.Errorf("DNS reads shares allowed %t, the scope listed %t and held by a grant %t", published.ProgramSharesAllowed, listed, scopeHeld)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nobody := merge14Host(sidecar.NewId()) + "." + merge14Scope + "." + zone
	for _, rrType := range []uint16{dns.TypeA, dns.TypeAAAA} {
		if err := dnsCertsRetry(ctx, settings.RetryInterval, func() error {
			answers := map[string][]netip.Addr{}
			for _, host := range []string{name, nobody} {
				answer, err := world.DnsQuery(ctx, host, rrType, settings)
				if err != nil {
					return err
				}
				if answer.Rcode != dns.RcodeSuccess {
					return fmt.Errorf("%s of %s answered %s", dns.TypeToString[rrType], host, dns.RcodeToString[answer.Rcode])
				}
				answers[host] = dnsCertsAnswerAddresses(answer, dns.Fqdn(host), rrType)
			}
			if want := dnsCertsLbAddresses(world, rrType); !slices.Equal(answers[name], want) || !slices.Equal(answers[nobody], want) {
				return fmt.Errorf("%s of the share's name is %v and of a name nobody has %v, want %v", dns.TypeToString[rrType], answers[name], answers[nobody], want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// listen, which no device may make, is refused.
func merge14Refused(ctx context.Context, t testing.TB, settings *WorldTlsSettings, what string, listen func(ctx context.Context) (*sidecar.SocketListener, error)) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	var refusal error
	// sockets answers unavailable until it has read the network's facts
	if err := dnsCertsRetry(waitCtx, settings.RetryInterval, func() error {
		listener, err := listen(waitCtx)
		if err == nil {
			listener.Close()
		}
		refusal = err
		if errors.Is(err, sidecar.ErrSocketUnavailable) {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("%s was not judged: %v", what, err)
	}
	if !errors.Is(refusal, sidecar.ErrSocketDenied) {
		t.Fatalf("%s: %v, want a refusal", what, refusal)
	}
}

// Asks for path as a visitor whose session the policy just ended until each desktop has sent them to sign in again,
// and answers that sign-in. No desktop shows them the program meanwhile.
func merge14Challenged(ctx context.Context, t testing.TB, shares *programShareWorld, visitor *programShareBrowser, path string) *url.URL {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, shares.stack.settings.Tls.Timeout)
	defer cancel()
	challenged := map[*programShareDesktop]bool{}
	var login *url.URL
	for len(challenged) < len(shares.desktops) {
		visitor.reconnect()
		response, body := visitor.get(ctx, t, path)
		desktop := shares.answered(t, response)
		if response.StatusCode == http.StatusOK || bytes.Contains(body, []byte("counter")) {
			t.Fatalf("%s showed the program to a visitor the policy no longer admits: status %d", desktop.device.Name, response.StatusCode)
		}
		if response.StatusCode == http.StatusFound {
			login, challenged[desktop] = shares.signIn(t, response), true
		}
	}
	return login
}

// Asks once for path of a share the policy just turned off: the page answers 404 until its listener is gone, and nothing
// answers after that.
func merge14Gone(ctx context.Context, t testing.TB, visitor *programShareBrowser, path string) {
	t.Helper()
	response, err := visitor.client.Do(visitor.request(ctx, t, visitor.world.origin+path, "none"))
	if err != nil {
		return
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte(programShareDescription)) {
		t.Fatalf("the share's %s under off: status %d", path, response.StatusCode)
	}
}

// Google Web Risk, listing one URL expression as a phishing page.
type merge14WebRisk struct {
	listed [sha256.Size]byte

	stateLock sync.Mutex
	// What the check searched for, a prefix of a hash each.
	searched [][]byte
	// Every query it sent, as sent.
	queries []string
}

// See http.RoundTripper.
func (self *merge14WebRisk) RoundTrip(request *http.Request) (*http.Response, error) {
	query := request.URL.Query()
	answer := map[string]any{}
	phishing := string(server.WebRiskThreatTypeSocialEngineering)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.queries = append(self.queries, request.URL.RawQuery)
	switch request.URL.Path {
	case "/v1/threatLists:computeDiff":
		prefix := []byte{}
		if query.Get("threatType") == phishing {
			prefix = self.listed[:4]
			answer["additions"] = map[string]any{"rawHashes": []any{map[string]any{"prefixSize": len(prefix), "rawHashes": base64.StdEncoding.EncodeToString(prefix)}}}
		}
		checksum := sha256.Sum256(prefix)
		answer["responseType"], answer["newVersionToken"] = "RESET", base64.StdEncoding.EncodeToString([]byte{1})
		answer["checksum"] = map[string]any{"sha256": base64.StdEncoding.EncodeToString(checksum[:])}
	case "/v1/hashes:search":
		prefix, err := base64.StdEncoding.DecodeString(query.Get("hashPrefix"))
		if err != nil {
			return nil, err
		}
		self.searched = append(self.searched, prefix)
		expires := server.NowUtc().Add(5 * time.Minute).Format(time.RFC3339Nano)
		threats := []any{}
		if bytes.HasPrefix(self.listed[:], prefix) && slices.Contains(query["threatTypes"], phishing) {
			threats = append(threats, map[string]any{"threatTypes": []string{phishing}, "hash": base64.StdEncoding.EncodeToString(self.listed[:]), "expireTime": expires})
		}
		answer["threats"], answer["negativeExpireTime"] = threats, expires
	default:
		return nil, errors.New("the check asked Web Risk for an unknown path")
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data)), Header: http.Header{}, Request: request}, nil
}

// The hourly check of every published name, the share's live lease among them, kills name's host, which one list holds.
func merge14Scan(ctx context.Context, t testing.TB, world *World, team *merge14Team, host, name string) {
	t.Helper()
	defer server.Testing_PushAbuseConfig(fmt.Sprintf("web_risk: {enabled: true}\nprotected_names: {roots: [%q], platform: [platform.fixture.example]}\n", userStoreLabelRoot))()
	defer server.Vault.PushSimpleResource(server.WebRiskKeyResourceName, []byte("api_key: fixture-web-risk-key\n"))()
	defer controller.InstallAbuseEffects()()
	risk := &merge14WebRisk{listed: sha256.Sum256([]byte(name + "/"))}
	defer work.Testing_UseAbuseWebRiskTransport(risk)()
	result, err := work.AbuseWebRisk(&work.AbuseWebRiskArgs{}, session.NewLocalClientSession(ctx, "", nil))
	if err != nil || result.Idle || result.Failed || result.More || result.ConfirmedCount != 1 || result.ReportedCount != 1 || result.ActedCount != 1 || result.RootIncidentCount != 0 {
		t.Fatalf("the hourly check: %+v, %v", result, err)
	}
	if len(risk.searched) != 1 || !bytes.Equal(risk.searched[0], risk.listed[:4]) {
		t.Fatalf("the check searched for %x, want the one listed prefix", risk.searched)
	}
	for _, query := range risk.queries {
		if strings.Contains(query, "programs-") || strings.Contains(query, merge14Scope) {
			t.Fatalf("the check named the host to Web Risk: %s", query)
		}
	}
	kills, err := world.T3().Host().Redis.HashGetAll(ctx, sidecar.TlsKillKey(sidecar.Id(team.NetworkId)))
	if err != nil || len(kills) != 1 || len(kills[host]) == 0 {
		t.Fatalf("the edge's kills after the hit: %d, %v, want %s alone", len(kills), err, host)
	}
}

// Runs body on a share world whose member makeMember makes, where what a Team falls to when it lapses has no endpoint at
// all.
func withMerge14World(t *testing.T, closing *caseClose, makeMember func(context.Context, testing.TB, *dnsCertsStack, func(string, *sidecar.SidecarSettings)) *programShareMember,
	body func(testing.TB, context.Context, *World, *programShareWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(irevWorker)}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
			configureUserDay1Release(settings)
			closing.join(settings)
			settings.T3.SidecarLimits.LimitKeyValues["tls_endpoints"] = 0
		})
		defer world.Close()
		defer space.Close()
		defer installUserDay1Issuer(t)()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		runProgramShareWorld(ctx, t, startDnsCertsOnWorld(t, defaultDnsCertsSettings(), world), space, makeMember, body)
	})
}

// MERGE-14. Dana, a member of a Team with a scope of her own, shares a program. Its host needs no other service, grant or
// endpoint, the Team's lapse leaves it up, and no ordinary listener takes it. Anyone reads the description; the graph and
// the file ask a sign-in, any account's under anyone and a member's under team, and off withdraws the share and refuses a
// new one. The hourly check of published names kills a listed share's host.
func TestE2eUserMerge14(t *testing.T) {
	qualification := qualifyUserReview(t, "MERGE-14", 3)
	requireUserSdkFixture(t)
	// as withProgramShareWorldOn, a process of its own for the fixture's authority
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := newCaseClose(t, "MERGE-14", defaultPebbleCaseCloseSettings("MERGE-14"))
	closing.leaveOut("no model is called, and the case reads the Team's lapse and renewal from its tier and its suspensions as it makes them", sidecartest.CaseCheckMoney)
	var team *merge14Team
	withMerge14World(t, closing, func(ctx context.Context, t testing.TB, stack *dnsCertsStack, device func(string, *sidecar.SidecarSettings)) *programShareMember {
		team = newMerge14Team(ctx, t, stack, device)
		return &programShareMember{
			network: &WorldNetwork{T3Network: team.T3Network, Clients: team.dana.Devices()}, root: strings.TrimPrefix(team.dana.Root, "Bearer "),
		}
	}, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		defer team.installPublishedNames()()
		first, second := shares.desktops[0], shares.desktops[1]
		core, tlsSettings := first.device.Sidecar(), shares.stack.settings.Tls
		labels, err := core.NetworkLabels()
		if err != nil {
			t.Fatal(err)
		}
		rows := labels.Networks()
		index := slices.IndexFunc(rows, func(row sidecar.NetworkLabelRow) bool { return row.NetworkId == sidecar.Id(team.NetworkId) })
		if index < 0 || rows[index].Label == "" {
			t.Fatal("the Team has no label")
		}
		zone := rows[index].Label + "." + userStoreLabelRoot
		host := merge14Host(team.dana.MemberId) + "." + merge14Scope
		name := host + "." + zone

		// the scope's wildcard answers for the name of a verified Team that lets its members share, and nothing serves it: the
		// edge finds no listener there, where a name the policy closes to the public is refused as unknown (§13.5)
		if _, err := world.AwaitDnsAnswer(ctx, dns.Fqdn(name), dns.TypeA, func(answer *dns.Msg) bool {
			addresses := dnsCertsAnswerAddresses(answer, dns.Fqdn(name), dns.TypeA)
			return len(addresses) != 0 && slices.Equal(addresses, dnsCertsLbAddresses(world, dns.TypeA))
		}, shares.stack.settings.Dns); err != nil {
			t.Fatal(err)
		}
		request := []byte("fixture visitor")
		team.checkUnserved(ctx, t, world, name, first.spkiSha256, request, tlsSettings)
		always := func(time.Time) bool { return true }
		merge14Refused(ctx, t, tlsSettings, "an ordinary listener at the share's host", func(ctx context.Context) (*sidecar.SocketListener, error) {
			return core.Listen(ctx, "tls/443/"+host, &sidecar.SocketListenSettings{AppMode: "http"})
		})
		merge14Refused(ctx, t, tlsSettings, "the admin's share host on Dana's desktop", func(ctx context.Context) (*sidecar.SocketListener, error) {
			return core.ListenProgramSharePublish(ctx, merge14Host(team.Owner.MemberId)+"."+merge14Scope, &sidecar.ProgramShareHostOrigin{MemberId: team.Owner.MemberId}, &sidecar.SocketListenSettings{AppMode: "http"}, always)
		})
		merge14Refused(ctx, t, tlsSettings, "Dana's share host outside her scope", func(ctx context.Context) (*sidecar.SocketListener, error) {
			return core.ListenProgramSharePublish(ctx, merge14Host(team.dana.MemberId), &sidecar.ProgramShareHostOrigin{MemberId: team.dana.MemberId}, &sidecar.SocketListenSettings{AppMode: "http"}, always)
		})
		team.checkUnserved(ctx, t, world, name, first.spkiSha256, request, tlsSettings)

		// the share asks for Dana's yes and is published by it: whichever answer of evs is lost, she is asked and it is shared once
		published := qualification.disturb(t, world, userLostPush(1, shares.desk.vault))
		program, review := shares.share(ctx, t)
		published()
		if shares.origin != "https://"+name || shares.host() != host {
			t.Fatalf("Dana's link is at %s, want %s", shares.origin, name)
		}
		const instructions = "the program's instructions"
		closing.settings.Privacy.UnshownKindReasons[instructions] = "a share's sheet, card and pages show its description and each agent's name, role and model, and the instructions stand in its file"
		for kind, words := range map[string]string{"the share id": review.ShareId, instructions: programShareInstructions, "the share's description": programShareDescription} {
			closing.Plant(closing.currentCapture(), kind, words)
		}
		closing.Effects().Did(progShareEffect, review.ShareId)
		shares.serve(ctx, t, world, first)
		shares.serve(ctx, t, world, second)
		anonymous := shares.browser(t, world, "")
		response, _ := anonymous.get(ctx, t, shares.page)
		shares.answered(t, response)
		names := slices.Clone(response.TLS.PeerCertificates[0].DNSNames)
		slices.Sort(names)
		if !slices.Equal(names, []string{"*." + merge14Scope + "." + zone, merge14Scope + "." + zone}) {
			t.Fatalf("the share's certificate names %v, want the scope alone", names)
		}
		team.checkLeases(ctx, t, host, shares.desktops)

		// the Team lapses to no endpoint at all: its shop goes, and the share stays and registers again
		lapse := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		if err := worldEndQuotaProBalance(ctx, team.NetworkId, lapse); err != nil {
			t.Fatal(err)
		}
		model.UpdateProNetwork(ctx, team.NetworkId)
		if tier := model.NetworkTierOfFresh(ctx, team.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the lapsed Team is on %s", tier)
		}
		team.downgrade(ctx, t, lapse.Add(merge14LapseGrace))
		requireQuotaDowngradeSuspension(t, ctx, world, team.NetworkId, merge14Shop)
		shares.stop(t, second)
		shares.serve(ctx, t, world, second)
		anonymous.reconnect()
		shares.checkPublic(ctx, t, anonymous)
		team.checkLeases(ctx, t, host, shares.desktops)
		if err := worldGrantTeamTier(ctx, team.NetworkId, team.settings.GrantPeriod); err != nil {
			t.Fatal(err)
		}
		team.downgrade(ctx, t, lapse.Add(merge14LapseGrace))
		requireQuotaDowngradeSuspension(t, ctx, world, team.NetworkId, "")

		anonymous.reconnect()
		shares.checkPublic(ctx, t, anonymous)
		for _, path := range []string{"/graph", "/program.agentx"} {
			response, body := anonymous.get(ctx, t, shares.page+path)
			shares.signIn(t, response)
			if bytes.Contains(body, []byte("counter")) {
				t.Errorf("%s showed the program to a visitor with no account", path)
			}
		}
		outsider := shares.browser(t, world, programShareOutsider(ctx, t, world, team.NetworkId))
		shares.checkSignedIn(ctx, t, outsider, review)

		// under team the same account is turned away at the issuer too, and the Team's admin gets in as a member
		// api takes the policy and its admin is told that no answer came: it is in force all the same
		if qualification.falls() {
			saved := qualification.put(t, world, userLostConfigBase())
			admin := team.Owner.Devices()[0]
			if pin, err := team.SaveAclPolicy(ctx, admin, merge14Policy("team")); err == nil {
				t.Fatalf("a save that had no answer says that it was made at %d", pin.GetVersion())
			}
			saved()
			client := admin.Follower().Client()
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			team.awaitShare(ctx, t, shares, "team", client.Pin().GetVersion())
		} else {
			team.setShare(ctx, t, shares, "team")
		}
		for _, desktop := range shares.desktops {
			desktop.server.Refresh()
		}
		for _, path := range []string{"/graph", "/program.agentx"} {
			login := merge14Challenged(ctx, t, shares, outsider, shares.page+path)
			for _, ask := range []string{"/oauth/consent", "/oauth/authorize"} {
				var refusal struct {
					Error string `json:"error"`
				}
				if status, text := outsider.ask(ctx, t, login, ask); status != http.StatusForbidden || json.Unmarshal(text, &refusal) != nil || refusal.Error != "access_denied" {
					t.Fatalf("the issuer's %s for a nonmember at %s: status %d, %s", ask, path, status, text)
				}
			}
		}
		credential, signIn, err := model.MintNetworkSignIn(ctx, team.Owner.UserId, team.Owner.PersonalNetworkId, "password", false)
		if err != nil || signIn == nil || credential == "" {
			t.Fatalf("sign the Team's admin in: %v", err)
		}
		teammate := shares.browser(t, world, credential)
		teammate.audience = oauth.EdgeAudienceMembers
		shares.checkSignedIn(ctx, t, teammate, review)
		shares.checkPublic(ctx, t, anonymous)
		component, err := core.ProgramShares()
		if err != nil {
			t.Fatal(err)
		}
		app := shares.app(ctx, t)
		raw, err := app.ReviewShare(program.Id.String(), "")
		reviewed := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
		if reviewed.Audience != "team" {
			t.Fatalf("a share's sheet under team: %+v", reviewed)
		}

		// off answers 404 at the next request, then holds no listener, and DNS tells nothing of the share
		team.setShare(ctx, t, shares, "off")
		merge14Gone(ctx, t, anonymous, shares.page)
		for _, path := range []string{"", "/graph", "/program.agentx"} {
			merge14Gone(ctx, t, teammate, shares.page+path)
		}
		if _, err := app.ReviewShare(program.Id.String(), ""); err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramsShareOff.Error()) {
			t.Fatalf("a new share's sheet under off: %v", err)
		}
		if _, err := app.Share(reviewed.ReviewId); err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramsShareOff.Error()) {
			t.Fatalf("a share reviewed before off: %v", err)
		}
		shares.awaitWithdrawn(ctx, t)
		team.checkUnserved(ctx, t, world, name, first.spkiSha256, request, tlsSettings)
		merge14Refused(ctx, t, tlsSettings, "a desktop that serves its share under off", func(ctx context.Context) (*sidecar.SocketListener, error) {
			return core.ListenProgramSharePublish(ctx, host, &sidecar.ProgramShareHostOrigin{MemberId: team.dana.MemberId}, &sidecar.SocketListenSettings{AppMode: "http"}, always)
		})
		team.checkNoShareInDns(ctx, t, world, name, zone, shares.stack.settings.Dns)

		// a new share the policy allows again, up on one desktop, is in the check's list by its lease alone
		team.setShare(ctx, t, shares, "anyone")
		// the vault's share is withdrawn, and the desktop that withdrew it hears nothing of it
		withdrawn := qualification.disturb(t, world, userLostPush(1, shares.desk.vault))
		revoked, err := component.Unshare(ctx, review.ShareId, true)
		if err != nil || !slices.Equal(revoked.Revoked, []string{review.ShareId}) {
			t.Fatalf("revoke the first share: %+v, %v", revoked, err)
		}
		if err := flushCaseRecord(ctx, shares.desk.writer); err != nil {
			t.Fatal(err)
		}
		withdrawn()
		closing.Effects().Undid(progShareEffect, review.ShareId)
		for _, desktop := range shares.desktops {
			shares.stop(t, desktop)
		}
		renewed, again := shares.share(ctx, t)
		if again.ShareId == review.ShareId || shares.host() != host {
			t.Fatalf("the new share: %+v", again)
		}
		closing.Plant(closing.currentCapture(), "the new share's id", again.ShareId)
		closing.Effects().Did(progShareEffect, again.ShareId)
		shares.serve(ctx, t, world, first)
		anonymous.reconnect()
		shares.checkPublic(ctx, t, anonymous)
		team.checkLeases(ctx, t, host, shares.desktops[:1])
		merge14Scan(ctx, t, world, team, host, name)
		awaitQuotaDowngradeTlsRefusal(t, ctx, world, name, first.spkiSha256, request, tlsSettings)

		// each share and the one kill are there once, and Dana's vault holds the two approvals of her shares
		closing.Effects().Did(merge14Kill, host)
		closing.Effects().Read(merge14Kill, func(ctx context.Context) ([]string, error) {
			kills, err := world.T3().Host().Redis.HashGetAll(ctx, sidecar.TlsKillKey(sidecar.Id(team.NetworkId)))
			if err != nil {
				return nil, err
			}
			return slices.Collect(maps.Keys(kills)), nil
		})
		closing.Effects().Read(progShareEffect, func(ctx context.Context) ([]string, error) {
			ids := []string{}
			for _, id := range []sidecar.Id{program.Id, renewed.Id} {
				active, err := component.Shares(ctx, id)
				if err != nil {
					return nil, err
				}
				for _, share := range active {
					ids = append(ids, share.ShareId)
				}
			}
			return ids, nil
		})
		// the front the desktops serve their link behind asks for its names with a key of its own
		if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
			t.Fatal(err)
		}
		tmplRecord(closing, "Dana's vault", shares.desk.vault, map[sidecar.Id]string{
			core.Identity().SidecarId: irevDesktop, second.device.Sidecar().Identity().SidecarId: tmplLaptop, shares.desk.app.Core().Identity().SidecarId: tmplPhone,
		}, slices.Concat(progApproval(irevDesktop), progApproval(irevDesktop)), shares.desk.writer, shares.desk.answers)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
