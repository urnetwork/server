//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// START-7's hosted native daemon case exercises project selection and device
// logout on one laptop enrolled in a personal network and an employer's team.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// After the native restart, each network has a separately signed note at the same path.
func TestE2eUserStart7(t *testing.T) {
	qualification := readUserStart7Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStartSelection(t, userStart7WorksOn, qualification, nil)
}

// How the laptop's membership of acme ends.
type userStart7End int

const (
	// The whole case: she has mail and a record in both networks, leaves acme, and works on in her own after a restart.
	userStart7WorksOn userStart7End = iota
	// Another of her devices removes the laptop from acme while its daemon is stopped.
	userStart7Removed
)

// Exercises the one laptop's actual native network selection, desktop search and signed logout. cut, nil for none, is
// the fault of a chaos run that ends in userStart7Removed.
func runUserStartSelection(t *testing.T, end userStart7End, qualification *userStart7Qualification, cut func(world *World)) {
	verifyRestartWrite := end == userStart7WorksOn
	closing := newCaseClose(t, "START-7", nil)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "the native fixture")
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range hosts.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and ur with the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") || !strings.HasSuffix(apiOrigin.Host, ".example") {
		t.Fatal("the native fixture requires a synthetic API origin")
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		// the mail edges take the networks' names under the root the DNS gives them
		settings.Hosts.TlsEdgeRoot, settings.Hosts.MxRouteRoot = clientSettings.UserRoot, clientSettings.UserRoot
		settings.Hosts.MxPlatformRoot, settings.Hosts.SmtpRoot = clientSettings.UserRoot, clientSettings.UserRoot
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		settings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		timeout := 4 * time.Minute
		if verifyRestartWrite {
			settings.Blocks = userMailWorldBlocks()
			timeout = 8 * time.Minute
		}
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()

		cleo, err := world.NewPerson(ctx, "cleo")
		if err != nil {
			t.Fatalf("create Cleo's account: %v", err)
		}
		personalNetwork, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
			Name: "cleo", NetworkId: cleo.PersonalNetworkId, OwnerUserId: cleo.UserId,
			OwnerMemberId: sidecar.Id(cleo.UserId), Root: cleo.PersonalRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		// the case is told on hosted, and a new person's network is on Community until it has a plan
		if err := worldNameHostedStore(ctx, personalNetwork.NetworkId, true); err != nil {
			t.Fatal(err)
		}
		personalDeviceCount := 1
		if verifyRestartWrite {
			// her mail comes in at a device that is always on
			personalDeviceCount = 2
		}
		personalDevices, err := personalNetwork.AddSidecars(ctx, personalDeviceCount, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := personalNetwork.Bootstrap(ctx, personalDevices[0]); err != nil {
			t.Fatal(err)
		}
		if err := personalNetwork.Admit(ctx, personalDevices[1:]); err != nil {
			t.Fatal(err)
		}
		personal := &WorldNetwork{T3Network: personalNetwork, Clients: personalDevices}
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "acme"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		work, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open Acme's team: %v", err)
		}
		invite, err := work.Invite(ctx, work.Owner, work.WorldNetwork.Owner(), cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := work.Accept(ctx, cleo, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := work.AdmitMember(ctx, work.WorldNetwork.Owner(), member); err != nil {
			t.Fatal(err)
		}
		if err := work.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		workDevices, err := work.AddMemberDevices(ctx, member, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		if member.UserId != personal.OwnerUserId || member.MemberId == personal.MemberId() {
			t.Fatal("the fixture needs one person with distinct memberships in two networks")
		}

		const name = "notes"
		const path = "notes.txt"
		const sharedTerm = "fjordreview"
		const personalTerm = "personalginkgo"
		const workTerm = "workplacequartz"
		personalRepo := createUserStartSelectionRepo(ctx, t, personal, personal.MemberId(), name)
		workRepo := createUserStartSelectionRepo(ctx, t, work.WorldNetwork, member.MemberId, name)
		personalKey, err := worldKeysAwaitGeneration(ctx, personal.Owner(), personalRepo.RepoId(), 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		workKey, err := worldKeysAwaitGeneration(ctx, workDevices[0], workRepo.RepoId(), 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		if personalRepo.RepoId() == workRepo.RepoId() || personalKey.GroupId() == workKey.GroupId() ||
			bytes.Equal(personalKey.Commitment(), workKey.Commitment()) {
			t.Fatal("the equally named repos do not have distinct identities and key commitments")
		}
		reader, err := workDevices[0].EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		workReader := reader.Repo(workRepo.RepoId())
		workReaderCore := workDevices[0].Sidecar()
		const personalBody = "Cleo's personal weekend notes " + sharedTerm + " " + personalTerm + "\n"
		const workBody = "Acme's internal planning notes " + sharedTerm + " " + workTerm + "\n"
		personalWrite := writeUserStartSelectionRepo(ctx, t, personalRepo, path, personalBody)
		workWrite := writeUserStartSelectionRepo(ctx, t, workRepo, path, workBody)
		personalRef := userStartSelectionPublishedIndex(ctx, t, personalRepo)
		workRef := userStartSelectionPublishedIndex(ctx, t, workRepo)
		workSigner := work.WorldNetwork.Owner().Sidecar().Identity().SidecarId
		personalSigner := personal.Owner().Sidecar().Identity().SidecarId
		var verified bytes.Buffer
		info, err := workReader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &verified)
		if err != nil || info == nil || info.PushId != workWrite.PushId || info.SignerSidecarId != workSigner || verified.String() != workBody {
			t.Fatalf("Cleo's other work device did not independently verify Acme's file: %v", err)
		}

		personalLabel, err := model.EnsureNetworkLabel(ctx, personal.NetworkId, clientSettings.UserRoot)
		if err != nil {
			t.Fatal(err)
		}
		workLabel, err := model.EnsureNetworkLabel(ctx, work.NetworkId, clientSettings.UserRoot)
		if err != nil {
			t.Fatal(err)
		}
		if personalLabel == "" || workLabel == "" || workLabel == personalLabel {
			t.Fatal("the hosted networks need distinct allocated labels")
		}
		home := t.TempDir()
		personalProject := userStartSelectionProject(t, home, "personal", personalLabel)
		workProject := userStartSelectionProject(t, home, "work", workLabel)
		neutralProject := userStartSelectionProject(t, home, "neutral", "")
		sideSettings := defaultUserStart7Settings()
		personalSide := &userStart7Side{
			settings: sideSettings, name: "her own network", reader: personalDevices[0], writer: personalDevices[0], networkId: personal.NetworkId, repo: personalRepo, key: personalKey,
			label: personalLabel, domain: personalLabel + "." + strings.TrimSuffix(clientSettings.UserRoot, "."), project: personalProject,
			path: path, body: personalBody, note: "The boots order is personalheather.", log: sidecar.RecordProjectionLogVault,
		}
		// a note a harness makes at a team goes to the team's directory
		workSide := &userStart7Side{
			settings: sideSettings, name: "acme", reader: workDevices[0], writer: work.WorldNetwork.Owner(), networkId: work.NetworkId, repo: workRepo, key: workKey,
			label: workLabel, domain: workLabel + "." + strings.TrimSuffix(clientSettings.UserRoot, "."), project: workProject,
			path: path, body: workBody, note: "The review figures are workplaceslate.", log: sidecar.RecordProjectionLogDirectory,
		}
		if verifyRestartWrite {
			openUserStart7Mail(ctx, t, world, personal, work, personalSide, workSide)
			t.Log("Cleo has one message at her own address and one at acme")
		}
		profile := newUserStartSelectionProfile(t, binary, world, clientSettings, home)
		profile.log = filepath.Join(home, "ur-daemon.log")
		// after the daemons have ended, which the defers below see to
		defer logUserStart7Daemon(t, profile.log)
		native := startUserStartSelectionDaemon(ctx, t, profile)
		defer native.close()
		if err := native.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		unlockUserStartSelectionKeyFile(ctx, t, native, neutralProject)
		t.Log("Cleo opened the native daemon's keychain on its terminal")
		personalBinding := enrollUserStartSelectionNetwork(ctx, t, native, world, personal, cleo.PersonalRoot)
		approveUserStartSelectionDevice(ctx, t, personal.Owner(), personalBinding, personal.MemberId())
		awaitUserStartSelectionNetworks(ctx, t, native, personalBinding)
		t.Log("Cleo's laptop follows the personal network")

		workBinding := enrollUserStartSelectionNetwork(ctx, t, native, world, work.WorldNetwork, member.Root)
		approveUserStartSelectionDevice(ctx, t, workDevices[0], workBinding, member.MemberId)
		awaitUserStartSelectionNetworks(ctx, t, native, personalBinding, workBinding)
		t.Log("Cleo's native daemon has two independently admitted network identities")
		personalSide.binding, workSide.binding = personalBinding, workBinding
		requireUserStart7Apart(t, personalSide, workSide)
		// These two clients of the laptop end: a pairing binds a new client, of generation n+1, to the same identity (DESIGN
		// 5.4, 5.8), and the entry that removes a device ends its client (5.15, D-CORE-29)
		expectUserStart7Ended(ctx, t, closing, "the laptop in acme's network", workBinding, work.NetworkId)
		expectUserStart7Ended(ctx, t, closing, "the laptop in her own network", personalBinding, personal.NetworkId)

		// The bare project has no default. Both labelled projects select only
		// their own repo and file, including the version and signing device.
		userStartSelectionMcpRefusal(ctx, t, native, neutralProject, "several networks: name one of", personalLabel, workLabel)
		closing.Screens().Showed("Cleo's laptop", "personal note",
			checkUserStartSelectionRepo(ctx, t, native, personalProject, personalRepo.RepoId(), workRepo.RepoId(), path, personalBody, personalSigner, personalWrite))
		closing.Screens().Showed("Cleo's laptop", "work note",
			checkUserStartSelectionRepo(ctx, t, native, workProject, workRepo.RepoId(), personalRepo.RepoId(), path, workBody, workSigner, workWrite))
		closing.Screens().Says("Cleo's laptop", "work note", strings.TrimSpace(workBody))
		t.Log("the two .ur files selected distinct signed notes, and the unconfigured folder asked which network to use")
		if end == userStart7Removed {
			away, after := runUserStart7Removed(ctx, t, closing, native, profile, neutralProject, personalSide, workSide, func() {
				if cut != nil {
					cut(world)
				}
			})
			personalSide.checkLog(ctx, t, closing, workSide)
			workSide.checkLog(ctx, t, closing, personalSide)
			capture := world.T3().Net().Capture()
			closing.Plant(capture, "personal note", personalTerm)
			closing.Plant(capture, "work notes", workTerm)
			closing.Screens().Reads("Cleo's work device", "work notes", func(ctx context.Context) (string, error) {
				var content bytes.Buffer
				_, err := workReader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
				return content.String(), err
			})
			closing.Screens().Says("Cleo's work device", "work notes", away)
			closing.expect(&caseNetwork{
				network: personal.T3Network, client: personal.Owner().Follower().Client(),
				deviceNames: map[sidecar.Id]string{personalSigner: "Cleo's desktop", personalBinding.SidecarId: "Cleo's laptop"},
				files: []*caseRepoFile{
					{repo: personalRepo, path: path, versions: []*caseFileWrite{{deviceName: "Cleo's desktop", byteCount: len(personalBody)}}},
					{repo: personalRepo, path: userStart7AfterPath, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: len(after)}}},
				},
				statements: []string{"repo_create by Cleo's desktop", "repo_grant by Cleo's desktop", "sidecar_admit by Cleo's desktop"},
			}, &caseNetwork{
				network: work.T3Network, client: workDevices[0].Follower().Client(),
				deviceNames: map[sidecar.Id]string{
					workSigner: "Ana's laptop", workReaderCore.Identity().SidecarId: "Cleo's work device", workBinding.SidecarId: "Cleo's laptop",
				},
				files: []*caseRepoFile{{repo: workReader, path: path, versions: []*caseFileWrite{
					{deviceName: "Ana's laptop", byteCount: len(workBody)}, {deviceName: "Ana's laptop", byteCount: len(away)},
				}}},
				statements: []string{
					"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
					"repo_create by Ana's laptop", "repo_grant by Ana's laptop",
					"sidecar_admit by Cleo's work device", "sidecar_revoke by Cleo's work device",
				},
			})
			closing.finish(ctx, t)
			return
		}

		personalSearch := userStartSelectionSearch{networkId: personalBinding.NetworkId, repoId: personalRepo.RepoId(), refId: personalRef, otherRepoId: workRepo.RepoId(),
			path: path, write: personalWrite, text: sharedTerm, excludedTexts: []string{workTerm}}
		workSearch := userStartSelectionSearch{networkId: workBinding.NetworkId, repoId: workRepo.RepoId(), refId: workRef, otherRepoId: personalRepo.RepoId(),
			path: path, write: workWrite, text: sharedTerm, excludedTexts: []string{personalTerm}}
		userStartSelectionToolRefusal(ctx, t, native, neutralProject, "search", map[string]any{"query": sharedTerm},
			"several networks: name one of", personalLabel, workLabel)
		personalSearch.sync(ctx, t, native, personalProject)
		workSearch.sync(ctx, t, native, workProject)
		personalSearch.check(ctx, t, native, personalProject)
		workSearch.check(ctx, t, native, workProject)
		t.Log("the daemon's control search in each project found its own copy of the shared term and omitted the other project's term and coverage")

		personalApp := openUserStartSelectionRemote(t, native)
		defer closeUserStartSelectionRemote(t, personalApp)
		query := &sdk.SidecarSearchQuery{Text: sharedTerm, Scope: sdk.SidecarSearchScopeLatest}
		if page := readUserStartSelectionRemote(ctx, t, personalApp, query); page.progress.Code != sdk.SidecarSearchCodeUnavailable || page.hits.Len() != 0 {
			t.Fatalf("the unpaired desktop app chose a network: %s, %d hits", page.progress.Code, page.hits.Len())
		}
		personalSpace := home2PairNetworkSpace(t, world, apiOrigin)
		defer personalSpace.Close()
		// A NetworkSpace owns its device's API token. Both spaces reach the
		// same fixture ingress while each keeps its own signed-in account.
		strategy := connect.DefaultClientStrategySettings()
		strategy.EnableResilient = false
		workSpace := sdk.NewNetworkSpaceWithUrls(ctx, personalSpace.GetApiUrl(), personalSpace.GetPlatformUrl(), strategy)
		defer workSpace.Close()
		personalDesk := newUserStartSelectionDesktop(ctx, t, personalSpace, cleo.PersonalRoot)
		defer closeUserStartSelectionDesktop(t, personalDesk)
		workDesk := newUserStartSelectionDesktop(ctx, t, workSpace, member.Root)
		defer closeUserStartSelectionDesktop(t, workDesk)
		workApp := openUserStartSelectionRemote(t, native)
		defer closeUserStartSelectionRemote(t, workApp)
		pairedPersonal := pairUserStartSelectionRemote(ctx, t, personalApp, personalDesk, personalBinding, personal.MemberId())
		pairedWork := pairUserStartSelectionRemote(ctx, t, workApp, workDesk, workBinding, member.MemberId)
		// this one ends too, with the logout below
		expectUserStart7Ended(ctx, t, closing, "the paired laptop in acme's network", pairedWork, work.NetworkId)
		awaitUserStartSelectionNetworks(ctx, t, native, personalBinding, workBinding)
		personalSearch.checkRemote(ctx, t, personalApp)
		workSearch.checkRemote(ctx, t, workApp)
		t.Log("two desktop views paired to the same daemon searched their own independently admitted networks")
		if verifyRestartWrite {
			personalSide.app, workSide.app = personalApp, workApp
			const asks = "several networks: name one of"
			for _, tool := range []string{"mail_aliases", "record_query"} {
				userStartSelectionToolRefusal(ctx, t, native, neutralProject, tool, map[string]any{}, asks, personalLabel, workLabel)
			}
			sides := [][2]*userStart7Side{{personalSide, workSide}, {workSide, personalSide}}
			for _, side := range sides {
				side[0].readHarness(ctx, t, native, side[1])
				// a daemon makes a person's vault on their own act alone: here, opening a note to edit it
				side[0].readApp(ctx, t, closing, side[1])
				side[0].record(ctx, t, native)
			}
			// only now does each of them know what the other one has
			for _, side := range sides {
				side[0].readRecord(ctx, t, closing, native, side[1])
				side[0].requireShut(t, side[1])
			}
			t.Log("the app and the harness showed each network's mail, addresses, files and record, and none of the other's")
		}
		qualification.checkNote(ctx, t, world, userStart7BeforeLogout, workReaderCore, workReader, path, workBody, workWrite, workSigner)

		var remainingWorkClientIds map[server.Id]bool
		if verifyRestartWrite {
			remainingWorkClientIds, err = worldNetworkActiveClientIds(ctx, work.NetworkId)
			if err != nil || !remainingWorkClientIds[server.Id(pairedWork.ClientId)] {
				t.Fatalf("the laptop's paired work client did not stand before logout: %v", err)
			}
			delete(remainingWorkClientIds, server.Id(workBinding.ClientId))
			delete(remainingWorkClientIds, server.Id(pairedWork.ClientId))
		}
		logout := runUserStartSelectionTerminal(ctx, t, native, workProject, "logout", "delete its keys for the network?", "y")
		if !strings.Contains(logout, "logged out") {
			t.Fatal("the native CLI did not acknowledge work logout")
		}
		awaitUserStartSelectionNetworks(ctx, t, native, personalBinding)
		workConfig := workDevices[0].Follower().Client()
		if err := workConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		workState := workConfig.State()
		row := workState.SidecarRow(workBinding.SidecarId)
		if row == nil || row.GetRevokedAt() == 0 {
			t.Fatal("Cleo's other work device did not verify the laptop's signed logout")
		}
		var logoutPin *bridge.AuthPin
		if verifyRestartWrite {
			logoutPin = verifyUserStartSelectionSignedLogout(ctx, t, workState, pairedWork, row.GetRevokedAt())
		}
		userStartSelectionMcpRefusal(ctx, t, native, workProject, "no network of this client goes by that name: one of", personalLabel)
		userStartSelectionToolRefusal(ctx, t, native, workProject, "search", map[string]any{"query": sharedTerm},
			"no network of this client goes by that name: one of", personalLabel)
		if page := readUserStartSelectionRemote(ctx, t, workApp, query); page.progress.Code != sdk.SidecarSearchCodeUnavailable || page.hits.Len() != 0 {
			t.Fatalf("the removed desktop network retained a search result: %s, %d hits", page.progress.Code, page.hits.Len())
		}
		if verifyRestartWrite {
			const gone = "no network of this client goes by that name: one of"
			for _, tool := range []string{"mail_aliases", "record_query"} {
				userStartSelectionToolRefusal(ctx, t, native, workProject, tool, map[string]any{}, gone, personalLabel)
			}
			workSide.requireGone(t, personalSide)
		}
		const personalUpdateTerm = "personalthimble"
		const personalUpdate = "Cleo's new personal notes after leaving work " + sharedTerm + " " + personalUpdateTerm + "\n"
		personalWrite = writeUserStartSelectionRepo(ctx, t, personalRepo, path, personalUpdate)
		closing.Screens().Showed("Cleo's laptop", "personal note after the logout",
			checkUserStartSelectionRepo(ctx, t, native, personalProject, personalRepo.RepoId(), workRepo.RepoId(), path, personalUpdate, personalSigner, personalWrite))
		checkUserStartSelectionRepo(ctx, t, native, neutralProject, personalRepo.RepoId(), workRepo.RepoId(), path, personalUpdate, personalSigner, personalWrite)
		personalSearch.write, personalSearch.text = personalWrite, personalUpdateTerm
		personalSearch.excludedTexts = append(personalSearch.excludedTexts, personalTerm)
		personalSearch.sync(ctx, t, native, personalProject)
		personalSearch.check(ctx, t, native, personalProject)
		personalSearch.check(ctx, t, native, neutralProject)
		personalSearch.checkRemote(ctx, t, personalApp)
		if verifyRestartWrite {
			personalSide.body = personalUpdate
			personalSide.readHarness(ctx, t, native, workSide)
			personalSide.readRecord(ctx, t, closing, native, workSide)
			personalSide.readApp(ctx, t, closing, workSide)
		}
		t.Log("after work logout, its desktop view refused search and the personal desktop view found the new personal file")
		t.Log("signed work logout removed only the work device, and both personal entry points verified a new signed personal file")

		closeUserStartSelectionRemote(t, workApp)
		closeUserStartSelectionRemote(t, personalApp)
		native.close()
		const restartedPath = userStart7AfterPath
		const workAfterStop = "Acme's notes from a standing work device\n"
		const personalAfterRestart = "Cleo's notes signed after reopening her personal project\n"
		var workAfterStopWrite *sidecar.EvsWriteResult
		if verifyRestartWrite {
			workAfterStopWrite = writeUserStartSelectionRepo(ctx, t, workRepo, restartedPath, workAfterStop)
			qualification.checkNote(ctx, t, world, userStart7WhileStopped, workReaderCore, workReader,
				restartedPath, workAfterStop, workAfterStopWrite, workSigner)
		}
		restarted := startUserStartSelectionDaemon(ctx, t, profile)
		defer restarted.close()
		if verifyRestartWrite {
			if err := restarted.waitReady(ctx); err != nil {
				t.Fatalf("start the returning laptop's private daemon: %v", err)
			}
			unlockUserStartSelectionKeyFile(ctx, t, restarted, neutralProject)
		}
		awaitUserStartSelectionNetworks(ctx, t, restarted, personalBinding)
		userStartSelectionMcpRefusal(ctx, t, restarted, workProject, "no network of this client goes by that name: one of", personalLabel)
		checkUserStartSelectionRepo(ctx, t, restarted, personalProject, personalRepo.RepoId(), workRepo.RepoId(), path, personalUpdate, personalSigner, personalWrite)
		personalSearch.check(ctx, t, restarted, personalProject)
		t.Log("a fresh native daemon on the same profile reopened only Cleo's personal network")
		if verifyRestartWrite {
			verifyUserStartSelectionRestartBinding(ctx, t, pairedPersonal)
			userStartSelectionToolRefusal(ctx, t, restarted, workProject, "evs_write", map[string]any{
				"repo": workRepo.RepoId().String(), "path": restartedPath, "content": "A new laptop note\n", "base_version": 0,
			}, "no network of this client goes by that name: one of", personalLabel)
			personalAfterRestartWrite := writeUserStartSelectionRestartNote(ctx, t, restarted, neutralProject,
				personalRepo, pairedPersonal, restartedPath, personalAfterRestart)
			fenced := mcp.McpUntrustedBegin + "\n" + personalAfterRestart + "\n" + mcp.McpUntrustedEnd
			checkUserStartSelectionRepoContent(ctx, t, restarted, personalProject, personalRepo.RepoId(), workRepo.RepoId(),
				restartedPath, fenced, pairedPersonal.SidecarId, personalAfterRestartWrite, mcp.McpTrustUntrusted)
			qualification.checkNote(ctx, t, world, userStart7AfterRestart, personal.Owner().Sidecar(), personalRepo,
				restartedPath, personalAfterRestart, personalAfterRestartWrite, pairedPersonal.SidecarId)

			verified.Reset()
			workInfo, err := workReader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: restartedPath, Fresh: true}, &verified)
			if err != nil || workInfo == nil || verified.String() != workAfterStop || workInfo.PushId != workAfterStopWrite.PushId ||
				workInfo.SignerSidecarId != workSigner || workInfo.CommitVersion != workAfterStopWrite.Version {
				t.Fatalf("Cleo's other work device did not verify the distinct work note: %v", err)
			}
			active, err := worldNetworkActiveClientIds(ctx, work.NetworkId)
			if err != nil || !maps.Equal(active, remainingWorkClientIds) {
				t.Fatalf("restart and personal use did not preserve exactly the remaining work clients: %v", err)
			}
			if err := workConfig.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			workState = workConfig.State()
			if row := workState.SidecarRow(pairedWork.SidecarId); row == nil || row.GetRevokedAt() != logoutPin.GetVersion() ||
				!workState.OnChain(logoutPin) {
				t.Fatal("the independent work device lost the exact signed logout after restart")
			}
			t.Log("independent devices verified separate work and personal notes after restart and the original signed work logout")
		}
		if qualification != nil {
			qualification.finish(t, world)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "personal note", personalTerm)
		closing.Plant(capture, "personal note's update", personalUpdateTerm)
		closing.Plant(capture, "work notes", workTerm)
		screens := closing.Screens()
		screens.Reads("Cleo's work device", "work notes", func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := workReader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says("Cleo's work device", "work notes", workBody)
		screens.Showed("Cleo's laptop", "work logout", logout)
		screens.Says("Cleo's laptop", "work logout", "logged out")
		screens.Says("Cleo's laptop", "personal note", personalTerm)
		screens.Says("Cleo's laptop", "personal note after the logout", personalUpdateTerm)
		personalFiles := []*caseRepoFile{{repo: personalRepo, path: path, versions: []*caseFileWrite{
			{deviceName: "Cleo's desktop", byteCount: len(personalBody)}, {deviceName: "Cleo's desktop", byteCount: len(personalUpdate)},
		}}}
		workFiles := []*caseRepoFile{{repo: workReader, path: path, versions: []*caseFileWrite{{deviceName: "Ana's laptop", byteCount: len(workBody)}}}}
		personalNames := map[sidecar.Id]string{personalSigner: "Cleo's desktop", personalBinding.SidecarId: "Cleo's laptop"}
		personalStatements := []string{"repo_create by Cleo's desktop", "repo_grant by Cleo's desktop", "sidecar_admit by Cleo's desktop"}
		workStatements := []string{
			"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop",
			"sidecar_admit by Cleo's work device", "sidecar_revoke by Cleo's laptop",
		}
		personalDraws := map[string]int64{}
		if verifyRestartWrite {
			personalFiles = append(personalFiles, &caseRepoFile{repo: personalRepo, path: restartedPath,
				versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: len(personalAfterRestart)}}})
			workFiles = append(workFiles, &caseRepoFile{repo: workReader, path: restartedPath,
				versions: []*caseFileWrite{{deviceName: "Ana's laptop", byteCount: len(workAfterStop)}}})
			personalSide.checkLog(ctx, t, closing, workSide)
			workSide.checkLog(ctx, t, closing, personalSide)
			personalSide.atClose(closing, world)
			workSide.atClose(closing, world)
			personalNames[personalDevices[1].Sidecar().Identity().SidecarId] = "Cleo's home server"
			// the mail was opened before the laptop joined, and the laptop is the first to open a file for her in each
			// network, for whose drafts it makes her vault there
			personalStatements = []string{
				"sidecar_admit by Cleo's desktop", "repo_create by Cleo's desktop", "repo_grant by Cleo's desktop",
				"repo_create(mailcfg) by Cleo's desktop", "repo_create(mailbox) by Cleo's desktop",
				"sidecar_admit by Cleo's desktop", "repo_create(vault) by Cleo's laptop",
			}
			workStatements = []string{
				"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"repo_create by Ana's laptop", "repo_grant by Ana's laptop",
				"repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop", "repo_create(mailbox) by Cleo's work device",
				"sidecar_admit by Cleo's work device", "repo_create(vault) by Cleo's laptop", "sidecar_revoke by Cleo's laptop",
			}
			personalDraws[sidecar.QuotaMeterMx] = int64(len(personalSide.message))
		}
		// the mail edge's streams reach a mail receiver in each network
		closing.expect(&caseNetwork{
			network: personal.T3Network, client: personal.Owner().Follower().Client(), reached: true,
			deviceNames: personalNames, files: personalFiles, draws: personalDraws, statements: personalStatements,
		}, &caseNetwork{
			network: work.T3Network, client: workConfig, reached: true,
			deviceNames: map[sidecar.Id]string{
				workSigner: "Ana's laptop", workReaderCore.Identity().SidecarId: "Cleo's work device", workBinding.SidecarId: "Cleo's laptop",
			},
			files: workFiles, statements: workStatements,
		})
		closing.finish(ctx, t)
	})
}

// Accounts for what the other devices of networkId were still sending who, the client that binding names, as it ended. The
// bound is each device's own (expectUserNetUnsent): up to three sequences wait side by side, each its 30 seconds once, and a
// fourth where the session's handshake was still open. A device that called the ended client again after those would be over
// it. Call it while the client stands.
func expectUserStart7Ended(ctx context.Context, t testing.TB, closing *caseClose, who string, binding *sidecar.SidecarIdentityBinding, networkId server.Id) {
	t.Helper()
	expectUserNetUnsent(ctx, t, closing, who, &userVariantNative{Binding: binding}, networkId)
	senders, err := worldNetworkActiveClientIds(ctx, networkId)
	if err != nil {
		t.Fatalf("who may still open a session with %s: %v", who, err)
	}
	for sender := range senders {
		if sender == server.Id(binding.ClientId) {
			continue
		}
		if err := closing.Surprises().Expect("the device "+sender.String()+" was still opening a session with "+who, sidecartest.CaseSurpriseError,
			`\[tls\]`+sender.String()+` client c=false `+binding.ClientId.String()+caseHandshakeUnanswered, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
}

// The note she writes once the laptop's daemon is up again.
const userStart7AfterPath = "after-restart.txt"

const (
	userStart7BeforeLogout = "after pairing and before Work logout"
	userStart7WhileStopped = "while the native laptop is stopped"
	userStart7AfterRestart = "after the Personal note is signed on the restarted laptop"
)

// The stock seed selects one authorized note read within the device lifecycle.
type userStart7Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
	completed  bool
}

// Ad hoc native replays keep the original journey when no cadence is selected.
func readUserStart7Qualification(t testing.TB) *userStart7Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("START-7 scheduled runs require the hosted stack, an explicit chaos mode and a decimal seed")
	}
	checkpoints := [...]string{userStart7BeforeLogout, userStart7WhileStopped, userStart7AfterRestart}
	return &userStart7Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The same standing reader verifies an acknowledged note before the
// interruption and after EVS restarts on its existing private stores.
func (self *userStart7Qualification) checkNote(ctx context.Context, t testing.TB, world *World, checkpoint string,
	reader *sidecar.Sidecar, repo *sidecar.EvsRepo, path, expected string, write *sidecar.EvsWriteResult, signer sidecar.Id,
) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	identity := reader.Identity()
	if self.verified || identity == nil || !reader.Admitted() || identity.SidecarId == signer ||
		write == nil || write.PushId == (sidecar.Id{}) || write.PathVersion == 0 || write.Version == 0 {
		t.Fatal("the selected START-7 checkpoint needs an independent admitted reader and an acknowledged note")
	}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(step, &sidecar.EvsReadArgs{Path: path, Version: write.PathVersion,
			Fresh: true, MaxByteCount: int64(len(expected))}, &body)
		return info, body.String(), err
	}
	verify := func() sidecar.Id {
		t.Helper()
		file, body, err := read()
		if err != nil || file == nil || file.RefId == (sidecar.Id{}) || file.Path != path || body != expected ||
			file.PushId != write.PushId || file.CommitVersion != write.Version || file.Version != write.PathVersion ||
			file.SignerSidecarId != signer {
			t.Fatalf("the independent reader did not verify the acknowledged note and its signature %s: %v", checkpoint, err)
		}
		return file.RefId
	}
	refId := verify()
	if self.chaos {
		evs := world.Block(WorldBlockEvs)
		if evs == nil || evs.RunCount() != 1 {
			t.Fatal("the START-7 checkpoint needs the original private EVS run")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop private EVS for the selected START-7 checkpoint: %v", err)
		}
		file, body, err := read()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || body != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("the admitted reader did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("private EVS changed before the admitted reader observed its outage")
		}
		t.Logf("START-7 independent reader observed a retryable EVS 503 with zero bytes %s", checkpoint)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restore private EVS on its existing stores: %v", err)
		}
		if evs.RunCount() != 2 || verify() != refId {
			t.Fatal("the independent reader did not recover the original signed ref after exactly one EVS restart")
		}
		self.faults++
	}
	t.Logf("START-7 independent reader verified the same signed note %s", checkpoint)
	self.verified = true
}

// The original pairing, logout and laptop restart must finish with this read.
func (self *userStart7Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !self.verified || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("START-7 selected read completed=%t with %d EVS outages, expected %d and the original GKM run",
			self.verified, self.faults, wantFaults)
	}
	self.completed = true
}

// The stock runner receives a qualification marker after the case and cleanup.
func (self *userStart7Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("START-7 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-7","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// Verifies the issuer's stored logout entry against the laptop's work key and the other device's applied chain.
func verifyUserStartSelectionSignedLogout(ctx context.Context, t testing.TB, state *sidecar.ConfigState,
	binding *sidecar.SidecarIdentityBinding, position uint64,
) *bridge.AuthPin {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatalf("open the private hosted work log: %v", err)
	}
	page, err := sequencer.Read(ctx, server.Id(binding.NetworkId), position-1)
	if err != nil || page == nil || len(page.Entries) == 0 {
		t.Fatalf("read the work logout entry independently: %v", err)
	}
	entry := &bridge.AuthEntry{}
	if err := proto.Unmarshal(page.Entries[0], entry); err != nil || entry.GetN() != position || entry.GetKind() != bridge.AuthEntryKindStatement {
		t.Fatal("the work device's revocation position did not contain a signed statement")
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(entry.GetBody(), signed); err != nil || !bytes.Equal(signed.GetSignerId(), binding.SidecarId.Bytes()) {
		t.Fatal("the work logout statement did not name the enrolled laptop as signer")
	}
	if err := bridge.VerifySigned(signed, bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_SIDECAR_REVOKE,
		bridge.SignedKeyAlgDouble, binding.IdentityPublicKey); err != nil {
		t.Fatalf("verify the work laptop's own signature on logout: %v", err)
	}
	revoke := &bridge.SidecarRevoke{}
	if err := proto.Unmarshal(signed.GetBody(), revoke); err != nil ||
		!bytes.Equal(revoke.GetHeader().GetNetworkId(), binding.NetworkId.Bytes()) ||
		!bytes.Equal(revoke.GetSidecarId(), binding.SidecarId.Bytes()) ||
		revoke.GetReason() != bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED {
		t.Fatal("the signed logout did not revoke only the laptop's work identity")
	}
	chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
	pin := &bridge.AuthPin{Version: position, Chain: chain[:]}
	if err != nil || !state.OnChain(pin) || !state.OnChain(revoke.GetHeader().GetAt()) {
		t.Fatalf("the work peer did not verify the exact logout and its authorization pin: %v", err)
	}
	return pin
}

// Checks that reopening the native profile kept the signed personal device and its active paired client.
func verifyUserStartSelectionRestartBinding(ctx context.Context, t testing.TB, expected *sidecar.SidecarIdentityBinding) {
	t.Helper()
	bound := model.GetSidecarIdentity(ctx, server.Id(expected.NetworkId), server.Id(expected.SidecarId), 0)
	if bound == nil || bound.Status != model.SidecarIdentityStatusActive {
		t.Fatal("the laptop's personal binding is not active after restart")
	}
	actual, err := sidecar.VerifySidecarIdentityBinding(bound.Binding)
	if err != nil || actual == nil || actual.NetworkId != expected.NetworkId || actual.SidecarId != expected.SidecarId ||
		actual.ClientId != expected.ClientId || actual.Generation != expected.Generation || !actual.IssuedAt.Equal(expected.IssuedAt) ||
		!bytes.Equal(actual.IdentityPublicKey, expected.IdentityPublicKey) || !bytes.Equal(actual.ClientPublicKey, expected.ClientPublicKey) {
		t.Fatalf("the restarted laptop did not preserve the exact signed personal binding: %v", err)
	}
	active, err := worldNetworkActiveClientIds(ctx, server.Id(expected.NetworkId))
	if err != nil || !active[server.Id(expected.ClientId)] {
		t.Fatalf("the existing paired personal client did not remain active: %v", err)
	}
}

// Lets the restarted stock MCP relay make an ordinary write which the independent personal device rereads.
func writeUserStartSelectionRestartNote(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string,
	ownerRepo *sidecar.EvsRepo, writer *sidecar.SidecarIdentityBinding, path, content string,
) *sidecar.EvsWriteResult {
	t.Helper()
	var reply struct {
		Status  string `json:"status"`
		Version uint64 `json:"version"`
		PushId  string `json:"push_id"`
	}
	refusal, err := callUserStartSelectionMcp(ctx, native, cwd, "evs_write", map[string]any{
		"repo": ownerRepo.RepoId().String(), "path": path, "content": content, "base_version": 0,
	}, &reply)
	if err != nil || refusal != nil || reply.Status != "written" || reply.Version == 0 || reply.PushId == "" {
		t.Fatalf("the restarted laptop could not sign a new personal note in the sole remaining network: %v (%+v)", err, refusal)
	}
	var verified bytes.Buffer
	file, err := ownerRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{
		Path: path, Version: reply.Version, Fresh: true, Provenance: true,
	}, &verified)
	if err != nil || file == nil || verified.String() != content || file.PushId.String() != reply.PushId ||
		file.Version != reply.Version || file.SignerSidecarId != writer.SidecarId || file.ClientId != writer.ClientId {
		t.Fatalf("the independent personal device did not verify the laptop's persisted push and paired client: %v", err)
	}
	if file.Provenance == nil || !file.Provenance.Tainted || file.Provenance.Imported || file.Provenance.Refused {
		t.Fatal("the independently verified write did not preserve the native session's tainted provenance")
	}
	return &sidecar.EvsWriteResult{PushId: file.PushId, Version: file.CommitVersion, PathVersion: file.Version}
}

// Creates an actual hosted file repo and saves the same label in each
// network's signed configuration under its independent config key.
func createUserStartSelectionRepo(ctx context.Context, t testing.TB, network *WorldNetwork, memberId sidecar.Id, name string) *sidecar.EvsRepo {
	t.Helper()
	owner := network.Owner()
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_GENERAL, DisplayName: name, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create %s's %s repo: %v", network.Name, name, err)
	}
	if _, err := network.Grant(ctx, owner, repo.RepoId(), memberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatal(err)
	}
	labels := &protocol.ConfigLabelTable{Labels: []*protocol.ConfigRepoLabel{{Label: name, RepoId: repo.RepoId().Bytes()}}}
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(labels)
	if err != nil {
		t.Fatal(err)
	}
	writer := owner.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the repo owner has no confirmed config writer")
	}
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadLabelsPath, wire)
	})
	if err != nil {
		t.Fatalf("save %s's repo label in the signed head: %v", network.Name, err)
	}
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := owner.Sidecar().BindSearchWrites(evs); err != nil {
		t.Fatalf("bind %s's normal index writer: %v", network.Name, err)
	}
	return repo
}

// Writes an agreed synthetic file through EVS's ordinary signed write.
func writeUserStartSelectionRepo(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, content string) *sidecar.EvsWriteResult {
	t.Helper()
	result, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: path, Content: strings.NewReader(content), Size: int64(len(content)), Versioning: sidecar.EvsVersioningOn,
	})
	if err != nil || result == nil || result.PushId == (sidecar.Id{}) {
		t.Fatalf("write %s: %v", path, err)
	}
	return result
}

// Checks the index that the authorized owner can verify in its own EVS repo.
func userStartSelectionPublishedIndex(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) sidecar.Id {
	t.Helper()
	status, err := repo.IndexStatus(ctx, nil)
	if err != nil {
		t.Fatalf("read the newly published signed index status: %v", err)
	}
	for _, root := range status.Roots {
		if root.State == sidecar.EvsIndexStateOn && root.FileCount > 0 && root.AlarmCount == 0 && root.RefId != (sidecar.Id{}) {
			t.Logf("the owner's signed index for %s has %d files and %d buckets", repo.RepoId(), root.FileCount, root.BucketCount)
			return root.RefId
		}
	}
	t.Fatalf("the owner's index for %s had no verified indexed files: %+v", repo.RepoId(), status.Roots)
	return sidecar.Id{}
}

// Places an optional .ur above the actual command's working directory.
func userStartSelectionProject(t testing.TB, home string, name string, label string) string {
	t.Helper()
	root := filepath.Join(home, name)
	cwd := filepath.Join(root, "src")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if label != "" {
		if err := os.WriteFile(filepath.Join(root, ".ur"), fmt.Appendf(nil, "network = %q\n", label), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cwd
}

// Sets up a private on-disk profile and the existing TLS-only hosted ingress.
// The headless daemon takes its supported key-file store in this directory.
func newUserStartSelectionProfile(t testing.TB, binary string, world *World, settings *sidecar.SidecarSettings, home string) *s5NativeUr {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-start7-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	proxy, caPath := startS5PlatformProxyWithIngress(t, world, settings, dir, userStartSelectionIngress(t, settings))
	return &s5NativeUr{binary: binary, dir: dir, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + dir, "UR_INSTANCE=s5",
		"XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"HTTPS_PROXY=" + proxy, connect.ExtraRootCAFileEnv + "=" + caPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "no-session-bus"),
	}}
}

// The world's TLS ingress on the port that the host table names, nil for a table that names none.
func userStartSelectionIngress(t testing.TB, settings *sidecar.SidecarSettings) net.Listener {
	t.Helper()
	api, err := url.Parse(settings.ApiUrl)
	if err != nil {
		t.Fatal(err)
	}
	if api.Port() == "" {
		return nil
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", api.Port()))
	if err != nil {
		t.Fatalf("bind the private TLS ingress: %v", err)
	}
	return listener
}

// Runs the actual disk-backed daemon in a new process on the same profile.
func startUserStartSelectionDaemon(ctx context.Context, t testing.TB, profile *s5NativeUr) *s5NativeUr {
	t.Helper()
	daemonCtx, stop := context.WithCancel(ctx)
	native := &s5NativeUr{
		binary: profile.binary, dir: profile.dir, env: profile.env, version: profile.version, log: profile.log, listen: profile.listen,
		firstPort: profile.firstPort, clockGuarded: profile.clockGuarded, collectorTraced: profile.collectorTraced, stays: profile.stays,
		done: make(chan struct{}), stop: stop,
	}
	arguments := []string{"daemon", "--listen=127.0.0.1"}
	if 0 < len(profile.listen) {
		arguments = []string{"daemon"}
		for _, address := range profile.listen {
			arguments = append(arguments, "--listen="+address)
		}
	}
	if profile.firstPort != 0 {
		arguments = append(arguments, "--port="+strconv.Itoa(profile.firstPort))
	}
	command := native.command(daemonCtx, arguments...)
	if profile.collectorTraced {
		command.Env = append(slices.Clone(command.Env), "GODEBUG=gctrace=1")
	}
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	readLog := func() {}
	if closing := caseCloseRunning.Load(); closing != nil {
		// what the daemon logs is looked through at the case's close, whether the case keeps it or not
		var err error
		if native.log, readLog, err = closing.hearDaemon(native.log); err != nil {
			stop()
			t.Fatal(err)
		}
	}
	if native.log != "" {
		kept, err := os.OpenFile(native.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		// the process holds its own copy once it starts
		defer kept.Close()
		command.Stdout, command.Stderr = kept, kept
	}
	start := command.Start
	if profile.clockGuarded {
		start = func() error { return startUserVariantClockGuarded(command) }
	}
	if err := start(); err != nil {
		stop()
		t.Fatal(err)
	}
	native.process = command.Process
	go func() {
		native.err = command.Wait()
		readLog()
		close(native.done)
	}()
	return native
}

// Spends the network's one-use key through stock ur and verifies the durable
// binding of the identity listed in the daemon. A just-created local profile
// can still say Locked until it observes the instance's open keychain.
func enrollUserStartSelectionNetwork(ctx context.Context, t testing.TB, native *s5NativeUr, world *World, network *WorldNetwork, bearer string) *sidecar.SidecarIdentityBinding {
	t.Helper()
	enrollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	attempts := 0
	var enrollmentErr error
	if err := s5Wait(enrollCtx, func() error {
		attempts++
		// The CLI consumes its local file on every attempt. A retry uses
		// a fresh key from the same network member's signed-in session.
		status, body, err := world.T3().Api().Call(enrollCtx, http.MethodPost, "/network/auth-keys", bearer, &model.CreateAuthKeyArgs{
			DurationSeconds: 300, MaxUses: 1,
		})
		var key model.CreateAuthKeyResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &key) != nil || key.AuthKey == "" {
			enrollmentErr = fmt.Errorf("mint a one-use enrollment key: HTTP %d (%v)", status, err)
			return nil
		}
		keyFile := filepath.Join(native.dir, "enrollment-"+server.NewId().String())
		defer os.Remove(keyFile)
		if err := os.WriteFile(keyFile, []byte(key.AuthKey), 0o600); err != nil {
			enrollmentErr = err
			return nil
		}
		output, err := native.run(enrollCtx, "connect", "--token-file="+keyFile)
		if err != nil && attempts < 3 && strings.Contains(output, "keychain locked") {
			return err
		}
		enrollmentErr = err
		return nil
	}); err != nil {
		t.Fatalf("wait for Cleo's %s keychain to open: %v", network.Name, err)
	}
	if enrollmentErr != nil {
		t.Fatalf("enroll Cleo's laptop in %s: %v", network.Name, enrollmentErr)
	}
	return readUserStartSelectionBinding(enrollCtx, t, native, network.NetworkId, network.Name)
}

// The signed binding the API holds for the device a native `ur` says it is in the network.
func readUserStartSelectionBinding(ctx context.Context, t testing.TB, native *s5NativeUr, networkId server.Id, name string) *sidecar.SidecarIdentityBinding {
	t.Helper()
	return awaitUserStartSelectionBinding(ctx, t, func(ctx context.Context) ([]userStartSelectionStatus, error) {
		return readUserStartSelectionNetworks(ctx, native)
	}, networkId, name)
}

// The binding of the device whose daemon answers read, once it names one in the network.
func awaitUserStartSelectionBinding(ctx context.Context, t testing.TB, read func(ctx context.Context) ([]userStartSelectionStatus, error), networkId server.Id, name string) *sidecar.SidecarIdentityBinding {
	t.Helper()
	var deviceId sidecar.Id
	if err := s5Wait(ctx, func() error {
		status, err := read(ctx)
		if err != nil {
			return err
		}
		for _, entry := range status {
			if entry.NetworkId == sidecar.Id(networkId) && entry.SidecarId != nil {
				deviceId = *entry.SidecarId
				return nil
			}
		}
		return fmt.Errorf("native status has no device for %s", name)
	}); err != nil {
		t.Fatal(err)
	}
	bound := model.GetSidecarIdentity(ctx, networkId, server.Id(deviceId), 0)
	if bound == nil {
		t.Fatalf("the API holds no durable binding for the native %s device", name)
	}
	binding, err := sidecar.VerifySidecarIdentityBinding(bound.Binding)
	if err != nil || binding == nil || binding.SidecarId != deviceId || binding.NetworkId != sidecar.Id(networkId) {
		t.Fatalf("the native %s binding did not verify: %v", name, err)
	}
	return binding
}

// A standing device consents to the actually bound native identity.
func approveUserStartSelectionDevice(ctx context.Context, t testing.TB, approver *sidecart3.T3Device, binding *sidecar.SidecarIdentityBinding, memberId sidecar.Id) {
	t.Helper()
	device := approver.Sidecar()
	approval, err := device.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: binding.SidecarId, MemberId: memberId, IdentityPublicKey: binding.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := device.DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("admit Cleo's native device: %v", err)
	}
}

// A network's verified status from the native daemon.
type userStartSelectionStatus struct {
	NetworkId sidecar.Id  `json:"network_id"`
	SidecarId *sidecar.Id `json:"sidecar_id"`
	Config    string      `json:"config"`
	ConfigPin uint64      `json:"config_pin"`
	Reason    string      `json:"config_reason"`
}

// Reads the status backing the stock CLI.
func readUserStartSelectionNetworks(ctx context.Context, native *s5NativeUr) ([]userStartSelectionStatus, error) {
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	client, err := sidecar.DialDaemon(callCtx, filepath.Join(native.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(native.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: native.dir,
	})
	if err != nil {
		return nil, err
	}
	defer client.Close()
	var status struct {
		Networks []userStartSelectionStatus
	}
	if err := client.Call(callCtx, "status", struct{}{}, false, &status); err != nil {
		return nil, err
	}
	return status.Networks, nil
}

// Checks status for the exact set of verified identities.
func awaitUserStartSelectionNetworks(ctx context.Context, t testing.TB, native *s5NativeUr, bindings ...*sidecar.SidecarIdentityBinding) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	err := s5Wait(waitCtx, func() error {
		networks, err := readUserStartSelectionNetworks(waitCtx, native)
		if err != nil {
			return err
		}
		if len(networks) != len(bindings) {
			return fmt.Errorf("status has %d networks, want %d", len(networks), len(bindings))
		}
		for _, binding := range bindings {
			found := false
			for _, entry := range networks {
				if entry.NetworkId == binding.NetworkId && entry.SidecarId != nil && *entry.SidecarId == binding.SidecarId {
					if entry.Config != string(sidecar.SidecarConfigFollowerStanding) || entry.ConfigPin == 0 {
						return fmt.Errorf("network %s has config %s: %s", entry.NetworkId, entry.Config, entry.Reason)
					}
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("status did not list the native identity in %s", binding.NetworkId)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Keeps the protocol's method error with its message and code.
type userStartSelectionMcpError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// Exchanges the standard MCP messages with the native stdio relay. Keeping
// the wire error lets the test distinguish a network question from a closed
// connection while the same released relay handles successful tools.
func callUserStartSelectionMcp(ctx context.Context, native *s5NativeUr, cwd string, method string, arguments map[string]any, output any) (*userStartSelectionMcpError, error) {
	return callUserStartSelectionMcpResult(ctx, native, cwd, method, arguments, output, nil)
}

// The longest an agent waits for the dry run of a drop. It writes its repo's drop table twice as unfunded background work,
// which gets no share before it asks for one: its process reports the demand, the budget's loop allots it and the process
// takes it, up to three accounting intervals of 5 s (DESIGN 11.13) and 30 s in all; four times that leaves room for a loaded
// host.
const userDropPreviewWait = 2 * time.Minute

// Reads a complete stock tool reply and optionally returns its envelope's trust label alongside its data.
func callUserStartSelectionMcpResult(ctx context.Context, native *s5NativeUr, cwd string, method string, arguments map[string]any,
	output any, resultTrust *mcp.McpTrust,
) (*userStartSelectionMcpError, error) {
	wait := 20 * time.Second
	if method == "evs_drop_preview" {
		wait = userDropPreviewWait
	}
	callCtx, cancel := context.WithTimeout(ctx, wait)
	command := native.command(callCtx, "mcp", "--agent=cleo-laptop")
	command.Dir = cwd
	input, err := command.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	reply, err := command.StdoutPipe()
	if err != nil {
		cancel()
		input.Close()
		return nil, err
	}
	if err := command.Start(); err != nil {
		cancel()
		return nil, err
	}
	defer func() {
		input.Close()
		cancel()
		command.Wait()
	}()
	sender := json.NewEncoder(input)
	receiver := json.NewDecoder(reply)
	request := func(id int, method string, params any) error {
		message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id != 0 {
			message["id"] = id
		}
		return sender.Encode(message)
	}
	read := func(id int) (json.RawMessage, *userStartSelectionMcpError, error) {
		for {
			var response struct {
				Id     int                         `json:"id"`
				Result json.RawMessage             `json:"result"`
				Error  *userStartSelectionMcpError `json:"error"`
			}
			if err := receiver.Decode(&response); err != nil {
				return nil, nil, err
			}
			if response.Id == id {
				return response.Result, response.Error, nil
			}
		}
	}
	if err := request(1, "initialize", map[string]any{
		"protocolVersion": "2025-11-25", "clientInfo": map[string]string{"name": "cleo-fixture", "version": "1"},
		"capabilities": map[string]any{},
	}); err != nil {
		return nil, fmt.Errorf("initialize the native MCP relay: %w", err)
	}
	if _, rpcErr, err := read(1); err != nil || rpcErr != nil {
		return rpcErr, fmt.Errorf("initialize reply from native MCP: %v (%+v)", err, rpcErr)
	}
	if err := request(0, "notifications/initialized", map[string]any{}); err != nil {
		return nil, err
	}
	if err := request(2, "tools/call", map[string]any{"name": method, "arguments": arguments}); err != nil {
		return nil, err
	}
	result, rpcErr, err := read(2)
	if rpcErr != nil && rpcErr.Code == mcp.McpCodeResultRefused {
		var metadata map[string]bool
		decodeErr := json.Unmarshal(rpcErr.Data, &metadata)
		retry, hasRetry := metadata["retryable"]
		if (len(result) != 0 && string(result) != "null") || decodeErr != nil || len(metadata) != 1 || !hasRetry || retry {
			return nil, errors.New("the MCP refusal did not carry only non-retryable status")
		}
	}
	if err != nil || rpcErr != nil {
		return rpcErr, err
	}
	var tool struct {
		IsError           bool `json:"isError"`
		StructuredContent struct {
			Truncated bool
			Trust     mcp.McpTrust
			Data      json.RawMessage
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(result, &tool); err != nil {
		return nil, err
	}
	if output == nil || tool.IsError || tool.StructuredContent.Truncated || len(tool.StructuredContent.Data) == 0 {
		return nil, fmt.Errorf("%s did not return a complete successful tool result: %s", method, result)
	}
	if resultTrust != nil {
		*resultTrust = tool.StructuredContent.Trust
	}
	return nil, json.Unmarshal(tool.StructuredContent.Data, output)
}

// Checks a specific network question, including the labels a user may select.
func userStartSelectionMcpRefusal(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string, reason string, labels ...string) {
	t.Helper()
	userStartSelectionToolRefusal(ctx, t, native, cwd, "evs_repos", map[string]any{}, reason, labels...)
}

// The network question is the same for every tool on the bound MCP session.
func userStartSelectionToolRefusal(ctx context.Context, t testing.TB, native *s5NativeUr, cwd, tool string, arguments map[string]any, reason string, labels ...string) {
	t.Helper()
	refusal, err := callUserStartSelectionMcp(ctx, native, cwd, tool, arguments, nil)
	if err != nil || refusal == nil || refusal.Code != mcp.McpCodeFailedPrecondition || !strings.HasPrefix(refusal.Message, reason) {
		t.Fatalf("the native MCP relay did not ask about the network: %v (%+v)", err, refusal)
	}
	choices := strings.Split(strings.TrimSpace(strings.TrimPrefix(refusal.Message, reason)), ", ")
	if len(choices) != len(labels) {
		t.Fatalf("the network question gave %v, wanted %v", choices, labels)
	}
	for _, label := range labels {
		if !slices.Contains(choices, label) {
			t.Fatalf("the network question did not offer %s: %s", label, refusal.Message)
		}
	}
}

// Expected search results and coverage for one of the two encrypted repos.
type userStartSelectionSearch struct {
	networkId     sidecar.Id
	repoId        sidecar.Id
	refId         sidecar.Id
	otherRepoId   sidecar.Id
	path          string
	write         *sidecar.EvsWriteResult
	text          string
	excludedTexts []string
}

// Brings the laptop's signed index up to date without sending a query to the service.
func (self userStartSelectionSearch) sync(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string) {
	t.Helper()
	syncCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	command := native.command(syncCtx, "search", "sync", "--repo="+self.repoId.String())
	command.Dir = cwd
	output, err := command.CombinedOutput()
	if err != nil || !slices.Contains(strings.Split(strings.TrimSpace(string(output)), "\n"), "synced 1 index refs") {
		self.reportRunningIndex(ctx, t, native)
		t.Fatalf("sync the signed index from %s: %s (%v)", cwd, strings.TrimSpace(string(output)), err)
	}
	t.Logf("the laptop synchronized one signed index ref in %s", self.networkId)
}

// Sees what the actual daemon knows for this repo independently of the MCP query.
func (self userStartSelectionSearch) reportRunningIndex(ctx context.Context, t testing.TB, native *s5NativeUr) {
	t.Helper()
	readCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	client, err := sidecar.DialDaemon(readCtx, filepath.Join(native.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(native.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: native.dir,
	})
	if err != nil {
		t.Logf("the daemon's search status socket answered %v", err)
		return
	}
	defer client.Close()
	var result json.RawMessage
	err = client.Call(readCtx, sidecar.DaemonMethodSearchStatus, map[string]any{
		"network": self.networkId.String(), "repos": []string{self.repoId.String()},
	}, false, &result)
	t.Logf("the daemon's status for the selected signed index: %s, %v", result, err)
}

// Ends a daemon that no longer answers, and logs what it had logged and what each of its goroutines waited for.
func logUserStartSelectionHang(t testing.TB, native *s5NativeUr) {
	t.Helper()
	if err := native.process.Signal(syscall.SIGQUIT); err != nil {
		t.Logf("the daemon has ended: %v", err)
	}
	select {
	case <-native.done:
	case <-time.After(10 * time.Second):
	}
	data, err := os.ReadFile(native.log)
	t.Logf("the daemon's log, %v:\n%s", err, data)
}

// Logs how the laptop's daemons ended, where the case failed: the end of what they logged, from before a crash on.
func logUserStart7Daemon(t testing.TB, path string) {
	t.Helper()
	if !t.Failed() {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Logf("the daemon's log: %v", err)
		return
	}
	lines := strings.Split(string(data), "\n")
	start := max(0, len(lines)-150)
	crash := slices.IndexFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ")
	})
	if 0 <= crash {
		start = min(start, max(0, crash-30))
	}
	t.Logf("the end of the daemon's log:\n%s", strings.Join(lines[start:], "\n"))
}

// Compares a project's user and agent search on the same running daemon.
func (self userStartSelectionSearch) check(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string) {
	t.Helper()
	control, err := sidecar.DialDaemon(ctx, filepath.Join(native.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(native.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: cwd,
	})
	if err != nil {
		t.Fatalf("open the project's control session: %v", err)
	}
	defer control.Close()
	for index, text := range append([]string{self.text}, self.excludedTexts...) {
		count := 0
		if index == 0 {
			count = 1
		}
		args := map[string]any{"query": text, "scope": "network", "latest": true, "verify": "local", "wait_ms": 3000}
		var result sidecar.SearchToolResult
		callCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		err := control.Call(callCtx, sidecar.DaemonMethodSearch, args, false, &result)
		stop()
		if err != nil {
			self.reportRunningIndex(ctx, t, native)
			logUserStartSelectionHang(t, native)
			t.Fatalf("search the project's network through the daemon control socket: %v", err)
		}
		self.checkResult(t, &result, count, false)
		var agentResult sidecar.SearchToolResult
		refusal, err := callUserStartSelectionMcp(ctx, native, cwd, "search", args, &agentResult)
		if err != nil {
			t.Fatalf("search through the stock MCP relay: %v", err)
		}
		if refusal == nil {
			self.checkResult(t, &agentResult, count, true)
			t.Logf("the MCP relay returned %d hits and index coverage in %s", count, self.networkId)
			continue
		}
		// QD-2160 requires a real delivered hit on this project's covered, confirmed local index.
		// An unconfirmed result still gets the ordinary assignment guard. Reproduce that case
		// on its public document object and keep checking that no data accompanied the refusal.
		var tokenForms *sidecar.SecretMatcher
		if count != 1 || refusal.Code != mcp.McpCodeResultRefused ||
			refusal.Message != "the result holds a credential or a token, so it is not returned" {
			t.Fatalf("the project's MCP search unexpectedly refused with code %d", refusal.Code)
		}
		hit := result.Hits[0]
		covered := slices.ContainsFunc(result.Coverage, func(row *sidecar.SearchToolCoverage) bool {
			return row != nil && row.State == "searched" && row.RepoId == hit.RepoId && row.RefId == hit.Ref && row.IndexedThrough >= self.write.Version
		})
		if covered && hit.Match == "confirmed" && !hit.Stub && hit.Indexer == "" && (hit.Trust == "own" || hit.Trust == "member") {
			t.Fatal("the stock MCP relay withheld the signed local search hit")
		}
		document, err := json.Marshal(hit.Doc)
		if err != nil || !tokenForms.Matches(document) {
			t.Fatal("the MCP refusal did not reproduce on the public document object")
		}
		t.Logf("MCP refused the matching query in %s, and the token matcher flags its public document ID", self.networkId)
	}
}

// A positive and a negative both require coverage of the expected signed ref. isTool is a tool's answer, which names a
// repo and a ref where the daemon's gives their ids, and a file by its path under the repo's name.
func (self userStartSelectionSearch) checkResult(t testing.TB, result *sidecar.SearchToolResult, count int, isTool bool) {
	t.Helper()
	repo, otherRepo, path := self.repoId.String(), self.otherRepoId.String(), self.path
	if isTool {
		repo, otherRepo = "id:"+repo, "id:"+otherRepo
		path = "/evs/" + repo + "/" + self.path
	}
	repoOf := func(repoId, name string) string {
		if isTool {
			return name
		}
		return repoId
	}
	covered := false
	var ownCoverage []sidecar.SearchToolCoverage
	for _, row := range result.Coverage {
		if repoOf(row.RepoId, row.Repo) == otherRepo || (row.Network != "" && row.Network != self.networkId.String()) {
			t.Fatal("search coverage named the other network or its repo")
		}
		if repoOf(row.RepoId, row.Repo) == repo {
			ownCoverage = append(ownCoverage, *row)
			// The first write proves contiguous coverage. Edits can replace
			// the earlier slot and are proven by the current hit's version.
			covered = covered || row.RefId == self.refId.String() && row.State == "searched" &&
				(self.write.Version != 1 || row.IndexedThrough >= self.write.Version)
		}
	}
	if !result.Status.Complete || result.Status.TooBroad || !covered || len(result.Hits) != count {
		t.Fatalf("search at signed ref version %d: %+v, %d hits (want %d), coverage %+v", self.write.Version, result.Status, len(result.Hits), count, ownCoverage)
	}
	if count == 0 {
		return
	}
	hit := result.Hits[0]
	ref := hit.Ref
	if isTool {
		ref = hit.RefId
	}
	if hit.Network != self.networkId.String() || repoOf(hit.RepoId, hit.Repo) != repo || ref != self.refId.String() || hit.Source != "index" ||
		hit.Open == nil || hit.Open.Tool != "evs_read" || hit.Open.Arguments["path"] != path || hit.Version != self.write.PathVersion {
		t.Fatal("the index result did not open the selected network's exact signed file version")
	}
}

// Opens the desktop SDK on the stock CLI's actual socket directory.
func openUserStartSelectionRemote(t testing.TB, native *s5NativeUr) *sdk.Sidecar {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", native.dir)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = "s5"
	socket, err := sidecar.DaemonSocketPath(settings.Instance)
	if err != nil || socket != filepath.Join(native.dir, "ur", "s5.sock") {
		t.Fatalf("the app did not resolve the running daemon's private socket: %q, %v", socket, err)
	}
	remote, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	return remote
}

func closeUserStartSelectionRemote(t testing.TB, remote *sdk.Sidecar) {
	t.Helper()
	closeCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := remote.CloseAndWait(closeCtx); err != nil {
		t.Errorf("close the desktop search adapter: %v", err)
	}
}

// Registers the existing signed-in user's desktop device on one network.
func newUserStartSelectionDesktop(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, bearer string) *sdk.DeviceLocal {
	t.Helper()
	api := space.GetApi()
	api.SetByJwt(strings.TrimPrefix(bearer, "Bearer "))
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: "Cleo's desktop app", DeviceSpec: "synthetic desktop",
	})
	api.SetByJwt("")
	if err != nil || parent == nil || parent.Error != nil || parent.ClientId == nil || parent.ByClientJwt == "" {
		t.Fatalf("register Cleo's desktop device: %v", err)
	}
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider = false
	settings.ProvideExtenderEnabled = false
	settings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Cleo's desktop app", "synthetic desktop", "start-seven", sdk.NewId(), settings)
	if err != nil {
		t.Fatal(err)
	}
	return device
}

func closeUserStartSelectionDesktop(t testing.TB, device *sdk.DeviceLocal) {
	t.Helper()
	closeCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := device.CloseAndWait(closeCtx); err != nil {
		t.Errorf("close Cleo's desktop device: %v", err)
	}
}

// The public app pairs to the already running signed identity on its own network.
func pairUserStartSelectionRemote(ctx context.Context, t testing.TB, app *sdk.Sidecar, device *sdk.DeviceLocal, original *sidecar.SidecarIdentityBinding, memberId sidecar.Id) *sidecar.SidecarIdentityBinding {
	t.Helper()
	claims, err := session.ParseByJwt(ctx, device.GetApi().GetByJwt())
	if err != nil || claims == nil || sidecar.Id(claims.NetworkId) != original.NetworkId {
		t.Fatalf("the desktop device holds no verified credential for %s: %v", original.NetworkId, err)
	}
	member := claims.UserId
	if claims.MemberId != nil {
		member = *claims.MemberId
	}
	if sidecar.Id(member) != memberId {
		t.Fatal("the desktop device's signed credential names a different member")
	}
	type outcome struct {
		result *sdk.SidecarResult
		err    error
	}
	returned := make(chan outcome, 1)
	app.EnrollWithDevice(device, home2PairResult(func(result *sdk.SidecarResult, err error) {
		returned <- outcome{result, err}
	}))
	pairCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	select {
	case pair := <-returned:
		if pair.err != nil || pair.result == nil || !pair.result.Ok {
			t.Fatalf("pair the desktop with the daemon in %s: %v (%+v)", original.NetworkId, pair.err, pair.result)
		}
		if id := app.GetSidecarId(); id == nil || id.String() != original.SidecarId.String() || pair.result.Value != original.SidecarId.String() {
			t.Fatal("the desktop paired to a different signed Sidecar identity")
		}
	case <-pairCtx.Done():
		t.Fatalf("wait for desktop pairing: %v", pairCtx.Err())
	}
	bound := model.GetSidecarIdentity(ctx, server.Id(original.NetworkId), server.Id(original.SidecarId), 0)
	if bound == nil {
		t.Fatal("the API holds no durable binding after desktop pairing")
	}
	successor, err := sidecar.VerifySidecarIdentityBinding(bound.Binding)
	if err != nil || successor == nil || successor.NetworkId != original.NetworkId || successor.SidecarId != original.SidecarId ||
		!bytes.Equal(successor.IdentityPublicKey, original.IdentityPublicKey) || successor.Generation != original.Generation+1 || successor.ClientId == original.ClientId {
		t.Fatalf("desktop pairing did not rotate the signed client of the existing network identity: %v", err)
	}
	t.Logf("the desktop paired to the existing signed identity in %s at generation %d", original.NetworkId, successor.Generation)
	return successor
}

// The desktop SDK's terminal search page.
type userStartSelectionRemotePage struct {
	hits     *sdk.SidecarSearchHitList
	progress *sdk.SidecarSearchProgress
}

// Delivers the terminal page without extending the SDK listener's lifetime.
type userStartSelectionRemoteListener func(*sdk.SidecarSearchHitList, *sdk.SidecarSearchProgress, bool)

func (self userStartSelectionRemoteListener) SearchPage(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
	self(hits, progress, done)
}

// Reads the app's typed pages on the native daemon's normal control socket.
func readUserStartSelectionRemote(ctx context.Context, t testing.TB, remote *sdk.Sidecar, query *sdk.SidecarSearchQuery) userStartSelectionRemotePage {
	t.Helper()
	search := remote.GetSearch()
	if search == nil {
		t.Fatal("the desktop app exposes no search adapter")
	}
	pages := make(chan userStartSelectionRemotePage, 1)
	handle := search.Search(query, userStartSelectionRemoteListener(func(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
		if done {
			select {
			case pages <- userStartSelectionRemotePage{hits, progress}:
			default:
			}
		}
	}))
	if handle == nil {
		t.Fatal("the desktop app did not start its search")
	}
	defer handle.Cancel()
	wait, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	select {
	case page := <-pages:
		if page.hits == nil || page.progress == nil {
			t.Fatal("the desktop app did not return typed results and progress")
		}
		return page
	case <-wait.Done():
		t.Fatalf("wait for the desktop app's search result: %v", wait.Err())
		return userStartSelectionRemotePage{}
	}
}

// The paired app searches exactly its own network, as the project does.
func (self userStartSelectionSearch) checkRemote(ctx context.Context, t testing.TB, remote *sdk.Sidecar) {
	t.Helper()
	page := readUserStartSelectionRemote(ctx, t, remote, &sdk.SidecarSearchQuery{Text: self.text, Scope: sdk.SidecarSearchScopeLatest})
	if page.progress.Code != "" || page.hits.Len() != 1 {
		t.Fatalf("the paired desktop search in %s: %s, %d hits (want one)", self.networkId, page.progress.Code, page.hits.Len())
	}
	hit := page.hits.Get(0)
	if hit == nil || hit.RepoId == nil || hit.RepoId.String() != self.repoId.String() || hit.Version != int64(self.write.PathVersion) {
		t.Fatal("the paired desktop returned a different repo or signed file version")
	}
	if hit.Path != self.path {
		t.Fatalf("the paired desktop's result for the exact signed file version had the wrong path (empty: %t)", hit.Path == "")
	}
	for _, text := range self.excludedTexts {
		page = readUserStartSelectionRemote(ctx, t, remote, &sdk.SidecarSearchQuery{Text: text, Scope: sdk.SidecarSearchScopeLatest})
		if page.progress.Code != "" || page.hits.Len() != 0 {
			t.Fatalf("the desktop's excluded-term search in %s: %s, %d hits (want none)", self.networkId, page.progress.Code, page.hits.Len())
		}
	}
}

// One native project lists the expected repo and independently verifies its
// file, without listing the other network's equally named repo.
func checkUserStartSelectionRepo(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string, repoId sidecar.Id, otherRepoId sidecar.Id, path string, content string, signerId sidecar.Id, write *sidecar.EvsWriteResult) string {
	t.Helper()
	return checkUserStartSelectionRepoContent(ctx, t, native, cwd, repoId, otherRepoId, path, content, signerId, write, "")
}

// Checks the selected signed file and the content representation returned by the daemon, and answers what it showed.
func checkUserStartSelectionRepoContent(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string,
	repoId, otherRepoId sidecar.Id, path, content string, signerId sidecar.Id, write *sidecar.EvsWriteResult, expectedTrust mcp.McpTrust,
) string {
	t.Helper()
	var listing struct {
		Repos []struct {
			RepoId string `json:"id"`
		}
	}
	refusal, err := callUserStartSelectionMcp(ctx, native, cwd, "evs_repos", map[string]any{}, &listing)
	if err != nil || refusal != nil {
		t.Fatalf("list the selected project's repos: %v (%+v)", err, refusal)
	}
	found := false
	for _, repo := range listing.Repos {
		if repo.RepoId == otherRepoId.String() {
			t.Fatal("the repo list included the other network's repo")
		}
		found = found || repo.RepoId == repoId.String()
	}
	if !found {
		t.Fatal("the repo list omitted the selected network's repo")
	}
	var read struct {
		Path          string
		Content       string
		Version       uint64
		CommitVersion uint64 `json:"commit_version"`
		SignerId      string `json:"signer_id"`
	}
	var trust mcp.McpTrust
	refusal, err = callUserStartSelectionMcpResult(ctx, native, cwd, "evs_read", map[string]any{"repo": repoId.String(), "path": path}, &read, &trust)
	if err != nil || refusal != nil || read.Path != "/evs/id:"+repoId.String()+"/"+path || read.Content != content || read.Version != write.PathVersion ||
		read.CommitVersion != write.Version || read.SignerId != signerId.String() {
		t.Fatalf("the selected project's file did not have the expected signed version: %v (%+v)", err, refusal)
	}
	if expectedTrust != "" && trust != expectedTrust {
		t.Fatalf("the selected file's trust was %s, expected %s", trust, expectedTrust)
	}
	return read.Content
}

// What ur unlock says on a computer that keeps ur's key.
const userOffUnlocked = "ur is open. Its key is kept on this computer, so it asks for no pass."

// Opens a laptop's keychain with ur unlock on a terminal. The profile has no session bus and so no desktop keyring, where
// ur keeps its key in a key file. That opens the keychain at the first start and at each later one, whether a pass is set
// or not (DESIGN.md 5.9), so there is nothing to ask: a question here fails the case, and so does any other word than that
// and the line that stays (native.stays).
func unlockUserStartSelectionKeyFile(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	command := native.command(callCtx, "unlock")
	command.Dir = cwd
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	output, readErr := io.ReadAll(terminal)
	if readErr != nil && !errors.Is(readErr, syscall.EIO) {
		t.Fatal(readErr)
	}
	said := strings.Replace(strings.ReplaceAll(string(output), "\r\n", "\n"), native.stays, "", 1)
	if err := command.Wait(); err != nil || strings.TrimSpace(said) != userOffUnlocked {
		t.Fatalf("native unlock with a key file: %v (%s)", err, output)
	}
	client, err := sidecar.DialDaemon(callCtx, filepath.Join(native.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(native.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: native.dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var status struct {
		KeyStore string `json:"key_store"`
	}
	if err := client.Call(callCtx, "status", struct{}{}, false, &status); err != nil || status.KeyStore != "key_file" {
		t.Fatalf("the laptop's key is in %q, want its key file: %v", status.KeyStore, err)
	}
}

// Answers a stock CLI prompt on its controlling terminal. The logout command
// sends no network argument and therefore uses its project's .ur.
func runUserStartSelectionTerminal(ctx context.Context, t testing.TB, native *s5NativeUr, cwd string, operation string, prompt string, answer string) string {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	command := native.command(callCtx, operation)
	command.Dir = cwd
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		command.Process.Kill()
		command.Wait()
	}()
	var output bytes.Buffer
	buffer := make([]byte, 4096)
	answered := false
	for {
		n, err := terminal.Read(buffer)
		output.Write(buffer[:n])
		if !answered && strings.Contains(output.String(), prompt) {
			if _, err := terminal.WriteString(answer + "\n"); err != nil {
				t.Fatal(err)
			}
			answered = true
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				t.Fatal(err)
			}
			break
		}
	}
	if err := command.Wait(); err != nil || !answered {
		t.Fatalf("native %s did not finish its terminal prompt: %v (%s)", operation, err, strings.ReplaceAll(output.String(), answer, "[answer]"))
	}
	return output.String()
}
