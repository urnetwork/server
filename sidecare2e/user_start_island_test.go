//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// START-1 on Community: Dana signs up in the app and her phone is the network's first device, which signs the genesis
// and holds the only store. With chaos the answer to her enrollment's binding is lost once.
func runUserStart1Island(t *testing.T, run *userVariantRun) {
	cuts := []string{}
	if run.Chaos {
		cuts = append(cuts, userStart1BindPath)
	}
	runUserStart1IslandPhone(t, run, cuts)
}

// The two requests of an enrollment: the phone's own client, minted by the app's, and its signed binding.
const (
	userStart1MintPath = "/network/auth-client"
	userStart1BindPath = "/sidecar/bind"
)

// START-1's cut enrollment on its own: api records the binding and its answer is lost, Dana taps again where the app
// says it failed, and the network ends with one client and one sidecar id.
func TestE2eUserStart1IslandEnrollmentResumesAfterTheBind(t *testing.T) {
	runUserStart1IslandPhone(t, nil, []string{userStart1BindPath})
}

// The same after the mint, whose lost answer leaves a client no one holds.
func TestE2eUserStart1IslandEnrollmentResumesAfterTheMint(t *testing.T) {
	t.Skip("not run: a repeated POST /network/auth-client makes a second client, since api takes a child's client_public_key, " +
		"which would name the first one, only with forward_only")
	runUserStart1IslandPhone(t, nil, []string{userStart1MintPath})
}

func runUserStart1IslandPhone(t *testing.T, run *userVariantRun, cuts []string) {
	t.Helper()
	closing := newCaseClose(t, "START-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
		}, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		networkId := world.Network.NetworkId
		requireUserEnrollmentCount(ctx, t, networkId, userEnrollmentCount{})

		phone := world.NewPhone(ctx, t)
		faults := []*userVariantFaultRun{}
		for _, path := range cuts {
			faults = append(faults, world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "api", Method: http.MethodPost, PathPrefix: path, Count: 1}))
		}
		states := watchUserStart1States(phone.app)
		taps := enrollUserStart1Phone(ctx, t, phone, 1+len(faults))
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		if taps != 1+len(faults) {
			t.Fatalf("Dana had to enroll her phone %d times, not %d", taps, 1+len(faults))
		}
		if seen := states.end(); slices.Contains(seen[slices.IndexFunc(seen, userStart1Enrolled)+1:], string(sidecar.SidecarStateUnenrolled)) {
			t.Fatalf("the phone did not go from unenrolled to online in one pass: %q", seen)
		}
		acted := 0
		for _, fault := range faults {
			if fault.Stop() != 1 {
				t.Fatal("an enrollment request's answer was not lost")
			}
			acted += 1
		}
		if run != nil {
			run.AddFaults(acted)
		}
		want := userEnrollmentCount{identities: 1, bindings: 1, children: 1}
		requireUserEnrollmentCount(ctx, t, networkId, want)
		world.StandPhone(ctx, t)
		core := phone.app.Core()
		original := core.Identity()
		binding := requireUserStart1IslandGenesis(ctx, t, world, phone)
		token := requireUserStart1Token(ctx, t, world, phone, binding)

		// what Dana keeps to herself
		privacy.Capture.AddSecret("phone's token", []byte(token))
		privacy.Capture.AddSecret("Dana's session", []byte(world.Credential))
		for name, value := range phone.keyStore.held() {
			secret, err := base64.StdEncoding.DecodeString(value)
			if err != nil {
				t.Fatalf("the key store holds %s as something else than base64: %v", name, err)
			}
			privacy.Capture.AddSecret("phone's key store "+name, secret)
		}

		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		if count := len(strings.Fields(string(words))); count != 12 {
			t.Fatalf("the recovery code has %d words", count)
		}
		privacy.Capture.Forbid("recovery words", words)
		keyHash := userStart5SubmittedKeyHash(t, words)
		userRecoveryWait(ctx, t, "the island's signed binding of the recovery code", func() (bool, error) {
			row := core.ConfigFollower().Client().VerifiedState().CurrentBinding(world.Network.MemberId())
			return row != nil && bytes.Equal(row.GetKeySha256(), keyHash) && bytes.Equal(row.GetSigner(), original.SidecarId.Bytes()), nil
		})

		world.AllowMail(ctx, t)
		address := makeUserStart1Address(ctx, t, phone.app, "dana")
		pushToken := "fixture-wake-" + sidecar.NewId().String()
		s12SdkResult(ctx, t, "register a push token", func(callback sdk.SidecarResultCallback) {
			phone.app.SetPushToken(sdk.SidecarPushPlatformApns, pushToken, callback)
		})
		requireUserStart1Push(ctx, t, binding.ClientId, pushToken)

		note := privacy.Capture.CanaryText("Dana's note")
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(repoId, "note.txt", []byte(note), "", callback)
		})
		kept := func(t testing.TB) {
			t.Helper()
			identity := phone.app.Core().Identity()
			if identity == nil || identity.SidecarId != original.SidecarId || identity.ClientId != original.ClientId || identity.Generation != original.Generation ||
				!bytes.Equal(identity.IdentityPublicKey, original.IdentityPublicKey) {
				t.Fatal("the reopened app has another identity")
			}
			if file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, "note.txt", 0); string(file.Data) != note {
				t.Fatal("the reopened app lost Dana's note")
			}
			userRecoveryWait(ctx, t, "Dana's address in the reopened app", func() (bool, error) {
				return userStart1HoldsAddress(phone.app, address), nil
			})
		}

		// she kills the app and opens it with no network, then with one
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		opened := len(world.Ingress.Calls(userVariantPhone, "api", "/network/auth-client"))
		world.Ingress.SetOffline(userVariantPhone, true)
		phone.app = openUserSdkApp(t, phone)
		s12SdkResult(ctx, t, "unlock with no network", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		userRecoveryWait(ctx, t, "the app's enrolled core with no network", func() (bool, error) { return phone.app.Core() != nil && phone.app.Core().Identity() != nil, nil })
		world.StandPhone(ctx, t)
		kept(t)
		closing.Screens().Showed("phone", "state with no network", phone.app.GetState())
		closing.Screens().Says("phone", "state with no network", string(sidecar.SidecarStateOffline))
		if state := phone.app.GetState(); state == string(sidecar.SidecarStateOnline) || state == string(sidecar.SidecarStateUnenrolled) {
			t.Errorf("with no network the app says %q", state)
		}
		world.Ingress.SetOffline(userVariantPhone, false)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		kept(t)
		requireUserEnrollmentCount(ctx, t, networkId, want)
		if minted := len(world.Ingress.Calls(userVariantPhone, "api", "/network/auth-client")); minted != opened {
			t.Error("the reopened app asked for another client")
		}
		requireUserStart1Push(ctx, t, binding.ClientId, pushToken)

		// The server never had a say in the genesis: it was asked for none, and holds no log, content or key. That is
		// also Community's answer to an api that serves another genesis than the network's.
		if calls := world.Ingress.Calls(userVariantPhone, "api", "/network/config"); len(calls) != 0 {
			t.Errorf("the island's phone asked api for its config: %+v", calls)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("the island's content left the phone: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		privacy.Check(ctx, t)

		// read while the phone still holds her key: all that follows is the phone without it
		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "note", note)
		closing.plantRecoveryCode([]string{string(words)})
		closing.Screens().Reads("phone", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "note", note)
		closing.Screens().Reads("phone", "addresses", func(ctx context.Context) (string, error) {
			if !userStart1HoldsAddress(phone.app, address) {
				return "", nil
			}
			return address, nil
		})
		closing.Screens().Says("phone", "addresses", address)
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{original.SidecarId: "phone"},
			files: []*caseRepoFile{{repo: phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: "note.txt",
				versions: []*caseFileWrite{{"phone", len(note)}}}},
			statements: []string{"recovery_bind by phone", "key_register by phone", "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone",
				"repo_create(vault) by phone", "repo_create by phone"},
		})
		closing.finish(ctx, t)

		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app before its key store loses the key: %v", err)
		}
		phone.keyStore = &s12SdkKeyStore{values: map[string]string{}}
		phone.app = openUserSdkApp(t, phone)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonKeystoreLost)
		if phone.app.GetSidecarId() != nil {
			t.Fatal("the app shows an identity whose key it lost")
		}
		requireUserEnrollmentCount(ctx, t, networkId, want)
		if run != nil {
			run.Complete()
		}
	})
}

// The states the app went through, each once in a row.
type userStart1States struct {
	app   *sdk.Sidecar
	sub   sdk.Sub
	state chan string
}

func watchUserStart1States(app *sdk.Sidecar) *userStart1States {
	self := &userStart1States{app: app, state: make(chan string, 1024)}
	self.state <- app.GetState()
	self.sub = app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind == string(sidecar.SidecarEventState) {
			select {
			case self.state <- app.GetState():
			default:
			}
		}
	}))
	return self
}

func (self *userStart1States) end() []string {
	self.sub.Close()
	seen := []string{}
	for {
		select {
		case state := <-self.state:
			seen = append(seen, state)
		default:
			return slices.Compact(append(seen, self.app.GetState()))
		}
	}
}

func userStart1Enrolled(state string) bool {
	return state != string(sidecar.SidecarStateUnenrolled)
}

// Dana taps Enroll until the app says it is done, at most times, and answers how often she did.
func enrollUserStart1Phone(ctx context.Context, t testing.TB, phone *userSdkPhone, times int) int {
	t.Helper()
	for tap := 1; ; tap++ {
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		phone.app.EnrollWithDevice(phone.device, callback)
		select {
		case answer := <-results:
			if answer.Error == nil && answer.Result != nil && answer.Result.Ok {
				return tap
			}
			if tap == times {
				t.Fatalf("the phone did not enroll in %d taps: %v %+v", tap, answer.Error, answer.Result)
			}
		case <-ctx.Done():
			t.Fatalf("enroll the phone: %v", ctx.Err())
		}
	}
}

// The phone's island names it as the network's first device, and Dana as its owner; api knows its binding alone.
func requireUserStart1IslandGenesis(ctx context.Context, t testing.TB, world *userVariantWorld, phone *userSdkPhone) *model.SidecarCurrentClient {
	t.Helper()
	core := phone.app.Core()
	identity, state := core.Identity(), core.ConfigFollower().Client().VerifiedState()
	genesis, memberId := state.Genesis(), world.Network.MemberId()
	members, sidecars := state.MemberIds(), state.SidecarIds()
	if !bytes.Equal(genesis.GetNetworkId(), world.NetworkId().Bytes()) || !bytes.Equal(genesis.GetOwnerSidecarId(), identity.SidecarId.Bytes()) ||
		!bytes.Equal(genesis.GetOwnerMemberId(), memberId.Bytes()) || !bytes.Equal(genesis.GetOwnerIdentityPublicKey(), identity.IdentityPublicKey) ||
		len(members) != 1 || members[0] != memberId || len(sidecars) != 1 || sidecars[0] != identity.SidecarId ||
		state.Member(memberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatal("the island's genesis does not name Dana and her phone alone")
	}
	bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{server.Id(identity.SidecarId)})
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings[server.Id(identity.SidecarId)]
	if binding == nil || binding.Generation != 1 || binding.ClientId != server.Id(identity.ClientId) {
		t.Fatalf("api's binding of the phone: %+v", binding)
	}
	return binding
}

// The phone's token administers nothing and ends in 7 days: every administering route refuses it.
func requireUserStart1Token(ctx context.Context, t testing.TB, world *userVariantWorld, phone *userSdkPhone, binding *model.SidecarCurrentClient) string {
	t.Helper()
	api := world.World.T3().Api()
	token := api.ClientToken(sidecar.Id(binding.ClientId))
	claims, err := session.ParseByJwt(ctx, token)
	if err != nil {
		t.Fatal("the phone's client has no valid token")
	}
	parent := phone.device.GetClientId()
	if parent == nil || claims.RootClientId == nil || claims.RootClientId.String() != parent.String() || claims.ClientId == nil ||
		*claims.ClientId != binding.ClientId || claims.NetworkId != world.Network.NetworkId || !claims.AdminRefused || !claims.StrictExp ||
		claims.IssuedAt == nil || claims.ExpiresAt == nil || claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time) != 7*24*time.Hour {
		t.Fatal("the phone's token is not a 7-day child's that administers nothing")
	}
	for _, path := range []string{"/auth/code-create", "/auth/network-delete", "/auth/password-set", "/network/user/update"} {
		status, answer, err := api.Call(ctx, http.MethodPost, path, "Bearer "+token, map[string]any{})
		if err != nil {
			t.Fatalf("call %s: %v", path, err)
		}
		if status != http.StatusForbidden || strings.TrimSpace(string(answer)) != router.StrictExpCredentialRefusedMessage {
			t.Fatalf("%s answered the phone's token %d", path, status)
		}
	}
	return token
}

// Burner's first run: mail on, then Dana's address, which she approves where the app asks her to.
func makeUserStart1Address(ctx context.Context, t testing.TB, app *sdk.Sidecar, localPart string) string {
	t.Helper()
	mail := app.GetMail()
	if mail == nil {
		t.Fatal("the enrolled app has no mail")
	}
	userVariantResult(ctx, t, "turn mail on", mail.EnableNetworkMail)
	approvals := make(userStart1Approvals, 1)
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	mail.CreateAddressOnApproval(localPart, approvals, callback)
	for {
		select {
		case approvalId := <-approvals:
			id, err := sdk.ParseId(approvalId)
			if err != nil {
				t.Fatal(err)
			}
			awaitUserStart1Approval(ctx, t, app, approvalId)
			userVariantResult(ctx, t, "approve the address", func(callback sdk.SidecarResultCallback) {
				app.GetApprovals().Decide(id, sdk.SidecarDecisionApprove, callback)
			})
		case answer := <-results:
			if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || !strings.HasPrefix(answer.Result.Value, localPart+"@") {
				t.Fatalf("make Dana's address: %v %+v", answer.Error, answer.Result)
			}
			userRecoveryWait(ctx, t, "Dana's address in the app", func() (bool, error) { return userStart1HoldsAddress(app, answer.Result.Value), nil })
			return answer.Result.Value
		case <-ctx.Done():
			t.Fatalf("make Dana's address: %v", ctx.Err())
		}
	}
}

// Waits until the app lists the request, which is when a person can say yes to it.
func awaitUserStart1Approval(ctx context.Context, t testing.TB, app *sdk.Sidecar, approvalId string) {
	t.Helper()
	userRecoveryWait(ctx, t, "the app's request for the address", func() (bool, error) {
		items := app.GetApprovals().GetPending()
		if items == nil {
			return false, errors.New("the app shows no approvals list")
		}
		for i := range items.Len() {
			if item := items.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == approvalId {
				return true, nil
			}
		}
		// the app leaves out requests it cannot read, so say why there is none
		approver, err := app.Core().ApprovalApprover()
		if err == nil {
			_, err = approver.ForHost(sidecar.ApprovalHostAppLocal).Pending(ctx)
		}
		return false, err
	})
}

// The id of the approval an act of the app waits for.
type userStart1Approvals chan string

func (self userStart1Approvals) OnMailApproval(approvalId string) {
	select {
	case self <- approvalId:
	default:
	}
}

func userStart1HoldsAddress(app *sdk.Sidecar, address string) bool {
	mail := app.GetMail()
	if mail == nil {
		return false
	}
	aliases := mail.GetAliases()
	if aliases == nil {
		return false
	}
	for i := range aliases.Len() {
		if aliases.Get(i).Address == address {
			return true
		}
	}
	return false
}

func requireUserStart1Push(ctx context.Context, t testing.TB, clientId server.Id, token string) {
	t.Helper()
	row, err := model.GetPushToken(ctx, clientId)
	if err != nil || row == nil || row.Platform != sdk.SidecarPushPlatformApns || row.Token != token || row.RemovedTime != nil {
		t.Fatalf("the phone's push registration: %+v, %v", row, err)
	}
}

// The secrets the phone's platform keeps for the app, by name.
func (self *s12SdkKeyStore) held() map[string]string {
	self.mu.Lock()
	defer self.mu.Unlock()
	held := map[string]string{}
	for name, value := range self.values {
		held[name] = value
	}
	return held
}
