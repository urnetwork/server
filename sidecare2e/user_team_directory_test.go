//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercises a private team's signed directory, app approvals and named sockets.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	team6RepoName = "Harbor rehearsal notebook"
	team6Task     = "glasswing rehearsal"
	team6Path     = "rehearsal/checklist.txt"
	team6Body     = "Glasswing rehearsal checklist: test the timer and bring the spare cable.\n"
	team6Socket   = "rehearsal/notes"
	// why Ben asks to read
	team6Reason = "Review the rehearsal checklist."
	// the effect the close holds to one decision for each request
	team6DecisionEffect = "access decision"
)

// Ana's signed run is discoverable without exposing the private repo name or
// claiming access. A consented admin phone decides Ben's own access request.
func TestE2eUserTeam6(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := userTeam6HostedQualificationFor(t)
	closing := newCaseClose(t, "TEAM-6", nil)
	closing.leaveOut("the case asks for and grants access, and moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each request, decision and grant where it is signed", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
		})
		defer world.Close()
		defer space.Close()
		capture := world.T3().Net().Capture()
		const nameKind = "a private repo's name"
		closing.settings.Privacy.UnshownKindReasons[nameKind] = "Ana announces the repo as private, and only the harness reads the name she announces later, to see it go when she takes it back"
		for kind, text := range map[string]string{nameKind: team6RepoName, "a private file": team6Body, "a request's reason": team6Reason} {
			closing.Plant(capture, kind, text)
		}

		settings := DefaultWorldTeamSettings()
		settings.Name = "harbor-rehearsal"
		settings.OwnerDeviceCount = 1
		settings.MemberDeviceSettings = turnOnUserTeamDirectory
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		settings.SidecarLimits[sidecar.DirectoryLimitRequestsPending] = 20
		settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerDay] = 50
		settings.SidecarLimits[sidecar.DirectoryLimitRequestsPerRun] = 5
		settings.SidecarLimits[sidecar.DirectoryLimitTargetPending] = 100
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("create the team and its directory: %v", err)
		}
		owner := team.Owner.Devices()[0]
		anaMember, ana := joinUserTeam6Member(ctx, t, world, team, "ana")
		benMember, ben := joinUserTeam6Member(ctx, t, world, team, "ben")

		adminPhone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), openUserTeam6App, sdk.SidecarComponentEvs)
		defer adminPhone.close(t)
		userFindAdmitPhone(ctx, t, owner, adminPhone.app)
		benPhone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), openUserTeam6App, sdk.SidecarComponentEvs)
		defer benPhone.close(t)
		userFindAdmitPhone(ctx, t, ben, benPhone.app)

		// The owner creates an ordinary general repo and makes Ana and the
		// phone its admins. Membership alone gives Ben no file permission.
		repo, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the rehearsal repo: %v", err)
		}
		repoId := repo.RepoId()
		anaId := ana.Sidecar().Identity().SidecarId
		benCore := benPhone.app.Core()
		adminId := adminPhone.app.Core().Identity().SidecarId
		for _, id := range []sidecar.Id{anaId, adminId} {
			if _, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
				RepoId: repoId.Bytes(), SidecarId: id.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
			}); err != nil {
				t.Fatalf("add an authorized repo admin: %v", err)
			}
		}
		if _, err := worldKeysAwaitGeneration(ctx, ana, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ana's repo keys did not become available: %v", err)
		}
		anaEvs, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "Ana's format-2 admission", func(context.Context) (bool, error) {
			return anaEvs.Format2Admitted(), nil
		})
		if err := ana.Sidecar().BindSearchWrites(anaEvs); err != nil {
			t.Fatalf("install Ana's signed EVS index writer: %v", err)
		}
		if _, err := anaEvs.Repo(repoId).IndexSettings(ctx, &sidecar.EvsIndexSettingsArgs{Action: sidecar.EvsIndexOn}); err != nil {
			t.Fatalf("turn on indexing for Ana's synthetic repo: %v", err)
		}
		// Keep the searchable file body inside the live, encrypted repo.
		written, err := anaEvs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
			Path: team6Path, Content: strings.NewReader(team6Body), Size: int64(len(team6Body)),
		})
		if err != nil || written == nil || written.PathVersion == 0 {
			t.Fatalf("write Ana's rehearsal file: %v", err)
		}

		anaRecord, anaDirectory := userDayTeamRecord(ctx, t, ana)
		benRecord, benDirectory := userDayTeamRecord(ctx, t, ben)
		benPhoneDirectory, benConfig := openUserTeam6Phone(ctx, t, benPhone.app)
		benSdkDirectory := benPhone.app.GetDirectory()
		benId := ben.Sidecar().Identity().SidecarId
		benPhoneId := benCore.Identity().SidecarId
		for _, reader := range []struct {
			config *sidecar.ConfigClient
			id     sidecar.Id
		}{
			{config: ben.Follower().Client(), id: benId},
			{config: benConfig, id: benPhoneId},
		} {
			checkUserTeam6Rights(t, reader.config, reader.id, repoId, false)
		}
		if benSdkDirectory == nil || benSdkDirectory.GetRepoId() == nil || benSdkDirectory.GetRepoId().String() != team.DirectoryId().String() {
			t.Fatal("Ben's SDK does not see the team's directory repo")
		}

		if _, err := anaDirectory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{
			RepoId: repoId, DisplayName: team6RepoName, Private: true, Confirmed: true,
		}); err != nil {
			t.Fatalf("publish the private repo marker: %v", err)
		}
		if err := anaRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := anaDirectory.Sync(ctx); err != nil {
			t.Fatalf("verify the published private marker on Ana's device: %v", err)
		}
		marker, ok := anaDirectory.RepoItem(repoId)
		if !ok || marker == nil || marker.Display != sidecar.DirectoryItemPrivate || marker.SignerSidecarId != anaId {
			t.Fatal("Ana's device did not verify its signed private repo marker before starting the run")
		}
		agent := newUserDayTeamAgent(ctx, t, ana, anaDirectory, repoId, "rehearsal-builder")
		// Prompt-mode directory runs publish on their first claim. Persist
		// Ana's underlying run first so the signing-time taint check can read it.
		runs, err := ana.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.Create(ctx, &sidecar.RunFile{
			RunId: agent.runId, Harness: "codex", SessionIds: []string{"rehearsal-session"},
		}); err != nil {
			t.Fatalf("persist Ana's rehearsal run before its first claim: %v", err)
		}
		if ana.Sidecar().RunTainted(agent.runId) {
			t.Fatal("Ana's persisted run is tainted before any claim")
		}
		claim := claimUserDayTeamRun(ctx, t, ana, anaRecord, agent, team6Task)
		announcementId := *claim.AnnouncementId
		initial := awaitUserTeam6InitialRunPublication(ctx, t, anaEvs, ben.Follower().Client(), team.DirectoryId(), anaId, agent.runId, claim)
		item := readUserDayTeamRun(ctx, t, benDirectory, announcementId, anaId, claim.Version, sidecar.DirectoryItemActive)
		initial.requireReadback(t, benDirectory, item)
		if item.Tainted || item.MemberId == nil || *item.MemberId != anaMember.MemberId {
			t.Fatalf("Ben's verified claim has unexpected publisher standing: member=%v, tainted=%t", item.MemberId, item.Tainted)
		}
		where := item.Announcement.GetWhere()
		if !where.GetPrivate() || !bytes.Equal(where.GetRepoId(), repoId.Bytes()) ||
			!bytes.Equal(item.Announcement.GetWhat().GetRunId(), agent.runId.Bytes()) ||
			where.GetBranch() != "" || where.GetProject() != "" || item.PushPin == nil {
			t.Fatal("the verified run did not reduce its private location to the repo ID")
		}
		marker, ok = benDirectory.RepoItem(repoId)
		if !ok || marker == nil || marker.Display != sidecar.DirectoryItemPrivate ||
			marker.Announcement.GetWhat().GetTitle() != "" {
			t.Fatal("Ben did not see the signed unnamed private repo marker")
		}
		phoneRun := readUserTeam6SdkRun(ctx, t, benSdkDirectory, benConfig, item)
		sdkRepoId := phoneRun.RepoId
		t.Log("Ben's phone independently verified Ana's signed run in SDK List and Get")
		if err := benRecord.Reader().Sync(ctx, team.DirectoryId()); err != nil {
			t.Fatalf("verify the directory's signed search policy on Ben's laptop: %v", err)
		}
		ben.Sidecar().BindMemberSearch(ctx, ben.EvsClient)
		ben.Sidecar().SetSearchConditions(true, true, false)
		ben.Sidecar().SetSearchForeground(true)
		searchCtx, cancelSearch := context.WithTimeout(ctx, 10*time.Second)
		err = ben.Sidecar().RunSearchBackgroundSync(searchCtx)
		cancelSearch()
		if err != nil {
			t.Fatalf("sync the signed directory index before the MCP search: %v", err)
		}
		runId := checkUserTeam6Mcp(ctx, t, ben, announcementId, repoId, team.DirectoryId(), agent)

		api := world.T3().Api()
		if ben.Sidecar().BindDirectoryRequests(&sidecar.DirectoryRequestsBinding{
			Limits: userTeam6Limits(api, ben.Bearer()), Land: benRecord.Flush,
		}) == nil {
			t.Fatal("Ben's harness device has no signed directory request client")
		}
		filed, err := benDirectory.Request(ctx, &sidecar.DirectoryRequestAsk{
			Target: &protocol.RequestTarget{RepoId: repoId.Bytes()}, Role: uint32(protocol.RepoGrantRole_REPO_GRANT_ROLE_READER),
			Reason: team6Reason, FiledBy: sidecar.DirectoryFiledByAgent, RunId: &runId,
		})
		if !errors.Is(err, sidecar.ErrDirectoryRequestUnendorsed) || filed != nil {
			t.Fatalf("Ben's unendorsed agent request did not stop at the endorsement gate: %v", err)
		}
		// A sleeping app needs the vendor path. Take its normal app shutdown
		// before publication, leaving the server lease and registration live.
		wake := startUserTeam6Wake(ctx, t, world, adminPhone, team.DirectoryId(), repoId)
		wake.sleep(ctx, t)
		before := len(wake.vendor.Submissions())
		request := requestUserTeam6Repo(ctx, t, benSdkDirectory, phoneRun, "reader", team6Reason)
		pending := readUserTeam6Request(ctx, t, benPhoneDirectory, request, sidecar.DirectoryRequestPending)
		if pending.RequesterSidecarId != benPhoneId || pending.RunId != nil || pending.Request.GetFiledBy() != uint32(sidecar.DirectoryFiledByPerson) ||
			!bytes.Equal(pending.Request.GetAnnouncementId(), phoneRun.AnnouncementId.Bytes()) ||
			!bytes.Equal(pending.Request.GetTarget().GetRepoId(), phoneRun.RepoId.Bytes()) || pending.NoticeVersion == 0 {
			t.Fatal("the signed request did not bind Ben's phone to the announcement it selected")
		}
		checkUserTeam6SdkRequest(t, benSdkDirectory, request, benMember.MemberId, "reader", "pending")
		notice := readUserTeam6Notice(ctx, t, anaEvs, team.DirectoryId(), pending, benPhoneId)
		wake.wait(ctx, t, team.DirectoryId(), notice, before)
		checkUserTeam6SleepingHint(ctx, t, wake)
		t.Log("the exact signed notice dispatched one APNs wake before the sleeping phone reconnected")

		wake.openWithApp(ctx, t, openUserTeam6App)
		adminCore := adminPhone.app.Core()
		if _, err := adminCore.ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("the reopened admin phone did not restore its verified authority: %v", err)
		}
		adminDirectory, adminConfig := openUserTeam6Phone(ctx, t, adminPhone.app)
		reopened := readUserTeam6Notice(ctx, t, adminCore.EvsClient(), team.DirectoryId(), pending, benPhoneId)
		if reopened.PushId != notice.PushId || reopened.RefId != notice.RefId || reopened.CommitVersion != notice.CommitVersion {
			t.Fatal("the reopened admin phone did not verify the same signed notice that caused its wake")
		}
		if err := adminDirectory.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		approvals := adminPhone.app.GetApprovals()
		offered := awaitUserRecordApprovalItem(ctx, t, approvals, request)
		if offered.Kind != sdk.SidecarApprovalKindAccessRequest || offered.AccessRequest == nil ||
			offered.AccessRequest.RepoId == nil || offered.AccessRequest.RepoId.String() != repoId.String() ||
			offered.AccessRequest.SubjectId == nil || offered.AccessRequest.SubjectId.String() != benMember.MemberId.String() ||
			!offered.AccessRequest.SubjectIsMember || offered.AccessRequest.Access != "reader" {
			t.Fatal("the phone did not display Ben's exact member-wide read request")
		}
		laptopLog := watchUserTeam6Grant(t, ben.Follower().Client())
		phoneLog := watchUserTeam6Grant(t, benConfig)
		shownRequest, err := json.Marshal(offered.AccessRequest)
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed("the admin's phone", "Ben's request", string(shownRequest))
		closing.Screens().Says("the admin's phone", "Ben's request", team6Reason, `"access":"reader"`)
		s12SdkResult(ctx, t, "approve Ben's private repo read on the phone", func(callback sdk.SidecarResultCallback) {
			approvals.Decide(offered.ApprovalId, sdk.SidecarDecisionApprove, callback)
		})
		published := awaitUserTeam6DecisionNotice(ctx, t, adminDirectory, pending, sidecar.DirectoryRequestApproved)
		readUserTeam6Notice(ctx, t, adminCore.EvsClient(), team.DirectoryId(), published, adminId)
		t.Log("The admin phone's SDK-approved decision settled in its signed directory notice")
		if err := benConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		decision := readUserTeam6Request(ctx, t, benPhoneDirectory, request, sidecar.DirectoryRequestApproved)
		checkUserTeam6NoticeDecision(t, pending, published, decision, adminId, sidecar.DirectoryOutcomeApproved)
		checkUserTeam6Grant(ctx, t, decision, adminId, repoId, benMember.MemberId, pending.Request.GetGrantExpiresMillis(), laptopLog, phoneLog)
		checkUserTeam6SdkRequest(t, benSdkDirectory, request, benMember.MemberId, "reader", "approved")
		checkUserTeam6Rights(t, ben.Follower().Client(), benId, repoId, true)
		checkUserTeam6Rights(t, benConfig, benPhoneId, repoId, true)

		if _, err := worldKeysAwaitGeneration(ctx, ben, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben's laptop did not receive its approved repo key: %v", err)
		}
		benEvs, err := ben.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		file, err := benEvs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: team6Path, Fresh: true}, &body)
		if err != nil || file == nil || file.RefId == (sidecar.Id{}) || file.HeadVersion < written.Version ||
			file.Version != written.PathVersion || file.CommitVersion != written.Version || file.SignerSidecarId != anaId || body.String() != team6Body {
			t.Fatalf("Ben's laptop did not read the signed rehearsal file at the verified head: %v", err)
		}
		userTeam1AwaitReadable(ctx, t, benCore.EvsClient().Repo(repoId), team6Path, written.PathVersion)
		phoneFile := userFindRead(ctx, t, benPhone.app.GetEvs(), sdkRepoId, team6Path, int64(written.PathVersion))
		if string(phoneFile.Data) != team6Body || phoneFile.SignerSidecarId == nil ||
			phoneFile.SignerSidecarId.String() != anaId.String() || phoneFile.Version != int64(written.PathVersion) ||
			phoneFile.CommitVersion != int64(written.Version) {
			t.Fatal("Ben's independently enrolled phone did not read Ana's signed file")
		}
		closing.Screens().Showed("ben's phone", "the rehearsal file", string(phoneFile.Data))
		closing.Screens().Says("ben's phone", "the rehearsal file", team6Body)
		checkUserTeam6Search(ctx, t, benPhone.app, repoId, sdkRepoId, file, phoneFile)
		t.Log("Both of Ben's devices verified the phone-approved reader grant, and SDK Find returned Ana's file")
		listener := openUserTeam6Worker(ctx, t, world, team, owner, ana, ben, anaRecord, anaDirectory, benDirectory)
		defer listener.Close()

		// A second, wider request is declined by the same authorized admin
		// with a note. The already granted reader rights remain the ceiling.
		const note = "Reading is enough for this rehearsal."
		const reason = "Add rehearsal comments."
		if err := benConfig.CatchUp(ctx); err != nil {
			t.Fatalf("follow the signed config before Ben's writer request: %v", err)
		}
		if err := benPhoneDirectory.Sync(ctx); err != nil {
			t.Fatalf("read Ben's directory before his writer request: %v", err)
		}
		cards, err := sidecar.NewDirectoryEvsCards(&sidecar.DirectoryEvsCardsArgs{Client: anaEvs})
		if err != nil {
			t.Fatal(err)
		}
		beforeRequest, err := cards.Refs(ctx, team.DirectoryId(), 0)
		if err != nil || beforeRequest == nil || beforeRequest.Sequence == 0 {
			t.Fatalf("read the directory ref sequence before Ben's writer request: %v", err)
		}
		cardPath := sidecar.DirectoryCardPath(anaId)
		beforeCards, err := anaEvs.Repo(team.DirectoryId()).History(ctx, &sidecar.EvsReadArgs{
			RefName: sidecar.DirectoryCardsRefName(), Path: cardPath, Fresh: true, NewestLife: true,
		})
		if err != nil || beforeCards == nil || beforeCards.RefId == (sidecar.Id{}) || beforeCards.Path != cardPath || len(beforeCards.Versions) == 0 {
			t.Fatalf("verify the cards ref through Ana's signed card history before Ben's writer request: %v", err)
		}
		latestCard := beforeCards.Versions[0]
		if latestCard.Removed || latestCard.Ignored || latestCard.SignerSidecarId != anaId || latestCard.PushId == (sidecar.Id{}) ||
			latestCard.CommitVersion == 0 || beforeCards.HeadVersion < latestCard.CommitVersion {
			t.Fatal("Ana's card history did not verify a live signed card at the pre-request cards ref head")
		}
		second := requestUserTeam6Repo(ctx, t, benSdkDirectory, phoneRun, "writer", reason)
		if second == request {
			t.Fatal("Ben's writer request reused his granted reader request ID")
		}
		publishedPending, noticeVersion := awaitUserTeam6WriterPublication(ctx, t, anaEvs, cards, beforeRequest, beforeCards,
			team.DirectoryId(), repoId, benPhoneId, second)
		if err := adminConfig.CatchUp(ctx); err != nil {
			t.Fatalf("follow the signed config on the admin phone before verifying Ben's writer request: %v", err)
		}
		if err := adminDirectory.Sync(ctx); err != nil {
			t.Fatalf("read the writer request on the admin phone: %v", err)
		}
		adminPending, err := adminDirectory.Requests().Get(ctx, second)
		if err != nil || adminPending == nil || !adminPending.Decidable || adminPending.State != sidecar.DirectoryRequestPending ||
			adminPending.NoticeVersion != noticeVersion || !proto.Equal(adminPending.Notice, publishedPending) {
			t.Fatalf("the admin phone did not verify the exact filed writer request as pending and decidable: %v", err)
		}
		t.Log("the admin phone verified Ben's signed pending writer request")
		secondPending := readUserTeam6Request(ctx, t, benPhoneDirectory, second, sidecar.DirectoryRequestPending)
		if secondPending.EntrySha256 != adminPending.EntrySha256 || !proto.Equal(secondPending.PushPin, adminPending.PushPin) ||
			secondPending.NoticeVersion != noticeVersion || !proto.Equal(secondPending.Notice, publishedPending) ||
			secondPending.RequesterSidecarId != benPhoneId || secondPending.RunId != nil ||
			secondPending.Request.GetRole() != uint32(protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER) ||
			secondPending.Request.GetFiledBy() != uint32(sidecar.DirectoryFiledByPerson) || secondPending.Request.GetReason() != reason ||
			!secondPending.Request.GetSubjectIsMember() || !bytes.Equal(secondPending.Request.GetSubject(), benMember.MemberId.Bytes()) ||
			!bytes.Equal(secondPending.Request.GetTarget().GetRepoId(), repoId.Bytes()) ||
			!bytes.Equal(secondPending.Request.GetAnnouncementId(), phoneRun.AnnouncementId.Bytes()) {
			t.Fatal("Ben's signed pending writer request did not match the admin's verified filing and selected repo")
		}
		checkUserTeam6SdkRequest(t, benSdkDirectory, second, benMember.MemberId, "writer", "pending")
		t.Log("Ben's phone matched the same signed pending writer request and notice in its SDK view")
		denial, err := adminDirectory.Decide(ctx, &sidecar.DirectoryDecideArgs{RequestId: second, Note: note})
		if err != nil || denial == nil || denial.Outcome != sidecar.DirectoryOutcomeDenied {
			t.Fatalf("deny Ben's wider request with a note: %v", err)
		}
		publishedDenial := awaitUserTeam6DecisionNotice(ctx, t, adminDirectory, secondPending, sidecar.DirectoryRequestDenied)
		deniedFile, deniedBody := readUserTeam6NoticeWithBody(ctx, t, adminCore.EvsClient(), team.DirectoryId(), publishedDenial, adminId)
		if qualification != nil {
			qualification.checkDenialDelivery(ctx, t, world, benCore, secondPending.RequesterSidecarId, team.DirectoryId(), repoId, deniedFile, deniedBody, file, func() {
				checkUserTeam6Rights(t, ben.Follower().Client(), benId, repoId, true)
				checkUserTeam6Rights(t, benConfig, benPhoneId, repoId, true)
			})
		}
		declined := readUserTeam6Request(ctx, t, benPhoneDirectory, second, sidecar.DirectoryRequestDenied)
		checkUserTeam6NoticeDecision(t, secondPending, publishedDenial, declined, adminId, sidecar.DirectoryOutcomeDenied)
		deniedDecision := declined.Decisions[0].Decision
		if deniedDecision.GetNote() != note || deniedDecision.GetStatementPosition() != 0 || len(deniedDecision.GetStatementSha256()) != 0 {
			t.Fatal("Ben did not verify the signed denial and its exact note")
		}
		checkUserTeam6SdkRequest(t, benSdkDirectory, second, benMember.MemberId, "writer", "denied")
		checkUserTeam6Rights(t, ben.Follower().Client(), benId, repoId, true)
		checkUserTeam6Rights(t, benConfig, benPhoneId, repoId, true)
		t.Log("Ben's phone verified the signed denial and both devices retained reader access")

		optOutUserTeam6Runs(ctx, t, anaEvs, team.DirectoryId(), beforeCards, anaRecord, anaDirectory, benDirectory,
			ben.Follower().Client(), anaId, anaMember.MemberId, announcementId)
		claimUserTeam6OptedOut(ctx, t, ana, anaRecord, benDirectory, agent, anaMember.MemberId)
		revokeUserTeam6Repo(ctx, t, anaRecord, anaDirectory, benDirectory, repoId)

		workerFilter := &sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindWorker, MemberId: &anaMember.MemberId, ActiveOnly: true}
		priorWorkers, err := benDirectory.List(workerFilter)
		if err != nil || len(priorWorkers) != 1 || priorWorkers[0].SignerSidecarId != anaId ||
			len(priorWorkers[0].Announcement.GetWhat().GetServices()) != 1 ||
			priorWorkers[0].Announcement.GetWhat().GetServices()[0].GetName() != team6Socket {
			t.Fatalf("Ben did not see Ana's signed worker hosting the scoped service: %v", err)
		}
		removed, err := team.RemoveMember(ctx, team.Owner, owner, anaMember)
		if err != nil || removed == nil || !ben.Follower().Client().State().MaskedInDirectory(anaId) {
			t.Fatalf("remove Ana and follow the verified membership change: %v", err)
		}
		masked, err := benDirectory.List(workerFilter)
		if err != nil || len(masked) != 0 {
			t.Fatalf("the cached worker remained visible after Ana's signed removal: %v", err)
		}
		t.Log("Ana's live socket delivered its scoped response, and her signed removal immediately masked the cached worker")

		for _, id := range []sidecar.Id{request, second} {
			closing.Effects().Did(team6DecisionEffect, id.String())
		}
		closing.Effects().Read(team6DecisionEffect, func(readCtx context.Context) ([]string, error) {
			views, err := benPhoneDirectory.GetRequests(readCtx, &sidecar.DirectoryRequestFilter{
				Mine: true, States: []sidecar.DirectoryRequestState{sidecar.DirectoryRequestApproved, sidecar.DirectoryRequestDenied},
			})
			if err != nil {
				return nil, err
			}
			ids := []string{}
			for _, view := range views {
				for range view.Decisions {
					ids = append(ids, view.RequestId.String())
				}
			}
			return ids, nil
		})
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.complete(t, world)
		}
	})
}

// Turns on what a member's device shows and takes once the owner has: its agents' runs, and requests for access.
func turnOnUserTeamDirectory(_ string, settings *sidecar.SidecarSettings) {
	settings.Directory.AnnounceUnasked = true
	settings.Directory.AccessRequests = true
}

// Opens an app that takes requests for access. It announces nothing by itself, as every app.
func openUserTeam6App(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings,
		func(settings *sidecar.SidecarSettings) { settings.Directory.AccessRequests = true })
	if err != nil {
		t.Fatalf("open the SDK app with requests for access: %v", err)
	}
	return app
}

// Delivers the member's fixture invitation and enrolls their first device.
func joinUserTeam6Member(ctx context.Context, t testing.TB, world *World, team *WorldTeam, name string) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite %s into the rehearsal team: %v", name, err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts their own invitation: %v", name, err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatalf("admit %s to the signed team configuration: %v", name, err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("enroll %s's independently consented laptop: %v", name, err)
	}
	return member, devices[0]
}

// Waits until the app's own core hosts the team's directory over its member replica, as it does by itself once its
// verified log names one.
func openUserTeam6Phone(ctx context.Context, t testing.TB, app *sdk.Sidecar) (*sidecar.DirectoryClient, *sidecar.ConfigClient) {
	t.Helper()
	core := app.Core()
	config := core.ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	var directory *sidecar.DirectoryClient
	awaitPassiveVaultT3(t, ctx, "the app's own team directory", func(wait context.Context) (bool, error) {
		directory = core.Directory()
		if directory == nil {
			return false, nil
		}
		err := directory.Sync(wait)
		return err == nil, err
	})
	return directory, config
}

// openUserTeam6Phone with the phone's own record, for the cases that bind the request component themselves.
func bindUserTeam6Phone(ctx context.Context, t testing.TB, app *sdk.Sidecar) (*sidecar.SidecarRecord, *sidecar.DirectoryClient, *sidecar.ConfigClient) {
	t.Helper()
	directory, config := openUserTeam6Phone(ctx, t, app)
	record, err := app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	return record, directory, config
}

// Converts the same opaque repo or announcement ID across the SDK boundary.
func userTeam6SdkId(t testing.TB, id sidecar.Id) *sdk.Id {
	t.Helper()
	result, err := sdk.IdFromBytes(id.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Checks the expected authorization ceiling in an independent follower.
func checkUserTeam6Rights(t testing.TB, config *sidecar.ConfigClient, readerId, repoId sidecar.Id, expectedRead bool) {
	t.Helper()
	acl, err := config.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	rights := acl.EvsAccess(sidecar.AclSidecarSubject(readerId), repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if rights.Has(sidecar.AclEvsRead) != expectedRead || rights.Has(sidecar.AclEvsWrite) {
		t.Fatalf("the verified authorization has rights %v for Ben, want read=%t and write=false", rights, expectedRead)
	}
}

// Compares both app projections with the independently verified signed item.
func readUserTeam6SdkRun(ctx context.Context, t testing.TB, directory *sdk.SidecarDirectory, config *sidecar.ConfigClient,
	signed *sidecar.DirectoryItem) *sdk.SidecarAnnouncement {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	position := signed.PushPin.GetVersion()
	if _, err := config.WaitFor(wait, position); err != nil {
		t.Fatalf("Ben's phone did not reach the run's signed publication at position %d: %v", position, err)
	}
	if _, err := config.Log().StateAt(signed.PushPin); err != nil {
		t.Fatalf("Ben's phone did not verify the run's exact publication pin at position %d: %v", position, err)
	}
	id := userTeam6SdkId(t, signed.Key.AnnouncementId)
	shown := make(chan *sdk.SidecarAnnouncement, 1)
	sub := directory.List(&sdk.SidecarDirectoryFilter{Kind: "run", Query: team6Task, ActiveOnly: true, AllowMetered: true},
		userTeam1DirectoryListener(func(page *sdk.SidecarDirectoryPage) {
			if page == nil || page.Announcements == nil {
				return
			}
			for i := range page.Announcements.Len() {
				item := page.Announcements.Get(i)
				if item != nil && item.AnnouncementId != nil && bytes.Equal(item.AnnouncementId.Bytes(), id.Bytes()) {
					select {
					case shown <- item:
					default:
					}
				}
			}
		}))
	defer sub.Close()
	check := func(source string, item *sdk.SidecarAnnouncement) {
		t.Helper()
		if item == nil {
			t.Errorf("SDK %s has no run %s at signed position %d", source, id, position)
			return
		}
		for _, field := range []struct {
			name string
			got  *sdk.Id
			want []byte
		}{
			{name: "announcement ID", got: item.AnnouncementId, want: signed.Key.AnnouncementId.Bytes()},
			{name: "signer ID", got: item.SidecarId, want: signed.SignerSidecarId.Bytes()},
			{name: "member ID", got: item.MemberId, want: signed.MemberId.Bytes()},
			{name: "run ID", got: item.RunId, want: signed.Announcement.GetWhat().GetRunId()},
			{name: "private repo ID", got: item.RepoId, want: signed.Announcement.GetWhere().GetRepoId()},
		} {
			if field.got == nil || !bytes.Equal(field.got.Bytes(), field.want) {
				t.Errorf("SDK %s %s is %v, want %x from the signed run", source, field.name, field.got, field.want)
			}
		}
		if item.Version != int64(signed.Announcement.GetVersion()) {
			t.Errorf("SDK %s run version is %d, want signed version %d", source, item.Version, signed.Announcement.GetVersion())
		}
		if item.Tainted || item.IdentifierTrust != sidecar.DirectoryStubTrustMember {
			t.Errorf("SDK %s run has taint=%t and identifier trust=%q, want the clean member's signed run", source, item.Tainted, item.IdentifierTrust)
		}
		if item.Kind != "run" || item.Display != string(signed.Display) {
			t.Errorf("SDK %s shows kind=%q and display=%q, want the signed active run", source, item.Kind, item.Display)
		}
	}
	select {
	case item := <-shown:
		check("List", item)
		selected := directory.Get(item.AnnouncementId)
		check("Get", selected)
		if t.Failed() {
			t.FailNow()
		}
		return selected
	case <-wait.Done():
		t.Fatalf("SDK List did not find signed run %s at position %d: %v", id, position, wait.Err())
		return nil
	}
}

// Lists and searches in the enrolled agent's MCP session and checks durable taint.
func checkUserTeam6Mcp(ctx context.Context, t testing.TB, ben *sidecart3.T3Device, announcement, repo, directory sidecar.Id,
	agent userDayTeamAgent) sidecar.Id {
	t.Helper()
	session, runs, runId, closeMcp := userCalendarMcp(ctx, t, ben)
	defer closeMcp()
	checkUserTeam6RelayDiscovery(ctx, t, session, announcement, repo, directory, agent)
	run, err := runs.Get(runId)
	if err != nil || run == nil || run.Tainted {
		t.Fatalf("the directory discovery changed the MCP run's trust: %v", err)
	}
	return runId
}

// Finds Ana's run by both tools, each as identifiers alone: no prose, and nothing of the private repo but its id.
func checkUserTeam6RelayDiscovery(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, announcement, repo, directory sidecar.Id,
	agent userDayTeamAgent) {
	t.Helper()
	for _, arguments := range []map[string]any{
		{"kind": "run", "active_only": true},
		{"kind": "run", "active_only": true, "query": team6Task},
	} {
		var result struct {
			Announcements []*sidecar.DirectoryStub
		}
		reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "directory_list", Arguments: arguments})
		wire := decodeUserRecordApproval(t, reply, err, &result)
		index := slices.IndexFunc(result.Announcements, func(item *sidecar.DirectoryStub) bool {
			return item != nil && item.AnnouncementId == announcement.String()
		})
		if index < 0 {
			t.Fatal("Ben's MCP agent did not find Ana's active run")
		}
		item := result.Announcements[index]
		if item.Tainted || item.RepoId != repo.String() || len(item.Untrusted) != 0 || item.UntrustedWithheld == 0 ||
			item.Identifiers["project"] != "" || item.Identifiers["branch"] != "" ||
			bytes.Contains(wire, []byte(team6Task)) || bytes.Contains(wire, []byte(team6RepoName)) {
			t.Fatal("Ben's MCP run received prose or the private project location")
		}
	}
	var groups sidecar.SearchAgentsToolResult
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "search_agents", Arguments: map[string]any{
		"task": team6Task, "repos": []string{directory.String()}, "wait_ms": 5000,
	}})
	wire := decodeUserRecordApproval(t, reply, err, &groups)
	found := slices.ContainsFunc(groups.Groups, func(group *sidecar.SearchToolGroup) bool {
		return group != nil && group.Active && group.AgentLabel == agent.name &&
			slices.ContainsFunc(group.Runs, func(run *sidecar.SearchToolRun) bool {
				return run != nil && run.RunId == sidecar.EvsKeyId(agent.runId) && run.Title == ""
			})
	})
	if !found || groups.Tainted || bytes.Contains(wire, []byte(team6Task)) || bytes.Contains(wire, []byte(team6RepoName)) {
		t.Fatalf("Ben's MCP task search did not return Ana's active agent %s of run %s as a prose-free result: %.1500s", agent.name,
			sidecar.EvsKeyId(agent.runId), wire)
	}
}

// Uses an admin's signed named-socket rule for the actual worker and dialer.
func openUserTeam6Worker(ctx context.Context, t testing.TB, world *World, team *WorldTeam,
	owner, ana, ben *sidecart3.T3Device, record *sidecar.SidecarRecord, directory, viewer *sidecar.DirectoryClient) *sidecar.SocketListener {
	t.Helper()
	writer := owner.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the team owner has no signed config writer for the private socket key")
	}
	key := sidecar.NewSocketKeyFile()
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	defer clear(key.GetCurrentKey())
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
	})
	if err != nil {
		t.Fatalf("file the team's private socket key: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	keys, err := sidecar.NewSocketKeys(sidecar.Id(team.NetworkId), key.GetCurrentKey())
	if err != nil {
		t.Fatal(err)
	}
	socketToken, err := keys.TokenPath(team6Socket)
	if err != nil {
		t.Fatal(err)
	}
	controlToken, err := keys.TokenPath("rehearsal/unshared")
	if err != nil {
		t.Fatal(err)
	}
	anaId, benId := ana.Sidecar().Identity().SidecarId, ben.Sidecar().Identity().SidecarId
	listen := map[string][]string{"src": {"sidecar:" + anaId.String()}, "dst": {"sock:" + team6Socket}, "allow": {"listen"}}
	dial := map[string][]string{"src": {"sidecar:" + benId.String()}, "dst": {"sock:" + team6Socket}, "allow": {"dial"}}
	push := func(grants ...map[string][]string) {
		t.Helper()
		source, err := json.Marshal(map[string]any{"grants": grants})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.SaveAclPolicy(ctx, owner, string(source)); err != nil {
			t.Fatalf("publish the signed private socket policy: %v", err)
		}
	}
	check := func(expected bool) {
		t.Helper()
		acl, err := ben.Follower().Client().State().Acl()
		if err != nil {
			t.Fatal(err)
		}
		subject := sidecar.AclSidecarSubject(benId)
		if acl.MayDialSocket(subject, socketToken, time.Now()).Allowed != expected ||
			acl.MayDialSocket(subject, controlToken, time.Now()).Allowed {
			t.Fatal("the verified socket grant did not stay scoped to Ana's announced service")
		}
	}
	push(listen)
	check(false)
	if err := world.StartSockets(ctx, ana); err != nil {
		t.Fatal(err)
	}
	listener, err := world.Listen(ctx, ana, team6Socket, &sidecar.SocketListenSettings{}, nil)
	if err != nil {
		t.Fatalf("open Ana's named private socket: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	worker := ana.Sidecar().BindDirectoryWorker(sidecar.DirectoryWorkerHostDaemon, userTeam6WorkerServices{})
	if worker == nil {
		t.Fatal("Ana's directory worker did not bind")
	}
	t.Cleanup(worker.Close)
	enabled := true
	if err := directory.SetWorker(ctx, &sidecar.DirectoryWorkerSetting{On: &enabled, Requests: sidecar.DirectoryRequestsOpen}); err != nil {
		t.Fatalf("publish the signed worker for Ana's listening service: %v", err)
	}
	shown, err := worker.Shown()
	if err != nil || shown == nil || !shown.On || shown.Moderated || shown.AnnouncementId == (sidecar.Id{}) || shown.Version != 1 {
		t.Fatalf("Ana's worker setting did not produce its first announcement: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatalf("flush Ana's records after enabling her worker: %v", err)
	}
	item := readUserTeam6Worker(ctx, t, team.DirectoryId(), ana, ben, viewer, shown)
	services := item.Announcement.GetWhat().GetServices()
	if len(services) != 1 || services[0].GetKind() != uint32(sidecar.DirectoryServiceKindSocket) ||
		services[0].GetName() != team6Socket {
		t.Fatal("the signed worker did not advertise the live private socket")
	}
	announcedName := services[0].GetName()
	t.Log("Ben verified Ana's exact signed worker and its live private socket before the dial grant")
	push(listen, dial)
	check(true)
	if err := world.StartSockets(ctx, ben); err != nil {
		t.Fatal(err)
	}
	var client *sidecar.SocketConn
	awaitPassiveVaultT3(t, ctx, "Ben's dial to the approved worker socket", func(wait context.Context) (bool, error) {
		opened, err := ben.Sidecar().Dial(wait, announcedName, nil)
		if errors.Is(err, sidecar.ErrSocketUnavailable) {
			return false, nil
		}
		client = opened
		return err == nil, err
	})
	defer client.Close()
	visit, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	accepted, err := listener.AcceptSocket(visit)
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	deadline, _ := visit.Deadline()
	if err := errors.Join(client.SetDeadline(deadline), accepted.SetDeadline(deadline)); err != nil {
		t.Fatal(err)
	}
	const message = "rehearsal notes ready"
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(accepted, message)
		sent <- err
	}()
	payload := make([]byte, len(message))
	_, err = io.ReadFull(client, payload)
	if err := errors.Join(err, <-sent); err != nil || string(payload) != message {
		t.Fatalf("the approved worker's private socket did not deliver Ana's exact response: %v", err)
	}
	return listener
}

type userTeam6InitialRunPublication struct {
	file         *sidecar.EvsFileInfo
	raw          []byte
	cardSequence uint64
	pin          *bridge.AuthPin
	announcement *protocol.Announcement
}

// The successful signed EVS push can precede publication of its cached head.
// Establish readiness for this initial card only. The original one-shot
// native Directory.Sync/Get remains the caller's separate next operation.
func awaitUserTeam6InitialRunPublication(ctx context.Context, t testing.TB, evs *sidecar.EvsClient,
	config *sidecar.ConfigClient, directoryId, signerId, runId sidecar.Id, claim *sidecar.RecordAppendResult,
) *userTeam6InitialRunPublication {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if claim == nil || claim.AnnouncementId == nil || claim.Version != 1 {
		t.Fatal("the fixture needs the first signed announcement of Ana's actual run")
	}
	repo := evs.Repo(directoryId)
	ref, err := repo.RefIdOf(wait, sidecar.DirectoryCardsRefName())
	if err != nil || ref == (sidecar.Id{}) {
		t.Fatalf("Ana did not resolve the canonical cards ref for the initial signed claim: %v", err)
	}
	path := sidecar.DirectoryCardPath(signerId)
	settings := sidecar.DefaultDirectoryCardSettings()
	var raw bytes.Buffer
	published, err := repo.ReadHead(wait, &sidecar.EvsReadArgs{
		RefId: &ref, Path: path, Fresh: true, MaxByteCount: int64(settings.CardFileByteCount),
	}, &raw)
	if err != nil || published == nil || published.RefId != ref || published.Path != path ||
		published.SignerSidecarId != signerId || published.Version == 0 || published.CommitVersion == 0 ||
		published.PushId == (sidecar.Id{}) {
		t.Fatalf("Ana did not verify the exact signed cards-ref file containing her first claim: %v", err)
	}
	stored, err := sidecar.DirectoryDecodeCard(raw.Bytes(), settings)
	if err != nil || !bytes.Equal(stored.Card.GetSidecarId(), signerId.Bytes()) ||
		!bytes.Equal(stored.Signed.GetSignerId(), signerId.Bytes()) || stored.Card.GetSeq() == 0 || stored.Card.GetAt() == nil {
		t.Fatalf("Ana's committed card did not carry her verified identity and position: %v", err)
	}
	items := stored.Card.GetItems()
	idx := slices.IndexFunc(items, func(item *protocol.Announcement) bool {
		return bytes.Equal(item.GetAnnouncementId(), claim.AnnouncementId.Bytes())
	})
	if idx < 0 || items[idx].GetKind() != uint32(sidecar.DirectoryAnnouncementKindRun) ||
		items[idx].GetVersion() != claim.Version || items[idx].GetState() != uint32(sidecar.DirectoryAnnouncementStateActive) ||
		!bytes.Equal(items[idx].GetWhat().GetRunId(), runId.Bytes()) {
		t.Fatalf("Ana's verified card sequence %d did not carry the exact active first claim", stored.Card.GetSeq())
	}
	pin := stored.Card.GetAt()
	if _, err := config.WaitForPin(wait, pin.GetVersion()); err != nil {
		t.Fatalf("Ben did not reach Ana's first claim at configuration position %d: %v", pin.GetVersion(), err)
	}
	at, err := config.Log().StateAt(pin)
	if err != nil {
		t.Fatalf("Ben did not verify the exact configuration pin for that card: %v", err)
	}
	if err := bridge.VerifySigned(stored.Signed, sidecar.DirectorySignedPurpose, bridge.SignedType_SIGNED_DIRECTORY_CARD,
		bridge.SignedKeyAlgDouble, at.IdentityKey(signerId)); err != nil {
		t.Fatalf("verify Ana's committed card with Ben's independently signed config view: %v", err)
	}
	cards, err := sidecar.NewDirectoryEvsCards(&sidecar.DirectoryEvsCardsArgs{Client: evs})
	if err != nil {
		t.Fatal(err)
	}
	phase := fmt.Sprintf("ordinary cards ref publication through EVS commit %d", published.CommitVersion)
	var readyVersion, readySequence uint64
	awaitPassiveVaultT3(t, wait, phase, func(step context.Context) (bool, error) {
		listing, err := cards.Refs(step, directoryId, 0)
		if err != nil {
			return false, err
		}
		if listing.Format != sidecar.EvsRepoFormat2 {
			return false, nil
		}
		for _, listed := range listing.Refs {
			// DirectoryEvsCards assigns this kind only to the canonical
			// cards ref ID, and EVS ties its sequence to this ref version.
			if listed.Kind == sidecar.DirectoryRefCards && listed.Version >= published.CommitVersion && listed.Sequence > 0 {
				readyVersion, readySequence = listed.Version, listed.Sequence
				return true, nil
			}
		}
		return false, nil
	})
	t.Logf("first signed claim publication ready before Ben's one-shot read at EVS commit %d, cards ref version %d, sequence %d and config position %d",
		published.CommitVersion, readyVersion, readySequence, pin.GetVersion())
	return &userTeam6InitialRunPublication{
		file: published, raw: bytes.Clone(raw.Bytes()), cardSequence: stored.Card.GetSeq(),
		pin: proto.Clone(pin).(*bridge.AuthPin), announcement: proto.Clone(items[idx]).(*protocol.Announcement),
	}
}

func (self *userTeam6InitialRunPublication) requireReadback(t testing.TB, viewer *sidecar.DirectoryClient, item *sidecar.DirectoryItem) {
	t.Helper()
	if item.Key.Kind != sidecar.DirectoryAnnouncementKindRun || item.Seq != self.cardSequence ||
		!proto.Equal(item.PushPin, self.pin) || !proto.Equal(item.Announcement, self.announcement) ||
		!slices.ContainsFunc(viewer.Cards(), func(file *sidecar.DirectoryCardFile) bool {
			return file.Path == self.file.Path && !file.Removed && file.Version == self.file.Version &&
				file.PushVersion == self.file.CommitVersion && file.SignerSidecarId == self.file.SignerSidecarId &&
				bytes.Equal(file.Content, self.raw)
		}) {
		t.Fatal("Ben's one-shot reader did not verify the same signed card, publication, position and active claim")
	}
	t.Logf("Ben verified Ana's original signed active claim after ordinary publication at card sequence %d, EVS commit %d and config position %d",
		item.Seq, self.file.CommitVersion, self.pin.GetVersion())
}

// Reads the committed card on Ana's replica and waits for Ben's own verified directory view.
func readUserTeam6Worker(ctx context.Context, t testing.TB, repoId sidecar.Id, ana, ben *sidecart3.T3Device,
	viewer *sidecar.DirectoryClient, shown *sidecar.DirectoryWorkerShown) *sidecar.DirectoryItem {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	anaId := ana.Sidecar().Identity().SidecarId
	evs, err := ana.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	path := sidecar.DirectoryCardPath(anaId)
	settings := sidecar.DefaultDirectoryCardSettings()
	var content bytes.Buffer
	file, err := evs.Repo(repoId).ReadHead(wait, &sidecar.EvsReadArgs{
		RefName: sidecar.DirectoryCardsRefName(), Path: path, Fresh: true, MaxByteCount: int64(settings.CardFileByteCount),
	}, &content)
	if err != nil || file == nil || file.SignerSidecarId != anaId || file.Version == 0 || file.CommitVersion == 0 {
		t.Fatalf("Ana's worker card did not land in signed EVS: %v", err)
	}
	stored, err := sidecar.DirectoryDecodeCard(content.Bytes(), settings)
	if err != nil {
		t.Fatalf("decode Ana's committed directory card: %v", err)
	}
	card := stored.Card
	if !bytes.Equal(card.GetSidecarId(), anaId.Bytes()) || !bytes.Equal(stored.Signed.GetSignerId(), anaId.Bytes()) {
		t.Fatal("Ana's committed card did not name its EVS signer")
	}
	items := card.GetItems()
	index := slices.IndexFunc(items, func(item *protocol.Announcement) bool {
		return bytes.Equal(item.GetAnnouncementId(), shown.AnnouncementId.Bytes())
	})
	if index < 0 || items[index].GetKind() != uint32(sidecar.DirectoryAnnouncementKindWorker) ||
		items[index].GetVersion() != shown.Version || items[index].GetState() != uint32(sidecar.DirectoryAnnouncementStateActive) {
		t.Fatalf("Ana's committed card sequence %d did not carry the exact active worker at version %d", card.GetSeq(), shown.Version)
	}
	pin := card.GetAt()
	config := ben.Follower().Client()
	if _, err := config.WaitForPin(wait, pin.GetVersion()); err != nil {
		t.Fatalf("Ben did not reach the worker card's config position %d: %v", pin.GetVersion(), err)
	}
	at, err := config.Log().StateAt(pin)
	if err != nil {
		t.Fatalf("Ben did not verify the worker card's config pin at position %d: %v", pin.GetVersion(), err)
	}
	if err := bridge.VerifySigned(stored.Signed, sidecar.DirectorySignedPurpose, bridge.SignedType_SIGNED_DIRECTORY_CARD,
		bridge.SignedKeyAlgDouble, at.IdentityKey(anaId)); err != nil {
		t.Fatalf("verify Ana's worker card with Ben's signed config view: %v", err)
	}
	t.Logf("Ana's signed worker landed at EVS ref version %d and card sequence %d, verified at Ben's config position %d",
		file.CommitVersion, card.GetSeq(), pin.GetVersion())
	var verified *sidecar.DirectoryItem
	phase := fmt.Sprintf("Ben's verified worker at card sequence %d and config position %d", card.GetSeq(), pin.GetVersion())
	awaitPassiveVaultT3(t, wait, phase, func(wait context.Context) (bool, error) {
		if err := viewer.Sync(wait); err != nil {
			return false, err
		}
		item, err := viewer.Get(shown.AnnouncementId, &anaId)
		if errors.Is(err, sidecar.ErrDirectoryItemNone) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if item.Key.Kind != sidecar.DirectoryAnnouncementKindWorker || item.SignerSidecarId != anaId ||
			item.MemberId == nil || *item.MemberId != ana.MemberId || item.Display != sidecar.DirectoryItemActive ||
			item.Seq != card.GetSeq() || !proto.Equal(item.PushPin, pin) || !proto.Equal(item.Announcement, items[index]) {
			return false, fmt.Errorf("directory view disagrees with the active signed worker card (display %s, sequence %d)", item.Display, item.Seq)
		}
		verified = item
		return true, nil
	})
	return verified
}

// Provides the name of the single listener this test starts. The directory
// writer and the actual socket listener still apply their normal checks.
type userTeam6WorkerServices struct{}

// Reports the listener the test has already started and the fixture harness label.
func (userTeam6WorkerServices) WorkerServing(context.Context) (*sidecar.DirectoryWorkerServing, error) {
	return &sidecar.DirectoryWorkerServing{
		Harnesses: []string{"codex"},
		Services:  []*sidecar.DirectoryWorkerService{{Kind: sidecar.DirectoryServiceKindSocket, Name: team6Socket}},
	}, nil
}

// Reads the enrolled caller's actual hosted directory quotas.
func userTeam6Limits(api *sidecart3.T3Api, bearer string) func(context.Context) (*sidecar.QuotaLimits, error) {
	return func(ctx context.Context) (*sidecar.QuotaLimits, error) {
		status, answer, err := api.Call(ctx, http.MethodGet, "/sidecar/limits", bearer, nil)
		if err != nil {
			return nil, err
		}
		limits := &sidecar.QuotaLimits{}
		if status != http.StatusOK || json.Unmarshal(answer, limits) != nil || limits.Tier != "team" || limits.Limits == nil {
			return nil, fmt.Errorf("the hosted sidecar limits returned HTTP %d without team limits", status)
		}
		return limits, nil
	}
}

// The missing directory-to-authority wiring is test-local. The enrolled phone
// signs only this confirmed reader grant and the actual API verifies and files it.
type userTeam6Authority struct {
	api             *sidecart3.T3Api
	bearer          string
	core            *sidecar.Sidecar
	config          *sidecar.ConfigClient
	repoId, subject sidecar.Id
}

// Signs exactly the reader grant named by the confirmed SDK decision.
func (self *userTeam6Authority) SignRepoAccess(ctx context.Context, access *sidecar.DirectoryRepoAccess) ([]byte, error) {
	if access == nil || access.RepoId != self.repoId || access.Subject != self.subject || access.OwnerBound ||
		access.Role != uint32(protocol.RepoGrantRole_REPO_GRANT_ROLE_READER) {
		return nil, errors.New("the admin confirmed only Ben's reader grant on this fixture repo")
	}
	if err := self.config.CatchUp(ctx); err != nil {
		return nil, err
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	signedType := bridge.SignedType_SIGNED_REPO_GRANT
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		return nil, errors.New("the ordinary RepoGrant signing purpose is unavailable")
	}
	canonical := proto.MarshalOptions{Deterministic: true}
	body, err := canonical.Marshal(&protocol.RepoGrant{
		Header: &bridge.StatementHeader{
			NetworkId: self.core.Identity().NetworkId.Bytes(), At: proto.Clone(self.config.Pin()).(*bridge.AuthPin),
			Nonce: nonce, NotAfterMs: time.Now().Add(time.Minute).UnixMilli(),
		},
		RepoId: self.repoId.Bytes(), Subject: self.subject.Bytes(), Role: protocol.RepoGrantRole(access.Role), Expires: access.ExpiresMillis,
	})
	if err != nil {
		return nil, err
	}
	signed, err := self.core.Sign(purpose, signedType, body, nil)
	if err != nil {
		return nil, err
	}
	return canonical.Marshal(signed)
}

// Files the signed bytes through the admitted phone's own hosted session.
func (self *userTeam6Authority) FileStatement(ctx context.Context, signed []byte) (uint64, error) {
	status, answer, err := self.api.Call(ctx, http.MethodPost, "/network/config/delta", self.bearer,
		&controller.NetworkConfigDeltaArgs{Signed: signed})
	if err != nil {
		return 0, err
	}
	var result controller.NetworkConfigPinResult
	if status != http.StatusOK || json.Unmarshal(answer, &result) != nil || result.N == 0 {
		return 0, fmt.Errorf("the phone's signed repo grant returned HTTP %d without a config pin", status)
	}
	return result.N, nil
}

// Requires the separate signed socket policy for the worker visit.
func (*userTeam6Authority) SignReachDecision(context.Context, *sidecar.StoredApprovalRequest, sidecar.Id, int64) ([]byte, error) {
	return nil, errors.New("this fixture signs repo grants only")
}

// Files the person's confirmed SDK request and returns its actual ID.
func requestUserTeam6Repo(ctx context.Context, t testing.TB, directory *sdk.SidecarDirectory, selected *sdk.SidecarAnnouncement,
	access, reason string) sidecar.Id {
	t.Helper()
	answer := make(chan *sdk.SidecarResult, 1)
	s12SdkResult(ctx, t, "file Ben's own "+access+" request", func(callback sdk.SidecarResultCallback) {
		directory.Request(&sdk.SidecarAccessRequest{
			TargetKind: sdk.SidecarAccessTargetRepo, RepoId: selected.RepoId, AnnouncementId: selected.AnnouncementId,
			Access: access, Reason: reason,
		},
			s12SdkCallback(func(result *sdk.SidecarResult, err error) {
				answer <- result
				callback.Result(result, err)
			}))
	})
	id, err := sidecar.ParseId((<-answer).Value)
	if err != nil {
		t.Fatal("the SDK did not report the filed request ID")
	}
	return id
}

// Checks the person's own SDK projection after verifying the signed request state.
func checkUserTeam6SdkRequest(t testing.TB, directory *sdk.SidecarDirectory, id, subject sidecar.Id, access, state string) {
	t.Helper()
	mine := directory.GetRequests(sdk.SidecarAccessRequestsMine)
	if mine == nil {
		t.Fatal("Ben's SDK could not read its own filed requests")
	}
	for i := range mine.Len() {
		request := mine.Get(i)
		if request.RequestId != nil && request.RequestId.String() == id.String() {
			if request.State != state || request.Access != access || !request.Mine ||
				!request.SubjectIsMember || request.SubjectId == nil || request.SubjectId.String() != subject.String() {
				t.Fatalf("Ben's SDK did not show the exact %s %s request", state, access)
			}
			return
		}
	}
	t.Fatalf("Ben's SDK did not list its own %s %s request", state, access)
}

// Verifies the new notice and waits for EVS to advertise both committed ref changes.
func awaitUserTeam6WriterPublication(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, cards *sidecar.DirectoryEvsCards,
	before *sidecar.DirectoryRefListing, beforeCards *sidecar.EvsHistory, directoryId, repoId, requesterId, requestId sidecar.Id) (*protocol.DirectoryNotice, uint64) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	path, err := sidecar.DirectoryNoticePath(&protocol.RequestTarget{RepoId: repoId.Bytes()}, requestId)
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	file, err := evs.Repo(directoryId).ReadHead(wait, &sidecar.EvsReadArgs{
		RefName: sidecar.DirectoryCardsRefName(), Path: path, Fresh: true, MaxByteCount: sidecar.DirectoryNoticeByteCount,
	}, &content)
	if err != nil {
		t.Fatalf("read Ben's signed pending writer notice through Ana's EVS client: %v", err)
	}
	if file == nil {
		t.Fatal("the verified EVS read returned no pending writer notice file")
	}
	if file.Path != path || file.RefId != beforeCards.RefId || file.SignerSidecarId != requesterId || file.PushId == (sidecar.Id{}) {
		t.Fatalf("the pending writer notice had unexpected EVS metadata (path match %t, ref match %t, requester match %t, push present %t)",
			file.Path == path, file.RefId == beforeCards.RefId, file.SignerSidecarId == requesterId, file.PushId != (sidecar.Id{}))
	}
	// A new path is its push's base ref version + 1. Ana's worker card may land after the version Ben's phone wrote from,
	// so its commit alone says that the notice came after all that was read before.
	if file.CommitVersion <= beforeCards.HeadVersion || file.HeadVersion < file.CommitVersion || file.Version == 0 || file.CommitVersion < file.Version {
		t.Fatalf("the writer notice did not advance the cards ref (path version %d, commit version %d, head version %d, previous ref version %d)",
			file.Version, file.CommitVersion, file.HeadVersion, beforeCards.HeadVersion)
	}
	notice, err := sidecar.DirectoryDecodeNotice(content.Bytes())
	if err != nil || !bytes.Equal(notice.GetRequestId(), requestId.Bytes()) || !bytes.Equal(notice.GetRequesterSidecarId(), requesterId.Bytes()) ||
		notice.GetState() != uint32(sidecar.DirectoryNoticeStatePending) || notice.GetEntrySeq() == 0 || len(notice.GetDecisions()) != 0 {
		t.Fatalf("Ben's signed EVS writer notice did not name the pending filing: %v", err)
	}
	streamOf := func(ref *sidecar.DirectoryRef) bool {
		return ref.Kind == sidecar.DirectoryRefStream && ref.WriterSidecarId == requesterId
	}
	prior := slices.IndexFunc(before.Refs, streamOf)
	if prior < 0 {
		t.Fatal("the directory ref listing omitted Ben's previous signed request stream")
	}
	streamVersion := before.Refs[prior].Version
	phase := fmt.Sprintf("the writer request stream above version %d and notice through cards ref version %d", streamVersion, file.CommitVersion)
	awaitPassiveVaultT3(t, wait, phase, func(step context.Context) (bool, error) {
		// The repo sequence and the per-ref sequences are published asynchronously.
		// Wait for both ref entries before a directory reader advances its cursor.
		moved, err := cards.Refs(step, directoryId, before.Sequence)
		if err != nil {
			return false, err
		}
		indexedStream := slices.ContainsFunc(moved.Refs, func(ref *sidecar.DirectoryRef) bool {
			return streamOf(ref) && ref.Version > streamVersion && ref.Sequence > before.Sequence
		})
		indexedNotice := slices.ContainsFunc(moved.Refs, func(ref *sidecar.DirectoryRef) bool {
			return ref.Kind == sidecar.DirectoryRefCards && ref.Version >= file.CommitVersion && ref.Sequence > before.Sequence
		})
		return indexedStream && indexedNotice, nil
	})
	t.Logf("Ben's signed pending writer notice landed at path version %d in cards ref commit %d for request entry %d",
		file.Version, file.CommitVersion, notice.GetEntrySeq())
	return notice, file.Version
}

// Waits for the requester's copy to verify the entry and the corresponding notice.
func readUserTeam6Request(ctx context.Context, t testing.TB, directory *sidecar.DirectoryClient, id sidecar.Id, state sidecar.DirectoryRequestState) *sidecar.DirectoryRequestView {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var match *sidecar.DirectoryRequestView
	awaitPassiveVaultT3(t, wait, "Ben's signed "+string(state)+" request", func(step context.Context) (bool, error) {
		if err := directory.Sync(step); err != nil {
			return false, err
		}
		requests, err := directory.GetRequests(step, &sidecar.DirectoryRequestFilter{Mine: true})
		for _, item := range requests {
			if item.RequestId == id && item.State == state && item.PushPin != nil && item.Notice != nil {
				match = item
				return true, nil
			}
		}
		return false, err
	})
	return match
}

// Drives the confirming device's directory maintenance through decision readback.
func awaitUserTeam6DecisionNotice(ctx context.Context, t testing.TB, admin *sidecar.DirectoryClient,
	pending *sidecar.DirectoryRequestView, state sidecar.DirectoryRequestState) *sidecar.DirectoryRequestView {
	t.Helper()
	var published *sidecar.DirectoryRequestView
	awaitPassiveVaultT3(t, ctx, "the admin's signed "+string(state)+" notice", func(step context.Context) (bool, error) {
		if err := admin.Sync(step); err != nil {
			return false, fmt.Errorf("read back the admin's directory stream: %w", err)
		}
		view, err := admin.Requests().Get(step, pending.RequestId)
		if err != nil {
			return false, fmt.Errorf("read the exact request on its deciding device: %w", err)
		}
		if view.State == state && view.Notice != nil && view.NoticeVersion > pending.NoticeVersion {
			published = view
			return true, nil
		}
		if _, err := admin.ResumeDecisions(step); err != nil {
			return false, fmt.Errorf("resume the admin's journaled decision: %w", err)
		}
		return false, nil
	})
	return published
}

// Binds Ben's verified notice to the admin's exact decision and original request.
func checkUserTeam6NoticeDecision(t testing.TB, pending, published, observed *sidecar.DirectoryRequestView,
	adminId sidecar.Id, outcome sidecar.DirectoryOutcome) {
	t.Helper()
	notice := observed.Notice
	if observed.NoticeVersion != published.NoticeVersion || observed.NoticeVersion <= pending.NoticeVersion ||
		!proto.Equal(notice, published.Notice) || notice.GetState() != uint32(sidecar.DirectoryNoticeStateDecided) ||
		notice.GetOutcome() != uint32(outcome) || !bytes.Equal(notice.GetRequestId(), pending.RequestId.Bytes()) ||
		!bytes.Equal(notice.GetRequesterSidecarId(), pending.RequesterSidecarId.Bytes()) ||
		notice.GetEntrySeq() != pending.EntrySeq || notice.GetNotAfterMillis() != pending.Request.GetNotAfterMillis() {
		t.Fatalf("Ben did not verify the admin's exact decided notice for outcome %v", outcome)
	}
	if len(notice.GetDecisions()) != 1 || len(observed.Decisions) != 1 {
		t.Fatal("the decided notice and Ben's verified directory must each hold one decision")
	}
	ref, decision := notice.GetDecisions()[0], observed.Decisions[0]
	if !decision.Eligible || !bytes.Equal(ref.GetDeciderSidecarId(), adminId.Bytes()) || decision.DeciderSidecarId != adminId ||
		ref.GetSeq() != decision.Seq || !bytes.Equal(ref.GetHeaderSha256(), decision.HeaderSha256[:]) ||
		!bytes.Equal(decision.Decision.GetRequestId(), pending.RequestId.Bytes()) ||
		!bytes.Equal(decision.Decision.GetRequestEntrySha256(), pending.EntrySha256[:]) || decision.Decision.GetOutcome() != uint32(outcome) {
		t.Fatal("the notice does not reference the exact signed decision Ben read for the original request")
	}
}

// Collects applied grants on one independent config follower.
type userTeam6GrantWatch struct {
	config    *sidecar.ConfigClient
	stateLock sync.Mutex
	entries   map[uint64]*sidecar.SidecarAuthorityEntry
}

// Observes the grant only after each independent follower has verified it.
func watchUserTeam6Grant(t testing.TB, config *sidecar.ConfigClient) *userTeam6GrantWatch {
	t.Helper()
	watch := &userTeam6GrantWatch{config: config, entries: map[uint64]*sidecar.SidecarAuthorityEntry{}}
	t.Cleanup(config.AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
		if entry.Applied && entry.Signed.GetType() == uint32(bridge.SignedType_SIGNED_REPO_GRANT) {
			watch.stateLock.Lock()
			defer watch.stateLock.Unlock()
			watch.entries[entry.Pin.GetVersion()] = entry
		}
	}))
	return watch
}

// Returns the grant this follower verified at the requested log position.
func (self *userTeam6GrantWatch) entry(position uint64) *sidecar.SidecarAuthorityEntry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.entries[position]
}

// Binds the notice's decision to the exact grant on each device's verified log.
func checkUserTeam6Grant(ctx context.Context, t testing.TB, request *sidecar.DirectoryRequestView, signer, repo, subject sidecar.Id,
	requestedExpiryMillis int64, watches ...*userTeam6GrantWatch) {
	t.Helper()
	if len(request.Decisions) != 1 || !request.Decisions[0].Eligible || request.Decisions[0].DeciderSidecarId != signer {
		t.Fatal("Ben did not accept exactly one decision from the authorized phone")
	}
	decision := request.Decisions[0].Decision
	position := decision.GetStatementPosition()
	if position == 0 || len(decision.GetStatementSha256()) != sha256.Size || !bytes.Equal(decision.GetSubject(), subject.Bytes()) {
		t.Fatal("the approved decision does not bind the requested member and grant's hash and position")
	}
	for _, watch := range watches {
		if _, err := watch.config.WaitFor(ctx, position); err != nil {
			t.Fatalf("follow the approved grant at position %d: %v", position, err)
		}
		var entry *sidecar.SidecarAuthorityEntry
		awaitPassiveVaultT3(t, ctx, "the follower's verified repo grant", func(context.Context) (bool, error) {
			entry = watch.entry(position)
			return entry != nil, nil
		})
		wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(entry.Signed)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(wire)
		statementId, err := sidecar.StatementId(wire)
		if err != nil {
			t.Fatal(err)
		}
		pin, ok := watch.config.Log().FindStatement(statementId)
		grant := &protocol.RepoGrant{}
		if !ok || !proto.Equal(pin, entry.Pin) || !bytes.Equal(hash[:], decision.GetStatementSha256()) ||
			len(entry.Signers) != 1 || entry.Signers[0].SidecarId != signer ||
			proto.Unmarshal(entry.Signed.GetBody(), grant) != nil || !bytes.Equal(grant.GetRepoId(), repo.Bytes()) ||
			!bytes.Equal(grant.GetSubject(), subject.Bytes()) || grant.GetRole() != protocol.RepoGrantRole_REPO_GRANT_ROLE_READER ||
			grant.GetExpires() != decision.GetGrantExpiresMillis() ||
			(requestedExpiryMillis > 0 && (grant.GetExpires() == 0 || grant.GetExpires() > requestedExpiryMillis)) {
			t.Fatalf("the decision did not name the phone's exact verified reader grant at position %d", position)
		}
	}
}

// Finds the specific file version inside the app's newly approved repo.
func checkUserTeam6Search(ctx context.Context, t testing.TB, app *sdk.Sidecar, repoId sidecar.Id, sdkRepoId *sdk.Id,
	head *sidecar.EvsFileInfo, expected *sdk.SidecarBytes) {
	t.Helper()
	search := app.GetSearch()
	if search == nil {
		t.Fatal("Ben's phone has no SDK Find surface")
	}
	search.SetConditions(true, true, false)
	search.SetForeground(true)
	s12SdkResult(ctx, t, "use the phone's own verified index for Find", func(callback sdk.SidecarResultCallback) {
		search.SetRemote(sidecar.SearchRemoteOff, callback)
	})
	s12SdkResult(ctx, t, "set the newly approved repo's search policy", func(callback sdk.SidecarResultCallback) {
		search.SetPolicy(sdkRepoId, sidecar.SearchPolicyOnDemand, callback)
	})
	s12SdkResult(ctx, t, "sync the phone's encrypted repo index", func(callback sdk.SidecarResultCallback) {
		search.RunBackgroundSync(5_000, callback)
	})
	cache, err := app.Core().SearchCache()
	if err != nil {
		t.Fatalf("open Ben's own replica index cache: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone's index at the signed content head", func(context.Context) (bool, error) {
		held, err := cache.Ref(repoId, head.RefId)
		if err != nil || held == nil || held.RefVersion != head.HeadVersion || len(held.Files) == 0 {
			return false, err
		}
		status := search.GetStatus(sdkRepoId)
		return status != nil && status.FormatSupported && status.IndexOn && status.LatestFromMillis > 0 &&
			status.Uncovered == 0 && status.Policy == sidecar.SearchPolicyOnDemand && status.Remote == sidecar.SearchRemoteOff, nil
	})
	t.Logf("Ben's phone has its latest signed index through ref version %d", head.HeadVersion)
	repos := sdk.NewIdList()
	repos.Add(sdkRepoId)
	// The fixture has one matching file. A page of two can reach the end
	// with that one row, and exposes any extra result on its first page.
	query := &sdk.SidecarSearchQuery{
		Text: team6Task, RepoIds: repos, Scope: sdk.SidecarSearchScopeLatest, Remote: sdk.SidecarSearchRemoteOff, PageSize: 2,
	}
	hit := readUserTeam6SearchHit(ctx, t, search, query)
	if hit.RepoId == nil || hit.RepoId.String() != sdkRepoId.String() || hit.Path != team6Path || hit.Version != expected.Version ||
		hit.By != "" || hit.Partition != sdk.SidecarSearchPartitionLatest {
		t.Fatal("Ben's local Find hit did not identify Ana's exact signed file version in the approved repo")
	}
	// The index alone confirms a name or a title and leaves a match in the body possible. Ben's phone showed this version of
	// the file before he searched, and a search verifies a hit in what its own device's reads showed (§11.14's confirm row,
	// owner decision 155).
	if hit.State != sdk.SidecarSearchHitVerified {
		t.Fatalf("Ben's exact local Find hit carries state %q, though his phone has read the file", hit.State)
	}
	// a file's name is searched beside its text, so a short file's snippet ends with it
	if text, named := strings.CutSuffix(hit.Snippet, team6Path); !named || strings.TrimSpace(text) != strings.TrimSpace(team6Body) {
		t.Fatalf("Ben's verified Find hit shows %q, which is not the file's text and name", hit.Snippet)
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 15*time.Second)
	defer cancelRead()
	opened := userFindRead(readCtx, t, app.GetEvs(), hit.RepoId, hit.Path, hit.Version)
	if opened.SignerSidecarId == nil || opened.SignerSidecarId.String() != expected.SignerSidecarId.String() ||
		opened.Version != expected.Version || opened.CommitVersion != expected.CommitVersion || !bytes.Equal(opened.Data, expected.Data) {
		t.Fatal("opening Ben's Find hit did not verify the original signed commit, version and contents")
	}
	t.Logf("Ben reopened Ana's exact signed file from a %s local SDK Find hit", hit.State)
}

// Completes one repo-scoped SDK search and keeps its last page state for failures.
func readUserTeam6SearchHit(ctx context.Context, t testing.TB, search *sdk.SidecarSearch, query *sdk.SidecarSearchQuery) *sdk.SidecarSearchHit {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pages, handle := startUserFindSearch(wait, search, query)
	defer handle.Cancel()
	var progress *sdk.SidecarSearchProgress
	var hitCount int
	for {
		select {
		case page := <-pages:
			if page.progress == nil || page.hits == nil {
				t.Fatal("Ben's SDK Find page omitted its hits or progress")
			}
			progress, hitCount = page.progress, page.hits.Len()
			if progress.Code != "" || progress.Waiting != "" {
				t.Fatalf("Ben's SDK Find stopped with code %q and waiting state %q", progress.Code, progress.Waiting)
			}
			if hitCount > 1 || page.done && hitCount != 1 {
				t.Fatalf("Ben's SDK Find returned %d hits after %d/%d partitions, want one exact candidate", hitCount, progress.Searched, progress.Total)
			}
			if page.done {
				hit := page.hits.Get(0)
				if hit == nil {
					t.Fatal("Ben's only SDK Find hit was empty")
				}
				return hit
			}
		case <-wait.Done():
			if progress == nil {
				t.Fatalf("Ben's SDK Find delivered no page after its signed index was ready: %v", wait.Err())
			}
			t.Fatalf("Ben's SDK Find stopped after %d/%d partitions with %d hits: %v", progress.Searched, progress.Total, hitCount, wait.Err())
		}
	}
}

// Reads the exact signed notice independently of the wake queue or SDK view.
func readUserTeam6Notice(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, directory sidecar.Id,
	request *sidecar.DirectoryRequestView, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	info, _ := readUserTeam6NoticeWithBody(ctx, t, evs, directory, request, signer)
	return info
}

// The recovery checkpoint also needs the exact verified EVS bytes, not a
// re-encoding of the decoded notice.
func readUserTeam6NoticeWithBody(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, directory sidecar.Id,
	request *sidecar.DirectoryRequestView, signer sidecar.Id) (*sidecar.EvsFileInfo, []byte) {
	t.Helper()
	if evs == nil {
		t.Fatal("the notice observer has no hosted EVS client")
	}
	var body bytes.Buffer
	notice, err := evs.Repo(directory).ReadHead(ctx, &sidecar.EvsReadArgs{
		RefName: sidecar.DirectoryCardsRefName(), Path: request.NoticePath, Fresh: true,
	}, &body)
	if err != nil || notice == nil || notice.Version != request.NoticeVersion || notice.SignerSidecarId != signer ||
		notice.PushId == (sidecar.Id{}) || notice.RefId == (sidecar.Id{}) || notice.CommitVersion == 0 {
		t.Fatalf("verify the exact signed directory notice in EVS: %v", err)
	}
	decoded, err := sidecar.DirectoryDecodeNotice(body.Bytes())
	if err != nil || !proto.Equal(decoded, request.Notice) {
		t.Fatalf("the signed EVS write did not carry the request's exact notice: %v", err)
	}
	return notice, body.Bytes()
}

// The last live session's cumulative cursor must still precede this dispatch.
func checkUserTeam6SleepingHint(ctx context.Context, t testing.TB, wake *userLifeWakePhone) {
	t.Helper()
	ack, found, err := wake.redis.Get(ctx, pushservice.HintAckKey(wake.clientId))
	if err != nil {
		t.Fatalf("read the sleeping client's in-band hint cursor: %v", err)
	}
	if found {
		order, err := pushservice.CompareStreamId(string(ack), wake.cursor)
		if err != nil || 0 <= order {
			t.Fatalf("in-band cursor %q does not precede dispatched hint %q before reopening: %v", ack, wake.cursor, err)
		}
	}
}

// Leases the approver's exact request prefix and uses the standard app wake
// lifecycle with a real registration and a local APNs vendor.
func startUserTeam6Wake(ctx context.Context, t testing.TB, world *World, phone *userSdkPhone, directory, repo sidecar.Id) *userLifeWakePhone {
	t.Helper()
	host := world.T3().Host()
	identity := phone.app.Core().Identity()
	vendor := newCaseWakeVendor(world, pushservice.WakePlatformApns)
	wake := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), vendor: vendor,
			settled: make(chan *pushservice.WakeSettled, 64),
		},
		phone: phone, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	token := "fixture-team-directory-" + sidecar.NewId().String()
	wake.setToken(ctx, t, token)
	prefix, err := sidecar.DirectoryNoticePrefix(&protocol.RequestTarget{RepoId: repo.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	evs := phone.app.Core().EvsClient()
	if evs == nil {
		t.Fatal("the phone cannot subscribe through its EVS client")
	}
	lease, err := evs.Repo(directory).Subscribe(ctx, &sidecar.EvsSubscribeArgs{
		RefName: sidecar.DirectoryCardsRefName(), Paths: []string{strings.TrimSuffix(prefix, "/")},
	})
	if err != nil {
		t.Fatalf("lease the admin's exact directory request prefix: %v", err)
	}
	t.Cleanup(lease.Close)
	tail, found, err := pushservice.ReadHintTail(ctx, wake.redis, wake.clientId)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		wake.cursor = tail.Id
	}
	sender := startUserLifeWakeSender(ctx, t, world, wake)
	t.Cleanup(sender.Close)
	return wake
}

// Verifies the signed replacement card and Ben's independent view after Ana opts out.
func optOutUserTeam6Runs(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, directoryId sidecar.Id, before *sidecar.EvsHistory,
	record *sidecar.SidecarRecord, publisher, reader *sidecar.DirectoryClient, config *sidecar.ConfigClient,
	anaId, memberId, announcementId sidecar.Id) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	active, err := reader.Get(announcementId, &anaId)
	if err != nil || active == nil || active.Display != sidecar.DirectoryItemActive || active.Key.Kind != sidecar.DirectoryAnnouncementKindRun {
		t.Fatalf("Ben did not see Ana's exact active run before her opt-out: %v", err)
	}
	workers, err := reader.List(&sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindWorker, MemberId: &memberId, ActiveOnly: true})
	if err != nil || len(workers) != 1 || workers[0].SignerSidecarId != anaId {
		t.Fatalf("Ben did not see Ana's active worker before her opt-out: %v", err)
	}
	worker := workers[0]
	if err := publisher.SetRuns(wait, "", sidecar.DirectoryRunClaimsOff); err != nil {
		t.Fatalf("Ana opts out of announcing her runs: %v", err)
	}
	if err := record.Flush(wait); err != nil {
		t.Fatalf("flush Ana's opt-out: %v", err)
	}
	settings := sidecar.DefaultDirectoryCardSettings()
	var content bytes.Buffer
	file, err := evs.Repo(directoryId).ReadHead(wait, &sidecar.EvsReadArgs{
		RefName: sidecar.DirectoryCardsRefName(), Path: before.Path, Fresh: true, MaxByteCount: int64(settings.CardFileByteCount),
	}, &content)
	if err != nil || file == nil || file.RefId != before.RefId || file.SignerSidecarId != anaId ||
		file.Version <= before.Versions[0].Version || file.CommitVersion <= before.HeadVersion {
		t.Fatalf("Ana's opt-out did not publish a newer signed card: %v", err)
	}
	stored, err := sidecar.DirectoryDecodeCard(content.Bytes(), settings)
	if err != nil {
		t.Fatalf("decode Ana's replacement card: %v", err)
	}
	card := stored.Card
	if card.GetSeq() <= worker.Seq || !bytes.Equal(stored.Signed.GetSignerId(), anaId.Bytes()) ||
		!bytes.Equal(card.GetSidecarId(), anaId.Bytes()) || len(card.GetItems()) != 1 || !proto.Equal(card.GetItems()[0], worker.Announcement) {
		t.Fatalf("Ana's replacement card at sequence %d did not keep the exact worker alone", card.GetSeq())
	}
	pin := card.GetAt()
	if _, err := config.WaitForPin(wait, pin.GetVersion()); err != nil {
		t.Fatalf("Ben did not reach the opt-out card's config position %d: %v", pin.GetVersion(), err)
	}
	if _, err := config.Log().StateAt(pin); err != nil {
		t.Fatalf("Ben did not verify the opt-out card's exact config pin at position %d: %v", pin.GetVersion(), err)
	}
	phase := fmt.Sprintf("Ben's verified replacement card at sequence %d", card.GetSeq())
	awaitPassiveVaultT3(t, wait, phase, func(step context.Context) (bool, error) {
		if err := reader.Sync(step); err != nil {
			return false, err
		}
		current, err := reader.Get(worker.Key.AnnouncementId, &anaId)
		if errors.Is(err, sidecar.ErrDirectoryItemNone) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if current.Seq < card.GetSeq() {
			return false, nil
		}
		if current.Seq != card.GetSeq() || current.Display != sidecar.DirectoryItemActive ||
			!proto.Equal(current.PushPin, pin) || !proto.Equal(current.Announcement, worker.Announcement) {
			return false, fmt.Errorf("Ben saw a different worker at card sequence %d", current.Seq)
		}
		if _, err := reader.Get(announcementId, &anaId); !errors.Is(err, sidecar.ErrDirectoryItemNone) {
			if err != nil {
				return false, err
			}
			return false, errors.New("Ben still showed Ana's exact run after verifying the replacement card")
		}
		active, err := reader.List(&sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindRun, MemberId: &memberId, ActiveOnly: true})
		if err != nil {
			return false, err
		}
		if len(active) != 0 {
			return false, fmt.Errorf("Ben still showed %d active runs after verifying the replacement card", len(active))
		}
		return true, nil
	})
	t.Logf("Ben verified Ana's signed replacement card at sequence %d and her opted-out run disappeared", card.GetSeq())
}

// The agent whose run Ana took back claims its next work. The claim is refused, and nothing of it reaches Ben.
func claimUserTeam6OptedOut(ctx context.Context, t testing.TB, ana *sidecart3.T3Device, record *sidecar.SidecarRecord,
	reader *sidecar.DirectoryClient, agent userDayTeamAgent, memberId sidecar.Id) {
	t.Helper()
	projection, err := ana.Sidecar().RecordProjection()
	if err != nil {
		t.Fatal(err)
	}
	claim, err := projection.Append(ctx, &sidecar.RecordAppendArgs{
		Kind: sidecar.RecordKindClaim, RunId: &agent.runId, Targets: []string{"demo.txt"}, Text: team6Task,
	})
	if !errors.Is(err, sidecar.ErrDirectoryRunsClaimsOff) || claim != nil {
		t.Fatalf("a claim after the opt-out: %+v, %v", claim, err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := reader.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := reader.List(&sidecar.DirectoryFilter{Kind: sidecar.DirectoryAnnouncementKindRun, MemberId: &memberId, ActiveOnly: true})
	if err != nil || len(active) != 0 {
		t.Fatalf("Ben sees %d runs of Ana's after her agent's next claim: %v", len(active), err)
	}
}

// Verifies that revoking an observed repo name replaces its live view with a marker.
func revokeUserTeam6Repo(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord,
	publisher, reader *sidecar.DirectoryClient, repoId sidecar.Id) {
	t.Helper()
	// Publish a harmless display name before revoking so that the check has
	// an independently observed readable value to lose.
	published, err := publisher.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{RepoId: repoId, DisplayName: team6RepoName, Confirmed: true})
	if err != nil || published == nil || published.Item == nil {
		t.Fatalf("publish the fixture repo name as a revocation control: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	awaitVersion := func(phase string, version uint64, display sidecar.DirectoryItemDisplay, title string) {
		awaitPassiveVaultT3(t, ctx, phase, func(step context.Context) (bool, error) {
			if err := reader.Sync(step); err != nil {
				return false, err
			}
			item, found := reader.RepoItem(repoId)
			if !found || item.Announcement.GetVersion() < version {
				return false, nil
			}
			if item.Announcement.GetVersion() != version || item.Display != display || item.Announcement.GetWhat().GetTitle() != title ||
				!bytes.Equal(item.SignerSidecarId.Bytes(), published.Item.GetWho().GetSidecarId()) {
				return false, fmt.Errorf("the signed repo view at version %d did not match its expected display %s", item.Announcement.GetVersion(), display)
			}
			return true, nil
		})
	}
	awaitVersion("the original signed repo name", published.Item.GetVersion(), sidecar.DirectoryItemActive, team6RepoName)
	revoked, err := publisher.RevokeRepo(ctx, &sidecar.DirectoryRevokeArgs{RepoId: repoId, Confirmed: true})
	if err != nil || revoked == nil || revoked.MarkerVersion <= published.Item.GetVersion() {
		t.Fatalf("revoke the published fixture name: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	awaitVersion("the signed private marker after revoking the repo name", revoked.MarkerVersion, sidecar.DirectoryItemPrivate, "")
	t.Log("Ben verified the signed repo name and its replacement private marker")
}
