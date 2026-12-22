//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const userStart5EntryCaptureLabel = "START-5 SDK fixture's transient recovery input"

// The real native SDK submission, real hosted authorization and activation,
// and signed readback. In-memory input stands in for the app form only. This
// does not exercise a shipped mobile screen, and is not canonical START-5.
func TestE2eUserStart5HostedSDKRecoveryEntry(t *testing.T) {
	closing := newCaseClose(t, "START-5", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, donorSpace, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.NetworkCount = 0
		})
		defer world.Close()
		defer donorSpace.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		capture := world.T3().Net().Capture()
		traffic := observeUserStart5RecoveryTraffic(t, world, capture)
		defer world.T3().Api().SetApiHook(nil)
		owner := newUserRecoveryNetwork(ctx, t, world, "start5sdkentry")
		ownerLogin, ownerReady := userStart5FixturePasswordLogin(ctx, owner)
		if !ownerReady {
			t.Fatal("the original fixture account has no canonical verified password credential")
		}
		old := owner.Owner()
		oldId := old.Sidecar().Identity().SidecarId
		existing := seedUserRecoveryData(ctx, t, owner)
		file := captureUserStart5SignedFile(ctx, t, old.Sidecar(), existing.repoId, userRecoveryPath)
		vault := captureUserStart5SignedVault(ctx, t, old.Sidecar(), existing)
		seq, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal("the production hosted sequencer did not start")
		}
		original, err := seq.Read(ctx, owner.NetworkId, 0)
		if err != nil || original == nil || len(original.SignedGenesis) == 0 {
			t.Fatal("the original signed Genesis did not read")
		}
		genesis := bridge.GenesisChain(original.SignedGenesis)

		// The donor signs in with the ordinary password and gains standing
		// from the original owner before the public binding callback is used.
		requireUserStart5FreshPhoneSpace(t, donorSpace)
		donor := openUserStart5EntryPasswordPhone(ctx, t, donorSpace, owner, ownerLogin, sdk.SidecarComponentEvs)
		donorClosed := false
		defer func() {
			if !donorClosed {
				donor.close(t)
			}
		}()
		userFindAdmitPhone(ctx, t, old, donor.app)
		donorCore := donor.app.Core()
		donorId := donorCore.Identity().SidecarId
		if donorId == oldId {
			t.Fatal("the original devices do not have distinct signed identities")
		}
		assertUserStart5SignedGenesis(t, donorCore, genesis)
		words := readUserStart5PrivateBindingInput(ctx, t, donor.app)
		defer clear(words)
		capture.Forbid(userStart5EntryCaptureLabel, words)
		expectedKey := userStart5SubmittedKeyHash(t, words)
		userRecoveryWait(ctx, t, "the original member's independently verified signed binding", func() (bool, error) {
			config := old.Follower().Client()
			if err := config.CatchUp(ctx); err != nil {
				return false, errors.New("the original verifier did not catch up")
			}
			row := config.VerifiedState().CurrentBinding(owner.MemberId())
			return row != nil && bytes.Equal(row.GetSigner(), donorId.Bytes()) && bytes.Equal(row.GetKeySha256(), expectedKey), nil
		})
		assertUserStart5BindingCoverage(ctx, t, donorCore, owner.MemberId(), expectedKey)

		// In another real signed-in account the same well-formed code is
		// not current. No recovery admission may be posted in either network.
		// Provision the unrelated signed account through the same ordinary
		// password fixture, immediately before its independent login.
		unrelated := newUserRecoveryNetwork(ctx, t, world, "start5otherowner")
		if owner.MemberId() == unrelated.MemberId() || owner.NetworkId == unrelated.NetworkId {
			t.Fatal("the fixture did not provision independent signed-in accounts")
		}
		alternateLogin, alternateReady := userStart5FixturePasswordLogin(ctx, unrelated)
		if !alternateReady {
			t.Fatal("the unrelated fixture account has no canonical verified password credential")
		}
		if current, ready := userStart5FixturePasswordLogin(ctx, owner); !ready || current != ownerLogin || current == alternateLogin {
			t.Fatal("both independent fixture accounts do not have distinct live password credentials")
		}
		foreignSpace := newUserStart5EntryPhoneSpace(t, world)
		defer foreignSpace.Close()
		requireUserStart5FreshPhoneSpace(t, foreignSpace, donorSpace)
		foreign := openUserStart5EntryPasswordPhone(ctx, t, foreignSpace, unrelated, alternateLogin, sdk.SidecarComponentEvs)
		defer foreign.close(t)
		if donorSpace.GetApi().GetByJwt() == "" {
			t.Fatal("opening the unrelated START-5 phone retired the donor session")
		}
		assertUserStart5SignedGenesis(t, donorCore, genesis)
		awaitUserRecoveryJoining(ctx, t, foreign.app.Core())
		before := userStart5EntryTip(ctx, t, seq, owner)
		foreignBefore := userStart5EntryTip(ctx, t, seq, unrelated)
		foreignRequests := traffic.snapshot()
		wrong := submitUserStart5RecoveryInput(ctx, t, capture, foreign.app, words)
		if wrong.Ok || wrong.Phase != "" || wrong.Code != sdk.SidecarCodeRecoveryCodeNotCurrent || wrong.MemberId != nil || len(wrong.StatementId) != 0 {
			t.Fatal("a recovery binding escaped its independently signed-in account")
		}
		assertUserRecoveryHeld(t, foreign.app.Core())
		if traffic.snapshot() != foreignRequests || !proto.Equal(foreignBefore, userStart5EntryTip(ctx, t, seq, unrelated)) ||
			!proto.Equal(before, userStart5EntryTip(ctx, t, seq, owner)) {
			t.Fatal("a code entered in the wrong account reached recovery wraps or authorization")
		}

		// The replacement receives no ordinary sidecar admission and both
		// original devices stop before the first valid submission.
		donor.close(t)
		donorClosed = true
		donorSpace.Close()
		stop, stopped := context.WithTimeout(ctx, 15*time.Second)
		if err := old.Sidecar().CloseAndWait(stop); err != nil {
			stopped()
			t.Fatal("the other original device did not stop")
		}
		stopped()
		old.Close()
		if current, ready := userStart5FixturePasswordLogin(ctx, owner); !ready || current != ownerLogin {
			t.Fatal("the original fixture credential changed before the replacement password sign-in")
		}
		replacementSpace := newUserStart5EntryPhoneSpace(t, world)
		defer replacementSpace.Close()
		requireUserStart5FreshPhoneSpace(t, replacementSpace, donorSpace, foreignSpace)
		phone := openUserStart5EntryPasswordPhone(ctx, t, replacementSpace, owner, ownerLogin, sdk.SidecarComponentEvs)
		defer phone.close(t)
		core := phone.app.Core()
		awaitUserRecoveryJoining(ctx, t, core)
		candidate := core.Identity()
		if candidate == nil || candidate.NetworkId != sidecar.Id(owner.NetworkId) || candidate.SidecarId == oldId || candidate.SidecarId == donorId {
			t.Fatal("the replacement did not use a fresh child identity on the original account")
		}
		assertUserRecoveryHeld(t, core)
		before = userStart5EntryTip(ctx, t, seq, owner)
		bad := makeUserStart5ChecksumInput(t)
		priorRequests := traffic.snapshot()
		capture.Forbid(userStart5EntryCaptureLabel, bad)
		denied := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, bad)
		clear(bad)
		if denied.Ok || denied.Phase != "" || denied.Code != sdk.SidecarCodeRecoveryChecksum || len(denied.StatementId) != 0 ||
			traffic.snapshot() != priorRequests || !proto.Equal(before, userStart5EntryTip(ctx, t, seq, owner)) {
			t.Fatal("the checksum refusal did not precede recovery requests and authorization changes")
		}

		submitted := clock.Now()
		pending := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		deadline := time.UnixMilli(pending.ActivatesAfterMillis)
		if pending.Ok || pending.Phase != sdk.SidecarRecoveryPhasePending || pending.Code != "" || !pending.Proposal || pending.PostedVersion == 0 ||
			pending.MemberId == nil || pending.MemberId.String() != owner.MemberId().String() || len(pending.StatementId) != sha256.Size ||
			deadline.Before(submitted.Add(72*time.Hour-time.Minute)) || deadline.After(submitted.Add(72*time.Hour+time.Minute)) {
			t.Fatal("the public SDK did not report the correct pending 72-hour recovery")
		}
		if observed := traffic.snapshot(); observed[0] <= priorRequests[0] || observed[1] <= priorRequests[1] {
			t.Fatal("the good entry did not reach both monitored production routes")
		}
		assertUserStart5SignedRecoveryProposal(ctx, t, seq, owner, before.GetVersion(), candidate, pending, expectedKey)
		assertUserRecoveryHeld(t, core)
		earlyReply := submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
		if earlyReply.Phase != sdk.SidecarRecoveryPhasePending || earlyReply.Ok || !bytes.Equal(earlyReply.StatementId, pending.StatementId) {
			t.Fatal("re-entering during the window did not keep the same pending signed proposal")
		}
		clock.advanceTo(deadline.Add(-time.Minute))
		early := activateUserRecovery(ctx, t, owner.NetworkId, pending.StatementId)
		if early.N != nil || early.RunAt == nil || !early.RunAt.Equal(deadline) {
			t.Fatal("the production activation worker did not hold the full recovery window")
		}
		if standing, err := seq.Admitted(ctx, owner.NetworkId, candidate.SidecarId); err != nil || standing {
			t.Fatal("the signed log gave early standing to the replacement")
		}
		assertUserRecoveryHeld(t, core)

		clock.advanceTo(deadline)
		if activation := activateUserRecovery(ctx, t, owner.NetworkId, pending.StatementId); activation.N == nil {
			t.Fatal("the original signed proposal did not activate at the elapsed window")
		}
		// The signed admission alone cannot unblock the app. The public
		// entry must be submitted again and the original genesis verified.
		if !core.RecoveryAwaitingAnchor() {
			t.Fatal("the replacement did not hold its recovery at the anchor gate")
		}
		assertUserRecoveryHeld(t, core)
		var anchored *sdk.SidecarRecoveryResult
		userRecoveryWait(ctx, t, "the SDK recovery anchor and GKM pass", func() (bool, error) {
			anchored = submitUserStart5RecoveryInput(ctx, t, capture, phone.app, words)
			if anchored.Phase == sdk.SidecarRecoveryPhaseStopped {
				t.Fatal("the original signed genesis unexpectedly caused a stop")
			}
			return anchored.Phase == sdk.SidecarRecoveryPhaseAnchored && anchored.Ok && anchored.OfferRotate, nil
		})
		if !bytes.Equal(anchored.StatementId, pending.StatementId) {
			t.Fatal("the anchor completed a different proposal")
		}
		assertUserStart5SignedGenesis(t, core, genesis)
		assertUserStart5SignedRecoveryProposal(ctx, t, seq, owner, before.GetVersion(), candidate, pending, expectedKey)
		assertUserRecoveryData(ctx, t, closing, phone.app, existing)
		file.readBack(ctx, t, core)
		if got := captureUserStart5SignedVault(ctx, t, core, existing); got != vault {
			t.Fatal("the recovered reader changed the signed vault note identity")
		}
		for _, finding := range capture.Scan() {
			if finding.Needle == userStart5EntryCaptureLabel || strings.HasPrefix(finding.Needle, "recovery_") {
				t.Fatalf("the fixture captured private recovery material outside the input or core: %s", finding)
			}
		}

		closing.Screens().Showed("recovered phone", "recovery", anchored.Phase)
		closing.Screens().Says("recovered phone", "recovery", sdk.SidecarRecoveryPhaseAnchored)
		closing.Effects().Refused("admission to "+unrelated.Name, "Dana's code on another account")
		closing.expect(&caseNetwork{
			network: owner.T3Network, client: core.ConfigFollower().Client(),
			deviceNames: map[sidecar.Id]string{oldId: "laptop", donorId: "donor phone", candidate.SidecarId: "recovered phone"},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(existing.repoId), path: userRecoveryPath,
				versions: []*caseFileWrite{{"laptop", len(userRecoveryFile)}}}},
			statements: append(slices.Clone(userRecoveryDataStatements), "sidecar_admit by laptop", "recovery_bind by donor phone",
				"authority_proposal by "+caseRecoverySigner),
		}, &caseNetwork{
			network: unrelated.T3Network, client: unrelated.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{unrelated.Owner().Sidecar().Identity().SidecarId: "another person's laptop"},
			// its first device pushes the network's first configuration, and Dana's code, refused there, writes nothing
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, unwritten: "Dana's code is refused on another person's account before any statement",
		})
		closing.finish(ctx, t)
	})
}

type userStart5RecoveryTraffic struct {
	wrapReads, configPosts atomic.Int64
}

func (self *userStart5RecoveryTraffic) snapshot() [2]int64 {
	return [2]int64{self.wrapReads.Load(), self.configPosts.Load()}
}

// Observe the real fixture's dispatched routes without replacing their
// handlers' authorization or replies. The known-good submission below must
// trip both witnesses so an unwired observation cannot make a refusal pass.
func observeUserStart5RecoveryTraffic(t testing.TB, world *World, capture *sidecartest.PrivacyCapture) *userStart5RecoveryTraffic {
	t.Helper()
	traffic := &userStart5RecoveryTraffic{}
	api := world.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.Method == http.MethodPost && request.URL.Path == "/network/config/delta" {
			traffic.configPosts.Add(1)
			// The fixture hook reads a copy. The production route sees the
			// original body through serve, with its own signed checks intact.
			if request.Body == nil {
				return nil, errors.New("the observed statement request had no body")
			}
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, errors.New("could not observe the fixture statement request")
			}
			capture.Add(sidecartest.PrivacyClassHandler, "hosted config submission", body)
		}
		return serve()
	})
	block := world.Block(WorldBlockGkm)
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal("could not attach the fixture's recovery observer")
	}
	// by the block's own name, as the world's capture of it is, so a bearer passes where it is checked and nowhere else
	handler := capture.WrapHandler(WorldBlockGkm, &worldLb{block: block})
	if err := api.ServeService(block.service, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/gkm/recovery/") && strings.HasSuffix(request.URL.Path, "/wraps") {
			traffic.wrapReads.Add(1)
		}
		handler.ServeHTTP(writer, request)
	})); err != nil {
		t.Fatal("could not observe the production recovery-wrap route")
	}
	userFindCaptureEvs(t, world, capture)
	return traffic
}

// These callbacks represent the local fixture input and result surfaces. Never
// use a generic assertion that might print a result containing code creation.
func readUserStart5PrivateBindingInput(ctx context.Context, t testing.TB, app *sdk.Sidecar) []byte {
	t.Helper()
	out := make(chan []byte, 1)
	app.GetApprovals().CreateRecoveryCode(connect.NewApiCallback[*sdk.SidecarResult](func(result *sdk.SidecarResult, err error) {
		if result == nil || err != nil || !result.Ok {
			out <- nil
			return
		}
		words := []byte(result.Value)
		result.Value = ""
		out <- words
	}))
	select {
	case words := <-out:
		if len(words) == 0 {
			t.Fatal("the consented donor did not create a binding")
		}
		return words
	case <-ctx.Done():
		t.Fatal("the donor binding callback did not answer")
		return nil
	}
}

func userStart5SubmittedKeyHash(t testing.TB, words []byte) []byte {
	t.Helper()
	code, err := sidecar.ParseRecoveryCode(string(words))
	if err != nil {
		t.Fatal("the donor returned an invalid recovery input")
	}
	defer code.Erase()
	keys, err := code.Keys()
	if err != nil {
		t.Fatal("could not derive the fixture's public binding fingerprint")
	}
	defer keys.Erase()
	return keys.KeySha256()
}

func makeUserStart5ChecksumInput(t testing.TB) []byte {
	t.Helper()
	// The core gives the capture every code it draws, so these bytes must be found nowhere else: sixteen zeros are in
	// any answer that pads.
	entropy := sha256.Sum256([]byte("START-5's mistyped recovery code"))
	code, err := sidecar.NewRecoveryCode(bytes.NewReader(entropy[:16]))
	if err != nil {
		t.Fatal("cannot allocate the checksum fixture")
	}
	defer code.Erase()
	words, err := code.Words()
	if err != nil || len(words) != 12 {
		t.Fatal("cannot construct the checksum fixture")
	}
	defer clear(words)
	words[len(words)-1] = words[0]
	mistyped := strings.Join(words, " ")
	if _, err := sidecar.ParseRecoveryCode(mistyped); !errors.Is(err, sidecar.ErrRecoveryCodeChecksum) {
		t.Fatal("the mistyped code does not fail its checksum")
	}
	return []byte(mistyped)
}

func submitUserStart5RecoveryInput(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture, app *sdk.Sidecar, words []byte) *sdk.SidecarRecoveryResult {
	t.Helper()
	callback, received := connect.NewBlockingApiCallback[*sdk.SidecarRecoveryResult](ctx)
	input := bytes.Clone(words)
	app.RecoverWithCode(input, callback)
	clear(input)
	select {
	case response := <-received:
		if response.Error != nil || response.Result == nil {
			t.Fatal("the app did not answer one sanitized recovery result")
		}
		wire, err := json.Marshal(response.Result)
		if err != nil || bytes.Contains(wire, words) {
			t.Fatal("the app recovery result did not keep the input private")
		}
		capture.Add(sidecartest.PrivacyClassHandler, "public recovery SDK result", wire)
		return response.Result
	case <-ctx.Done():
		t.Fatal("the app recovery result did not arrive")
		return nil
	}
}

func userStart5EntryTip(ctx context.Context, t testing.TB, seq *model.ConfigLogSequencer, network *WorldNetwork) *bridge.AuthPin {
	t.Helper()
	tip, err := seq.Tip(ctx, network.NetworkId)
	if err != nil || tip == nil {
		t.Fatal("the fixture could not read an authorization tip")
	}
	return tip
}

// Match the exact signed proposal and its nested admission against the real
// hosted config log. Count every proposal targeting this replacement, not
// merely those that happened to match the returned identifier.
func assertUserStart5SignedRecoveryProposal(ctx context.Context, t testing.TB, seq *model.ConfigLogSequencer, network *WorldNetwork,
	after uint64, candidate *sidecar.SidecarIdentity, pending *sdk.SidecarRecoveryResult, keyHash []byte) {
	t.Helper()
	count := 0
	for {
		page, err := seq.Read(ctx, network.NetworkId, after)
		if err != nil || page == nil {
			t.Fatal("the independently read hosted authorization log did not arrive")
		}
		for _, entryBytes := range page.Entries {
			var entry bridge.AuthEntry
			if proto.Unmarshal(entryBytes, &entry) != nil {
				t.Fatal("the hosted authorization log returned a malformed entry")
			}
			if entry.GetKind() != bridge.AuthEntryKindStatement {
				continue
			}
			var signed bridge.Signed
			if proto.Unmarshal(entry.GetBody(), &signed) != nil {
				t.Fatal("an authorization statement did not carry its signature")
			}
			if signed.GetType() != uint32(bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL) {
				continue
			}
			var proposal protocol.AuthorityProposal
			if proto.Unmarshal(signed.GetBody(), &proposal) != nil {
				t.Fatal("the authority proposal did not decode")
			}
			if proposal.GetStatementType() != uint32(bridge.SignedType_SIGNED_SIDECAR_ADMIT) {
				continue
			}
			var admit protocol.SidecarAdmit
			if proto.Unmarshal(proposal.GetStatement(), &admit) != nil {
				t.Fatal("the proposed device admission did not decode")
			}
			if !bytes.Equal(admit.GetSidecarId(), candidate.SidecarId.Bytes()) {
				continue
			}
			count++
			id, err := sidecar.StatementId(entry.GetBody())
			if err != nil || !bytes.Equal(id[:], pending.StatementId) || entry.GetN() != uint64(pending.PostedVersion) ||
				!bytes.Equal(signed.GetSignerId(), network.MemberId().Bytes()) || !bytes.Equal(admit.GetMemberId(), network.MemberId().Bytes()) ||
				!bytes.Equal(entry.GetNetworkId(), candidate.NetworkId.Bytes()) || !bytes.Equal(admit.GetNetworkId(), candidate.NetworkId.Bytes()) ||
				!bytes.Equal(proposal.GetHeader().GetNetworkId(), candidate.NetworkId.Bytes()) ||
				!bytes.Equal(admit.GetIdentityPublicKey(), candidate.IdentityPublicKey) ||
				bridge.VerifyRecoverySigned(&signed, bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL, keyHash) != nil {
				t.Fatal("the signed proposal was not the original member's authorization for this new identity")
			}
		}
		if !page.More {
			break
		}
		if page.Tip == nil || page.Tip.GetVersion() <= after {
			t.Fatal("the signed proposal scan could not advance")
		}
		after = page.Tip.GetVersion()
	}
	if count != 1 {
		t.Fatalf("the actual authorization log filed %d replacement proposals, expected one", count)
	}
}

// A T3 personal fixture is provisioned by world.AddNetwork ->
// model.Testing_CreateNetwork, which writes the ordinary verified password
// credential for its synthetic owner. The legacy admin-contact projection
// isn't a password credential. Check precisely what password sign-in uses,
// scoped to the actual signed fixture network and its owner. The query emits
// only a boolean and neither reads out nor changes password material.
func userStart5FixturePasswordLogin(ctx context.Context, network *WorldNetwork) (string, bool) {
	if network == nil || network.T3Network == nil ||
		network.NetworkId == (server.Id{}) || network.OwnerUserId == (server.Id{}) ||
		network.MemberId() != sidecar.Id(network.OwnerUserId) {
		return "", false
	}
	login, kind := model.NormalUserAuth(network.NetworkId.String() + "@bringyour.com")
	if login == "" || kind != model.UserAuthTypeEmail {
		return "", false
	}
	verified := false
	var checkErr error
	server.Db(ctx, func(conn server.PgConn) {
		checkErr = conn.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM network n
				JOIN network_user_auth_password p ON p.user_id = n.admin_user_id
				WHERE n.network_id = $1 AND n.admin_user_id = $2
				  AND p.user_auth = $3 AND p.auth_type = 'email' AND p.verified
				  AND octet_length(p.password_hash) > 0 AND octet_length(p.password_salt) > 0
			)`, network.NetworkId, network.OwnerUserId, login).Scan(&verified)
	}, server.OptReadOnly())
	if checkErr != nil || !verified {
		return "", false
	}
	return login, true
}

// Keep both the intentional negative and the real successful hosted
// password request. Only the result of that API supplies the SDK's
// strict native enrollment, and the resulting identity must match.
func openUserStart5EntryPasswordPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, login string, components ...string) *userSdkPhone {
	t.Helper()
	api := space.GetApi()
	if api.GetByJwt() != "" {
		t.Fatal("the fresh START-5 fixture phone already has an account session")
	}
	const fixturePassword = "password"
	denied, err := api.AuthLoginWithPasswordSyncWithContext(ctx, &sdk.AuthLoginWithPasswordArgs{UserAuth: login, Password: "not-" + fixturePassword})
	if err != nil || denied == nil || denied.Error == nil || denied.Network != nil || denied.VerificationRequired != nil {
		t.Fatal("the hosted password route did not give the clean wrong-password refusal")
	}
	result, err := api.AuthLoginWithPasswordSyncWithContext(ctx, &sdk.AuthLoginWithPasswordArgs{UserAuth: login, Password: fixturePassword})
	if err != nil || result == nil || result.Error != nil || result.VerificationRequired != nil || result.Network == nil || result.Network.ByJwt == "" {
		t.Fatal("the verified fixture account did not complete ordinary hosted password sign-in")
	}
	phone := openUserSdkPhoneWithRoot(ctx, t, space, result.Network.ByJwt, components...)
	var identity *sidecar.SidecarIdentity
	if core := phone.app.Core(); core != nil {
		identity = core.Identity()
	}
	if identity == nil || identity.NetworkId != sidecar.Id(network.NetworkId) {
		phone.close(t)
		t.Fatal("the password-enrolled phone did not select its fixture's signed network")
	}
	return phone
}

// The existing world owns the TLS ingress and exchange and has already
// disabled external extender discovery for this fixture. Take only its
// endpoints, with a newly allocated dial configuration and SDK API.
func newUserStart5EntryPhoneSpace(t testing.TB, world *World) *sdk.NetworkSpace {
	t.Helper()
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), world.T3().Api().Settings().ApiOrigin, world.T3().Exchange().PlatformUrl(), dial)
	if space == nil {
		t.Fatal("could not open a separate START-5 fixture phone space")
	}
	return space
}

// A normal DeviceLocal publishes its own live credential to its space's API.
// Do not clear that API to repurpose it for another phone. Enforce distinct
// storage-less spaces and API instances before any SDK password request.
func requireUserStart5FreshPhoneSpace(t testing.TB, space *sdk.NetworkSpace, previous ...*sdk.NetworkSpace) {
	t.Helper()
	if space == nil || space.GetAsyncLocalState() != nil || space.GetApi() == nil || space.GetApi().GetByJwt() != "" {
		t.Fatal("the new START-5 phone did not have a fresh storage-less SDK API")
	}
	for _, old := range previous {
		if old == nil || space == old || space.GetApi() == old.GetApi() {
			t.Fatal("two START-5 phones shared an SDK space or API")
		}
		if space.GetApiUrl() != old.GetApiUrl() || space.GetPlatformUrl() != old.GetPlatformUrl() {
			t.Fatal("an isolated START-5 phone did not use the same hosted fixture endpoints")
		}
	}
}
