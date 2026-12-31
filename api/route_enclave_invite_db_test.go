//go:build sidecar_pending

// The one enrollment key of an indexer enclave's incarnation (POST /sidecar/enclave-invite), through the private API
// router, over the broker's rows and a real log of the network in memory.

package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const enclaveInvitePath = "/sidecar/enclave-invite"

// The log's writer as the shared log world posts to it.
type enclaveInviteLog struct {
	*model.ConfigLogSequencer
}

func (self enclaveInviteLog) AppendBase(ctx context.Context, networkId sidecar.Id, signedHeader []byte, rows []byte, genesis []byte, configPushes [][]byte) (*bridge.AuthPin, error) {
	return self.ConfigLogSequencer.AppendBase(ctx, networkId, &model.ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
}

// A network whose owner's device, bearer, signed its log's genesis, with the enclaves feature on.
type enclaveInviteFixture struct {
	*routeAccessDbFixture
	t         testing.TB
	bearer    *strictExpBearer
	sidecarId server.Id
	log       enclaveInviteLog
	world     *sidecartest.ConfigLogSuiteWorld
}

// team makes it a Team whose one member, the caller, is its Owner.
func newEnclaveInviteFixture(test *testing.T, t testing.TB, team bool) *enclaveInviteFixture {
	t.Helper()
	ctx := t.Context()
	self := &enclaveInviteFixture{routeAccessDbFixture: newRouteAccessDbFixture(t, ctx), t: t}
	ownerId := self.userId
	if team {
		ownerId = self.joinTeam()
	}
	t.Cleanup(server.Testing_PushSidecarConfig(self.previewYaml()))
	self.bearer = mintStrictExpBearer(test, self.routeAccessDbFixture)
	self.sidecarId = self.sidecarOf(self.bearer)

	host := sidecartest.NewFakeHost(ctx, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), nil, nil, nil)
	cluster, err := host.Blobs.FirstCluster()
	server.Raise(err)
	self.world = sidecartest.NewConfigLogSuiteWorldFor(ctx, cluster, self.networkId, ownerId, self.sidecarId)
	settings := model.DefaultConfigLogSettings()
	settings.Clock = self.world.Clock()
	self.log = enclaveInviteLog{model.NewConfigLogSequencer(cluster, settings, nil)}
	model.SetConfigLogSequencer(self.log.ConfigLogSequencer)
	t.Cleanup(func() { model.SetConfigLogSequencer(nil) })
	// the keys' time is the log's, by which an admission stands
	t.Cleanup(model.Testing_SetAuthKeyClock(self.world.Clock().Now))
	server.Raise(self.world.Start(self.log))
	rowsBytes, err := self.world.FoldRows()
	server.Raise(err)
	rows := &bridge.ProjectionRows{}
	server.Raise(proto.Unmarshal(rowsBytes, rows))
	if rows.Settings == nil {
		rows.Settings = &bridge.ProjectionSettings{}
	}
	rows.Settings.AuthFeatures |= uint32(sidecar.AuthFeatureEnclaves)
	rowsBytes, err = proto.MarshalOptions{Deterministic: true}.Marshal(rows)
	server.Raise(err)
	_, err = self.world.PostFold(self.log, rowsBytes)
	server.Raise(err)
	return self
}

// Moves the fixture to a new Team with the caller as its Owner, and returns that member's id.
func (self *enclaveInviteFixture) joinTeam() server.Id {
	self.t.Helper()
	teamId := server.NewId()
	model.Testing_CreateNetwork(self.ctx, teamId, "team-"+teamId.String(), server.NewId())
	data := model.Pro().Pro.Data
	model.Pro().Pro.Data = 10 * model.Tib
	self.t.Cleanup(func() { model.Pro().Pro.Data = data })
	var member *model.NetworkMember
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, "INSERT INTO network_team(network_id) VALUES ($1)", teamId))
		// a team that is not paid for takes no first device
		now := server.NowUtc()
		_, err := model.AddTeamGrantInTx(self.ctx, tx, teamId, now.Add(-time.Hour), now.Add(30*24*time.Hour), 0)
		server.Raise(err)
		member, err = model.AddNetworkMemberInTx(self.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: self.userId, Role: model.NetworkMemberRoleOwner})
		server.Raise(err)
	})
	self.networkId = teamId
	signIn := model.ResolveNetworkSignIn(self.ctx, self.userId, teamId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		self.t.Fatal("the team sign-in is missing")
	}
	self.rootToken = model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()
	return member.MemberId
}

func (self *enclaveInviteFixture) sidecarOf(bearer *strictExpBearer) (sidecarId server.Id) {
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, "SELECT sidecar_id FROM sidecar_identity_binding WHERE client_id = $1", bearer.clientId).Scan(&sidecarId))
	})
	return
}

// Posts a statement of the owner's device.
func (self *enclaveInviteFixture) land(signedType bridge.SignedType, body proto.Message) {
	self.t.Helper()
	pin, err := self.log.AppendStatement(self.ctx, self.networkId, self.world.SignAsOwner(signedType, body))
	if err != nil {
		self.t.Fatalf("%s: %v", signedType, err)
	}
	self.world.SetTip(pin)
}

func (self *enclaveInviteFixture) admission(sidecarId server.Id) *protocol.SidecarAdmit {
	return &protocol.SidecarAdmit{
		Header: self.world.Header(), NetworkId: self.networkId.Bytes(), SidecarId: sidecarId.Bytes(),
		IdentityPublicKey: sidecartest.TestSigningKey(sidecarId.String()).PublicKey(), IdentityAlg: "mldsa65-ed25519",
	}
}

// Admits a new sidecar as an incarnation of the enclave, the indexer's unless agents.
func (self *enclaveInviteFixture) admit(enclaveId server.Id, agents bool) server.Id {
	self.t.Helper()
	sidecarId := server.NewId()
	enclaveTagId, enclaveIdTagId := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(enclaveId)
	admit := self.admission(sidecarId)
	admit.TagIds = [][]byte{enclaveTagId.Bytes(), enclaveIdTagId.Bytes()}
	admit.NotAfter = self.world.Clock().Now().Add(24 * time.Hour).UnixMilli()
	if agents {
		admit.MemberId = self.world.OwnerMemberId().Bytes()
		admit.Capabilities = uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE)
	}
	self.land(bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit)
	return sidecarId
}

func (self *enclaveInviteFixture) revoke(sidecarId server.Id) {
	self.t.Helper()
	self.land(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		Header: self.world.Header(), SidecarId: sidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
	})
}

// A room as the broker's committed row says it. What a test leaves open is an approved indexer's, attesting, of the caller.
type enclaveInviteRoom struct {
	enclaveId   server.Id
	incarnation int64
	networkId   server.Id
	sponsorId   server.Id
	role        protocol.EnclaveRole
	shape       string
	state       protocol.EnclaveState
	cause       computeservice.EnclaveTransitionCause
	unapproved  bool
	keeperStart bool
	stopAsked   bool
	vmGone      bool
	removed     bool
	// the balance stopped it
	balance bool
	age     time.Duration
}

func (self *enclaveInviteFixture) room(room enclaveInviteRoom) {
	self.t.Helper()
	if room.incarnation == 0 {
		room.incarnation = 1
	}
	if room.networkId == (server.Id{}) {
		room.networkId = self.networkId
	}
	if room.sponsorId == (server.Id{}) {
		room.sponsorId = self.sidecarId
	}
	if room.role == 0 {
		room.role = protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
	}
	if room.shape == "" {
		room.shape = "cpu-2"
	}
	if room.state == 0 {
		room.state = protocol.EnclaveState_ENCLAVE_STATE_ATTESTING
	}
	var approvalId *server.Id
	var approvalUse *int32
	var effectKey []byte
	if !room.unapproved && !room.keeperStart {
		id, use := server.NewId(), int32(1)
		approvalId, approvalUse, effectKey = &id, &use, slices.Concat(id.Bytes(), id.Bytes())
	}
	createTime := server.NowUtc().Add(-room.age)
	var removedTime, balanceStopTime *time.Time
	if room.removed {
		removedTime = &createTime
	}
	if room.balance {
		balanceStopTime = &createTime
	}
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `
			INSERT INTO compute_enclave (enclave_id, incarnation, network_id, sponsor_sidecar_id, shape, provider, role, label,
				egress_mode, price_per_hour_nano_usd, bootstrap_sha256, approval_id, approval_use, effect_key, state, state_cause,
				try_count, state_time, create_time, vm_gone, removed_time, keeper_start, stop_asked, balance_stop_time, balance_restart)
			VALUES ($1, $2, $3, $4, $5, $6, $7, '', 'auto', 1, $8, $9, $10, $11, $12, $13, 1, $14, $14, $15, $16, $17, $18, $19, $20)
		`, room.enclaveId, room.incarnation, room.networkId, room.sponsorId, room.shape, int16(computeservice.ComputeProviderCodeCathedral),
			int16(room.role), slices.Repeat([]byte{1}, 32), approvalId, approvalUse, effectKey, int16(room.state), int16(room.cause),
			createTime, room.vmGone, removedTime, room.keeperStart, room.stopAsked, balanceStopTime, room.balance))
	})
}

// An incarnation that the seller lost.
func (self *enclaveInviteFixture) lost(room enclaveInviteRoom) {
	self.t.Helper()
	room.state, room.cause, room.vmGone = protocol.EnclaveState_ENCLAVE_STATE_FAILED, computeservice.EnclaveCauseProviderLost, true
	self.room(room)
}

func enclaveInviteBody(enclaveId server.Id, incarnation int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"duration_seconds":300,"enclave_id":%q,"incarnation":%d}`, enclaveId, incarnation))
}

func (self *enclaveInviteFixture) ask(bearer *strictExpBearer, enclaveId server.Id, incarnation int64) *httptest.ResponseRecorder {
	return self.serveEdited(http.MethodPost, enclaveInvitePath, bearer.authorization(), enclaveInviteBody(enclaveId, incarnation), bearer.proof())
}

// The key an ask gets.
func (self *enclaveInviteFixture) mint(bearer *strictExpBearer, enclaveId server.Id, incarnation int64) string {
	self.t.Helper()
	response := self.ask(bearer, enclaveId, incarnation)
	result := map[string]string{}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result) != 1 || result["auth_key"] == "" {
		self.t.Fatalf("no key: %d %s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		self.t.Fatal("a cache may keep the key")
	}
	return result["auth_key"]
}

// Requires the one refusal, no key, and an incarnation that could still get one.
func (self *enclaveInviteFixture) refused(what string, bearer *strictExpBearer, enclaveId server.Id, incarnation int64) {
	self.t.Helper()
	before := cloudInviteKeyCount(self.ctx, self.networkId)
	response := self.ask(bearer, enclaveId, incarnation)
	if response.Code != http.StatusForbidden || strings.TrimSpace(response.Body.String()) != "This device cannot invite that enclave." {
		self.t.Fatalf("%s: %d %s", what, response.Code, response.Body.String())
	}
	if after := cloudInviteKeyCount(self.ctx, self.networkId); after != before {
		self.t.Fatalf("%s: %d keys, then %d", what, before, after)
	}
	if self.keyOf(enclaveId, incarnation) != nil {
		self.t.Fatalf("%s: the refusal used up the incarnation's one key", what)
	}
}

func (self *enclaveInviteFixture) keyOf(enclaveId server.Id, incarnation int64) (authKeyId *server.Id) {
	server.Db(self.ctx, func(conn server.PgConn) {
		rows, err := conn.Query(self.ctx, "SELECT auth_key_id FROM compute_enclave WHERE enclave_id = $1 AND incarnation = $2", enclaveId, incarnation)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&authKeyId))
			}
		})
	})
	return
}

func (self *enclaveInviteFixture) exec(sql string, args ...any) {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, sql, args...))
	})
}

// Asks for a new client with the key.
func (self *enclaveInviteFixture) enroll(authKey string) (*model.NetworkEnrollResult, int) {
	self.t.Helper()
	publicKey, _, err := ed25519.GenerateKey(nil)
	server.Raise(err)
	response := self.serve(http.MethodPost, "/network/enroll", "", &model.NetworkEnrollArgs{
		AuthKey: authKey, ClientPublicKey: publicKey, DeviceSpec: "indexer-enclave", AdminRefused: true, StrictExp: true,
	})
	enrolled := &model.NetworkEnrollResult{}
	if response.Code == http.StatusOK {
		server.Raise(json.Unmarshal(response.Body.Bytes(), enrolled))
	}
	return enrolled, response.Code
}

// The approved room's key carries the enclave's two tags and nothing more, enrolls one tagged client, and is the only one:
// a second ask for the same incarnation is refused. The proof is asked for as on the cloud invite, whose keys stay
// untagged, and the network's key administration stays closed to the device.
func TestEnclaveInviteEnrollsOnce(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		enclaveId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: enclaveId})
		self.admit(enclaveId, false)

		body := enclaveInviteBody(enclaveId, 1)
		for name, authorization := range map[string]string{"no proof": self.bearer.authorization(), "a network token": self.root(), "an API key": self.key()} {
			response := self.serve(http.MethodPost, enclaveInvitePath, authorization, body)
			if response.Code != http.StatusForbidden || self.keyOf(enclaveId, 1) != nil {
				t.Fatalf("%s: %d %s", name, response.Code, response.Body.String())
			}
		}
		authKey := self.mint(self.bearer, enclaveId, 1)
		enclaveTagId, enclaveIdTagId := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(enclaveId)
		key, err := model.PeekAuthKey(self.ctx, authKey)
		server.Raise(err)
		tagged := len(key.TagIds) == 2 && slices.Equal(key.TagIds[0], enclaveTagId.Bytes()) && slices.Equal(key.TagIds[1], enclaveIdTagId.Bytes())
		if !tagged || key.NetworkId != self.networkId || key.CreatorUserId != self.userId || key.Ephemeral || key.PreApproved || key.UseCount != 0 ||
			key.MaxUses != 1 || key.ExpireTime.Sub(key.CreateTime) != 300*time.Second {
			t.Fatalf("the key: %+v", key)
		}
		if claimed := self.keyOf(enclaveId, 1); claimed == nil || *claimed != key.AuthKeyId {
			t.Fatalf("the incarnation holds %v", claimed)
		}
		if response := self.ask(self.bearer, enclaveId, 1); response.Code != http.StatusForbidden || cloudInviteKeyCount(self.ctx, self.networkId) != 1 {
			t.Fatalf("a second key: %d", response.Code)
		}

		enrolled, status := self.enroll(authKey)
		if status != http.StatusOK {
			t.Fatalf("the enrollment: %d", status)
		}
		var clientCount int
		server.Db(self.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(self.ctx, `
				SELECT count(*) FROM network_client c JOIN network_client_owner o ON o.client_id = c.client_id
				WHERE c.client_id = $1 AND c.network_id = $2 AND o.tagged AND NOT o.ephemeral AND o.auth_key_id = $3
			`, enrolled.ClientId, self.networkId, key.AuthKeyId).Scan(&clientCount))
		})
		if clientCount != 1 {
			t.Fatal("the enclave enrolled as no tagged client")
		}
		if _, status := self.enroll(authKey); status != http.StatusUnauthorized {
			t.Fatalf("a spent key: %d", status)
		}

		cloud := self.serveEdited(http.MethodPost, "/sidecar/cloud-invite", self.bearer.authorization(), map[string]int{"duration_seconds": 300}, self.bearer.proof())
		cloudKey := map[string]string{}
		if cloud.Code != http.StatusOK || json.Unmarshal(cloud.Body.Bytes(), &cloudKey) != nil {
			t.Fatalf("the cloud invite: %d", cloud.Code)
		}
		if key, err := model.PeekAuthKey(self.ctx, cloudKey["auth_key"]); err != nil || len(key.TagIds) != 0 {
			t.Fatalf("the cloud invite's key: %+v %v", key, err)
		}
		administered := map[string]any{"duration_seconds": 300, "max_uses": 1, "tags": []string{fmt.Sprintf("%x", enclaveTagId.Bytes())}}
		if response := self.serveEdited(http.MethodPost, "/network/auth-keys", self.bearer.authorization(), administered, self.bearer.proof()); response.Code != http.StatusForbidden {
			t.Fatalf("the key administration: %d", response.Code)
		}
	})
}

// The body is exactly the three fields, whatever their order.
func TestEnclaveInviteBody(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		enclaveId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: enclaveId})
		self.admit(enclaveId, false)
		post := func(body string) *httptest.ResponseRecorder {
			return self.serveEdited(http.MethodPost, enclaveInvitePath, self.bearer.authorization(), json.RawMessage(body), self.bearer.proof())
		}
		id := enclaveId.String()
		for _, body := range []string{
			`{}`, `null`, `[]`,
			`{"duration_seconds":300,"enclave_id":"` + id + `"}`,
			`{"duration_seconds":300,"incarnation":1}`,
			`{"enclave_id":"` + id + `","incarnation":1}`,
			`{"duration_seconds":299,"enclave_id":"` + id + `","incarnation":1}`,
			`{"duration_seconds":901,"enclave_id":"` + id + `","incarnation":1}`,
			`{"duration_seconds":300.5,"enclave_id":"` + id + `","incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":0}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":-1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":"1"}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":18446744073709551615}`,
			`{"duration_seconds":300,"enclave_id":"{` + id + `}","incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + strings.Replace(id, "-", "", 1) + `","incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"00000000-0000-0000-0000-000000000000","incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":null,"incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1,"incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","Incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1,"tags":[]}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1,"max_uses":2}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1,"pre_approved":true}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1,"network_id":"` + id + `"}`,
		} {
			if response := post(body); response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "ur-authkey-") {
				t.Errorf("%s: %d", body, response.Code)
			}
		}
		if cloudInviteKeyCount(self.ctx, self.networkId) != 0 || self.keyOf(enclaveId, 1) != nil {
			t.Fatal("a malformed body left a key")
		}
		if response := post(`{"incarnation":1,"enclave_id":"` + strings.ReplaceAll(id, "-", "") + `","duration_seconds":900}`); response.Code != http.StatusOK {
			t.Fatalf("the fields in another order, the id without dashes: %d", response.Code)
		}
		// it was the incarnation's one key, whatever the spelling of the next ask
		for _, again := range []string{id, strings.ToUpper(id), strings.ReplaceAll(id, "-", "")} {
			if response := post(`{"duration_seconds":300,"enclave_id":"` + again + `","incarnation":1}`); response.Code != http.StatusForbidden {
				t.Fatalf("a second key for %s: %d", again, response.Code)
			}
		}
		if count := cloudInviteKeyCount(self.ctx, self.networkId); count != 1 {
			t.Fatalf("%d keys for one incarnation", count)
		}
	})
}

// Only the caller's own approved indexer room that is attesting now gets a key. Every other row answers as one that isn't
// there.
func TestEnclaveInviteRefusesOtherRooms(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		second := mintStrictExpBearer(test, self.routeAccessDbFixture)
		self.refused("no such enclave", self.bearer, server.NewId(), 1)
		rooms := map[string]enclaveInviteRoom{
			"another network's":    {networkId: server.NewId()},
			"another sponsor's":    {sponsorId: self.sidecarOf(second)},
			"an agents'":           {role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS},
			"a person's own start": {unapproved: true},
			"one whose room ended": {vmGone: true},
			"a removed one":        {removed: true},
		}
		for state := protocol.EnclaveState_ENCLAVE_STATE_REQUESTED; state <= protocol.EnclaveState_ENCLAVE_STATE_FAILED; state++ {
			if state != protocol.EnclaveState_ENCLAVE_STATE_ATTESTING {
				rooms[state.String()] = enclaveInviteRoom{state: state}
			}
		}
		for what, room := range rooms {
			room.enclaveId = server.NewId()
			self.admit(room.enclaveId, false)
			self.room(room)
			self.refused(what, self.bearer, room.enclaveId, 1)
			self.refused(what+", the next incarnation", self.bearer, room.enclaveId, 2)
		}

		// the sponsor's own ask, once the other's was refused
		enclaveId := server.NewId()
		self.admit(enclaveId, false)
		self.room(enclaveInviteRoom{enclaveId: enclaveId})
		self.refused("another device of the owner", second, enclaveId, 1)
		self.mint(self.bearer, enclaveId, 1)
	})
}

// The key needs a standing admission of this very enclave as an indexer, of a sidecar that isn't there yet. A log that
// can't be read makes none, and no refusal uses up the incarnation's one key.
func TestEnclaveInviteAsksTheLog(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		room := func() server.Id {
			enclaveId := server.NewId()
			self.room(enclaveInviteRoom{enclaveId: enclaveId})
			return enclaveId
		}
		enclaveId := room()
		self.refused("no admission", self.bearer, enclaveId, 1)
		self.admit(server.NewId(), false)
		self.refused("another enclave's admission", self.bearer, enclaveId, 1)
		self.revoke(self.admit(enclaveId, false))
		self.refused("a revoked admission", self.bearer, enclaveId, 1)
		suspended, suspendId := self.admit(enclaveId, false), server.NewId()
		self.land(bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{Header: self.world.Header(), Subject: suspended.Bytes(), SuspendId: suspendId.Bytes()})
		self.refused("a suspended admission", self.bearer, enclaveId, 1)

		agentsId := room()
		self.admit(agentsId, true)
		self.refused("an agents' admission", self.bearer, agentsId, 1)

		expiredId := room()
		self.admit(expiredId, false)
		restore := model.Testing_SetAuthKeyClock(func() time.Time { return self.world.Clock().Now().Add(25 * time.Hour) })
		self.refused("an admission past its time", self.bearer, expiredId, 1)
		restore()

		boundId := room()
		bound := self.admit(boundId, false)
		self.exec(`
			INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
			VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', now())
		`, bound, self.networkId, sidecartest.TestSigningKey(bound.String()).PublicKey())
		self.refused("an earlier incarnation's admission", self.bearer, boundId, 1)
		self.admit(boundId, false)
		self.mint(self.bearer, boundId, 1)

		// no log to read: 503, the same for an enclave that isn't there
		keyCount := cloudInviteKeyCount(self.ctx, self.networkId)
		model.SetConfigLogSequencer(nil)
		for _, id := range []server.Id{enclaveId, server.NewId()} {
			if response := self.ask(self.bearer, id, 1); response.Code != http.StatusServiceUnavailable {
				t.Fatalf("without a log: %d %s", response.Code, response.Body.String())
			}
		}
		model.SetConfigLogSequencer(self.log.ConfigLogSequencer)
		if cloudInviteKeyCount(self.ctx, self.networkId) != keyCount || self.keyOf(enclaveId, 1) != nil {
			t.Fatal("a key without the log")
		}
		self.admit(enclaveId, false)
		self.mint(self.bearer, enclaveId, 1)
	})
}

// A device that the log doesn't know, or that is marked as no person's own, gets no key for a room it sponsors.
func TestEnclaveInviteChecksTheDevice(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		unknown := mintStrictExpBearer(test, self.routeAccessDbFixture)
		enclaveId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: enclaveId, sponsorId: self.sidecarOf(unknown)})
		self.admit(enclaveId, false)
		self.refused("a device the log doesn't know", unknown, enclaveId, 1)

		ownId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: ownId})
		self.admit(ownId, false)
		mark := func(column string, value bool) {
			self.exec("UPDATE network_client_owner SET "+column+" = $2 WHERE client_id = $1", self.bearer.clientId, value)
		}
		for _, column := range []string{"tagged", "ephemeral"} {
			mark(column, true)
			self.refused(column, self.bearer, ownId, 1)
			mark(column, false)
		}
		// refused at the route's own gate, before the handler
		mark("forward_only", true)
		if response := self.ask(self.bearer, ownId, 1); response.Code != http.StatusForbidden || self.keyOf(ownId, 1) != nil {
			t.Fatalf("forward_only: %d", response.Code)
		}
		mark("forward_only", false)
		self.mint(self.bearer, ownId, 1)
	})
}

// In a Team an Owner and an Admin get the key and every other role none, whatever rights it was given, also when the role
// or the membership ends after it was read. None of them learns whether the log can be read.
func TestEnclaveInviteTeamRoles(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, true)
		set := func(update string) {
			self.exec("UPDATE network_member SET "+update+" WHERE network_id = $1 AND user_id = $2", self.networkId, self.userId)
		}
		room := func() server.Id {
			enclaveId := server.NewId()
			self.room(enclaveInviteRoom{enclaveId: enclaveId})
			self.admit(enclaveId, false)
			return enclaveId
		}
		enclaveId := room()
		for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleMember, model.NetworkMemberRoleNetworkAdmin, model.NetworkMemberRoleItAdmin,
			model.NetworkMemberRoleBillingAdmin, model.NetworkMemberRoleAuditor, "unknown"} {
			for _, rights := range []int{0, 1<<15 - 1} {
				set(fmt.Sprintf("role = '%s', rights = %d", role, rights))
				self.refused(fmt.Sprintf("%s with rights %d", role, rights), self.bearer, enclaveId, 1)
			}
		}
		model.SetConfigLogSequencer(nil)
		self.refused("a role that gets none, without a log", self.bearer, enclaveId, 1)
		model.SetConfigLogSequencer(self.log.ConfigLogSequencer)

		set("role = 'admin', rights = 0")
		previous := model.Testing_CreateAuthKeyBeforeTx
		defer func() { model.Testing_CreateAuthKeyBeforeTx = previous }()
		for _, update := range []string{"role = 'member'", "role = 'network_admin'", "pending = true"} {
			called := false
			model.Testing_CreateAuthKeyBeforeTx = func() { set(update); called = true }
			self.refused("after "+update, self.bearer, enclaveId, 1)
			if !called {
				t.Fatalf("%s came before the role was read", update)
			}
			set("role = 'admin', pending = false")
		}
		model.Testing_CreateAuthKeyBeforeTx = nil
		self.mint(self.bearer, enclaveId, 1)
		set("role = 'owner'")
		self.mint(self.bearer, room(), 1)

		lastId := room()
		model.Testing_CreateAuthKeyBeforeTx = func() {
			self.exec("DELETE FROM network_member WHERE network_id = $1 AND user_id = $2", self.networkId, self.userId)
		}
		self.refused("a removed Owner", self.bearer, lastId, 1)
	})
}

// Two asks at once for one incarnation, both past every check that comes before the key's transaction: one key.
func TestEnclaveInviteRace(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		previous := model.Testing_CreateAuthKeyBeforeTx
		defer func() { model.Testing_CreateAuthKeyBeforeTx = previous }()
		for round := range 5 {
			enclaveId := server.NewId()
			self.room(enclaveInviteRoom{enclaveId: enclaveId})
			self.admit(enclaveId, false)
			var both, done sync.WaitGroup
			both.Add(2)
			model.Testing_CreateAuthKeyBeforeTx = func() { both.Done(); both.Wait() }
			statuses := make([]int, 2)
			proofs := []func(*http.Request){self.bearer.proof(), self.bearer.proof()}
			for i := range statuses {
				done.Add(1)
				go func() {
					defer done.Done()
					statuses[i] = self.serveEdited(http.MethodPost, enclaveInvitePath, self.bearer.authorization(), enclaveInviteBody(enclaveId, 1), proofs[i]).Code
				}()
			}
			done.Wait()
			slices.Sort(statuses)
			if !slices.Equal(statuses, []int{http.StatusOK, http.StatusForbidden}) || cloudInviteKeyCount(self.ctx, self.networkId) != round+1 {
				t.Fatalf("round %d: %v and %d keys", round, statuses, cloudInviteKeyCount(self.ctx, self.networkId))
			}
		}
	})
}

// The next incarnation's key ends the unused ones of the incarnations before it, with an event as any revoked key has. A
// used one is left as it is, since it enrolls nobody.
func TestEnclaveInviteEndsEarlierKeys(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		enclaveId := server.NewId()
		next := func(incarnation int64) string {
			t.Helper()
			self.exec("UPDATE compute_enclave SET state = $2, vm_gone = true WHERE enclave_id = $1", enclaveId, int16(protocol.EnclaveState_ENCLAVE_STATE_STOPPED))
			self.room(enclaveInviteRoom{enclaveId: enclaveId, incarnation: incarnation})
			self.admit(enclaveId, false)
			return self.mint(self.bearer, enclaveId, incarnation)
		}
		first := next(1)
		if _, status := self.enroll(first); status != http.StatusOK {
			t.Fatalf("the first enrollment: %d", status)
		}
		second := next(2)
		third := next(3)
		if _, status := self.enroll(second); status != http.StatusUnauthorized {
			t.Fatalf("the ended incarnation's unused key: %d", status)
		}
		var revokedCount int
		server.Db(self.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(self.ctx, "SELECT count(*) FROM network_admin_event WHERE network_id = $1 AND action = $2",
				self.networkId, model.AdminEventActionAuthKeyRevoke).Scan(&revokedCount))
		})
		if keyCount := cloudInviteKeyCount(self.ctx, self.networkId); revokedCount != 1 || keyCount != 2 {
			t.Fatalf("%d keys revoked, %d left", revokedCount, keyCount)
		}
		if _, status := self.enroll(third); status != http.StatusOK {
			t.Fatalf("the third enrollment: %d", status)
		}
	})
}

// A keeper's start, which nobody approved, gets its key only where the enclave's first start was approved, the seller lost
// the room or the balance stopped it and has recovered, nobody stopped it, it is the same room, at most two such starts
// came before it in a week, and the calling device alone signed the one admission that is left.
func TestEnclaveInviteKeeperStart(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newEnclaveInviteFixture(test, t, false)
		// a restart after a lost first room, as each case changes it
		start := func(first enclaveInviteRoom, second enclaveInviteRoom) server.Id {
			t.Helper()
			enclaveId := server.NewId()
			first.enclaveId, second.enclaveId, second.incarnation, second.keeperStart = enclaveId, enclaveId, 2, true
			if first.state == 0 {
				self.lost(first)
			} else {
				self.room(first)
			}
			self.room(second)
			self.admit(enclaveId, false)
			return enclaveId
		}
		stopped := enclaveInviteRoom{state: protocol.EnclaveState_ENCLAVE_STATE_STOPPED, vmGone: true}
		balance := stopped
		balance.balance = true
		person := balance
		person.stopAsked = true
		balanceId, personId := start(balance, enclaveInviteRoom{}), start(person, enclaveInviteRoom{})
		for what, enclaveId := range map[string]server.Id{
			"an unapproved first start":      start(enclaveInviteRoom{unapproved: true}, enclaveInviteRoom{}),
			"an agents' first start":         start(enclaveInviteRoom{role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS}, enclaveInviteRoom{}),
			"another shape":                  start(enclaveInviteRoom{}, enclaveInviteRoom{shape: "cpu-4"}),
			"a person's stop":                start(stopped, enclaveInviteRoom{}),
			"a person's stop of a lost room": start(enclaveInviteRoom{stopAsked: true}, enclaveInviteRoom{}),
			"a removal":                      start(enclaveInviteRoom{removed: true}, enclaveInviteRoom{}),
			"a room that still runs":         start(enclaveInviteRoom{state: protocol.EnclaveState_ENCLAVE_STATE_RUNNING}, enclaveInviteRoom{}),
			"a balance with no account":      balanceId,
			"another device's start":         start(enclaveInviteRoom{}, enclaveInviteRoom{sponsorId: server.NewId()}),
		} {
			self.refused(what, self.bearer, enclaveId, 2)
		}
		aloneId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: aloneId, keeperStart: true})
		self.admit(aloneId, false)
		self.refused("a first incarnation", self.bearer, aloneId, 1)
		self.mint(self.bearer, start(enclaveInviteRoom{}, enclaveInviteRoom{}), 2)

		account := func(state sidecarmodel.ComputeAccountState, settled int64) {
			t.Helper()
			self.exec(`
				INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time)
				VALUES ($1, $2, $3, 0, 1, now())
				ON CONFLICT (network_id) DO UPDATE SET settled_nano_usd = $2, state = $3
			`, self.networkId, settled, int16(state))
		}
		account(sidecarmodel.ComputeAccountStateSuspended, 1000)
		self.refused("a suspended account", self.bearer, balanceId, 2)
		account(sidecarmodel.ComputeAccountStateActive, 0)
		self.refused("an empty balance", self.bearer, balanceId, 2)
		account(sidecarmodel.ComputeAccountStateActive, 1000)
		self.refused("a person's stop beside the balance's", self.bearer, personId, 2)
		self.mint(self.bearer, balanceId, 2)

		// an earlier incarnation still admitted, and only then revoked
		leftId := server.NewId()
		self.lost(enclaveInviteRoom{enclaveId: leftId})
		left := self.admit(leftId, false)
		self.room(enclaveInviteRoom{enclaveId: leftId, incarnation: 2, keeperStart: true})
		self.admit(leftId, false)
		self.refused("the lost incarnation is still admitted", self.bearer, leftId, 2)
		self.revoke(left)
		self.mint(self.bearer, leftId, 2)

		// a start of the keeper's that failed before it ran rests on the loss before it, unless a person stopped it
		again := func(failed enclaveInviteRoom) server.Id {
			t.Helper()
			failed.enclaveId, failed.incarnation = server.NewId(), 2
			failed.state, failed.cause, failed.vmGone = protocol.EnclaveState_ENCLAVE_STATE_FAILED, computeservice.EnclaveCauseTimeout, true
			self.lost(enclaveInviteRoom{enclaveId: failed.enclaveId})
			self.room(failed)
			self.room(enclaveInviteRoom{enclaveId: failed.enclaveId, incarnation: 3, keeperStart: true})
			self.admit(failed.enclaveId, false)
			return failed.enclaveId
		}
		self.mint(self.bearer, again(enclaveInviteRoom{keeperStart: true}), 3)
		self.refused("a person's stop of the failed start", self.bearer, again(enclaveInviteRoom{keeperStart: true, stopAsked: true}), 3)
		self.refused("a person's failed start", self.bearer, again(enclaveInviteRoom{}), 3)

		// the third such start in a week, until the first of them is older
		weekId := server.NewId()
		self.lost(enclaveInviteRoom{enclaveId: weekId, age: 30 * 24 * time.Hour})
		self.lost(enclaveInviteRoom{enclaveId: weekId, incarnation: 2, keeperStart: true, age: 6 * 24 * time.Hour})
		self.lost(enclaveInviteRoom{enclaveId: weekId, incarnation: 3, keeperStart: true, age: time.Hour})
		self.room(enclaveInviteRoom{enclaveId: weekId, incarnation: 4, keeperStart: true})
		self.admit(weekId, false)
		self.refused("a third start in a week", self.bearer, weekId, 4)
		self.exec("UPDATE compute_enclave SET create_time = create_time - interval '2 days' WHERE enclave_id = $1 AND incarnation = 2", weekId)
		self.mint(self.bearer, weekId, 4)

		// the owner's second device started it, and the first one signed its admission: with an approval that is enough
		second := mintStrictExpBearer(test, self.routeAccessDbFixture)
		secondId := self.sidecarOf(second)
		device := self.admission(secondId)
		device.MemberId = self.world.OwnerMemberId().Bytes()
		self.land(bridge.SignedType_SIGNED_SIDECAR_ADMIT, device)
		self.refused("an admission that another device signed", second, start(enclaveInviteRoom{sponsorId: secondId}, enclaveInviteRoom{sponsorId: secondId}), 2)
		approvedId := server.NewId()
		self.room(enclaveInviteRoom{enclaveId: approvedId, sponsorId: secondId})
		self.admit(approvedId, false)
		self.mint(second, approvedId, 1)
	})
}
