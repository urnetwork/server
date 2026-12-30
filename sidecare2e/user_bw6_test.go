//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-6 (D-BW-5): the servers learn nothing of whom Dana blocks, only that she made a change. Everything the services
// take is captured and scanned at the close, and what evs holds of her Done is read here from its own signed log.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A ref as far as a case has read it.
type bw6Head struct {
	refId   sidecar.Id
	version uint64
}

// The repo's newest version, as the device has it from evs.
func readBw6Head(ctx context.Context, t testing.TB, device *bwApp, repoId sidecar.Id) bw6Head {
	t.Helper()
	listing, err := device.app.Core().EvsClient().Repo(repoId).List(ctx, &sidecar.EvsReadArgs{Fresh: true})
	if err != nil {
		t.Fatalf("list a repo of Dana's: %v", err)
	}
	return bw6Head{refId: listing.RefId, version: listing.HeadVersion}
}

// The pushes evs took of a repo after since: all that its log tells evs of them, beside sealed bytes.
func readBw6Pushes(ctx context.Context, t testing.TB, device *bwApp, repoId sidecar.Id, since uint64) []*protocol.EvsPush {
	t.Helper()
	head := readBw6Head(ctx, t, device, repoId)
	walked, err := device.app.Core().EvsClient().Verifier().Walk(ctx, repoId, head.refId, 0, sidecar.EvsChainStart(repoId, head.refId), head.version)
	if err != nil {
		t.Fatalf("read a repo's log: %v", err)
	}
	pushes := []*protocol.EvsPush{}
	for _, statement := range walked {
		if since < statement.Version {
			pushes = append(pushes, statement.Statement.Push)
		}
	}
	return pushes
}

// How many files pushes wrote, as evs sees them: each a path of 16-byte tokens and nothing else. depth is a file's. A
// push whose changes do not fit in its statement tells their count there, and the token paths that cover them: a Done
// writes the records again that Dana's choices wrote one by one, so its count is not added to theirs.
func bw6FileCount(t testing.TB, what string, pushes []*protocol.EvsPush, depth int) int {
	t.Helper()
	paths, elsewhere := map[string]bool{}, 0
	check := func(tokens [][]byte) {
		for _, token := range tokens {
			if len(token) != 16 {
				t.Errorf("a push of %s names a path by a token of %d bytes", what, len(token))
			}
		}
	}
	for _, push := range pushes {
		if push.GetChangeCount() != 0 && len(push.GetChangedPrefixes()) == 0 {
			t.Errorf("a push of %s holds its %d changes elsewhere and covers them by no path", what, push.GetChangeCount())
		}
		elsewhere = max(elsewhere, int(push.GetChangeCount()))
		for _, prefix := range push.GetChangedPrefixes() {
			check(prefix.GetToken())
		}
		for _, change := range push.GetChanges() {
			tokens := change.GetTokenPath()
			check(tokens)
			if len(tokens) == depth {
				paths[string(bytes.Join(tokens, nil))] = true
			}
		}
	}
	return max(len(paths), elsewhere)
}

// Dana blocks the senders of every card the wizard has, a batch a Done, and answers the keys in the order of the Dones.
func finishBw6Cleanup(ctx context.Context, t testing.TB, phone *bwApp, before func(batch int)) []string {
	t.Helper()
	blocked := []string{}
	for index := 0; ; index++ {
		batch := phone.Batch(ctx, t)
		if batch.Cards.Len() == 0 {
			return blocked
		}
		before(index)
		for _, card := range bwCards(batch) {
			phone.Decide(ctx, t, card.Key, "block")
			blocked = append(blocked, card.Key)
		}
		phone.Done(ctx, t)
	}
}

// The entries of a network's log, by their kinds, but those that come on their own time whatever a Done does, which the
// close takes wherever they stand (authorityRecord): the service's ticks, a device's listeners repo ten seconds after it
// knows what it serves, the vault an app makes for its member, and a device's own seat as an admin of the mailbox at
// mailboxId.
func bw6Filed(entries []*sidecar.BridgeConfigEntry, mailboxId sidecar.Id) ([]string, error) {
	filed := []string{}
	for _, each := range entries {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := proto.Unmarshal(each.EntryBytes, entry); err != nil {
			return nil, fmt.Errorf("entry %d: %w", each.N, err)
		}
		switch entry.GetKind() {
		case bridge.AuthEntryKindTick:
			continue
		case bridge.AuthEntryKindStatement:
		default:
			filed = append(filed, fmt.Sprintf("an entry of kind %d", entry.GetKind()))
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			return nil, fmt.Errorf("entry %d's statement: %w", each.N, err)
		}
		signedType := bridge.SignedType(signed.GetType())
		kind := strings.ToLower(strings.TrimPrefix(signedType.String(), "SIGNED_"))
		switch signedType {
		case bridge.SignedType_SIGNED_REPO_CREATE:
			create := &protocol.RepoCreate{}
			if err := proto.Unmarshal(signed.GetBody(), create); err != nil {
				return nil, fmt.Errorf("entry %d's repo: %w", each.N, err)
			}
			if create.GetKind() == protocol.RepoKind_REPO_KIND_LISTENERS || create.GetKind() == protocol.RepoKind_REPO_KIND_VAULT {
				continue
			}
			kind += "(" + strings.ToLower(strings.TrimPrefix(create.GetKind().String(), "REPO_KIND_")) + ")"
		case bridge.SignedType_SIGNED_REPO_ADMIN:
			admin := &protocol.RepoAdmin{}
			if err := proto.Unmarshal(signed.GetBody(), admin); err != nil {
				return nil, fmt.Errorf("entry %d's repo admin: %w", each.N, err)
			}
			if admin.GetChange() == protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD && bytes.Equal(admin.GetSidecarId(), signed.GetSignerId()) &&
				bytes.Equal(admin.GetRepoId(), mailboxId.Bytes()) {
				continue
			}
		}
		filed = append(filed, kind)
	}
	return filed, nil
}

// What comes on its own time beside a Done is told from what the Done files, whichever of them stands first.
func TestBw6FiledTellsADoneFromWhatComesOnItsOwnTime(t *testing.T) {
	mailboxId, blockId, phoneId, laptopId := sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
	entries := []*sidecar.BridgeConfigEntry{}
	add := func(kind uint32, body []byte) {
		entry, err := proto.Marshal(&bridge.AuthEntry{N: uint64(len(entries) + 1), Kind: kind, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, &sidecar.BridgeConfigEntry{N: uint64(len(entries) + 1), EntryBytes: entry})
	}
	sign := func(signedType bridge.SignedType, statement proto.Message) {
		body, err := proto.Marshal(statement)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := proto.Marshal(&bridge.Signed{Type: uint32(signedType), Body: body, SignerId: phoneId.Bytes()})
		if err != nil {
			t.Fatal(err)
		}
		add(bridge.AuthEntryKindStatement, signed)
	}
	seat := func(repoId sidecar.Id, sidecarId sidecar.Id, change protocol.RepoAdminChange) {
		sign(bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{RepoId: repoId.Bytes(), SidecarId: sidecarId.Bytes(), Change: change})
	}
	create := func(kind protocol.RepoKind) {
		sign(bridge.SignedType_SIGNED_REPO_CREATE, &protocol.RepoCreate{Kind: kind})
	}
	check := func(after int, want ...string) {
		t.Helper()
		if filed, err := bw6Filed(entries[after:], mailboxId); err != nil || !slices.Equal(filed, want) {
			t.Errorf("after entry %d of %d the log reads %v %v, not %v", after, len(entries), filed, err, want)
		}
	}

	create(protocol.RepoKind_REPO_KIND_SECRET)
	version := len(entries)
	check(version)
	create(protocol.RepoKind_REPO_KIND_LISTENERS)
	create(protocol.RepoKind_REPO_KIND_VAULT)
	add(bridge.AuthEntryKindTick, nil)
	seat(mailboxId, phoneId, protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD)
	check(version)
	check(0, "repo_create(secret)")

	// a seat in the block set, another device's seat, a seat given up, a second block set, a share and a new base
	seat(blockId, phoneId, protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD)
	check(version, "repo_admin")
	seat(mailboxId, laptopId, protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD)
	seat(mailboxId, phoneId, protocol.RepoAdminChange_REPO_ADMIN_CHANGE_REMOVE)
	create(protocol.RepoKind_REPO_KIND_SECRET)
	sign(bridge.SignedType_SIGNED_EVS_SHARE, &protocol.RepoCreate{})
	add(bridge.AuthEntryKindBase, nil)
	check(version, "repo_admin", "repo_admin", "repo_admin", "repo_create(secret)", "evs_share", "an entry of kind 1")
}

// BW-6. On Community the store and its one receiver are Dana's own laptop, and the network has one member: what a
// designated indexer, another member, an audit reader and MCP may read is the Team's part.
func TestE2eUserBw6(t *testing.T) {
	const senderCount = 20
	const domainName = "harbor.example"
	steps := func(ctx context.Context, t testing.TB, bw *bwCase, team *bw6Team) {
		phone, laptop := bw.Handset, bw.Receiver
		capture := bw.World.T3().Net().Capture()
		domain := bw.Domains.Get(t, domainName)
		lists, deliveries := []*bwList{}, []*bwDelivery{}
		for index := range senderCount {
			// names of different lengths, which no size may tell apart
			list := newBwList(domain, "Harbor list "+strings.Repeat("very ", index%4)+fmt.Sprint(index+1), fmt.Sprintf("list-%s%d", strings.Repeat("x", index), index+1))
			lists = append(lists, list)
			for issue := range 3 {
				deliveries = append(deliveries, newBw5ListDelivery(list, bw.Address, fmt.Sprintf("%s, issue %d", list.Name, issue+1)))
			}
		}
		var indexer *bw6Indexer
		if team != nil {
			indexer = team.indexers[0]
		}
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		phone.AwaitMessages(ctx, t, len(deliveries), 0)
		bw.closing.Plant(capture, "list", lists[0].Id)
		bw.closing.Plant(capture, "list's name", lists[1].Name)
		capture.Forbid("list's address", []byte(lists[2].From))
		capture.Forbid("list's domain", []byte(domainName))
		capture.Forbid("decision", []byte(`"decision":"block"`))

		// 1. The first batch of twelve makes her block set. What the second leaves with the services is measured.
		mailboxId := phone.MailboxId(t)
		var mailboxHead, secretHead bw6Head
		var first *sidecar.MailBlockPublicationForTest
		var logVersion uint64
		// the version the network's log is at, read from its service: the device's own follower may be a statement behind
		logClient := phone.app.Core().ConfigFollower().Client()
		readLogVersion := func() uint64 {
			if err := logClient.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			return logClient.Pin().GetVersion()
		}
		blocked := finishBw6Cleanup(ctx, t, phone, func(batch int) {
			if batch == 1 {
				first = readBw5Publication(ctx, t, phone.Mail(ctx, t))
				mailboxHead, secretHead = readBw6Head(ctx, t, phone, mailboxId), readBw6Head(ctx, t, phone, first.Repo)
				logVersion = readLogVersion()
			}
		})
		if len(blocked) != senderCount || first == nil {
			t.Fatalf("the wizard had %d cards of %d senders", len(blocked), senderCount)
		}
		last := readBw5Publication(ctx, t, phone.Mail(ctx, t))
		mailboxId2, secrets := phone.MailboxId(t), phone.Repos(t, protocol.RepoKind_REPO_KIND_SECRET)
		if mailboxId2 != mailboxId || !slices.Equal(secrets, []sidecar.Id{last.Repo}) || first.Repo != last.Repo || last.Version != first.Version+1 {
			t.Errorf("Dana has the secret repos %v; her block set moved from version %d to %d", secrets, first.Version, last.Version)
		}
		version := readLogVersion()
		if entries := logClient.BridgeEntries(logVersion+1, version); uint64(len(entries)) != version-logVersion {
			t.Errorf("the phone holds %d of the log's entries after %d through %d", len(entries), logVersion, version)
		} else if filed, err := bw6Filed(entries, mailboxId); err != nil || len(filed) != 0 {
			t.Errorf("a Done with no new receiver filed %v %v", filed, err)
		}
		// bw/<shard>/<name>: eight records, each named by tokens alone, and the block key's and its receipt's family
		records := bw6FileCount(t, "her mailbox", readBw6Pushes(ctx, t, phone, mailboxId, mailboxHead.version), 3)
		if want := senderCount - 12; records != want && records != want+1 {
			t.Errorf("the second batch wrote %d files of her mailbox, not %d records and at most one receipt", records, want)
		}
		sets := readBw6Pushes(ctx, t, phone, last.Repo, secretHead.version)
		if files := bw6FileCount(t, "her block set", sets, 1); len(sets) != 1 || files != 1 {
			t.Errorf("the second Done made %d pushes of %d files to her block set, not one new version", len(sets), files)
		}
		for _, name := range bw6StoredNames(ctx, t, phone, mailboxId) {
			if len(name) < 32 || strings.ContainsAny(name, "@.:/ ") || strings.ToLower(name) != name {
				t.Errorf("a record of bw/ is named %q, which is no hash", name)
			}
		}
		for _, record := range phone.Records(ctx, t) {
			if !strings.HasPrefix(record.Path, "bw/") {
				t.Errorf("a record of the wizard's is at %q", record.Path)
			}
			capture.Forbid("wizard's record", []byte(record.Path))
		}

		// 2. 64 tags, 20 of them hers, sealed to the receivers alone.
		set, took := awaitBw5Set(ctx, t, "the laptop", laptop.Mail(ctx, t), mailboxId, last.Version)
		t.Logf("the laptop held set %d %s after it was asked for", set.Version, took)
		checkBw5Set(t, "the laptop's receiver", set, blocked, []string{"domain:" + domainName, "address:" + lists[0].From})
		capture.Forbid("block key", set.Key)
		for _, tag := range set.Tags {
			capture.Forbid("block tag", tag)
		}
		file, err := sidecar.ReadMailBlockFileForTest(ctx, phone.app.Core(), last.Repo)
		if err != nil || file == nil || file.Version != last.Version {
			t.Fatalf("read the block set's file: %+v %v", file, err)
		}
		readers := slices.SortedFunc(slices.Values(file.Readers), sidecar.Id.Cmp)
		if !slices.Equal(readers, slices.SortedFunc(slices.Values(last.Receivers), sidecar.Id.Cmp)) || !slices.Contains(readers, laptop.sidecarId) {
			t.Errorf("the block set is sealed to %v, not to its receivers %v", readers, last.Receivers)
		}
		for _, secret := range []string{lists[0].Id, lists[1].Name, domainName, `"tags"`} {
			if bytes.Contains(file.Content, []byte(secret)) {
				t.Errorf("the block set's file holds %q", secret)
			}
		}
		if team != nil {
			checkBw6Team(ctx, t, team, indexer, last, file, blocked)
		} else {
			if !slices.Equal(readers, []sidecar.Id{laptop.sidecarId}) {
				t.Errorf("a Community block set is sealed to %v, not to the store's laptop alone", readers)
			}
		}
		// the set refuses what it blocks, through an edge that has just started too
		bw.Chaos(t)
		if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, newBw5ListDelivery(lists[0], bw.Address, lists[0].Name+", issue 4")); !answer.blocked() {
			t.Errorf("%s was answered %q", lists[0].Name, answer.Reply)
		}

		entries, texts := bwEntries(t, phone.History(ctx, t)), []string{}
		for _, list := range lists {
			entry := entries["list:"+list.Id]
			if entry == nil || entry.State != "blocked" || entry.Card.Decision != "block" {
				t.Errorf("the history of %s reads %+v", list.Name, entry)
				continue
			}
			texts = append(texts, entry.Card.Name+" "+entry.Card.Key)
		}
		bw.closing.Screens().Showed("phone", "history", strings.Join(texts, "\n"))
		bw.closing.Screens().Says("phone", "history", lists[1].Name+" list:"+lists[1].Id)
	}
	if bw6OnStore() {
		runBwCase(t, "BW-6", adjustBw5Home("BW-6", nil), func(ctx context.Context, t testing.TB, bw *bwCase) {
			steps(ctx, t, bw, nil)
			bw.statements = append(bw.statements, userBwSecretBy(t, bw))
		}, domainName)
		return
	}
	runBw6Team(t, "BW-6", &bw6TeamSettings{
		Grants:         append(defaultWorldSmokeMailSettings().AclGrants, `{"src": ["tag:mail"], "dst": ["sock:smtp/25/mx"], "allow": ["listen"]}`),
		LaptopReceives: true, Indexers: []string{"indexer"},
	}, func(ctx context.Context, t testing.TB, team *bw6Team) {
		steps(ctx, t, team.bwCase, team)
	}, domainName)
}

// The names of the bw/ records as Dana's own device lists them.
func bw6StoredNames(ctx context.Context, t testing.TB, device *bwApp, mailboxId sidecar.Id) []string {
	t.Helper()
	names := []string{}
	for _, record := range device.Records(ctx, t) {
		names = append(names, record.Path[strings.LastIndex(record.Path, "/")+1:])
	}
	return names
}

// What a device's verified policy says of the audit block and of who reads repo by it, for a failure that turns on it.
func bw6AuditOf(device *sidecart3.T3Device, repo sidecar.Id) string {
	state := device.Follower().VerifiedState()
	acl, err := state.Acl()
	if err != nil {
		return fmt.Sprintf("%s has no policy (%v)", device.Name, err)
	}
	block := acl.Rows().GetAudit()
	return fmt.Sprintf("at %d %s holds the audit block %v with an opt-in of %d bytes, which lets %v read", state.Pin().GetVersion(), device.Name,
		&protocol.AclAudit{ReaderAtoms: block.GetReaderAtoms(), RepoKinds: block.GetRepoKinds(), RepoIds: block.GetRepoIds()},
		len(block.GetAuditOptIn()), acl.AuditReaders(repo, time.Now()))
}

// A device's evs client, with its component on the device's Sidecar. One with gkm's keys lists it as it makes the client.
func bw6EvsOf(t testing.TB, device *sidecart3.T3Device) *sidecar.EvsClient {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if device.Sidecar().EvsClient() == nil {
		if _, err := device.Sidecar().AddComponent(sidecar.NewEvsComponent(client)); err != nil {
			t.Fatal(err)
		}
	}
	return client
}

// What the Team's others may read of it: the designated indexer the set alone, by Dana's share; Ana, a member, nothing;
// an audit reader admitted to the kind the file and not what is in it; and MCP nothing of bw/, on Dana's own device.
func checkBw6Team(ctx context.Context, t testing.TB, team *bw6Team, indexer *bw6Indexer, last *sidecar.MailBlockPublicationForTest, file *sidecar.MailBlockFileForTest, blocked []string) {
	t.Helper()
	phone := team.Handset
	mailboxId := phone.MailboxId(t)
	team.checkBlockStatements(ctx, t, map[string]int{"repo_create(secret)": 1, "evs_share": 1})
	if shares := team.shares(t, last.Repo); !slices.Equal(shares, []sidecar.Id{indexer.id}) || !slices.Contains(file.Readers, indexer.id) {
		t.Errorf("the block set is shared with %v, not with the network's indexer alone", shares)
	}
	set, took := awaitBw5Set(ctx, t, "the network's indexer", indexer.mail, mailboxId, last.Version)
	t.Logf("the indexer held set %d %s after it was asked for", set.Version, took)
	checkBw5Set(t, "the network's indexer", set, blocked, nil)
	// The key stands in her vault/ family. Her phone's vault opens it, the one the sets carry, and no read by its path does,
	// on her own phone either (DESIGN 11.12, 15.8).
	keyPath, phoneEvs := sidecar.MailBlockKeyPathForTest(), phone.app.Core().EvsClient()
	if key, err := phone.Mail(ctx, t).BlockKeyForTest(ctx); err != nil || !bytes.Equal(key, set.Key) {
		t.Errorf("the vault on Dana's own phone opens another block key than the sets carry: %v", err)
	}
	keyHistory := func(client *sidecar.EvsClient) (*sidecar.EvsHistory, error) {
		return client.Repo(mailboxId).History(ctx, &sidecar.EvsReadArgs{Path: keyPath, Fresh: true})
	}
	readKey := func(client *sidecar.EvsClient) error {
		_, err := client.Repo(mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: keyPath, Fresh: true}, &bytes.Buffer{})
		return err
	}
	if history, err := keyHistory(phoneEvs); err != nil || len(history.Versions) == 0 || history.Versions[0].Removed {
		t.Errorf("Dana's own phone finds no block key at its path: %+v, %v", history, err)
	}
	if err := readKey(phoneEvs); !errors.Is(err, sidecar.ErrMailVaultClosed) {
		t.Errorf("a read of the block key by its path on Dana's own phone: %v", err)
	}
	// as the vault's own code reads it, past the device's own gate, so that the services alone refuse the others below
	vaultReadKey := func(client *sidecar.EvsClient) error {
		return sidecar.ReadMailBlockKeyForTest(ctx, client, mailboxId)
	}
	if err := vaultReadKey(phoneEvs); err != nil {
		t.Errorf("the vault's own code on Dana's phone cannot read her block key: %v", err)
	}

	ana, anaLaptop := enrollUserTeam4Member(ctx, t, team.World, team.team, team.Owner, "ana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	team.deviceNames[anaLaptop.Sidecar().Identity().SidecarId] = "ana's laptop"
	team.statements = append(team.statements, "member_admit by first device", "sidecar_admit by first device")
	audit := team.addAuditReader(ctx, t, "secret")
	secret := []sidecar.Id{last.Repo}
	danas := append(slices.Clone(secret), phone.Repos(t, protocol.RepoKind_REPO_KIND_MAILBOX)...)
	danas = append(danas, phone.Repos(t, protocol.RepoKind_REPO_KIND_VAULT)...)

	// 3. What Ana's sidecar can read, by the policy it verified itself, and by asking.
	acl, err := anaLaptop.Follower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	readable := []string{}
	for _, repoId := range acl.RepoIds() {
		if !worldEvsAccess(anaLaptop, repoId).Rights.Has(sidecar.AclEvsRead) {
			continue
		}
		repo := acl.Repo(repoId)
		readable = append(readable, repo.GetKind().String())
		if owner, err := sidecar.IdFromBytes(repo.GetOwnerMemberId()); slices.Contains(danas, repoId) || (err == nil && owner == team.team.Owner.MemberId) {
			t.Errorf("Ana's sidecar can read Dana's %s", repo.GetKind())
		}
	}
	if len(readable) == 0 {
		t.Errorf("Ana's sidecar can read no repo at all, so its list shows nothing")
	}
	team.closing.Screens().Showed("ana's laptop", "repos", strings.Join(readable, "\n"))
	// what is every member's: the Team's directory
	team.closing.Screens().Says("ana's laptop", "repos", protocol.RepoKind_REPO_KIND_DIRECTORY.String())
	anaEvs, err := anaLaptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	for _, repoId := range danas {
		if _, err := anaEvs.Repo(repoId).List(ctx, &sidecar.EvsReadArgs{Fresh: true}); err == nil {
			t.Errorf("Ana's sidecar listed a repo of Dana's, %s", acl.Repo(repoId).GetKind())
		}
	}

	// The audit reader is let into the kind, and the file has no entry for it.
	auditEvs := bw6EvsOf(t, audit)
	// what it reads of another member's leaves a receipt, in the record a daemon binds as it starts to follow the network
	userDay4Record(ctx, t, audit, false)
	var read *sidecar.MailBlockFileForTest
	team.await(ctx, t, "the audit reader to read the block set's file", func() error {
		if !worldEvsAccess(audit, last.Repo).Rights.Has(sidecar.AclEvsRead) {
			return fmt.Errorf("the policy gives it no read: %s; %s", bw6AuditOf(audit, last.Repo), bw6AuditOf(team.Owner, last.Repo))
		}
		var err error
		if read, err = sidecar.ReadMailBlockFileForTest(ctx, audit.Sidecar(), last.Repo); err == nil && read == nil {
			err = errors.New("the repo holds no file")
		}
		return err
	})
	if !bytes.Equal(read.Content, file.Content) {
		t.Errorf("the audit reader has another file, of version %d", read.Version)
	}
	if _, err := sidecar.OpenMailBlockFileForTest(audit.Sidecar(), last.Repo, mailboxId, read.Content); !errors.Is(err, sidecar.ErrDeviceSealNoEntry) {
		t.Errorf("the audit reader opened the block set: %v", err)
	}
	if opened, err := sidecar.OpenMailBlockFileForTest(indexer.Sidecar(), last.Repo, mailboxId, read.Content); err != nil {
		t.Errorf("the network's indexer cannot open the same file: %v", err)
	} else {
		checkBw5Set(t, "the file as the indexer opens it", opened, blocked, nil)
	}

	// None of the three finds the key, nor reads it.
	for name, client := range map[string]*sidecar.EvsClient{"the network's indexer": indexer.Sidecar().EvsClient(), "Ana's sidecar": anaEvs, "the audit reader": auditEvs} {
		if history, err := keyHistory(client); err == nil {
			t.Errorf("%s found Dana's block key, in %d versions", name, len(history.Versions))
		}
		for _, read := range []func(*sidecar.EvsClient) error{readKey, vaultReadKey} {
			if err := read(client); err == nil {
				t.Errorf("%s read Dana's block key", name)
			}
		}
	}
	if rights := worldEvsAccess(anaLaptop, last.Repo).Rights; rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) {
		t.Errorf("the policy lets Ana's sidecar at Dana's block set")
	}
	if ana.MemberId == team.team.Owner.MemberId {
		t.Errorf("Ana is not another member")
	}

	// An agent on Dana's first device, through MCP.
	first := team.Owner
	bw6EvsOf(t, first)
	record := ""
	for _, stored := range phone.Records(ctx, t) {
		record = stored.Path
	}
	relay, _, _, closeMcp := userEnc3Mcp(ctx, t, first, "bw6-first-device")
	defer closeMcp()
	ask := func(tool string, arguments map[string]any) string {
		reply, err := relay.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: arguments})
		if err != nil {
			return "refused: " + err.Error()
		}
		text, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		if reply.IsError {
			return "refused: " + string(text)
		}
		return string(text)
	}
	if answer := ask("evs_repos", map[string]any{}); !strings.Contains(answer, mailboxId.String()) || strings.HasPrefix(answer, "refused: ") {
		t.Errorf("MCP does not name Dana's own mailbox: %s", answer)
	}
	for _, call := range []struct {
		tool string
		path string
	}{{tool: "evs_list", path: "bw"}, {tool: "evs_list", path: record[:strings.LastIndex(record, "/")]}, {tool: "evs_read", path: record}, {tool: "evs_history", path: record}} {
		answer := ask(call.tool, map[string]any{"repo": mailboxId.String(), "path": call.path})
		if !strings.HasPrefix(answer, "refused: ") || !strings.Contains(answer, "MCP never reaches approved-recipient records") {
			t.Errorf("MCP's %s of Dana's decisions was answered %s", call.tool, answer)
		}
	}
}

// Where a device's mail component is about to read the wizard's records, keyed by the device.
const bw6PassBarrier = "mail.block.pass.before"

// The set's two bounds: the 65th sender doubles its padding, and a sender past 5,000 is refused on its card, beside
// the oldest blocks she could give up.
func TestE2eUserBw6Limits(t *testing.T) {
	const domainName, senderMaxCount = "harbor.example", 5000
	runBwCase(t, "BW-6", adjustBw5Home("BW-6", nil), func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop := bw.Handset, bw.Receiver
		domain := bw.Domains.Get(t, domainName)
		// the sender whose block is refused, whom only her own card names
		bw.closing.Plant(bw.World.T3().Net().Capture(), "sender", "late2@"+domainName)
		// each of the 5,000 is a record of its own, and on Community the relay carries them to the store and back
		bw.closing.settings.RelayMostByteCount = 1024 * 1024 * 1024
		subjects := []string{"One sender more", "One sender too many"}
		for index, subject := range subjects {
			delivery := newBw5Delivery(domain, fmt.Sprintf("late%d", index+1), "", bw.Address, subject, "What the message says.")
			if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, delivery); err != nil {
				t.Fatal(err)
			}
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		phone.AwaitMessages(ctx, t, len(subjects), 0)
		mail, mailboxId := phone.Mail(ctx, t), phone.MailboxId(t)
		addresses := []string{}
		for index := range senderMaxCount - 1 {
			addresses = append(addresses, fmt.Sprintf("sender%04d@%s", index+1, domainName))
		}
		keys := func(count int) []string {
			keys := []string{}
			for _, address := range addresses[:count] {
				keys = append(keys, "address:"+address)
			}
			return keys
		}
		held := func(what string) *sidecar.MailBlockSetForTest {
			set, took := awaitBw5Set(ctx, t, "the laptop", laptop.Mail(ctx, t), mailboxId, readBw5Publication(ctx, t, mail).Version)
			t.Logf("the laptop held set %d, %s, %s after it was asked for", set.Version, what, took)
			return set
		}

		// 64 are the smallest set, full
		if err := mail.AddAddressBlocksForTest(ctx, addresses[:64]); err != nil {
			t.Fatal(err)
		}
		checkBw5Set(t, "a full set", held("full"), keys(64), nil)
		late := phone.BlockSenderOf(ctx, t, subjects[0], "block")
		checkBw5Set(t, "the set of a 65th sender", held("doubled"), append(keys(64), late), nil)
		bw.Chaos(t)

		// Months of Dones, and each device looks at the wizard's records after every one of them: held meanwhile, both read
		// the full set once, as after a long time away.
		barriers, sites := bw.World.T3().Net().Barriers(), []string{}
		release := func() {
			for _, site := range sites {
				if err := barriers.Release(site); err != nil {
					t.Errorf("let a device look again: %v", err)
				}
			}
			sites = nil
		}
		defer release()
		for _, device := range []*bwApp{phone, laptop} {
			site := bw6PassBarrier + "@" + device.sidecarId.String()
			if err := barriers.Arm(site, "", 0); err != nil {
				t.Fatal(err)
			}
			device.Mail(ctx, t).LookForTest()
			if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
				t.Fatalf("the %s does not look at the wizard's records: %v", device.Name, err)
			}
			sites = append(sites, site)
		}
		if err := mail.AddAddressBlocksForTest(ctx, addresses[64:]); err != nil {
			t.Fatalf("fill the set: %v", err)
		}
		release()
		full := held("at its limit")
		checkBw5Set(t, "the set of 5,000 senders", full, append(keys(senderMaxCount-1), late), nil)

		// the 5,001st, as she would block it from its message
		review := bwAnswer(ctx, t, "review one sender too many", func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
			phone.app.GetMail().BlockSender(bw6MessageId(ctx, t, phone, subjects[1]), callback)
		})
		if review == nil || !review.Ok || review.Cards == nil || review.Cards.Len() != 1 {
			t.Fatalf("the sender of %q has no one card: %+v", subjects[1], review)
		}
		key := review.Cards.Get(0).Key
		bw.closing.Screens().Showed("phone", "refused sender", review.Cards.Get(0).Name+" "+key)
		bw.closing.Screens().Says("phone", "refused sender", "late2@"+domainName)
		phone.Decide(ctx, t, key, "block")
		refused := phone.TryDone(ctx, t, phone.Batch(ctx, t).Review)
		if refused == nil || refused.Ok || refused.Done || refused.Code != "MAIL_BLOCK_FULL" || refused.Message == "" {
			t.Errorf("a 5,001st block was answered %+v", refused)
		}
		history := phone.History(ctx, t)
		if history.Count != senderMaxCount || history.Oldest == nil || history.Oldest.Len() != 3 {
			t.Fatalf("the history counts %d blocks and names %+v as the oldest", history.Count, history.Oldest)
		}
		names := []string{refused.Message}
		for index := range history.Oldest.Len() {
			card := history.Oldest.Get(index)
			if !slices.Contains(keys(64), card.Key) {
				t.Errorf("%s stands among the oldest blocks", card.Key)
			}
			names = append(names, card.Name)
		}
		bw.closing.Screens().Showed("phone", "block sender", strings.Join(names, "\n"))
		bw.closing.Screens().Says("phone", "block sender", refused.Message)
		if entry := bwEntries(t, history)[key]; entry != nil {
			t.Errorf("the refused sender stands in the history as %+v", entry)
		}
		if set := held("after the refusal"); set.Version != full.Version || bw5SetHolds(set, key) {
			t.Errorf("a refused block moved the set from version %d to %d", full.Version, set.Version)
		}
		if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, newBw5Delivery(domain, "late2", "", bw.Address, "Still welcome", "What the message says.")); !answer.taken() {
			t.Errorf("mail of the sender past the limit was answered %q", answer.Reply)
		}
		blocked := newBw5Delivery(domain, "sender4999", "", bw.Address, "Refused", "What the message says.")
		if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, blocked); !answer.blocked() {
			t.Errorf("mail of a sender among the 5,000 was answered %q", answer.Reply)
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, domainName)
}

// The app's id of the message under subject.
func bw6MessageId(ctx context.Context, t testing.TB, device *bwApp, subject string) *sdk.Id {
	t.Helper()
	ref, err := sidecar.ParseMailMessageRef(awaitBw5Message(ctx, t, device, "inbox", subject).Id)
	if err != nil {
		t.Fatal(err)
	}
	messageId, err := sdk.ParseId(ref.Id.String())
	if err != nil {
		t.Fatal(err)
	}
	return messageId
}
