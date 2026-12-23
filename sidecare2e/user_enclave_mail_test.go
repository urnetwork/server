//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-4's hosted Team mailbox consent. A tagged Sidecar stands in for the
// pending managed incarnation. Its mailbox access uses the real owner-signed
// EVS share and the real key service.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Ana designates one network indexer. Cleo grants its exact identity access
// to her retained mail, while Ben continues to read his own private mailbox.
func TestE2eUserEnc4IncarnationMail(t *testing.T) {
	reportUserCase(t, "ENC-4", "default")
	requireUserSdkFixture(t)
	qualification := newUserVariantRun(t, "ENC-4", "default")
	closing := newCaseClose(t, "ENC-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "studio-indexer-consent"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{"mail"}
		settings.Grants = defaultWorldSmokeMailSettings().AclGrants
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create the indexer's hosted team", err, nil)
		}
		owner := team.Owner.Devices()[0]
		ana, admin := enrollUserTeam4Member(ctx, t, world, team, owner, "ana", bridge.MemberRole_MEMBER_ROLE_ADMIN)
		if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{ana}); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		cleo, cleoLaptop := enrollUserTeam4Member(ctx, t, world, team, owner, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		_, benLaptop := enrollUserTeam4Member(ctx, t, world, team, owner, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(cleo.Root, "Bearer "), sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, cleoLaptop, phone.app)
		if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}

		mailSettings := DefaultWorldMailSettings()
		if _, err := world.InstallApprovalGate(ctx, owner); err != nil {
			t.Fatal(err)
		}
		receiver, err := world.StartMail(ctx, owner, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, receiver, mailSettings); err != nil {
			t.Fatal(err)
		}
		cleoMail, cleoAddress := openUserEnc4Mailbox(ctx, t, world, cleoLaptop, "cleo", mailSettings)
		benMail, benAddress := openUserEnc4Mailbox(ctx, t, world, benLaptop, "ben", mailSettings)
		if cleoAddress.MailboxRepoId == benAddress.MailboxRepoId {
			t.Fatal("Cleo and Ben do not have independent owner-bound mailboxes")
		}
		awaitUserEnc4ReceiverAliases(ctx, t, receiver, cleoAddress, benAddress)
		if _, err := world.AwaitMailReceiver(ctx, owner, receiver, mailSettings); err != nil {
			t.Fatal(err)
		}
		_, domain, ok := strings.Cut(cleoAddress.Address, "@")
		if !ok || !strings.HasSuffix(benAddress.Address, "@"+domain) {
			t.Fatal("both personal aliases must use the hosted Team's mail domain")
		}
		key, err := owner.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		dns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		deliver := func(laptop *sidecart3.T3Device, client *sidecar.MailClient, alias *sidecar.MailAddressLookup, label, subject, body string) *WorldMailMessage {
			t.Helper()
			const sender = "notices@enc4-sender.example"
			deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
				Dns: dns, From: sender, To: []string{alias.Address},
				Message: worldMailMessageBytes(sender, alias.Address, subject, label+"@enc4-sender.example", body),
			}, mailSettings)
			found, err := world.AwaitMailMessage(ctx, laptop, client, subject, nil, mailSettings)
			if err != nil || found == nil || found.Read.RepoId != alias.MailboxRepoId || strings.TrimSpace(found.Read.Text) != body ||
				found.Read.Trust != sidecar.MailTrustUntrusted {
				t.Fatalf("read the received fixture mail for %s: %v", label, err)
			}
			return found
		}
		const cleoSubject = "Cleo's archive booking"
		const cleoBody = "Cleo can find the blue rehearsal folder in her archive."
		const benSubject = "Ben's private booking"
		const benBody = "Ben's private workshop ledger stays in his inbox."
		cleoEntry := deliver(cleoLaptop, cleoMail, cleoAddress, "cleo-archived", cleoSubject, cleoBody)
		benEntry := deliver(benLaptop, benMail, benAddress, "ben-private", benSubject, benBody)
		cleoRepoId, benRepoId := cleoAddress.MailboxRepoId, benAddress.MailboxRepoId
		cleoEvs, err := cleoLaptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		benEvs, err := benLaptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		cleoStored := requireUserEnc4StoredMail(ctx, t, cleoEvs, cleoRepoId, cleoEntry, cleoBody)
		benStored := requireUserEnc4StoredMail(ctx, t, benEvs, benRepoId, benEntry, benBody)
		archivePush := requireUserEnc4MailPush(ctx, t, cleoEvs, cleoRepoId, cleoStored)

		// The initial ACL already grants the Owner this tag. Ana designates
		// the admitted device using her separate Admin authority.
		devices, err := team.AddTagged(ctx, owner, "mail", 1)
		if err != nil || len(devices) != 1 {
			t.Fatalf("the Owner admits the one tagged fixture device: %v", err)
		}
		indexer := devices[0]
		indexerId := indexer.Sidecar().Identity().SidecarId
		designated := designateUserEnc4Indexer(ctx, t, world, team, admin, indexerId)
		for _, reader := range []*sidecart3.T3Device{admin, cleoLaptop, benLaptop} {
			config := reader.Follower().Client()
			state, err := config.WaitFor(ctx, designated.GetVersion())
			if err != nil {
				t.Fatal(err)
			}
			rows := state.Indexers()
			if len(rows) != 1 || rows[0].At != designated.GetVersion() || rows[0].SidecarId != indexerId ||
				rows[0].Signer != admin.Sidecar().Identity().SidecarId || rows[0].Scope != protocol.IndexerScope_INDEXER_SCOPE_NETWORK {
				t.Fatal("the Team reader did not verify Ana's one network indexer")
			}
			services, err := rows[0].OpenServices(userEnc4ConfigKeys(ctx, reader))
			if err != nil || !slices.Equal(services, []protocol.IndexerService{
				protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH,
			}) {
				t.Fatalf("the Team reader did not open the same sealed mail and search designation: %v", err)
			}
			acl, err := state.Acl()
			if err != nil || acl.ConsentedFor(indexerId, cleo.MemberId) || acl.ConsentedFor(indexerId, benLaptop.MemberId) {
				t.Fatal("the tagged indexer gained a member device's standing")
			}
		}
		checkUserEnc4Scopes(ctx, t, world, team, indexer, cleoRepoId, benRepoId, false)
		indexEvs, err := indexer.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		refuseUserEnc4Mail(ctx, t, indexEvs, cleoRepoId, cleoStored, false)
		refuseUserEnc4Mail(ctx, t, indexEvs, benRepoId, benStored, false)

		// The absent evidence and mailbox-seat coordinator is represented by
		// one fixture provider whose response Cleo checks before signing.
		stopProvider := verifyUserEnc4Fixture(ctx, t, team, cleoLaptop, indexer)
		defer stopProvider()
		shared, err := team.FileStatement(ctx, cleoLaptop, bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{
			RepoId: cleoRepoId.Bytes(), Subject: indexerId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Cleo shares her one mailbox with the verified fixture identity: %v", err)
		}
		phoneConfig := phone.app.Core().ConfigFollower().Client()
		state, err := phoneConfig.WaitFor(ctx, shared.GetVersion())
		if err != nil {
			t.Fatal(err)
		}
		cleosShares := state.Repo(cleoRepoId).GetShares()
		benShares := state.Repo(benRepoId).GetShares()
		if len(cleosShares) != 1 || cleosShares[0].GetAt() != shared.GetVersion() ||
			!bytes.Equal(cleosShares[0].GetSubject(), indexerId.Bytes()) ||
			!bytes.Equal(cleosShares[0].GetSigner(), cleoLaptop.Sidecar().Identity().SidecarId.Bytes()) || len(benShares) != 0 {
			t.Fatal("Cleo's phone did not verify a share of her mailbox alone signed by her own laptop")
		}
		checkUserEnc4Scopes(ctx, t, world, team, indexer, cleoRepoId, benRepoId, true)
		// The shipped remote-search predicate still requires an owner's device.
		services := sidecar.ConfigIndexerServicesOpener(userEnc4ConfigKeys(ctx, cleoLaptop))
		phoneId := phone.app.Core().Identity().SidecarId
		if candidates := state.SearchIndexersFor(phoneId, cleoRepoId, services); len(candidates) != 0 {
			t.Fatal("the present owner-device search policy unexpectedly routes Cleo's query to a tagged device")
		}
		content := readUserEnc4IndexerArchive(ctx, t, indexer, indexEvs, cleoRepoId, cleoStored, archivePush)
		defer clear(content)
		verifyUserEnc4ReadReceipt(ctx, t, cleoLaptop, cleoEvs.Repo(cleoRepoId), indexerId, shared.GetVersion())
		docs, extracted := sidecar.TestHookIndexExtract(true, []byte(cleoStored.Path), content)
		if !extracted || len(docs) != 1 || docs[0].Skipped || docs[0].Subject != cleoSubject || !bytes.Contains(docs[0].Fields[4], []byte(cleoBody)) {
			t.Fatal("the indexer's native mail extractor did not read the retained message Cleo shared")
		}
		if key := indexer.Sidecar().GkmHeldKey(cleoRepoId, archivePush.GetGeneration()); !userEnc4MailKeyMatches(key, archivePush) {
			t.Fatal("the authorized indexer did not hold the retained message's verified key")
		}
		refuseUserEnc4Mail(ctx, t, indexEvs, benRepoId, benStored, false)
		readUserEnc4Phone(ctx, t, phone.app, cleoEntry, cleoSubject, cleoBody)
		t.Log("Cleo verified the tagged indexer's signed read receipt before it extracted her retained mail. The indexer could not read Ben's mailbox.")

		before, err := cleoLaptop.Gkm.CurrentRepoKey(ctx, cleoRepoId)
		if err != nil || before == nil {
			t.Fatalf("read Cleo's key before withdrawing the share: %v", err)
		}
		withdrawn, err := team.FileStatement(ctx, cleoLaptop, bridge.SignedType_SIGNED_REPO_REVOKE, &protocol.RepoRevoke{
			RepoId: cleoRepoId.Bytes(), Subject: indexerId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Cleo withdraws her mailbox share: %v", err)
		}
		checkUserEnc4Scopes(ctx, t, world, team, indexer, cleoRepoId, benRepoId, false)
		// The standard writer operation completes the removal rotation before
		// the receiver needs its covering drop key for the next delivery.
		after, err := cleoLaptop.Gkm.EnsureWritable(ctx, cleoRepoId)
		if err != nil || after == nil || after.Generation() <= before.Generation() || after.GroupId() != before.GroupId() ||
			bytes.Equal(after.Commitment(), before.Commitment()) || after.Cause() != sidecar.GkmCauseRemove ||
			after.Auth().GetVersion() < withdrawn.GetVersion() {
			t.Fatalf("Cleo's mailbox did not rotate after withdrawing the share: %v", err)
		}
		drop, err := owner.Gkm.DropKey(ctx, cleoRepoId)
		if err != nil || drop == nil || drop.GroupId != after.GroupId() || drop.Generation != after.Generation() ||
			!bytes.Equal(drop.Commitment, after.Commitment()) {
			t.Fatalf("the SMTP receiver could not verify Cleo's covering drop key: %v", err)
		}
		userEncRestartVaults(t, world, qualification)
		const nextSubject = "Cleo's later private booking"
		const nextBody = "The rehearsal moved after Cleo withdrew the share."
		later := deliver(cleoLaptop, cleoMail, cleoAddress, "cleo-after-revoke", nextSubject, nextBody)
		readUserEnc4Phone(ctx, t, phone.app, later, nextSubject, nextBody)
		phoneEvs := phone.app.Core().EvsClient()
		nextStored := requireUserEnc4StoredMail(ctx, t, phoneEvs, cleoRepoId, later, nextBody)
		nextPush := requireUserEnc4MailPush(ctx, t, phoneEvs, cleoRepoId, nextStored)
		if nextStored.PushId == cleoStored.PushId || nextPush.GetGeneration() <= archivePush.GetGeneration() ||
			nextPush.GetAuth().GetVersion() < withdrawn.GetVersion() || !userEnc4MailKeyMatches(after, nextPush) ||
			!userEnc4MailKeyMatches(phone.app.Core().GkmHeldKey(cleoRepoId, nextPush.GetGeneration()), nextPush) {
			t.Fatal("Cleo's phone did not verify the later message under the exact mailbox generation created after withdrawal")
		}
		refuseUserEnc4Mail(ctx, t, indexEvs, cleoRepoId, nextStored, true)
		if key := indexer.Sidecar().GkmHeldKey(cleoRepoId, nextPush.GetGeneration()); userEnc4MailKeyMatches(key, nextPush) {
			t.Fatal("the withdrawn indexer holds the later message's generation key")
		}

		// each letter stands once in its own inbox, whose device showed it
		letters := []struct {
			device, subject, body string
		}{
			{device: "Cleo's phone", subject: cleoSubject, body: cleoBody}, {device: "Cleo's phone", subject: nextSubject, body: nextBody},
			{device: "Ben's laptop", subject: benSubject, body: benBody},
		}
		for _, letter := range letters {
			userEncShowed(closing, letter.device, letter.subject, letter.subject+"\n"+letter.body, map[string]string{"subject": letter.subject, "letter": letter.body})
			closing.Effects().Did("letter", letter.subject)
		}
		closing.Effects().Read("letter", func(ctx context.Context) ([]string, error) {
			held := []string{}
			for _, client := range []*sidecar.MailClient{cleoMail, benMail} {
				page, err := client.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 10})
				if err != nil {
					return nil, err
				}
				if page.Next != nil || page.Unreadable != 0 {
					return nil, fmt.Errorf("an inbox holds more than the case sent, or %d it cannot read", page.Unreadable)
				}
				for _, entry := range page.Entries {
					held = append(held, entry.Entry.GetSubject())
				}
			}
			return held, nil
		})
		closing.leaveOut(userEncLetterMoney, sidecartest.CaseCheckMoney)
		closing.leaveOut("the case reads each designation, share and withdrawal in the log as it is signed", sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		qualification.Complete()
		t.Log("Cleo's phone opened a message sealed to the exact new mailbox generation; the withdrawn indexer had neither that key nor read scope")
	})
}

// Opens each sealed designation with the reader's real config generation.
func userEnc4ConfigKeys(ctx context.Context, device *sidecart3.T3Device) func(uint64) *sidecar.EvsRepoKey {
	repoId, err := sidecar.IdFromBytes(device.Follower().VerifiedState().Genesis().GetConfigRepoId())
	if err != nil {
		return nil
	}
	return func(generation uint64) *sidecar.EvsRepoKey {
		key, _ := device.Gkm.RepoKey(ctx, repoId, generation)
		return key
	}
}

// Runs the stock MailClient with an explicit fixture approval for its own alias.
func openUserEnc4Mailbox(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device, name string,
	settings *WorldMailSettings) (*sidecar.MailClient, *sidecar.MailAddressLookup) {
	t.Helper()
	if _, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate); err != nil {
		t.Fatal(err)
	}
	client, err := world.StartMail(ctx, laptop, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, laptop, client, settings); err != nil {
		t.Fatal(err)
	}
	alias, err := client.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
	mailboxId, known := worldMemberMailboxId(laptop)
	if err != nil || alias == nil || !alias.Known || !known || alias.MailboxRepoId != mailboxId ||
		alias.CreatorSidecarId != laptop.Sidecar().Identity().SidecarId {
		t.Fatalf("create %s's personal alias: %v", name, err)
	}
	return client, alias
}

// The network receiver must observe both member aliases before the first delivery.
func awaitUserEnc4ReceiverAliases(ctx context.Context, t testing.TB, receiver *sidecar.MailClient, cleo, ben *sidecar.MailAddressLookup) {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	userRecoveryWait(step, t, "the receiver's verified Cleo and Ben aliases", func() (bool, error) {
		rows, err := receiver.Aliases(step)
		if err != nil {
			return false, err
		}
		hasAlias := func(alias *sidecar.MailAddressLookup) bool {
			return slices.ContainsFunc(rows, func(row *sidecar.MailAddressLookup) bool {
				return row != nil && row.Known && row.Kind == protocol.MailAddressKind_MAIL_ADDRESS_ID && row.Address == alias.Address &&
					row.CreatorSidecarId == alias.CreatorSidecarId && row.MailboxRepoId == alias.MailboxRepoId
			})
		}
		return hasAlias(cleo) && hasAlias(ben), nil
	})
}

// Uses Ana's actual Admin key to file the network-scoped IndexerSet through
// the hosted sequencer. A tagged subject cannot sign this designation itself.
func designateUserEnc4Indexer(ctx context.Context, t testing.TB, world *World, team *WorldTeam, admin *sidecart3.T3Device, indexerId sidecar.Id) *bridge.AuthPin {
	t.Helper()
	if err := admin.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if len(admin.Follower().VerifiedState().Indexers()) != 0 {
		t.Fatal("the fixture already has a network indexer")
	}
	return designateUserMailIndexer(ctx, t, world, team, admin, indexerId)
}

// Files admin's network-scoped IndexerSet of indexerId for mail and search, beside any the team has.
func designateUserMailIndexer(ctx context.Context, t testing.TB, world *World, team *WorldTeam, admin *sidecart3.T3Device, indexerId sidecar.Id) *bridge.AuthPin {
	t.Helper()
	follower := admin.Follower()
	key, err := follower.CurrentConfigKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	header := &bridge.StatementHeader{
		NetworkId: sidecar.Id(team.NetworkId).Bytes(), At: follower.Client().Pin(), Nonce: nonce, NotAfterMs: time.Now().Add(time.Minute).UnixMilli(),
	}
	kind := bridge.SignedType_SIGNED_INDEXER_SET
	sealed, err := sidecar.SealConfigBody(key, sidecar.NewConfigSealContext(kind, header), &protocol.IndexerServices{
		Services: []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.IndexerSet{
		Header: header, SidecarId: indexerId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, SealedServices: sealed,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := admin.Sidecar().Sign(bridge.SignedPurposeAuthority, kind, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	statement, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/config/delta", admin.Bearer(), &controller.NetworkConfigDeltaArgs{Signed: statement})
	var pin controller.NetworkConfigPinResult
	if err != nil || status != http.StatusOK || json.Unmarshal(answer, &pin) != nil || pin.N == 0 {
		t.Fatalf("Ana's signed indexer designation returned HTTP %d: %v", status, err)
	}
	if err := team.Sync(ctx, pin.N); err != nil {
		t.Fatal(err)
	}
	return &bridge.AuthPin{Version: pin.N, Chain: pin.Chain}
}

// Checks the EVS scopes the issuer grants the indexer, with the config repo as a positive control even where both
// mailbox reads are refused. A tag:mail device puts mail into every mailbox (§8.5), and may read one only while its
// member shares it.
func checkUserEnc4Scopes(ctx context.Context, t testing.TB, world *World, team *WorldTeam, indexer *sidecart3.T3Device,
	cleoRepoId, benRepoId sidecar.Id, wantCleo bool) {
	t.Helper()
	state := indexer.Follower().VerifiedState()
	if err := world.T3().SyncGates(ctx, team.NetworkId, state.Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	configRead := controlPlaneRepoScope(configRepoId, "r")
	cleoRead, benRead := controlPlaneRepoScope(cleoRepoId, "r"), controlPlaneRepoScope(benRepoId, "r")
	cleoDeposit, benDeposit := controlPlaneRepoScope(cleoRepoId, "deposit"), controlPlaneRepoScope(benRepoId, "deposit")
	cleoWrite := controlPlaneRepoScope(cleoRepoId, "rw")
	granted, err := controlPlaneGrantedScopes(ctx, world, indexer, WorldBlockEvs, []string{configRead, cleoRead, benRead, cleoWrite, cleoDeposit, benDeposit})
	if err != nil || !granted[configRead] || granted[cleoRead] != wantCleo || granted[benRead] || granted[cleoWrite] ||
		!granted[cleoDeposit] || !granted[benDeposit] {
		t.Fatalf("the hosted exchange gave the tagged fixture, which may read Cleo's mailbox %t, the scopes %v: %v", wantCleo, granted, err)
	}
	cleoRights := worldEvsAccess(indexer, cleoRepoId).Rights
	benRights := worldEvsAccess(indexer, benRepoId).Rights
	if cleoRights.Has(sidecar.AclEvsRead) != wantCleo || !cleoRights.Has(sidecar.AclEvsDeposit) ||
		cleoRights.Has(sidecar.AclEvsWrite) || benRights.Has(sidecar.AclEvsRead) || !benRights.Has(sidecar.AclEvsDeposit) {
		t.Fatalf("the tag's verified ACL gives it %v on Cleo's mailbox, which it may read %t, and %v on Ben's", cleoRights, wantCleo, benRights)
	}
}

const userEnc4MailMaxByteCount = 64 << 10

// The owner's verified read binds the fixture body to one stored version.
func requireUserEnc4StoredMail(ctx context.Context, t testing.TB, client *sidecar.EvsClient, repoId sidecar.Id,
	received *WorldMailMessage, body string) *sidecar.EvsFileInfo {
	t.Helper()
	if client == nil {
		t.Fatal("the member's EVS component did not start")
	}
	id, err := sidecar.IdFromBytes(received.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(received.Entry.Entry.GetTime()), id)
	var content bytes.Buffer
	file, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{
		Path: path, Fresh: true, MaxByteCount: userEnc4MailMaxByteCount,
	}, &content)
	if err != nil || file == nil || file.RefId == (sidecar.Id{}) || file.PushId == (sidecar.Id{}) ||
		file.Path != path || file.Version == 0 || file.CommitVersion == 0 || !bytes.Contains(content.Bytes(), []byte(body)) {
		t.Fatalf("the member could not verify the exact stored mail: %v", err)
	}
	return file
}

// The signed push for the file's commit supplies the cipher generation.
func requireUserEnc4MailPush(ctx context.Context, t testing.TB, client *sidecar.EvsClient, repoId sidecar.Id, file *sidecar.EvsFileInfo) *protocol.EvsPush {
	t.Helper()
	walked, err := client.Verifier().Walk(ctx, repoId, file.RefId, 0, sidecar.EvsChainStart(repoId, file.RefId), file.CommitVersion)
	if err != nil || len(walked) == 0 {
		t.Fatalf("the member could not verify the stored mail's signed commit: %v", err)
	}
	commit := walked[len(walked)-1]
	push := commit.Statement.Push
	if commit.Version != file.CommitVersion || !bytes.Equal(push.GetPushId(), file.PushId.Bytes()) || push.GetGeneration() == 0 {
		t.Fatal("the signed mail push differs from the member's verified file")
	}
	return push
}

func userEnc4MailKeyMatches(key *sidecar.EvsRepoKey, push *protocol.EvsPush) bool {
	return key != nil && key.Generation() == push.GetGeneration() && bytes.Equal(key.GroupId().Bytes(), push.GetGroupId()) &&
		bytes.Equal(key.Commitment(), push.GetGenerationCommitment())
}

func userEnc4ExactMailRead(file *sidecar.EvsFileInfo) *sidecar.EvsReadArgs {
	return &sidecar.EvsReadArgs{
		RefId: &file.RefId, Path: file.Path, Version: file.Version, Fresh: true, MaxByteCount: userEnc4MailMaxByteCount,
	}
}

// Uses the tagged device's real receipt writer with its existing EVS client.
func readUserEnc4IndexerArchive(ctx context.Context, t testing.TB, indexer *sidecart3.T3Device, evs *sidecar.EvsClient,
	repoId sidecar.Id, file *sidecar.EvsFileInfo, push *protocol.EvsPush) []byte {
	t.Helper()
	keyStep, cancelKey := context.WithTimeout(ctx, 30*time.Second)
	defer cancelKey()
	userRecoveryWait(keyStep, t, "GKM grants the tagged device Cleo's exact archive key", func() (bool, error) {
		key, err := indexer.Gkm.RepoKey(keyStep, repoId, push.GetGeneration())
		if err != nil {
			return false, errors.New(userEnc4ArchiveFailure(err))
		}
		if !userEnc4MailKeyMatches(key, push) {
			return false, errors.New("the reader key disagrees with the archived mail's signed generation")
		}
		return true, nil
	})
	var content bytes.Buffer
	repo := evs.Repo(repoId)
	args := userEnc4ExactMailRead(file)
	read := func() (*sidecar.EvsFileInfo, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		step = sidecar.WithEvsReadContext(step, &sidecar.EvsReadContext{Purpose: sidecar.RecordReadPurposeSearch, NoSession: true})
		return repo.ReadHead(step, args, &content)
	}
	info, err := read()
	if info != nil || content.Len() != 0 || !errors.Is(err, sidecar.ErrEvsReceiptGate) {
		t.Fatalf("the unbound read did not stop at the receipt gate (%s)", userEnc4ArchiveFailure(err))
	}
	record, err := indexer.Sidecar().Record()
	if err != nil {
		t.Fatalf("open the tagged device's receipt writer (%T)", err)
	}
	if err := record.BindMemberReplica(indexer.Follower().Client(), evs); err != nil {
		t.Fatalf("bind the tagged device's receipt writer to its verified config and EVS (%T)", err)
	}
	info, err = read()
	if err != nil || info == nil || info.RefId != file.RefId || info.Version != file.Version || info.CommitVersion != file.CommitVersion ||
		info.PushId != file.PushId || content.Len() == 0 {
		t.Fatalf("the receipted read did not return Cleo's exact stored file (%s)", userEnc4ArchiveFailure(err))
	}
	return content.Bytes()
}

// Identifies the first failed boundary without including any file or key data.
func userEnc4ArchiveFailure(err error) string {
	if code, ok := sidecar.RecordStreamRefusalCode(err); ok {
		return "record stream refusal " + code.String()
	}
	if refusal, ok := sidecar.EvsErrorOf(err); ok {
		return fmt.Sprintf("EVS response %d %s", refusal.Status, refusal.Code)
	}
	var exchange *sidecar.SidecarApiError
	if errors.As(err, &exchange) {
		return fmt.Sprintf("API response %d %s", exchange.Status, exchange.Code)
	}
	switch {
	case err == nil:
		return "read succeeded"
	case errors.Is(err, sidecar.ErrRecordReceiptNotDepositor):
		return "missing read-receipt authority"
	case errors.Is(err, sidecar.ErrRecordReceiptRefused):
		return "read-receipt deposit failed"
	case errors.Is(err, sidecar.ErrEvsReceiptGate):
		return "EVS receipt gate"
	case errors.Is(err, sidecar.ErrGkmKeyMissing):
		return "missing GKM key"
	case errors.Is(err, sidecar.ErrEvsPathAbsent):
		return "EVS path absent"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	default:
		return fmt.Sprintf("read error %T", err)
	}
}

// Cleo opens the receipt from the real, tagged author's deposit ref and
// verifies its signed identity, mailbox, authorization position and purpose.
func verifyUserEnc4ReadReceipt(ctx context.Context, t testing.TB, cleo *sidecart3.T3Device, repo *sidecar.EvsRepo,
	indexerId sidecar.Id, grantedAt uint64) {
	t.Helper()
	indexerKey := cleo.Follower().VerifiedState().IdentityKey(indexerId)
	var receipts int
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := repo.ReadDeposits(step, indexerId, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		if deposit.SignerSidecarId != indexerId || deposit.AuthPin.GetVersion() < grantedAt {
			return errors.New("unexpected signer or authorization pin in the receipt deposit")
		}
		maxBytes := sidecar.DefaultSidecarSettings().Record.DepositByteCount
		if deposit.Size == 0 || deposit.Size > uint64(maxBytes) {
			return errors.New("invalid read-receipt deposit size")
		}
		encoded, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
		defer clear(encoded)
		if err != nil || uint64(len(encoded)) != deposit.Size {
			return errors.New("read-receipt deposit body was incomplete")
		}
		entries, err := sidecar.RecordDepositBatchParse(sidecar.BlobOf(encoded), maxBytes)
		if err != nil || len(entries) != 1 {
			return errors.New("the receipt deposit did not carry exactly one record")
		}
		entry := entries[0]
		defer clear(entry.Key)
		defer clear(entry.Salt)
		signed := &bridge.Signed{}
		if proto.Unmarshal(entry.Signed, signed) != nil || !bytes.Equal(signed.GetSignerId(), indexerId.Bytes()) ||
			bridge.VerifySigned(signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER, bridge.SignedKeyAlgDouble, indexerKey) != nil {
			return errors.New("the read receipt's signed record was not authentic")
		}
		header, err := sidecar.ParseStoredRecordHeader(signed.GetBody())
		if err != nil || !bytes.Equal(header.Header.GetWriterSidecarId(), indexerId.Bytes()) ||
			!bytes.Equal(header.Header.GetLogId(), repo.RepoId().Bytes()) || header.Header.GetPolicyVersion() < grantedAt ||
			header.Header.GetPolicyVersion() > deposit.AuthPin.GetVersion() || header.Header.GetKind() != uint32(sidecar.RecordKindRead) ||
			header.Header.GetSource() != uint32(sidecar.RecordSourceObserved) {
			return errors.New("the receipt did not describe an observed read under Cleo's signed mailbox share")
		}
		sealed, err := sidecar.RecordStreamBytes(entry.SealedBody)
		if err != nil {
			return errors.New("the signed receipt's sealed body was unavailable")
		}
		opened, err := sidecar.RecordOpen(header, sealed, entry.Key, entry.Salt)
		defer clear(opened)
		read := &protocol.ReadBody{}
		if err != nil || proto.Unmarshal(opened, read) != nil || sidecar.RecordBodyValidate(sidecar.RecordKindRead, read) != nil ||
			read.GetPurpose() != uint32(sidecar.RecordReadPurposeSearch) || len(read.GetObjectIds()) == 0 {
			return errors.New("the verified read receipt did not name the indexer's search objects")
		}
		receipts++
		return nil
	})
	if err != nil || receipts != 1 {
		t.Fatalf("Cleo could not verify exactly one receipt from the tagged device (%s, count %d)", userEnc4ArchiveFailure(err), receipts)
	}
}

func userEnc4ScopeRefused(err error) bool {
	var exchange *sidecar.SidecarApiError
	if errors.As(err, &exchange) && exchange.Route == "POST /oauth/token" && exchange.Status == http.StatusBadRequest && exchange.Code == "invalid_scope" {
		return true
	}
	refusal, ok := sidecar.EvsErrorOf(err)
	return ok && refusal.Status == http.StatusForbidden && refusal.Code == protocol.EvsRefusalCode_EVS_REFUSAL_SCOPE
}

// Scope refusal denies the exact file the member already opened. A read
// blocked on its new key still has to show the remote refusal on that ref.
func refuseUserEnc4Mail(ctx context.Context, t testing.TB, indexer *sidecar.EvsClient, repoId sidecar.Id, file *sidecar.EvsFileInfo, rotated bool) {
	t.Helper()
	var content bytes.Buffer
	step, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	info, err := indexer.Repo(repoId).ReadHead(step, userEnc4ExactMailRead(file), &content)
	if info != nil || content.Len() != 0 || step.Err() != nil {
		t.Fatalf("the tagged read yielded data or failed to settle: %v", err)
	}
	if userEnc4ScopeRefused(err) {
		return
	}
	if !rotated || !errors.Is(err, sidecar.ErrGkmKeyMissing) {
		t.Fatalf("the tagged mailbox read did not return a typed scope refusal: %v", err)
	}
	statements, err := indexer.Verifier().Walk(step, repoId, file.RefId, 0, sidecar.EvsChainStart(repoId, file.RefId), file.CommitVersion)
	if step.Err() != nil || len(statements) != 0 || !userEnc4ScopeRefused(err) {
		t.Fatalf("the live EVS log did not refuse the rotated mailbox read scope: %v", err)
	}
}

// The same Cleo SDK app uses its own enrolled member client to open the exact
// received message. This paired SDK leaves the actual read on the core API.
func readUserEnc4Phone(ctx context.Context, t testing.TB, app *sdk.Sidecar, received *WorldMailMessage, subject, body string) {
	t.Helper()
	args := userDayPrivacyMailRead(t, received)
	userRecoveryWait(ctx, t, "Cleo's independent phone mailbox read", func() (bool, error) {
		if app.GetMail() == nil {
			return false, nil
		}
		client, err := app.Core().Mail()
		if err != nil {
			return false, err
		}
		read, err := client.Read(ctx, args)
		return err == nil && read != nil && read.RepoId == received.Read.RepoId && read.Entry.GetSubject() == subject &&
			strings.TrimSpace(read.Text) == body && read.Trust == sidecar.MailTrustUntrusted, err
	})
}

// An opaque, signed description from the local fake provider. This schema is
// private to the case and carries no real hardware evidence or credentials.
type userEnc4FixtureEvidence struct {
	NetworkId sidecar.Id `json:"network_id"`
	SidecarId sidecar.Id `json:"sidecar_id"`
	PublicKey []byte     `json:"public_key"`
	Nonce     []byte     `json:"nonce"`
	Role      string     `json:"role"`
	Provider  string     `json:"provider"`
}

// The private provider answers Cleo's fresh challenge for the one running
// fixture identity. Cleo compares it to the admission her device verified.
func verifyUserEnc4Fixture(ctx context.Context, t testing.TB, team *WorldTeam, cleo, indexer *sidecart3.T3Device) func() {
	t.Helper()
	const shape, image, vmId, scheme = "fixture-cpu", "fixture-indexer", "fixture-vm", "enc4-fixture-evidence-v1"
	identity := indexer.Sidecar().Identity()
	publicKey, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(signingKey)
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(&userEnc4FixtureEvidence{
		NetworkId: sidecar.Id(team.NetworkId), SidecarId: identity.SidecarId, PublicKey: identity.IdentityPublicKey,
		Nonce: nonce, Role: "indexer", Provider: string(computeservice.ComputeProviderIdReference),
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence := &computeservice.ComputeEvidence{Scheme: scheme, Document: append(ed25519.Sign(signingKey, document), document...)}
	fixture := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
		Clock: sidecar.RealClock{}, Scripts: []computetest.FakeEnclaveVmScript{{
			Match: computetest.FakeEnclaveVmMatch{Incarnation: 1, ShapeId: shape, ImageVersion: image},
			Vm:    &computeservice.ComputeVm{VmId: vmId, State: computeservice.ComputeVmCreating},
			Steps: []computetest.FakeEnclaveVmStep{
				{Operation: computetest.FakeEnclaveStatus, Vm: &computeservice.ComputeVm{VmId: vmId, State: computeservice.ComputeVmRunning}},
				{Operation: computetest.FakeEnclaveEvidence, Nonce: nonce, Evidence: evidence},
				{Operation: computetest.FakeEnclaveDelete},
			},
		}},
	})
	provider := computeservice.NewReferenceProvider(fixture)
	created, err := provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: sidecar.NewId(), Incarnation: 1, ShapeId: shape, ImageVersion: image})
	if err != nil || created == nil || created.VmId != vmId {
		t.Fatal("start the private indexer provider fixture")
	}
	report, err := provider.VmStatus(ctx, vmId)
	if err != nil || report == nil || report.State != computeservice.ComputeVmRunning {
		t.Fatal("the private provider did not report the one fixture VM running")
	}
	checked, err := provider.VmEvidence(ctx, vmId, nonce)
	if err != nil || checked == nil || checked.Scheme != scheme || len(checked.Document) <= ed25519.SignatureSize {
		t.Fatal("Cleo's fixture challenge received no evidence")
	}
	signature, claimsBytes := checked.Document[:ed25519.SignatureSize], checked.Document[ed25519.SignatureSize:]
	claims := &userEnc4FixtureEvidence{}
	standing := cleo.Follower().VerifiedState().Sidecar(identity.SidecarId)
	if !ed25519.Verify(publicKey, claimsBytes, signature) || json.Unmarshal(claimsBytes, claims) != nil || standing == nil ||
		!worldAdmissionKeyEqual(standing.IdentityKey, claims.PublicKey) || !bytes.Equal(claims.Nonce, nonce) ||
		claims.SidecarId != identity.SidecarId || claims.NetworkId != sidecar.Id(team.NetworkId) || claims.Role != "indexer" ||
		claims.Provider != string(computeservice.ComputeProviderIdReference) {
		t.Fatal("Cleo's challenge evidence does not bind the approved tag, role and admitted identity")
	}
	return func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.DeleteVm(closeCtx, vmId); err != nil || len(fixture.Calls()) != 4 {
			t.Errorf("the private fixture did not finish its one create, status, evidence and delete: %v", err)
		}
	}
}
