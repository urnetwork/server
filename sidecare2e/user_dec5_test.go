//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-5 (QD-1754, QD-1758, QD-1801): an agent lists a repo of a network that has no name yet and stock Git clones the
// address it is given, by the network's canonical id and then by its label. The network has no policy document, so its
// Owner's and Admins' devices admit a tagged server directly, once one of them has reviewed the tag inventory and sealed
// it. That server reads no repo by either address.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One evs_repos row as an agent reads it.
type userDecRepoRow struct {
	RepoId string `json:"repo_id"`
	Url    string `json:"url"`
}

// The laptop's agent, on the shipped `ur mcp` over the daemon the person's git uses.
type userDecAgent struct {
	session *mcpclient.ClientSession
}

func openUserDecAgent(ctx context.Context, t testing.TB, device *userStoreGitDevice, urBinary string) *userDecAgent {
	t.Helper()
	server := mcp.NewMcpServer(mcp.DaemonOf(device.daemon), mcp.NewMcpServerSettings(sidecar.DefaultSidecarSettings(), sidecar.Version))
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	if err := device.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, urBinary, "mcp")
	command.Env, command.WaitDelay = device.environment, 5*time.Second
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "laptop-agent", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect the laptop's agent: %v", err)
	}
	return &userDecAgent{session: session}
}

// The address evs_repos gives for repoId, once the listing names the repo at the address want.
func (self *userDecAgent) awaitUrl(ctx context.Context, t testing.TB, repoId sidecar.Id, want string) string {
	t.Helper()
	url := ""
	userRecoveryWait(ctx, t, "the agent's listing at "+want, func() (bool, error) {
		reply, err := self.session.CallTool(ctx, &mcpclient.CallToolParams{Name: "evs_repos", Arguments: map[string]any{}})
		if err != nil || reply == nil || reply.IsError {
			return false, err
		}
		encoded, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			return false, err
		}
		var answer struct {
			Data struct {
				Repos []userDecRepoRow `json:"repos"`
			} `json:"data"`
		}
		if err := json.Unmarshal(encoded, &answer); err != nil {
			return false, err
		}
		for _, row := range answer.Data.Repos {
			if row.RepoId == repoId.String() {
				url = row.Url
			}
		}
		if url != want {
			return false, errors.New("it reads " + url)
		}
		return true, nil
	})
	return url
}

// A clone of url into a directory of its own, read back.
func (self *userStoreGitDevice) userDecCloneReads(name string, url string, path string, want string) {
	self.t.Helper()
	directory := filepath.Join(filepath.Dir(self.cloneDir), name)
	self.run("clone", "--quiet", url, directory)
	content, err := os.ReadFile(filepath.Join(directory, path))
	if err != nil || string(content) != want {
		self.t.Fatalf("the clone of %s reads %q: %v", url, content, err)
	}
}

// A device with no access clones url and gets no commit, no file and nothing that says what the repo holds.
func (self *userStoreGitDevice) userDecCloneRefused(url string, private ...string) {
	self.t.Helper()
	directory := filepath.Join(self.t.TempDir(), "refused")
	command := self.command("clone", url, directory)
	output, err := command.CombinedOutput()
	if err == nil {
		self.t.Errorf("a device with no access cloned %s", url)
	}
	for _, word := range private {
		if bytes.Contains(output, []byte(word)) {
			self.t.Errorf("the refused clone of %s says what the repo holds", url)
		}
	}
	if left := userDecFiles(self.t, directory); len(left) != 0 {
		self.t.Errorf("the refused clone of %s left %d files", url, len(left))
	}
}

// Saves a head device makes from the current one, as any config file a device changes is saved.
func userDecSaveHead(ctx context.Context, device *sidecart3.T3Device, edit func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error)) (*bridge.AuthPin, error) {
	writer := device.Follower().Client().ConfirmedWriter()
	if writer == nil {
		return nil, errors.New("the device has no confirmed config writer")
	}
	return writer.SaveHead(ctx, edit)
}

// Saves one file of the team's config head, or removes it for nil, and answers the position every device has followed.
func saveUserDecFile(ctx context.Context, t testing.TB, team *WorldTeam, device *sidecart3.T3Device, path string, content []byte) uint64 {
	t.Helper()
	pin, err := userDecSaveHead(ctx, device, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(path, content)
	})
	if err != nil {
		t.Fatalf("save the config's %s: %v", path, err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	return pin.GetVersion()
}

// head with implicit_tag_owners on and sealed over the inventory the seal names, signed by device: what a device that
// skips the review would write. sealed nil keeps the settings' own seal.
func userDecFlaggedHead(device *sidecart3.T3Device, head *sidecar.ConfigHead, sealed []byte) (*sidecar.ConfigHead, error) {
	return userDecSettingsHead(device, head, func(settings *protocol.ServiceSettings) {
		settings.AuthFeatures |= uint32(sidecar.AuthFeatureImplicitTagOwners)
		if sealed != nil {
			settings.ImplicitTagInventorySha256 = sealed
		}
	})
}

// head with its service settings as edit leaves them, signed by device.
func userDecSettingsHead(device *sidecart3.T3Device, head *sidecar.ConfigHead, edit func(settings *protocol.ServiceSettings)) (*sidecar.ConfigHead, error) {
	current, _, err := head.ServiceSettings()
	if err != nil {
		return nil, err
	}
	settings := &protocol.ServiceSettings{}
	if current != nil {
		settings = proto.Clone(current).(*protocol.ServiceSettings)
	}
	edit(settings)
	signedType := bridge.SignedType_SIGNED_SERVICE_SETTINGS
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		return nil, errors.New("ServiceSettings has no signing purpose")
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(settings)
	if err != nil {
		return nil, err
	}
	signed, err := device.Sidecar().Sign(purpose, signedType, body, nil)
	if err != nil {
		return nil, err
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
	if err != nil {
		return nil, err
	}
	return head.WithFile(sidecar.ConfigHeadServiceSettingsPath, encoded)
}

func userDecTags(t testing.TB, atoms ...*protocol.ConfigAtomName) []byte {
	t.Helper()
	table, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigAtomTable{Atoms: atoms})
	if err != nil {
		t.Fatal(err)
	}
	return table
}

// The direct-admission list and the ordinary ownership of tagId, as device's verified config holds them.
func userDecTagStanding(t testing.TB, device *sidecart3.T3Device, tagId sidecar.Id) (listed bool, owned bool) {
	t.Helper()
	state := device.Follower().Client().State()
	rows := &protocol.AclRows{}
	if err := proto.Unmarshal(state.Rows().GetAcl(), rows); err != nil {
		t.Fatal(err)
	}
	for _, id := range rows.GetImplicitAdmissionTagIds() {
		listed = listed || bytes.Equal(id, tagId.Bytes())
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	return listed, acl.CanApplyTag(device.Sidecar().Identity().SidecarId, tagId)
}

// api refuses a statement and the log stays where it was.
func requireUserDecRefused(ctx context.Context, t testing.TB, what string, witness *sidecart3.T3Device, file func() error) {
	t.Helper()
	client := witness.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	before := client.Pin().GetVersion()
	err := file()
	var refusal *sidecar.SidecarApiError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden || refusal.Code != "config_refused" {
		t.Errorf("%s was not refused by its authority: %v", what, err)
	}
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if after := client.Pin().GetVersion(); after != before {
		t.Errorf("%s moved the log from %d to %d", what, before, after)
	}
}

// DEC-5.
func TestE2eUserDec5(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-5", 2)
	closing := newCaseClose(t, "DEC-5", nil)
	requireLoopbackOnly(t, "the hosted Git fixture")
	urBinary := os.Getenv(nativePublicTlsBinaryEnv)
	if urBinary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the paired ur binary for git-remote-ur, git-hook and ur mcp")
	}
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(urBinary, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.CaseClose = closing
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "dec-harbor"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		// the root the devices' labels are under, once they ask for them
		labeled := func(_ string, settings *sidecar.SidecarSettings) { settings.UserRoot = userStoreLabelRoot }
		teamSettings.OwnerDeviceSettings = labeled
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open the hosted network: %v", err)
		}
		laptop := team.Owner.Devices()[0]
		networkId := sidecar.Id(team.NetworkId)
		// a Team starts under a document, and the direct admission is for a network whose Owner keeps none
		saveUserDecFile(ctx, t, team, laptop, sidecar.ConfigHeadPolicyPath, nil)
		// the case saves another document at its end, and the laptop lets go of the entries before this one then
		if err := closing.hearLog(ctx, laptop.Follower().Client()); err != nil {
			t.Fatalf("read the network's log: %v", err)
		}
		if acl, err := laptop.Follower().Client().State().Acl(); err != nil || acl.HasDocument() {
			t.Fatalf("the network still has a policy document: %v", err)
		}
		repo, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()

		// 1. The laptop has fetched no name for its network, so the listing gives the canonical id and git takes it.
		const notesPath, notes, message = "berths.txt", "berth nine is free from Thursday\n", "Note the free berth"
		state, err := os.MkdirTemp("", "ur-dec-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(state) })
		git := openUserStoreGitDeviceNamed(ctx, t, laptop, gitBinary, binDir, state, "")
		agent := openUserDecAgent(ctx, t, git, urBinary)
		defer agent.session.Close()
		byId := agent.awaitUrl(ctx, t, repoId, "ur://"+networkId.String()+"/id:"+repoId.String())
		git.run("clone", "--quiet", byId, git.cloneDir)
		git.mount(repoId, "Ana")
		commit := git.commit(notesPath, notes, message)
		// evs takes Ana's push and git hears nothing of it: the repo holds it once, by whichever address she reads it
		pushed := qualification.disturb(t, world, userLostPush(1, repoId))
		git.git("push", "origin", "HEAD:refs/heads/main")
		pushed()
		git.userDecCloneReads("by-id", byId, notesPath, notes)
		label := userStoreDeviceLabel(ctx, t, laptop)
		if label == networkId.String() {
			t.Fatal("the network's label is its id")
		}
		byLabel := agent.awaitUrl(ctx, t, repoId, "ur://"+label+"/id:"+repoId.String())
		git.userDecCloneReads("by-label", byLabel, notesPath, notes)
		git.userDecCloneReads("by-id-again", byId, notesPath, notes)

		// 2. A tag is in the network's inventory and no document gives it an owner. Before an Owner or Admin has
		// reviewed the inventory, no head turns the direct admission on and no device admits by it.
		adminJoin := userTeam4Enroll(ctx, t, world, team, laptop, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, false)
		memberJoin := userTeam4Enroll(ctx, t, world, team, laptop, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, false)
		if _, err := team.SetAdmins(ctx, laptop, []*WorldTeamMember{adminJoin.member}); err != nil {
			t.Fatalf("make Ben an Admin: %v", err)
		}
		tagId, otherId := sidecar.NewId(), sidecar.NewId()
		inventory := userDecTags(t, &protocol.ConfigAtomName{Name: "server", AtomId: tagId.Bytes()})
		saveTags := func(tags []byte) {
			t.Helper()
			saveUserDecFile(ctx, t, team, laptop, sidecar.ConfigHeadTagsPath, tags)
		}
		saveTags(inventory)
		servers, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
			Root: team.Owner.Root, Tags: []string{hex.EncodeToString(tagId.Bytes())}, Count: 3, Name: "server", Settings: labeled,
		})
		if err != nil {
			t.Fatalf("enroll the servers: %v", err)
		}
		admit := func(signer *sidecart3.T3Device, server *sidecart3.T3Device) error {
			return WorldAdmitTagged(ctx, team.T3Network, signer, server, tagId, teamSettings.TaggedAdmissionLife)
		}
		requireUserDecRefused(ctx, t, "a direct admission before the review", laptop, func() error { return admit(laptop, servers[0]) })
		core := laptop.Sidecar()
		if _, err := core.TurnOnAuthFeature(ctx, &sidecar.AuthFeatureTurnOnArgs{Feature: sidecar.AuthFeatureImplicitTagOwners, Confirmed: true}); !errors.Is(err, sidecar.ErrImplicitTagActivationRequired) {
			t.Errorf("a settings change turned the direct admission on: %v", err)
		}
		client := laptop.Follower().Client()
		refuseHead := func(what string, edit func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error)) {
			t.Helper()
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			before := client.Pin().GetVersion()
			if pin, err := userDecSaveHead(ctx, laptop, edit); err == nil || !errors.Is(err, sidecar.ErrImplicitTagInventoryUnsealed) {
				t.Errorf("a head with %s saved at %v: %v", what, pin, err)
			}
			if err := client.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			if after := client.Pin().GetVersion(); after != before {
				t.Errorf("a head with %s moved the log from %d to %d", what, before, after)
			}
		}
		refuseHead("the bit and no seal", func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return userDecFlaggedHead(laptop, head, nil)
		})
		unknownField := append(bytes.Clone(inventory), 0x7a, 0x01, 0x00)
		for _, attempt := range []struct {
			name string
			tags []byte
		}{
			{name: "an inventory that is no table", tags: []byte("server")},
			{name: "an inventory with a field no reader knows", tags: unknownField},
			{name: "an unsorted inventory", tags: userDecTags(t,
				&protocol.ConfigAtomName{Name: "server", AtomId: tagId.Bytes()}, &protocol.ConfigAtomName{Name: "backup", AtomId: otherId.Bytes()})},
			{name: "one id under two names", tags: userDecTags(t,
				&protocol.ConfigAtomName{Name: "backup", AtomId: tagId.Bytes()}, &protocol.ConfigAtomName{Name: "server", AtomId: tagId.Bytes()})},
			{name: "a tag that takes the enclaves' id", tags: userDecTags(t,
				&protocol.ConfigAtomName{Name: "server", AtomId: sidecar.EnclaveTagAtom().Bytes()})},
		} {
			refuseHead(attempt.name, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
				edited, err := head.WithFile(sidecar.ConfigHeadTagsPath, attempt.tags)
				if err != nil {
					return nil, err
				}
				// the seal is right for the bytes, so only what they say refuses them
				return userDecFlaggedHead(laptop, edited, sidecartest.AdmissionImplicitTagInventorySha256(networkId, edited))
			})
		}
		refuseHead("an inventory other than the sealed one", func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			sealed := sidecartest.AdmissionImplicitTagInventorySha256(networkId, head)
			edited, err := head.WithFile(sidecar.ConfigHeadTagsPath, userDecTags(t,
				&protocol.ConfigAtomName{Name: "backup", AtomId: otherId.Bytes()}, &protocol.ConfigAtomName{Name: "server", AtomId: tagId.Bytes()}))
			if err != nil {
				return nil, err
			}
			return userDecFlaggedHead(laptop, edited, sealed)
		})
		if listed, owned := userDecTagStanding(t, laptop, tagId); listed || owned {
			t.Fatalf("a refused head left the tag listed=%t, owned=%t", listed, owned)
		}

		// 3. The Owner reviews the inventory and confirms what was shown, and no one else and nothing else does.
		var review *sidecar.ImplicitTagInventoryPreview
		preview := func() (bool, error) {
			var err error
			review, err = core.PreviewImplicitTagInventory(ctx, networkId)
			return err == nil, err
		}
		userRecoveryWait(ctx, t, "the Owner's review of the inventory", preview)
		if len(review.Direct) != 1 || review.Direct[0].Name != "server" || review.Direct[0].AtomId != tagId || len(review.Reserved) != 0 {
			t.Fatalf("the review shows %+v", review)
		}
		for _, args := range []*sidecar.ImplicitTagActivationArgs{
			{NetworkId: networkId, ReviewSha256: review.ReviewSha256},
			{NetworkId: networkId, ReviewSha256: review.ReviewSha256, Confirmed: true, HarnessAncestor: true},
		} {
			if _, err := core.ActivateImplicitTagOwners(ctx, args); !errors.Is(err, sidecar.ErrImplicitTagActivationUnconfirmed) {
				t.Errorf("an activation no person confirmed answered %v", err)
			}
		}
		confirmed := &sidecar.ImplicitTagActivationArgs{NetworkId: networkId, ReviewSha256: review.ReviewSha256, Confirmed: true}
		if _, err := memberJoin.device.Sidecar().ActivateImplicitTagOwners(ctx, confirmed); err == nil {
			t.Error("a member's device activated the inventory")
		}
		// the inventory moves after Ana read it, so what she confirms is not what the head holds
		moved := userDecTags(t, &protocol.ConfigAtomName{Name: "backup", AtomId: otherId.Bytes()}, &protocol.ConfigAtomName{Name: "server", AtomId: tagId.Bytes()})
		saveTags(moved)
		userRecoveryWait(ctx, t, "the refusal of a stale review", func() (bool, error) {
			_, err := core.ActivateImplicitTagOwners(ctx, confirmed)
			return errors.Is(err, sidecar.ErrImplicitTagReviewStale), err
		})
		saveTags(inventory)
		// the Owner's one decision is one save of the config, also where its answer is lost
		qualification.savesOnce(ctx, t, world, laptop, func(bool) (activated error) {
			userRecoveryWait(ctx, t, "the activation of the inventory the Owner reviewed", func() (bool, error) {
				if ok, err := preview(); !ok {
					return false, err
				}
				_, activated = core.ActivateImplicitTagOwners(ctx, &sidecar.ImplicitTagActivationArgs{
					NetworkId: networkId, ReviewSha256: review.ReviewSha256, Confirmed: true,
				})
				return !errors.Is(activated, sidecar.ErrImplicitTagReviewStale), activated
			})
			return activated
		})
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if err := team.Sync(ctx, client.Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		if listed, owned := userDecTagStanding(t, laptop, tagId); !listed || owned {
			t.Fatalf("the activation left the tag listed=%t, owned=%t", listed, owned)
		}

		if err := admit(laptop, servers[0]); err != nil {
			t.Fatalf("the Owner admits a server directly: %v", err)
		}
		if err := admit(adminJoin.device, servers[1]); err != nil {
			t.Fatalf("the Admin admits a server directly: %v", err)
		}
		requireUserDecRefused(ctx, t, "a member's direct admission", laptop, func() error { return admit(memberJoin.device, servers[2]) })
		delegationKey, err := bridge.NewSigningKey(bytes.Repeat([]byte{0x31}, 32))
		if err != nil {
			t.Fatal(err)
		}
		requireUserDecRefused(ctx, t, "a delegation over the listed tag", laptop, func() error {
			_, err := team.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_DELEGATION, &protocol.Delegation{
				Pubkey: delegationKey.PublicKey(), ReaderXwingPublicKey: bytes.Repeat([]byte{0x5a}, 1216), MaxAdmits: 1,
				NotAfter: time.Now().Add(teamSettings.TaggedAdmissionLife).UnixMilli(), TagIds: [][]byte{tagId.Bytes()},
			})
			return err
		})
		if _, err := team.SetAdmins(ctx, laptop, nil); err != nil {
			t.Fatalf("end Ben's role: %v", err)
		}
		requireUserDecRefused(ctx, t, "a demoted Admin's direct admission", laptop, func() error { return admit(adminJoin.device, servers[2]) })

		// the server the Owner admitted has a standing of its own and no access to the repo by either address
		if err := team.Follow(ctx, servers[:1]); err != nil {
			t.Fatalf("the admitted server does not follow its network: %v", err)
		}
		outsiderState, err := os.MkdirTemp("", "ur-dec-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(outsiderState) })
		outsider := openUserStoreGitDeviceNamed(ctx, t, servers[0], gitBinary, binDir, outsiderState, "")
		if serverLabel := userStoreDeviceLabel(ctx, t, servers[0]); serverLabel != label {
			t.Fatalf("the server knows its network as %s, not %s", serverLabel, label)
		}
		for _, url := range []string{byId, byLabel} {
			outsider.userDecCloneRefused(url, strings.TrimSpace(notes), notesPath, message, commit)
		}

		// a document takes the list away, and gives the tag the owners it names and no other
		if _, err := team.SaveAclPolicy(ctx, laptop, `{"grants":[]}`); err != nil {
			t.Fatalf("save a document with no owners: %v", err)
		}
		if listed, owned := userDecTagStanding(t, laptop, tagId); listed || owned {
			t.Errorf("under a document the tag is listed=%t, owned=%t", listed, owned)
		}
		requireUserDecRefused(ctx, t, "a direct admission under a document", laptop, func() error { return admit(laptop, servers[2]) })

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "berth note", strings.TrimSpace(notes))
		closing.Plant(capture, "commit message", message)
		closing.Screens().Showed("laptop", "berth note", notes)
		closing.Screens().Says("laptop", "berth note", strings.TrimSpace(notes))
		closing.Screens().Showed("laptop", "commit message", git.git("log", "-1", "--format=%s"))
		closing.Screens().Says("laptop", "commit message", message)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: client,
			deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId:            "laptop",
				adminJoin.device.Sidecar().Identity().SidecarId:  "Ben's laptop",
				memberJoin.device.Sidecar().Identity().SidecarId: "Cleo's laptop",
				servers[0].Sidecar().Identity().SidecarId:        "first server",
				servers[1].Sidecar().Identity().SidecarId:        "second server",
			},
			files: []*caseRepoFile{{repo: repo, path: notesPath, versions: []*caseFileWrite{{"laptop", len(notes)}}}},
			statements: []string{
				"repo_create(directory) by laptop", "repo_create by laptop",
				"member_admit by laptop", "sidecar_admit by laptop", "member_admit by laptop", "sidecar_admit by laptop",
				"admin_set by laptop", "sidecar_admit by laptop", "sidecar_admit by Ben's laptop", "admin_set by laptop",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
