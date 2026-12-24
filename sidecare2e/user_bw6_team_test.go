//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Dana's home on a Team (INTEGRATION.md's BW-6 and BW-7): the devices of bw_home_test.go, and beside them the network's
// own mail indexers. An indexer is a sidecar of tag:mail, admitted by Dana's first device and designated for the whole
// network's mail. One takes the place of the network's enclave among several receivers; the block set of a running
// enclave is TestE2eUserBw7Enclave's.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Whether this run is the case's Community variant, which has one member and one receiver.
func bw6OnStore() bool { return os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore }

// One of the network's own mail indexers.
type bw6Indexer struct {
	*sidecart3.T3Device
	Name string
	mail *sidecar.MailClient
	id   sidecar.Id
	// its way onto the network, which a case cuts
	link *sidecart3.T3DeviceLink
}

// Dana's Team while a case runs. Owner is her first device, which signs for the Team.
type bw6Team struct {
	*bwCase
	team *WorldTeam
	// every device the Team admitted, by the name the close knows it by
	deviceNames map[sidecar.Id]string
	// the settings the network's indexers take mail with
	indexerMail *WorldMailSettings
	indexers    []*bw6Indexer
}

type bw6TeamSettings struct {
	// The Team's grants beside its tags.
	Grants []string
	// Whether Dana's own laptop takes the Team's mail.
	LaptopReceives bool
	// The names of the indexers there from the start.
	Indexers []string
}

// Runs steps on Dana's Team, then closes the case (runBwCase).
func runBw6Team(t *testing.T, caseId string, settings *bw6TeamSettings, steps func(ctx context.Context, t testing.TB, team *bw6Team), domains ...string) {
	t.Helper()
	bw := newBwCase(t, caseId)
	e2eTestEnv().Run(t, func(t testing.TB) {
		home := defaultBwHomeSettings(userVariantHosted, domains...)
		home.Configure = append(home.Configure, bw.closing.join)
		world := newBwWorld(t, home)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound(caseId))
		defer cancel()
		team := openBw6Team(ctx, t, bw, world, home, settings)
		steps(ctx, t, team)
		team.close(ctx, t)
		if !t.Failed() {
			bw.run.Complete()
		}
	})
}

// Opens the Team, its indexers, Dana's laptop and phone, and her address.
func openBw6Team(ctx context.Context, t testing.TB, bw *bwCase, world *userVariantWorld, home *bwHomeSettings, settings *bw6TeamSettings) *bw6Team {
	t.Helper()
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags, teamSettings.Grants = "atelier", 1, []string{"mail", "audit"}, settings.Grants
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	opened, err := world.World.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		t.Fatalf("open Dana's Team: %v", err)
	}
	if err := worldAgeNetwork(ctx, opened.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	world.Network, world.Credential, world.Owner = opened.T3Network, strings.TrimPrefix(opened.Owner.Root, "Bearer "), opened.Owner.Devices()[0]
	indexerMail := *home.Mail
	// far apart, so that only a push can bring an indexer a new block set within seconds
	indexerMail.CheckInterval = 2 * time.Minute
	self := &bw6Team{bwCase: bw, team: opened, deviceNames: map[sidecar.Id]string{}, indexerMail: &indexerMail}
	bw.bwHome = &bwHome{userVariantWorld: world, settings: home, Domains: serveBwDomains(t, world.World, home.Sender, home.Domains...)}
	self.deviceNames[self.Owner.Sidecar().Identity().SidecarId] = "first device"
	self.statements = append(self.statements, "repo_create(directory) by first device")
	self.hearLog(ctx, t)

	// The device that writes the Team's configuration turns its mail on: another of hers would make mail settings of her
	// own scope, which no indexer of the Team may read.
	mail, err := world.World.StartMail(ctx, self.Owner, false, home.Mail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.World.EnableMail(ctx, self.Owner, mail, home.Mail); err != nil {
		t.Fatal(err)
	}
	mail.Close()
	self.statements = append(self.statements, "repo_create(mailcfg) by first device", "repo_create(mailbox) by first device")

	self.Receiver = self.addApp(ctx, t, "laptop", sdk.SidecarHostClassDesktop, settings.LaptopReceives)
	self.Phone = self.Receiver.userSdkPhone
	self.Receiver.takeActs(ctx, t)
	self.Address = self.makeAddress(ctx, t, home.LocalPart)
	if settings.LaptopReceives {
		self.Receiver.awaitServing(ctx, t)
	}
	for _, name := range settings.Indexers {
		self.addIndexer(ctx, t, name)
	}
	self.awaitKeys(ctx, t)

	self.Handset = self.addApp(ctx, t, "phone", sdk.SidecarHostClassIos, false)
	self.Phone = self.Handset.userSdkPhone
	self.Handset.takeActs(ctx, t)
	self.Handset.Mail(ctx, t)
	return self
}

// Dana's address, made on her laptop once its mail works on the Team's settings and holds her mailbox's key.
func (self *bw6Team) makeAddress(ctx context.Context, t testing.TB, localPart string) string {
	t.Helper()
	mail, address := self.Receiver.Mail(ctx, t), ""
	self.await(ctx, t, "Dana's laptop to make her address", func() error {
		alias, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
		if errors.Is(err, sidecar.ErrMailUnbound) || errors.Is(err, sidecar.ErrGkmUnavailable) {
			return err
		}
		if err != nil || alias == nil || !alias.Known || alias.Address == "" {
			t.Fatalf("make Dana's address %s: %v (%+v)", localPart, err, alias)
		}
		address = alias.Address
		return nil
	})
	return address
}

// One of Dana's own devices, admitted by her first.
func (self *bw6Team) addApp(ctx context.Context, t testing.TB, name string, hostClass string, receives bool) *bwApp {
	t.Helper()
	app := self.openApp(ctx, t, name, hostClass, receives)
	userFindAdmitPhone(ctx, t, self.Owner, app.app)
	self.standApp(ctx, t, app.userSdkPhone)
	self.deviceNames[app.sidecarId] = name
	self.statements = append(self.statements, "sidecar_admit by first device")
	return app
}

// Another of the network's mail indexers, once it takes the Team's mail.
func (self *bw6Team) addIndexer(ctx context.Context, t testing.TB, name string) *bw6Indexer {
	t.Helper()
	link, err := sidecart3.NewT3DeviceLink(nil, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := self.addTagged(ctx, t, "mail", name, link.Attach)
	indexer := &bw6Indexer{T3Device: device, Name: name, id: device.Sidecar().Identity().SidecarId, link: link}
	if err := self.Owner.Sidecar().DesignateIndexerSidecar(ctx, &sidecar.IndexerDesignation{
		SidecarId: indexer.id, Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, ConfigKey: self.Owner.Follower().CurrentConfigKey,
		Services: []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL},
	}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("designate %s: %v", name, err)
	}
	self.statements = append(self.statements, "indexer_set by first device")
	self.sync(ctx, t)
	if _, err := self.World.InstallApprovalGate(ctx, device); err != nil {
		t.Fatal(err)
	}
	// a person's block set is hers: an indexer reads it with a receipt in its own record, which a daemon binds as it
	// starts to follow the network
	userDay4Record(ctx, t, device, false)
	if indexer.mail, err = self.World.StartMail(ctx, device, true, self.indexerMail); err != nil {
		t.Fatalf("start %s's mail: %v", name, err)
	}
	if _, err := self.World.AwaitMailReceiver(ctx, device, indexer.mail, self.indexerMail); err != nil {
		t.Fatalf("%s takes no mail: %v", name, err)
	}
	self.indexers = append(self.indexers, indexer)
	return indexer
}

// A sidecar of tag's, which is nobody's own device. adjust, where set, changes its settings before it starts.
func (self *bw6Team) addTagged(ctx context.Context, t testing.TB, tag string, name string, adjust func(settings *sidecar.SidecarSettings)) *sidecart3.T3Device {
	t.Helper()
	tagId, ok := self.team.TagId(tag)
	if !ok {
		t.Fatalf("the Team has no tag %s", tag)
	}
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: self.team.Owner.Root, Tags: []string{hex.EncodeToString(tagId.Bytes())}, Count: 1,
		Settings: func(_ string, settings *sidecar.SidecarSettings) {
			if adjust != nil {
				adjust(settings)
			}
		},
	})
	if err != nil || len(devices) != 1 {
		t.Fatalf("enroll %s: %v", name, err)
	}
	if err := self.team.AdmitTaggedDevices(ctx, self.Owner, tag, devices); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	self.deviceNames[devices[0].Sidecar().Identity().SidecarId] = name
	self.statements = append(self.statements, "sidecar_admit by first device")
	return devices[0]
}

// Waits until every device the world drives follows the Team's log as far as Dana's first device does.
func (self *bw6Team) sync(ctx context.Context, t testing.TB) {
	t.Helper()
	client := self.Owner.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.team.Sync(ctx, client.Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	self.hearLog(ctx, t)
}

// Keeps what the Team's log holds so far for the close: a client lets the entries before its last base but one go.
func (self *bw6Team) hearLog(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.closing.hearLog(ctx, self.Owner.Follower().Client()); err != nil {
		t.Fatal(err)
	}
}

// Waits until the Team's DNS names the key of every device that takes its mail now, which a sender checks by, and each
// of them knows Dana's address: one that has just joined asks a sender to come again until it can read the Team's
// addresses, whose key another device hands it.
func (self *bw6Team) awaitKeys(ctx context.Context, t testing.TB) {
	t.Helper()
	spkis, waiting := [][]byte{}, map[[32]byte]string{}
	add := func(name string, core *sidecar.Sidecar) {
		key, err := core.TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		waiting[spki] = name
		spkis = append(spkis, spki[:])
	}
	if self.Receiver.receives {
		add("laptop", self.Receiver.app.Core())
	}
	for _, indexer := range self.indexers {
		add(indexer.Name, indexer.Sidecar())
	}
	_, domain, _ := strings.Cut(self.Address, "@")
	var err error
	if self.Dns, err = self.World.AwaitMailDns(ctx, domain, spkis, nil); err != nil {
		t.Fatal(err)
	}
	sources, asked := self.settings.Sender.SourceAddresses, 0
	self.await(ctx, t, "every receiver to know Dana's address", func() error {
		// it may read the Team's addresses only once its mail runs, and looks for them again after its long CheckInterval
		for _, indexer := range self.indexers {
			indexer.mail.LookForTest()
		}
		mta, err := openBwMta(ctx, self.World, self.Dns, sources[asked%len(sources)], self.settings.Sender)
		if err != nil {
			return err
		}
		defer mta.Close()
		asked++
		replies, err := mta.Begin("nobody@mta.sender.example", self.Address)
		if err != nil {
			return err
		}
		if !replies[0].Is(250) {
			return fmt.Errorf("%s answered %s", waiting[mta.Receiver], replies[0])
		}
		delete(waiting, mta.Receiver)
		if len(waiting) != 0 {
			return fmt.Errorf("%v have not answered yet", slices.Sorted(maps.Values(waiting)))
		}
		return nil
	})
}

// A sender's connection that the network's edge handed to this one receiver.
func (self *bw6Team) dial(ctx context.Context, t testing.TB, indexer *bw6Indexer) *bwMta {
	t.Helper()
	mta, err := self.tryDial(ctx, indexer)
	if err != nil {
		t.Fatal(err)
	}
	return mta
}

// dial, once a receiver that was away stands behind the edge again.
func (self *bw6Team) awaitDial(ctx context.Context, t testing.TB, indexer *bw6Indexer) *bwMta {
	t.Helper()
	var mta *bwMta
	self.await(ctx, t, "a connection to "+indexer.Name, func() error {
		var err error
		mta, err = self.tryDial(ctx, indexer)
		return err
	})
	return mta
}

// The edge picks a receiver for each connection, so a few may go by.
func (self *bw6Team) tryDial(ctx context.Context, indexer *bw6Indexer) (*bwMta, error) {
	key, err := indexer.Sidecar().TlsDeviceKey()
	if err != nil {
		return nil, err
	}
	want := key.SpkiSha256()
	sources := self.settings.Sender.SourceAddresses
	// with a handful of receivers, more than it takes for each to have been picked
	const dialMaxCount = 64
	for index := range dialMaxCount {
		mta, err := openBwMta(ctx, self.World, self.Dns, sources[index%len(sources)], self.settings.Sender)
		if err != nil {
			return nil, err
		}
		if mta.Receiver == want {
			return mta, nil
		}
		mta.Close()
	}
	return nil, fmt.Errorf("the edge never handed a connection to %s", indexer.Name)
}

// The members a repo's owner has shared it with, by the phone's verified state.
func (self *bw6Team) shares(t testing.TB, repoId sidecar.Id) []sidecar.Id {
	t.Helper()
	subjects := []sidecar.Id{}
	for _, share := range self.Handset.app.Core().ConfigFollower().VerifiedState().Repo(repoId).GetShares() {
		id, err := sidecar.IdFromBytes(share.GetSubject())
		if err != nil {
			t.Fatal(err)
		}
		subjects = append(subjects, id)
	}
	slices.SortFunc(subjects, sidecar.Id.Cmp)
	return subjects
}

// The statements of the Team's log so far, in its order, by the names the close knows them by.
func (self *bw6Team) logStatements(ctx context.Context, t testing.TB) []string {
	t.Helper()
	self.hearLog(ctx, t)
	client := self.Owner.Follower().Client()
	statements := []string{}
	for _, read := range self.closing.heardEntries(client, client.Pin().GetVersion()) {
		entry, signed, create := &bridge.AuthEntry{}, &bridge.Signed{}, &protocol.RepoCreate{}
		if err := proto.Unmarshal(read.EntryBytes, entry); err != nil {
			t.Fatalf("entry %d of the Team's log: %v", read.N, err)
		}
		if entry.GetKind() != bridge.AuthEntryKindStatement {
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			t.Fatalf("entry %d's statement: %v", read.N, err)
		}
		signerId, err := sidecar.IdFromBytes(signed.GetSignerId())
		if err != nil {
			t.Fatal(err)
		}
		signedType := bridge.SignedType(signed.GetType())
		kind := strings.ToLower(strings.TrimPrefix(signedType.String(), "SIGNED_"))
		if signedType == bridge.SignedType_SIGNED_REPO_CREATE {
			if err := proto.Unmarshal(signed.GetBody(), create); err != nil {
				t.Fatalf("entry %d's repo: %v", read.N, err)
			}
			if create.GetKind() != protocol.RepoKind_REPO_KIND_GENERAL {
				kind += "(" + strings.ToLower(strings.TrimPrefix(create.GetKind().String(), "REPO_KIND_")) + ")"
			}
		}
		statements = append(statements, kind+" by "+self.deviceNames[signerId])
	}
	return statements
}

// The statements of statements that are on block sets, each held to be filed by one of Dana's devices with her mail.
func bw6BlockStatements(t testing.TB, statements []string) []string {
	t.Helper()
	blocks := []string{}
	for _, statement := range statements {
		kind, signer, _ := strings.Cut(statement, " by ")
		if !slices.Contains([]string{"repo_create(secret)", "evs_share", "repo_revoke"}, kind) {
			continue
		}
		if signer != "laptop" && signer != "phone" {
			t.Errorf("%s was filed by %q, which is no device of Dana's with her mail", kind, signer)
		}
		blocks = append(blocks, statement)
	}
	return blocks
}

// Holds the log to want statements of each kind on block sets, whichever of Dana's devices filed them, and none beside.
func (self *bw6Team) checkBlockStatements(ctx context.Context, t testing.TB, want map[string]int) {
	t.Helper()
	blocks := bw6BlockStatements(t, self.logStatements(ctx, t))
	filed := map[string]int{}
	for _, statement := range blocks {
		kind, _, _ := strings.Cut(statement, " ")
		filed[kind]++
	}
	if !maps.Equal(filed, want) {
		t.Errorf("the log has %v on Dana's block set, not %v", blocks, want)
	}
}

// Holds the close to what the case did on the Team. Dana's devices make her repos and file her block set's statements
// beside what her first device does, so the log's own order of them stands, once it has each as often as the case did.
func (self *bw6Team) close(ctx context.Context, t testing.TB) {
	t.Helper()
	// an app makes a vault or a listeners repo on its own time, which the close takes one of wherever it stands, and the
	// close itself holds the Team's record to stand right after its directory
	logged := slices.DeleteFunc(self.logStatements(ctx, t), func(statement string) bool {
		kind, _, _ := strings.Cut(statement, " by ")
		return slices.Contains([]string{"repo_create(vault)", "repo_create(listeners)", "repo_create(team_record)"}, kind) && !slices.Contains(self.statements, statement)
	})
	// the shared close states the team's record itself, right after its directory
	if index := slices.Index(logged, "repo_create(directory) by first device"); 0 <= index && index+1 < len(logged) &&
		logged[index+1] == "repo_create(team_record) by first device" {
		logged = slices.Delete(logged, index+1, index+2)
	}
	self.statements = append(self.statements, bw6BlockStatements(t, logged)...)
	if slices.Equal(slices.Sorted(slices.Values(logged)), slices.Sorted(slices.Values(self.statements))) {
		self.statements = logged
	}
	if self.draws[sidecar.QuotaMeterEvs] == 0 {
		// a hosted mailbox keeps what the MX took on evs
		self.draws[sidecar.QuotaMeterEvs] = 1
	}
	self.closing.expect(&caseNetwork{
		network: self.Network, client: self.Owner.Follower().Client(), deviceNames: self.deviceNames,
		files: self.files, draws: self.draws, statements: self.statements,
	})
	self.closing.finish(ctx, t)
}

// Files the k-of-n opt-in for an audit reader of repoKind and a policy that names it, and answers the reader.
func (self *bw6Team) addAuditReader(ctx context.Context, t testing.TB, repoKind string) *sidecart3.T3Device {
	t.Helper()
	reader := self.addTagged(ctx, t, "audit", "audit reader", nil)
	tagId, ok := self.team.TagId("audit")
	if !ok {
		t.Fatal("the Team has no audit tag")
	}
	// no one signer opts in to an audit reader: it is proposed, and done at once where the Team's owners need no second
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	optIn, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.AuditOptIn{
		Header: &bridge.StatementHeader{
			NetworkId: sidecar.Id(self.team.NetworkId).Bytes(), At: self.Owner.Follower().Client().Pin(), Nonce: nonce,
			NotAfterMs: time.Now().Add(time.Minute).UnixMilli(),
		},
		ReaderAtoms: [][]byte{tagId.Bytes()}, NotAfter: time.Now().Add(7 * 24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.team.FileStatement(ctx, self.Owner, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, &protocol.AuthorityProposal{
		StatementType: uint32(bridge.SignedType_SIGNED_AUDIT_OPT_IN), Statement: optIn,
	}); err != nil {
		t.Fatalf("opt in to the audit reader: %v", err)
	}
	self.statements = append(self.statements, "authority_proposal by first device")
	policy := self.team.AclPolicy(self.team.settings.Grants...)
	policy = strings.TrimSuffix(policy, "}") + fmt.Sprintf(`, "audit": {"reader": "tag:audit", "repos": ["kind:%s"]}}`, repoKind)
	if _, err := self.team.SaveAclPolicy(ctx, self.Owner, policy); err != nil {
		t.Fatalf("save the policy that names the audit reader: %v", err)
	}
	self.sync(ctx, t)
	return reader
}
