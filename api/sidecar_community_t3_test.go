//go:build sidecar_pending

package api

// FS-139's server half and FS-128's server clauses at T3 (storage-community-api; DESIGN.md §7.8's Community rows,
// §7.10's Community paragraph, D-TEAM-38, D-ACL-26, §8.9; owner decision 816; questions storage-plan-remove-client-signed
// and storage-plan-gates-in-grace): api's own route table and handlers over Postgres and Redis, with Community's rule
// on (model.NetworkLogLocalSettings) for a free network and the MG groups sidecar_pending links. api writes no object
// for a Community network, which is the clause, so nothing here needs the local stack's object store; no listing of
// a store checks that no proj/ object was written, the paths here writing none.
//
//   - enrollment: an ephemeral key enrolls before any base with no no_genesis, which the rule off answers 403; an
//     admission is refused 409 local_store, and an unreadable rule 503, with none of the key's uses spent
//   - api holds no projection: no network_acl_head row, no {acl_} key, GetNetworkAclHeads leaves the network out, and
//     the internal projection and rows routes answer the gates' bearers 409 local_store, never cached, with 503 for a
//     failed read of the rule; a network whose log is api's reads past the marker
//   - in a grace: the head stands for evs's and gkm's gates, GetNetworkAclHeads leaves the network out once the grace
//     pass has started it, and the routes answer the marker; a head with no grace stays in the map
//   - a revocation removes the client at once: POST /network/remove-client {signed} with a device's token removes
//     another device, whose token the state check connect's transport runs then refuses, as does every route, whose
//     proof key is gone so the exchange refuses it, whose binding answers sidecar_revoked, and whose rev/ objects,
//     which sockets and the edges read, are owed
//
// The exchange's refusal of evs and gkm and its proj_v 0 tokens are oauth's (exchange_test.go), over the same rule.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/task"
)

// A free network of the route fixture in sidecar.yml's preview_networks, with Community's rule on, and its owner's
// network credential as a session.
func newCommunityT3Fixture(t testing.TB, ctx context.Context) (*routeAccessDbFixture, *session.ClientSession) {
	t.Helper()
	self := newRouteAccessDbFixture(t, ctx)
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", self.networkId)))
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
	owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: self.networkId, UserId: self.userId, NetworkName: self.networkName})
	t.Cleanup(owner.Cancel)
	return self, owner
}

// POST /network/enroll with bearer, a new ClientKey and admission, if any.
func (self *routeAccessDbFixture) communityEnroll(t testing.TB, bearer string, admission []byte) *httptest.ResponseRecorder {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{
		"auth_key":          bearer,
		"client_public_key": []byte(publicKey),
		"device_spec":       "community",
		"admin_refused":     true,
		"strict_exp":        true,
	}
	if admission != nil {
		body["admission"] = admission
	}
	return self.serve(http.MethodPost, "/network/enroll", "", body)
}

// A new auth key of the owner's, its bearer and id.
func newCommunityT3AuthKey(t testing.TB, owner *session.ClientSession, args *model.CreateAuthKeyArgs) (string, server.Id) {
	t.Helper()
	args.DurationSeconds, args.MaxUses = 3600, 10
	result, err := model.CreateAuthKey(args, owner)
	if err != nil || result.Error != nil || result.AuthKeyId == nil {
		t.Fatalf("create auth key: %v %+v", err, result)
	}
	return result.AuthKey, *result.AuthKeyId
}

// The key's spent uses.
func communityT3AuthKeyUses(t testing.TB, ctx context.Context, authKeyId server.Id) (useCount int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT use_count FROM network_auth_key WHERE auth_key_id = $1`, authKeyId).Scan(&useCount))
	})
	return
}

// A refusal's {"error", "code"} body.
func requireCommunityT3Refusal(t testing.TB, name string, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	refusal := struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{}
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || refusal.Code != code || refusal.Error == "" {
		t.Fatalf("%s: %d %s, want %d %s", name, w.Code, w.Body.String(), status, code)
	}
}

// Enrollment on Community (§7.8's enroll row, D-TEAM-38): an ephemeral key's enrollment waits for no base, where the
// rule off answers 403 no_genesis before the network's base 1; an admission is refused 409 local_store, api having
// no log to append it to, before the key's use is spent; a failed read of the rule answers 503 with nothing spent; and
// the network gains no head or {acl_} key by any.
func TestCommunityEnrollmentWaitsForNoGenesisAndTakesNoAdmission(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self, owner := newCommunityT3Fixture(t, ctx)
		bearer, authKeyId := newCommunityT3AuthKey(t, owner, &model.CreateAuthKeyArgs{Ephemeral: true})

		// the rule off, api's log has no base 1 yet
		withoutRule := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false})
		withoutGenesis := model.Testing_SetNetworkEnrollHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return false, nil
		})
		requireCommunityT3Refusal(t, "the rule off", self.communityEnroll(t, bearer, nil), http.StatusForbidden, model.NetworkEnrollCodeNoGenesis)
		withoutGenesis()
		withoutRule()

		var enrolled model.NetworkEnrollResult
		w := self.communityEnroll(t, bearer, nil)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &enrolled) != nil || enrolled.ClientId == (server.Id{}) {
			t.Fatalf("enroll: %d %s", w.Code, w.Body.String())
		}
		connect.AssertEqual(t, enrolled.ApprovalState, model.NetworkEnrollApprovalStatePending)
		connect.AssertEqual(t, communityT3AuthKeyUses(t, ctx, authKeyId), 1)

		admitBody, err := proto.Marshal(&protocol.SidecarAdmit{})
		server.Raise(err)
		delegationId := sha256.Sum256([]byte("a Delegation"))
		admission, err := proto.Marshal(&bridge.Signed{
			Type:      uint32(bridge.SignedType_SIGNED_SIDECAR_ADMIT),
			Body:      admitBody,
			SignerId:  delegationId[:],
			KeyId:     delegationId[:],
			Signature: make([]byte, bridge.SigningSignatureSize),
		})
		server.Raise(err)
		requireCommunityT3Refusal(t, "an admission", self.communityEnroll(t, bearer, admission), http.StatusConflict, model.NetworkEnrollCodeLocalStore)
		connect.AssertEqual(t, communityT3AuthKeyUses(t, ctx, authKeyId), 1)

		// a read of the rule that fails answers 503, never a mint that skipped the wait
		unreadable := model.Testing_SetNetworkEnrollLogLocal(func(ctx context.Context, networkId server.Id) (bool, bool, error) {
			return false, false, errors.New("the tier is unreadable")
		})
		if w := self.communityEnroll(t, bearer, nil); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("an unreadable rule: %d %s", w.Code, w.Body.String())
		}
		unreadable()
		connect.AssertEqual(t, communityT3AuthKeyUses(t, ctx, authKeyId), 1)

		requireCommunityT3NoProjection(t, ctx, self.networkId)
	})
}

// No network_acl_head row, no {acl_} key and no entry in GetNetworkAclHeads for networkId.
func requireCommunityT3NoProjection(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	head, err := model.GetNetworkAclHead(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, head == nil, true)
	heads, err := model.GetNetworkAclHeads(ctx)
	connect.AssertEqual(t, err, nil)
	_, listed := heads[networkId]
	connect.AssertEqual(t, listed, false)
	var keyCount int64
	server.Redis(ctx, func(r server.RedisClient) {
		keyCount, err = r.Exists(ctx, sidecar.AclVersionKey(sidecar.Id(networkId)), sidecar.AclEntryCacheKey(sidecar.Id(networkId))).Result()
		server.Raise(err)
	})
	connect.AssertEqual(t, keyCount, int64(0))
}

// The internal projection routes with their own verifier, and the bearers of connect, sockets and dns. Its sequencer
// counts the reads that got past the marker, and answers each 503, as api's does while this process holds no log.
type communityT3Gate struct {
	router         *router.Router
	bearers        []string
	sequencerReads atomic.Int64
}

func newCommunityT3Gate(t testing.TB, ctx context.Context, localStore func(ctx context.Context, networkId server.Id) (bool, error)) *communityT3Gate {
	t.Helper()
	self := &communityT3Gate{}
	verifyFile := ""
	for _, caller := range []server.InternalGateCaller{server.InternalGateCallerConnect, server.InternalGateCallerSockets, server.InternalGateCallerDns} {
		raw := make([]byte, server.DefaultInternalGateSettings().BearerByteCount)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		bearer := base64.RawURLEncoding.EncodeToString(raw)
		digest := sha256.Sum256([]byte(bearer))
		self.bearers = append(self.bearers, bearer)
		verifyFile += string(caller) + ": {class: " + string(caller) + ", sha256: [" + hex.EncodeToString(digest[:]) + "]}\n"
	}
	verifier, err := server.NewInternalGateVerifier([]byte(verifyFile))
	if err != nil {
		t.Fatal(err)
	}
	gateHandlers := handlers.NewInternalGateProjectionHandlers(&handlers.InternalGateProjectionDeps{
		Verifier: verifier,
		Sequencer: func() (*model.ConfigLogSequencer, error) {
			self.sequencerReads.Add(1)
			return nil, errors.New("no sequencer in this process")
		},
		LocalStore: localStore,
	})
	self.router = router.NewRouter(ctx, gateHandlers.Routes())
	return self
}

// Both routes' answers for networkId to every bearer: each must have status, and with 409, api's marker; and whether
// any read got past the marker to the sequencer must be sequencerRead.
func (self *communityT3Gate) require(t testing.TB, name string, networkId server.Id, status int, sequencerRead bool) {
	t.Helper()
	defer func() {
		if !t.Failed() && (0 < self.sequencerReads.Load()) != sequencerRead {
			t.Fatalf("%s: %d reads reached the sequencer", name, self.sequencerReads.Load())
		}
	}()
	rowsSha256 := sha256.Sum256([]byte("rows"))
	for _, path := range []string{
		sidecar.AclGateApiProjectionPath + networkId.String() + "?after=0",
		sidecar.AclGateApiRowsPath + networkId.String() + "/" + hex.EncodeToString(rowsSha256[:]),
	} {
		for _, bearer := range self.bearers {
			w := serveRouteAccess(self.router, http.MethodGet, path, "Bearer "+bearer)
			if w.Code != status {
				t.Fatalf("%s: GET %s answered %d %s, want %d", name, path, w.Code, w.Body.String(), status)
			}
			if status != http.StatusConflict {
				continue
			}
			marker := struct {
				Code string `json:"code"`
			}{}
			if json.Unmarshal(w.Body.Bytes(), &marker) != nil || marker.Code != model.ConfigLogCodeLocalStore || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s: GET %s answered %q with Cache-Control %q", name, path, w.Body.String(), w.Header().Get("Cache-Control"))
			}
		}
	}
}

// api holds no projection of a Community network outside a grace, and its gates learn so: the internal routes answer
// the local_store marker, and a failed read of the rule answers 503, never the marker. A network whose log is api's,
// the rule off, reads past the marker to the sequencer, which this process does not hold (503).
func TestCommunityApiHoldsNoProjectionAndGatesLearnTheNetworkIsLocal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self, _ := newCommunityT3Fixture(t, ctx)
		requireCommunityT3NoProjection(t, ctx, self.networkId)

		newCommunityT3Gate(t, ctx, nil).require(t, "Community", self.networkId, http.StatusConflict, false)
		newCommunityT3Gate(t, ctx, func(ctx context.Context, networkId server.Id) (bool, error) {
			return false, errors.New("the tier is unreadable")
		}).require(t, "an unreadable rule", self.networkId, http.StatusServiceUnavailable, false)

		withoutRule := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false})
		defer withoutRule()
		newCommunityT3Gate(t, ctx, nil).require(t, "the rule off", self.networkId, http.StatusServiceUnavailable, true)
	})
}

// In a downgrade's grace the head stands for evs's and gkm's gates, while GetNetworkAclHeads, the contract gate's
// heads, leaves the network out once the grace pass has started it (QD-1546), and the internal routes answer the
// marker; a network with a head and no grace stays in the map, and with the rule off every head is there.
func TestCommunityGraceLeavesTheNetworkOutOfTheGatesHeads(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self, _ := newCommunityT3Fixture(t, ctx)
		hosted := newRouteAccessDbFixture(t, ctx)
		chain := sha256.Sum256([]byte("frozen tip"))
		for _, networkId := range []server.Id{self.networkId, hosted.networkId} {
			if _, err := model.AdvanceNetworkAclHead(ctx, networkId, 7, chain[:], false); err != nil {
				t.Fatal(err)
			}
		}
		heads, err := model.GetNetworkAclHeads(ctx)
		connect.AssertEqual(t, err, nil)
		_, listed := heads[self.networkId]
		connect.AssertEqual(t, listed, true)

		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, model.StartNetworkDowngradeGraceInTx(ctx, tx, self.networkId, server.NowUtc().Add(90*24*time.Hour)), true)
		})
		head, err := model.GetNetworkAclHead(ctx, self.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, head != nil && head.Version == 7, true)
		heads, err = model.GetNetworkAclHeads(ctx)
		connect.AssertEqual(t, err, nil)
		_, listed = heads[self.networkId]
		connect.AssertEqual(t, listed, false)
		_, listed = heads[hosted.networkId]
		connect.AssertEqual(t, listed, true)
		newCommunityT3Gate(t, ctx, nil).require(t, "a grace", self.networkId, http.StatusConflict, false)

		withoutRule := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: false})
		defer withoutRule()
		heads, err = model.GetNetworkAclHeads(ctx)
		connect.AssertEqual(t, err, nil)
		_, listed = heads[self.networkId]
		connect.AssertEqual(t, listed, true)
	})
}

// A device of the Community network: a sidecar's client minted with a sidecar's marks, bound to its own sidecar, its
// token and identity key.
type communityT3Device struct {
	clientId        server.Id
	clientPublicKey []byte
	sidecarId       server.Id
	identityKey     *bridge.SigningSeamKey
	token           string
}

func newCommunityT3Device(t testing.TB, ctx context.Context, owner *session.ClientSession) *communityT3Device {
	t.Helper()
	result, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "device", DeviceSpec: "test", AdminRefused: true, StrictExp: true}, owner)
	if err != nil || result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("mint: %v %+v", err, result)
	}
	sidecarId := server.NewId()
	clientPublicKey, _, err := ed25519.GenerateKey(nil)
	server.Raise(err)
	self := &communityT3Device{
		clientId:        *result.ClientId,
		clientPublicKey: clientPublicKey,
		sidecarId:       sidecarId,
		identityKey:     bridge.TestSigningKey("community t3 " + sidecarId.String()),
		token:           *result.ByClientJwt,
	}
	if outcome, _ := model.BindSidecarIdentity(ctx, self.bindingRecord(owner.ByJwt.NetworkId, self.clientId, 1), server.NowUtc()); outcome != model.SidecarBindAppended {
		t.Fatalf("bind: %s", outcome)
	}
	return self
}

// A binding record of the device's sidecar for clientId at generation, with synthetic bytes, as the model takes it.
func (self *communityT3Device) bindingRecord(networkId server.Id, clientId server.Id, generation int64) *model.SidecarBindingRecord {
	return &model.SidecarBindingRecord{
		NetworkId:         networkId,
		SidecarId:         self.sidecarId,
		ClientId:          clientId,
		Generation:        generation,
		ClientPublicKey:   self.clientPublicKey,
		IdentityPublicKey: self.identityKey.PublicKey(),
		SignedBinding:     append([]byte("synthetic binding of "), clientId.Bytes()...),
	}
}

// The device's Signed SidecarRevoke of subjectId in networkId, for reason.
func (self *communityT3Device) sidecarRevoke(t testing.TB, networkId server.Id, subjectId server.Id, reason bridge.SidecarRevokeReason) []byte {
	t.Helper()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	body, err := proto.Marshal(&bridge.SidecarRevoke{
		Header:    &bridge.StatementHeader{NetworkId: networkId.Bytes(), Nonce: nonce, NotAfterMs: time.Now().Add(time.Hour).UnixMilli()},
		SidecarId: subjectId.Bytes(),
		Reason:    reason,
	})
	server.Raise(err)
	signed, err := proto.Marshal(&bridge.Signed{
		Type:      uint32(bridge.SignedType_SIGNED_SIDECAR_REVOKE),
		Body:      body,
		SignerId:  self.sidecarId.Bytes(),
		Signature: self.identityKey.Sign(bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_SIDECAR_REVOKE, body),
		PublicKey: self.identityKey.PublicKey(),
	})
	server.Raise(err)
	return signed
}

// The pending rev/ writes owing an object of subjectId.
func communityT3RevOwed(t testing.TB, ctx context.Context, subjectId server.Id) bool {
	t.Helper()
	for _, pending := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
		if !strings.HasSuffix(pending.FunctionName, "WriteSidecarRevTask") {
			continue
		}
		args := &model.WriteSidecarRevArgs{}
		if err := json.Unmarshal([]byte(pending.ArgsJson), args); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(args.Revocations, func(revocation *model.SidecarRevocation) bool { return revocation.SubjectId == subjectId }) {
			return true
		}
	}
	return false
}

// FS-139's revocation clause at api: a device's signed SidecarRevoke, posted with its own token to POST
// /network/remove-client {signed}, removes the other device at once. The removed client's token is refused by the
// state check connect's transport runs and by api's routes, its proof key is gone so the exchange takes no proof of
// it, and the socket authenticator voids a previously issued token using the rev/ object the removal wrote.
// An unpairing is refused in the 200 with its code and leaves the client active.
func TestCommunityRevocationRemovesTheClientAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self, owner := newCommunityT3Fixture(t, ctx)
		signer := newCommunityT3Device(t, ctx, owner)
		subject := newCommunityT3Device(t, ctx, owner)
		subjectByJwt, err := session.ParseByJwt(ctx, subject.token)
		server.Raise(err)
		connect.AssertEqual(t, session.ValidateByJwtState(ctx, subjectByJwt, true), nil)
		if _, err := model.ClientProofPublicKey(ctx, subject.clientId); err != nil {
			t.Fatalf("the subject's proof key before: %v", err)
		}
		const issuer = "https://issuer.community.example"
		t.Cleanup(oauth.Testing_SetIssuer(issuer))
		t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetService)))
		verifier, err := oauth.NewServiceTokenVerifier(&oauth.PublicJwksDocument{
			Issuer: issuer,
			Keys:   oauth.PublicJwks(oauth.SignerKeySetService).Keys,
		})
		server.Raise(err)
		blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
		cluster, err := blobs.FirstCluster()
		server.Raise(err)
		t.Cleanup(model.InstallSidecarRevStore(model.NewSidecarRevStore(cluster, oauth.SignRevocation, nil)))
		revocationSettings := sidecar.DefaultRevocationSettings()
		revocationSettings.CacheTimeout = 0
		checker := sidecar.NewRevocationChecker(blobs, verifier.VerifyRevocation, revocationSettings)
		socketsAuth := sidecarhost.NewRevocationAuthenticatorWithVerifier("sockets", checker, verifier)
		socketsToken, _, err := oauth.MintServiceToken(&oauth.MintServiceTokenArgs{
			NetworkId: self.networkId,
			ClientId:  subject.clientId,
			SidecarId: &subject.sidecarId,
			Audience:  "sockets",
		})
		server.Raise(err)
		if _, err := socketsAuth.Authenticate(ctx, "sockets", socketsToken); err != nil {
			t.Fatalf("sockets refused the live client: %v", err)
		}

		var refused model.RemoveNetworkClientResult
		self.call(t, http.MethodPost, "/network/remove-client", "Bearer "+signer.token, map[string]any{
			"signed": signer.sidecarRevoke(t, self.networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_UNPAIRED),
		}, http.StatusOK, &refused)
		if refused.Error == nil || refused.Error.Code != model.RemoveClientSignedCodeUnpaired {
			t.Fatalf("an unpairing: %+v", refused)
		}
		connect.AssertEqual(t, session.ValidateByJwtState(ctx, subjectByJwt, true), nil)

		var removed model.RemoveNetworkClientResult
		self.call(t, http.MethodPost, "/network/remove-client", "Bearer "+signer.token, map[string]any{
			"signed": signer.sidecarRevoke(t, self.networkId, subject.sidecarId, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST),
		}, http.StatusOK, &removed)
		if removed.Error != nil {
			t.Fatalf("the removal: %+v", removed.Error)
		}

		if session.ValidateByJwtState(ctx, subjectByJwt, true) == nil {
			t.Fatal("connect's state check passes the removed client's token")
		}
		if w := self.serve(http.MethodPost, "/network/remove-client", "Bearer "+subject.token, map[string]any{"client_id": subject.clientId}); w.Code != http.StatusUnauthorized {
			t.Fatalf("the removed client's token at api: %d %s", w.Code, w.Body.String())
		}
		if _, err := model.ClientProofPublicKey(ctx, subject.clientId); err == nil {
			t.Fatal("the removed client's proof key stands")
		}
		// its refresh hears the 401 that ends its generation, as an unsigned removal's does, never the proof gate's 403,
		// which a sidecar asks past
		if w := self.serve(http.MethodGet, "/auth/refresh", "Bearer "+subject.token, nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("the removed client's refresh: %d %s", w.Code, w.Body.String())
		}
		if w := self.serve(http.MethodGet, "/auth/refresh", "Bearer "+signer.token, nil); w.Code != http.StatusForbidden {
			t.Fatalf("a live client's refresh without a proof: %d %s", w.Code, w.Body.String())
		}
		if outcome, _ := model.BindSidecarIdentity(ctx, subject.bindingRecord(self.networkId, server.NewId(), 2), server.NowUtc()); outcome != model.SidecarBindSidecarRevoked {
			t.Fatalf("a bind of the revoked sidecar: %s", outcome)
		}
		connect.AssertEqual(t, communityT3RevOwed(t, ctx, subject.sidecarId), true)
		connect.AssertEqual(t, communityT3RevOwed(t, ctx, subject.clientId), true)
		if _, err := socketsAuth.Authenticate(ctx, "sockets", socketsToken); !errors.Is(err, sidecar.ErrRevocationVoidsToken) {
			t.Fatalf("sockets did not see the removal: %v", err)
		}

		// the signer's own device stands, and api kept the event alone
		signerByJwt, err := session.ParseByJwt(ctx, signer.token)
		server.Raise(err)
		connect.AssertEqual(t, session.ValidateByJwtState(ctx, signerByJwt, true), nil)
		requireCommunityT3NoProjection(t, ctx, self.networkId)
		events := 0
		for _, event := range model.GetNetworkAdminEvents(ctx, self.networkId, 0, 1000) {
			if event.Action == model.AdminEventActionClientRemoveSigned {
				events += 1
			}
		}
		connect.AssertEqual(t, events, 1)
	})
}
