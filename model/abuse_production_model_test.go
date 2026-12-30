package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// §21.9's productions (abuse_production_model.go; ABUSE-M5-17): the allowlist against §21.9's text, a production's
// sections, its access log row before anything is read, canaries in content, keys and reasons reaching no export,
// and a sealed request's production writing no notice, admin event or hint. On Community (owner decision 816,
// D-ABUSE-9; storage-community-abuse): the store's sections saying no store held outside a grace, a hold there
// keeping server rows alone, sock-1's live registrations at production time and nothing sealed or signed of them,
// a grace and a hold placed in it reading as hosted, and a compute plan unchanged. On the private stack with sidecar_pending.

// A §2.8 row id.
func testProductionRowPattern() *regexp.Regexp {
	return regexp.MustCompile(`\b(api|connect|evs|gkm|tls|mx|smtp|dns|ops|sock)-[0-9]+\b`)
}

// §21.9's Production paragraph, through its bullets and up to "It never reaches".
func testProductionDesignParagraph(t testing.TB) string {
	t.Helper()
	sectionBytes, err := os.ReadFile(filepath.Join("..", "..", "sidecar", "design", "source", "sections", "21-ABUSE.md"))
	if err != nil {
		t.Fatal(err)
	}
	section := string(sectionBytes)
	start := strings.Index(section, "**Production** reaches only")
	end := strings.Index(section, "It never reaches")
	if start < 0 || end < start {
		t.Fatal("§21.9's Production paragraph moved")
	}
	return section[start:end]
}

// The §2.8 rows §21.9's Production paragraph names, and gkm's membership as the rows §2.8 says it shows in.
func testProductionDesignRows(t testing.TB) []string {
	t.Helper()
	paragraph := testProductionDesignParagraph(t)
	rowPattern := testProductionRowPattern()
	rows := rowPattern.FindAllString(paragraph, -1)
	if !strings.Contains(paragraph, "gkm's membership as sidecar ids") {
		t.Fatal("§21.9 no longer names gkm's membership")
	}
	listBytes, err := os.ReadFile(filepath.Join("..", "..", "sidecar", "metadata_list.yml"))
	if err != nil {
		t.Fatal(err)
	}
	membership := regexp.MustCompile(`membership shows only as sidecar ids in ([^,]+(?:, [^,]+)*) and ([a-z]+-[0-9]+), as in api-7`).FindStringSubmatch(string(listBytes))
	if membership == nil {
		t.Fatal("§2.8 no longer says where gkm's membership shows")
	}
	rows = append(rows, rowPattern.FindAllString(membership[1]+" "+membership[2], -1)...)
	slices.Sort(rows)
	return slices.Compact(rows)
}

// The allowlist is exactly §21.9's list, and holds none of the rows §21.9 says a production never reaches.
func TestProductionAllowlistMatchesDesign(t *testing.T) {
	allowed := []string{}
	names := map[string]bool{}
	for _, row := range AbuseProductionRows() {
		if names[row.Name] || row.Reach == "" || len(row.Rows) == 0 {
			t.Fatalf("entry %+v", row)
		}
		names[row.Name] = true
		allowed = append(allowed, row.Rows...)
	}
	slices.Sort(allowed)
	if design := testProductionDesignRows(t); !slices.Equal(allowed, design) {
		t.Fatalf("the allowlist reaches %v, §21.9 %v", allowed, design)
	}
	for _, never := range []string{"connect-2", "connect-3", "tls-2", "dns-2"} {
		if slices.Contains(allowed, never) {
			t.Fatalf("the allowlist reaches %s", never)
		}
	}

	// §21.9's Community bullet decides which networks each entry reaches: the rows it alone names on Community
	// alone, the projection's, evs's and gkm's where URnetwork holds the store, and the rest on every network
	paragraph := testProductionDesignParagraph(t)
	bulletStart := strings.Index(paragraph, "- for a Community network")
	if bulletStart < 0 {
		t.Fatal("§21.9 no longer has its Community bullet")
	}
	bullet, _, _ := strings.Cut(paragraph[bulletStart:], "\n")
	for _, phrase := range []string{
		"only the accounts, identities, abuse cases, contract pairs and edge and send records above",
		"it has no projection",
		"URnetwork holds none of its evs or gkm objects",
		"but for a downgrade's hosted copies during its grace",
	} {
		if !strings.Contains(bullet, phrase) {
			t.Fatalf("§21.9's Community bullet no longer says %q", phrase)
		}
	}
	rowPattern := testProductionRowPattern()
	otherRows := rowPattern.FindAllString(strings.Replace(paragraph, bullet, "", 1), -1)
	communityRows := []string{}
	for _, row := range rowPattern.FindAllString(bullet, -1) {
		if !slices.Contains(otherRows, row) {
			communityRows = append(communityRows, row)
		}
	}
	if !slices.Equal(communityRows, []string{"sock-1"}) {
		t.Fatalf("§21.9's Community bullet adds %v", communityRows)
	}
	storeRow := regexp.MustCompile(`^(api-7|evs-[0-9]+|gkm-[0-9]+)$`)
	for _, row := range AbuseProductionRows() {
		for _, id := range row.Rows {
			want := AbuseProductionEveryNetwork
			if slices.Contains(communityRows, id) {
				want = AbuseProductionCommunityNetwork
			} else if storeRow.MatchString(id) {
				want = AbuseProductionStoreNetwork
			}
			if row.Networks != want {
				t.Errorf("%s (%s) reaches %q, §21.9 %q", row.Name, id, row.Networks, want)
			}
		}
	}
}

// A push history source a test fills.
type testProductionPushHistory struct {
	rows []*evsservice.EvsPushHistoryRow
}

func (self *testProductionPushHistory) PushHistory(ctx context.Context, networkId server.Id, write func(row *evsservice.EvsPushHistoryRow) error) (*evsservice.EvsPushHistoryExport, error) {
	for _, row := range self.rows {
		if err := write(row); err != nil {
			return nil, err
		}
	}
	return &evsservice.EvsPushHistoryExport{RefCount: 1, VersionCount: len(self.rows)}, nil
}

// One network with what a production reads, a canary planted in each column it must not: a password hash, an SSO
// token, an identity's and a client's public keys, a binding's signatures, a reviewer's reason, an appellant's text
// and a device's description.
type testProductionWorld struct {
	networkId server.Id
	userAuth  string
	sidecarId server.Id
	caseId    server.Id
	capture   *sidecartest.PrivacyCapture
}

func newTestProductionWorld(t testing.TB, ctx context.Context) *testProductionWorld {
	t.Helper()
	world := &testProductionWorld{networkId: server.NewId(), sidecarId: server.NewId(), capture: sidecartest.NewPrivacyCapture()}
	adminUserId := server.NewId()
	world.userAuth = Testing_CreateNetwork(ctx, world.networkId, "production-"+strings.ReplaceAll(world.networkId.String()[24:], "-", ""), adminUserId)
	capture := world.capture
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET password_hash = $2 WHERE user_id = $1`, adminUserId, capture.Canary("password hash")))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth) VALUES ($1, 'google', $2, $3)`,
			adminUserId, capture.CanaryText("sso token"), "sso-"+world.userAuth,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', now())
			`,
			world.sidecarId, world.networkId, capture.Canary("identity key"),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
				VALUES ($1, 1, $2, $3, $4, now())
			`,
			world.sidecarId, server.NewId(), capture.Canary("client key"), capture.Canary("signatures"),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client (client_id, network_id, active, description) VALUES ($1, $2, true, $3)`,
			server.NewId(), world.networkId, capture.CanaryText("description"),
		))
		var err error
		networkId := world.networkId
		world.caseId, _, err = OpenAbuseCaseInTx(ctx, tx, &AbuseCaseArgs{
			NetworkId:     &networkId,
			Category:      AbuseCategoryPhishing,
			Target:        AbuseTarget{Kind: AbuseTargetKindHost, Name: "shop.production.example"},
			ReporterClass: AbuseReporterClassPublic,
			JoinKind:      AbuseJoinKindHost,
			JoinKey:       "shop.production.example",
		}, server.NowUtc(), DefaultAbuseSettings())
		if err != nil {
			t.Fatal(err)
		}
		reviewerId := server.NewId()
		if _, _, _, err := RecordAbuseActionInTx(ctx, tx, &AbuseActionArgs{
			ActionId:     server.NewId(),
			CaseId:       world.caseId,
			Kind:         AbuseActionKindHostKill,
			Target:       "shop.production.example",
			ReviewerId:   &reviewerId,
			ReviewReason: capture.CanaryText("review reason"),
		}, server.NowUtc(), DefaultAbuseSettings()); err != nil {
			t.Fatal(err)
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO abuse_appeal (appeal_id, case_id, network_id, user_id, reason, state, create_time)
				VALUES ($1, $2, $3, $4, $5, 'pending', now())
			`,
			server.NewId(), world.caseId, world.networkId, adminUserId, capture.CanaryText("appeal reason"),
		))
	})
	return world
}

// A signed-off request naming the world's network.
func (self *testProductionWorld) signedRequest(t testing.TB, ctx context.Context, sealed bool) *LegalRequest {
	t.Helper()
	request := testFileLegalRequest(t, ctx, LegalInstrumentCourtOrder, sealed, self.networkId)
	if _, err := SignLegalProduction(ctx, request.RequestId, server.NewId(), LegalSignoffRoleLegal); err != nil {
		t.Fatal(err)
	}
	signed, err := SignLegalProduction(ctx, request.RequestId, server.NewId(), LegalSignoffRoleEngineering)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The production's section of name.
func testProductionSection(t testing.TB, production *AbuseProduction, name string) *AbuseProductionSection {
	t.Helper()
	for _, section := range production.Sections {
		if section.Name == name {
			return section
		}
	}
	t.Fatalf("no section %s", name)
	return nil
}

// The access log rows of a case, by lookup kind.
func testAbuseAccessLogKinds(ctx context.Context, caseId *server.Id) (kinds []string) {
	server.Db(ctx, func(conn server.PgConn) {
		sql := `SELECT lookup_kind FROM abuse_access_log WHERE case_id = $1 ORDER BY access_time, log_id`
		args := []any{caseId}
		if caseId == nil {
			sql = `SELECT lookup_kind FROM abuse_access_log WHERE case_id IS NULL ORDER BY access_time, log_id`
			args = nil
		}
		result, err := conn.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				server.Raise(result.Scan(&kind))
				kinds = append(kinds, kind)
			}
		})
	})
	return
}

// A production of a network whose log api holds has a section for each allowlist entry, the network's account, identity
// and case among them, an unavailable section saying why, and the push history once a source is installed; its read is
// logged before anything is read, a failed log producing nothing; and no canary reaches the file.
func TestProduceLegalRequestExportsAndLogs(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestProductionWorld(t, ctx)
		// its store is at our servers, as a compute plan's is
		if err := Testing_HoldNetworkLog(ctx, world.networkId); err != nil {
			t.Fatal(err)
		}
		request := world.signedRequest(t, ctx, false)
		reader, err := NewAbuseReader(server.NewId(), DefaultAbuseSettings())
		if err != nil {
			t.Fatal(err)
		}

		// a log that fails produces nothing and leaves the request pending
		restore := Testing_SetAbuseAccessHook(func(step string) error {
			if step == AbuseAccessStepLogBefore {
				return errors.New("the log is down")
			}
			return nil
		})
		_, err = reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), DefaultAbuseProductionSettings())
		restore()
		if !errors.Is(err, ErrAbuseAccessLogFailed) {
			t.Fatalf("a failed log: %v", err)
		}
		if pending := getLegalRequest(ctx, request.RequestId); pending.ProductionState != LegalProductionStatePending {
			t.Fatalf("a failed log marked the request %s", pending.ProductionState)
		}

		// the log row stands before the first read of the network's rows
		logged := false
		restore = Testing_SetAbuseAccessHook(func(step string) error {
			if step == AbuseAccessStepLogAfter {
				logged = slices.Contains(testAbuseAccessLogKinds(ctx, &request.CaseId), string(AbuseLookupKindProduction))
			}
			return nil
		})
		production, err := reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), DefaultAbuseProductionSettings())
		restore()
		if err != nil {
			t.Fatal(err)
		}
		if !logged {
			t.Fatal("no access log row before the read")
		}
		if production.Version != AbuseProductionVersion || production.RequestId != request.RequestId ||
			len(production.Sections) != len(AbuseProductionRows()) || production.LegalSignoffId == production.EngineeringSignoffId {
			t.Fatalf("the production: %+v", production)
		}
		if produced := getLegalRequest(ctx, request.RequestId); produced.ProductionState != LegalProductionStateProduced {
			t.Fatalf("the request reads %s", produced.ProductionState)
		}
		for _, name := range []string{"accounts", "identities", "abuse_cases", "contracts", "edge_connections"} {
			if section := testProductionSection(t, production, name); section.State != AbuseProductionStateExported || section.NetworkId != world.networkId {
				t.Errorf("%s: %+v", name, section)
			}
		}
		for _, name := range []string{"reach_graph", "push_history", "drops", "request_log", "group_membership"} {
			if section := testProductionSection(t, production, name); section.State != AbuseProductionStateUnavailable || section.Reason == "" || len(section.Records) != 0 {
				t.Errorf("%s: %+v", name, section)
			}
		}
		// sock-1 is a network's alone that keeps its own storage
		if section := testProductionSection(t, production, "socket_registrations"); section.State != AbuseProductionStateNotReached || section.Reason == "" || len(section.Records) != 0 {
			t.Errorf("socket_registrations: %+v", section)
		}

		productionBytes, err := json.Marshal(production)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{world.userAuth, world.sidecarId.String(), world.caseId.String(), "shop.production.example", "host_kill", "sso-" + world.userAuth} {
			if !strings.Contains(string(productionBytes), want) {
				t.Errorf("the production lacks %q", want)
			}
		}
		world.capture.Add(sidecartest.PrivacyClassObject, "production", productionBytes)
		if findings := world.capture.Scan(); len(findings) != 0 {
			t.Fatalf("canaries in the production: %+v", findings)
		}

		// with a source, the push history is exported, its rows as the source gave them
		pushId := server.NewId()
		SetAbuseProductionPushHistorySource(&testProductionPushHistory{rows: []*evsservice.EvsPushHistoryRow{
			{PushId: sidecar.Id(pushId), Version: 1, TokenPaths: []string{}},
		}})
		defer SetAbuseProductionPushHistorySource(nil)
		production, err = reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), DefaultAbuseProductionSettings())
		if err != nil {
			t.Fatal(err)
		}
		history := testProductionSection(t, production, "push_history")
		if history.State != AbuseProductionStateExported || len(history.Records) != 1 {
			t.Fatalf("the push history: %+v", history)
		}
		// a bound cuts a section and says so
		settings := DefaultAbuseProductionSettings()
		settings.SectionRecordMaxCount = 1
		production, err = reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), settings)
		if err != nil {
			t.Fatal(err)
		}
		if accounts := testProductionSection(t, production, "accounts"); accounts.State != AbuseProductionStateTruncated || len(accounts.Records) != 1 {
			t.Fatalf("a bounded section: %+v", accounts)
		}
		if kinds := testAbuseAccessLogKinds(ctx, &request.CaseId); len(kinds) != 3 {
			t.Fatalf("access log rows %v", kinds)
		}
	})
}

// A production under a seal writes nothing the network could see: no admin event, no notice in the outbox, and the
// case stays barred.
func TestProduceSealedRequestWritesNoHint(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestProductionWorld(t, ctx)
		counts := func() (adminEvents int64, messages int64) {
			server.Db(ctx, func(conn server.PgConn) {
				if server.SidecarMg1Linked() {
					server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_admin_event WHERE network_id = $1`, world.networkId).Scan(&adminEvents))
				}
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM account_message_outbox WHERE network_id = $1`, world.networkId).Scan(&messages))
			})
			return
		}
		adminEventsBefore, messagesBefore := counts()
		request := world.signedRequest(t, ctx, true)
		reader, err := NewAbuseReader(server.NewId(), DefaultAbuseSettings())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), DefaultAbuseProductionSettings()); err != nil {
			t.Fatal(err)
		}
		if adminEvents, messages := counts(); adminEvents != adminEventsBefore || messages != messagesBefore {
			t.Fatalf("a sealed production wrote %d admin events and %d messages", adminEvents-adminEventsBefore, messages-messagesBefore)
		}
		if abuseCase := GetAbuseCase(ctx, request.CaseId); !abuseCase.Barred {
			t.Fatal("the sealed request's case is not barred")
		}
	})
}

// The sections of the store's rows, which say no store held on a Community network outside a grace.
func testAbuseProductionStoreSections() []string {
	return []string{"reach_graph", "push_history", "drops", "request_log", "group_membership"}
}

// The server rows' sections this build exports on every network.
func testAbuseProductionServerSections() []string {
	return []string{"accounts", "identities", "abuse_cases", "contracts", "edge_connections"}
}

// A push history source no production may ask.
type testAbuseProductionUnaskedPushHistory struct {
	t testing.TB
}

func (self *testAbuseProductionUnaskedPushHistory) PushHistory(ctx context.Context, networkId server.Id, write func(row *evsservice.EvsPushHistoryRow) error) (*evsservice.EvsPushHistoryExport, error) {
	self.t.Errorf("the push history of %s was asked", networkId)
	return &evsservice.EvsPushHistoryExport{}, nil
}

// A sockets store whose listing does not read.
type testAbuseProductionFailingSocketStore struct {
	socketsservice.SocketStore
	err error
}

func (self *testAbuseProductionFailingSocketStore) ListNames(ctx context.Context, networkId connect.Id, cursor string, count int) ([]*sidecar.SocketListName, string, error) {
	return nil, "", self.err
}

// A network's leases on a sockets store on the test Redis, on a fake clock whose leases last an hour, so no real-time
// field ttl ends one while the test runs: its store holder's evs/store lease, marked network, with its store Genesis's
// hash, which the store keeps under the claim alone; its receiver's smtp/25/mx; a blinded name, its seal a canary; a
// tls/ lease the clock has ended by production time; and another network's lease, its name a canary. Every claim's key
// and signature are canaries. The world's sidecar holds the live leases.
type testAbuseProductionSockets struct {
	store            *SocketStore
	clock            *sidecartest.FakeClock
	listenerClientId connect.Id
	nameToken        []byte
	storeGenesis     []byte
	endedName        string
}

func newTestAbuseProductionSockets(t testing.TB, ctx context.Context, world *testProductionWorld) *testAbuseProductionSockets {
	t.Helper()
	settings := socketsservice.DefaultSocketStoreSettings()
	settings.Lease = time.Hour
	settings.ClientSetTtl = 2 * time.Hour
	storeGenesis := sha256.Sum256([]byte("production store genesis"))
	nameToken := testSocketStoreId()
	sockets := &testAbuseProductionSockets{
		clock:            sidecartest.NewFakeClock(sidecartest.DefaultClockStart()),
		listenerClientId: testSocketStoreId(),
		nameToken:        nameToken[:],
		storeGenesis:     storeGenesis[:],
		endedName:        "tls/443/ended.production.example",
	}
	sockets.store = testSocketStore(sockets.clock, settings)
	capture := world.capture
	registration := func(networkId connect.Id, name string, nameToken []byte, protocolName string, appMode string, storeGenesis []byte) *sidecar.SocketRegistration {
		listenId := testSocketStoreId()
		claimBody, err := proto.Marshal(&protocol.SocketRegistrationClaim{
			NetworkId:    networkId.Bytes(),
			Name:         name,
			NameToken:    nameToken,
			ListenId:     listenId.Bytes(),
			Protocol:     protocolName,
			AppMode:      appMode,
			StoreGenesis: storeGenesis,
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := proto.Marshal(&bridge.Signed{Body: claimBody, Signature: capture.Canary("claim signature"), PublicKey: capture.Canary("claim key")})
		if err != nil {
			t.Fatal(err)
		}
		registration := &sidecar.SocketRegistration{
			Name:         name,
			NameToken:    nameToken,
			ListenId:     &listenId,
			Protocol:     protocolName,
			Version:      1,
			AppMode:      appMode,
			Weight:       100,
			MaxStreams:   256,
			Serving:      true,
			Claim:        claim,
			StoreGenesis: storeGenesis,
		}
		if 0 < len(nameToken) {
			registration.SealedName = append(capture.Canary("sealed name"), bytes.Repeat([]byte{0x5a}, 120)...)
		}
		return registration
	}
	apply := func(networkId connect.Id, listenerClientId connect.Id, sidecarId connect.Id, registrations ...*sidecar.SocketRegistration) {
		slices.SortFunc(registrations, func(a *sidecar.SocketRegistration, b *sidecar.SocketRegistration) int {
			return bytes.Compare(a.NameKey(), b.NameKey())
		})
		if _, err := sockets.store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId:        networkId,
			ListenerClientId: listenerClientId,
			SetVersion:       1,
			SidecarId:        &sidecarId,
			Registrations:    registrations,
		}); err != nil {
			t.Fatal(err)
		}
	}
	networkId := connect.Id(world.networkId)
	apply(networkId, testSocketStoreId(), testSocketStoreId(), registration(networkId, sockets.endedName, nil, "tcp", "http", nil))
	sockets.clock.Advance(settings.Lease / 2)
	apply(networkId, sockets.listenerClientId, connect.Id(world.sidecarId),
		registration(networkId, sidecar.SocketStoreName, nil, sidecar.SocketStoreProtocol, sidecar.SocketStoreAppModeNetwork, sockets.storeGenesis),
		registration(networkId, "smtp/25/mx", nil, "tcp", "", nil),
		registration(networkId, "", sockets.nameToken, "tcp", "", nil),
	)
	otherNetworkId := testSocketStoreId()
	apply(otherNetworkId, testSocketStoreId(), testSocketStoreId(), registration(otherNetworkId, "tls/443/"+capture.CanaryText("other network's name")+".example", nil, "tcp", "http", nil))
	// the first lease has ended, and the world's and the other network's have not
	sockets.clock.Advance(settings.Lease/2 + time.Second)
	return sockets
}

// sock-1's section of a production, exported, as its records.
func testAbuseProductionSocketRecords(t testing.TB, production *AbuseProduction) []*AbuseProductionSocketRecord {
	t.Helper()
	section := testProductionSection(t, production, "socket_registrations")
	if section.State != AbuseProductionStateExported || !slices.Equal(section.Rows, []string{"sock-1"}) {
		t.Fatalf("socket_registrations: %+v", section)
	}
	records := []*AbuseProductionSocketRecord{}
	for _, record := range section.Records {
		socketRecord, ok := record.(*AbuseProductionSocketRecord)
		if !ok {
			t.Fatalf("a socket_registrations record %T", record)
		}
		records = append(records, socketRecord)
	}
	return records
}

// A world's signed request and a reader to produce it with.
func testAbuseProductionRequest(t testing.TB, ctx context.Context, world *testProductionWorld) func(now time.Time, settings *AbuseProductionSettings) *AbuseProduction {
	t.Helper()
	request := world.signedRequest(t, ctx, false)
	reader, err := NewAbuseReader(server.NewId(), DefaultAbuseSettings())
	if err != nil {
		t.Fatal(err)
	}
	return func(now time.Time, settings *AbuseProductionSettings) *AbuseProduction {
		t.Helper()
		production, err := reader.ProduceLegalRequest(ctx, request.RequestId, now, settings)
		if err != nil {
			t.Fatal(err)
		}
		if len(production.Sections) != len(AbuseProductionRows()) {
			t.Fatalf("%d sections for %d entries", len(production.Sections), len(AbuseProductionRows()))
		}
		return production
	}
}

// A Community network outside a grace: the store's sections say no store held, whole and empty, its push history
// source never asked, while its server rows export as any network's; and sock-1 lists its live leases at production
// time by the store's listing, one name a page alike, the ended lease and another network's absent, each lease's name
// in plaintext or as its token path, its listener's client and sidecar, its mark and its store Genesis's hash, read
// from under its claim, and never a seal or a claim's key or signature. A hold placed outside a grace covers the
// network's server rows alone, so the store's sections still say no store held. sock-1 past its bound says truncated,
// and a sockets store that does not read makes it unavailable, the rest of the production unchanged.
func TestAbuseProductionCommunityReachesOnlyWhatUrnetworkHolds(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestProductionWorld(t, ctx)
		sockets := newTestAbuseProductionSockets(t, ctx, world)
		defer Testing_SetAbuseProductionSocketStore(sockets.store)()
		SetAbuseProductionPushHistorySource(&testAbuseProductionUnaskedPushHistory{t: t})
		defer SetAbuseProductionPushHistorySource(nil)
		produce := testAbuseProductionRequest(t, ctx, world)
		now := server.NowUtc()
		checkReach := func(production *AbuseProduction) {
			t.Helper()
			for _, name := range testAbuseProductionStoreSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateNoStoreHeld || section.Reason == "" || len(section.Records) != 0 {
					t.Errorf("%s: %+v", name, section)
				}
			}
			for _, name := range testAbuseProductionServerSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateExported || section.NetworkId != world.networkId {
					t.Errorf("%s: %+v", name, section)
				}
			}
		}

		production := produce(now, DefaultAbuseProductionSettings())
		checkReach(production)
		records := testAbuseProductionSocketRecords(t, production)
		// in name order, a token path's empty name first
		if len(records) != 3 {
			t.Fatalf("sock-1 lists %d leases: %+v", len(records), records)
		}
		blinded, holder, receiver := records[0], records[1], records[2]
		if blinded.Name != "" || blinded.NameToken != hex.EncodeToString(sockets.nameToken) || blinded.StoreGenesis != "" {
			t.Errorf("the blinded name's lease: %+v", blinded)
		}
		if holder.Name != sidecar.SocketStoreName || holder.NameToken != "" || holder.AppMode != sidecar.SocketStoreAppModeNetwork ||
			holder.StoreGenesis != hex.EncodeToString(sockets.storeGenesis) || holder.Protocol != sidecar.SocketStoreProtocol || holder.Version != 1 {
			t.Errorf("the store holder's lease: %+v", holder)
		}
		if receiver.Name != "smtp/25/mx" || receiver.NameToken != "" || receiver.StoreGenesis != "" {
			t.Errorf("the receiver's lease: %+v", receiver)
		}
		for _, record := range records {
			if record.Kind != "socket_registration" || record.ListenerClientId != server.Id(sockets.listenerClientId) ||
				record.SidecarId == nil || *record.SidecarId != world.sidecarId || record.ListenId == (server.Id{}) ||
				!record.Serving || record.Draining || record.LeaseExpireTimeMs <= sockets.clock.Now().UnixMilli() {
				t.Errorf("a lease: %+v", record)
			}
		}
		productionBytes, err := json.Marshal(production)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(productionBytes), "ended.production.example") {
			t.Error("the ended lease reached the production")
		}
		world.capture.Add(sidecartest.PrivacyClassObject, "production", productionBytes)
		if findings := world.capture.Scan(); len(findings) != 0 {
			t.Fatalf("canaries in the production: %+v", findings)
		}

		// one name a page reads every name, once
		settings := DefaultAbuseProductionSettings()
		settings.SocketNamePageCount = 1
		recordsBytes, err := json.Marshal(records)
		if err != nil {
			t.Fatal(err)
		}
		pagedBytes, err := json.Marshal(testAbuseProductionSocketRecords(t, produce(now, settings)))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pagedBytes, recordsBytes) {
			t.Errorf("paged %s, whole %s", pagedBytes, recordsBytes)
		}

		// A hold outside a grace can be placed without an available hosted log source.
		newTestLegalHoldStore(t)
		SetAbuseHoldSoftStateSource(NewAbuseHoldSoftStateSource(nil, nil))
		hold, inserted, err := PlaceLegalHold(ctx, &LegalHoldArgs{
			NetworkId: world.networkId,
			CaseId:    world.caseId,
			Kind:      sidecar.HoldKindPreserve2703f,
		}, now, nil)
		if err != nil || !inserted {
			t.Fatalf("placing Community hold: inserted %t, err %v", inserted, err)
		}
		headers, keys := testHoldSoftStateParts(t, ctx, hold.NetworkId, hold.CaseId)
		if len(headers) != 1 || !headers[0].Complete || len(keys) != 0 {
			t.Fatalf("Community hold soft state: %d parts, %d keys", len(headers), len(keys))
		}
		if !HeldNetworkIds(ctx, now)[world.networkId] {
			t.Fatal("the hold does not stand")
		}
		checkReach(produce(now, DefaultAbuseProductionSettings()))

		// past either bound sock-1 is cut and says so: its records', and the names it reads, of which the listing
		// holds the three with a live lease
		settings = DefaultAbuseProductionSettings()
		settings.SectionRecordMaxCount = 1
		if section := testProductionSection(t, produce(now, settings), "socket_registrations"); section.State != AbuseProductionStateTruncated || len(section.Records) != 1 {
			t.Errorf("sock-1 bounded by its records: %+v", section)
		}
		settings = DefaultAbuseProductionSettings()
		settings.SocketNameMaxCount = 2
		if section := testProductionSection(t, produce(now, settings), "socket_registrations"); section.State != AbuseProductionStateTruncated || len(section.Records) != 2 {
			t.Errorf("sock-1 bounded by its names: %+v", section)
		}

		// a listing refused or down makes sock-1 unavailable, saying why, and the rest reads as before
		settings = DefaultAbuseProductionSettings()
		settings.SocketNamePageCount = 0
		production = produce(now, settings)
		if section := testProductionSection(t, production, "socket_registrations"); section.State != AbuseProductionStateUnavailable || section.Reason == "" || len(section.Records) != 0 {
			t.Errorf("sock-1 with no page: %+v", section)
		}
		checkReach(production)
		backendCanary := world.capture.CanaryText("socket backend error")
		backendEndpoint := "redis.private.invalid:6379"
		restore := Testing_SetAbuseProductionSocketStore(&testAbuseProductionFailingSocketStore{
			err: errors.New("dial " + backendEndpoint + ": " + backendCanary),
		})
		production = produce(now, DefaultAbuseProductionSettings())
		restore()
		if section := testProductionSection(t, production, "socket_registrations"); section.State != AbuseProductionStateUnavailable || section.Reason != "the sockets store could not be read" || len(section.Records) != 0 {
			t.Errorf("sock-1 with its store down: %+v", section)
		}
		productionBytes, err = json.Marshal(production)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(productionBytes, []byte(backendCanary)) || bytes.Contains(productionBytes, []byte(backendEndpoint)) {
			t.Error("sockets backend details reached the production")
		}
		checkReach(production)
	})
}

// A Community network in a downgrade's grace, its network_acl_head row standing, reads as a hosted network: its store's
// sections ask their readers, the push history source among them, while sock-1 still lists its leases. A hold placed
// in the grace keeps the hosted copies past the grace's end. An overlapping hold keeps those copies through the
// expiry pass's transfer, and a hold that starts at the last expiry leaves them out on either side of that pass.
func TestAbuseProductionCommunityGraceAndItsHoldReadAsHosted(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true})()
		world := newTestProductionWorld(t, ctx)
		sockets := newTestAbuseProductionSockets(t, ctx, world)
		defer Testing_SetAbuseProductionSocketStore(sockets.store)()
		SetAbuseProductionPushHistorySource(&testProductionPushHistory{rows: []*evsservice.EvsPushHistoryRow{
			{PushId: sidecar.Id(server.NewId()), Version: 1, TokenPaths: []string{}},
		}})
		defer SetAbuseProductionPushHistorySource(nil)
		produce := testAbuseProductionRequest(t, ctx, world)
		now := server.NowUtc()
		checkHosted := func(production *AbuseProduction) {
			t.Helper()
			if section := testProductionSection(t, production, "push_history"); section.State != AbuseProductionStateExported || len(section.Records) != 1 {
				t.Errorf("push_history: %+v", section)
			}
			for _, name := range []string{"reach_graph", "drops", "request_log", "group_membership"} {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateUnavailable || section.Reason == "" {
					t.Errorf("%s: %+v", name, section)
				}
			}
			if records := testAbuseProductionSocketRecords(t, production); len(records) != 3 {
				t.Errorf("sock-1 lists %d leases", len(records))
			}
		}

		chain := sha256.Sum256([]byte("production grace head"))
		if _, err := AdvanceNetworkAclHead(ctx, world.networkId, 1, chain[:], false); err != nil {
			t.Fatal(err)
		}
		// before the person moved it home the network is hosted, as a compute plan's is: the store's own rows are reached,
		// and the sockets' row, which is a network's alone that keeps its own storage, isn't
		production := produce(now, DefaultAbuseProductionSettings())
		if section := testProductionSection(t, production, "push_history"); section.State != AbuseProductionStateExported || len(section.Records) != 1 {
			t.Errorf("push_history before the move: %+v", section)
		}
		if section := testProductionSection(t, production, "socket_registrations"); section.State != AbuseProductionStateNotReached || len(section.Records) != 0 {
			t.Errorf("socket_registrations before the move: %+v", section)
		}
		// in the grace after the move
		server.Tx(ctx, func(tx server.PgTx) {
			Testing_SetNetworkLogMovedInTx(ctx, tx, world.networkId, now.Add(-time.Hour))
		})
		checkHosted(produce(now, DefaultAbuseProductionSettings()))

		// a hold placed in the grace, then the grace's end as its deletion's finish takes it
		holdExpireTime := now.Add(90 * 24 * time.Hour)
		firstCase := testRetentionHold(t, ctx, world.networkId, now.Add(-time.Hour), holdExpireTime)
		server.Tx(ctx, func(tx server.PgTx) {
			copyHeldAclHeadBeforeRemovalInTx(ctx, tx, world.networkId, now)
			removeNetworkAclHeadInTx(ctx, tx, world.networkId)
		})
		if head, err := GetNetworkAclHead(ctx, world.networkId); err != nil || head != nil {
			t.Fatalf("the head stands: %+v, %v", head, err)
		}
		checkHosted(produce(now, DefaultAbuseProductionSettings()))

		newTestLegalHoldStore(t)
		SetAbuseHoldSoftStateSource(NewAbuseHoldSoftStateSource(nil, nil))
		checkPlacementUnavailable := func(at time.Time) {
			t.Helper()
			if _, inserted, err := PlaceLegalHold(ctx, &LegalHoldArgs{
				NetworkId: world.networkId,
				CaseId:    world.caseId,
				Kind:      sidecar.HoldKindPreserve2703f,
			}, at, nil); inserted || !errors.Is(err, ErrHoldPlacementSnapshotUnavailable) {
				t.Fatalf("placing a hold with retained hosted copies: inserted %t, err %v", inserted, err)
			}
			if hold := GetLegalHold(ctx, world.networkId, world.caseId); hold != nil {
				t.Fatal("placement acknowledged a hold without its hosted snapshot")
			}
			if headers, _ := testHoldSoftStateParts(t, ctx, world.networkId, world.caseId); len(headers) != 0 {
				t.Fatal("placement wrote an empty hosted snapshot")
			}
		}
		checkPlacementUnavailable(now.Add(time.Minute))

		end := func(caseId server.Id, at time.Time, wantErr error) {
			t.Helper()
			var ended bool
			var err error
			server.Tx(ctx, func(tx server.PgTx) {
				_, ended, err = EndLegalHoldInTx(ctx, tx, world.networkId, caseId, at)
			})
			if !errors.Is(err, wantErr) || ended != (wantErr == nil) {
				t.Fatalf("ended %t, err %v, want %v", ended, err, wantErr)
			}
		}
		checkNoStore := func(production *AbuseProduction) {
			t.Helper()
			for _, name := range testAbuseProductionStoreSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateNoStoreHeld || len(section.Records) != 0 {
					t.Errorf("%s after continuous coverage ended: %+v", name, section)
				}
			}
		}

		// Exercise overlapping holds already recorded before placement checked retained hosted copies.
		laterExpireTime := holdExpireTime.Add(time.Hour)
		laterCase := testRetentionHold(t, ctx, world.networkId, now.Add(time.Hour), laterExpireTime)
		lastExpireTime := laterExpireTime.Add(time.Hour)
		lastCase := testRetentionHold(t, ctx, world.networkId, laterExpireTime.Add(-time.Minute), lastExpireTime)
		testRetentionHold(t, ctx, world.networkId, lastExpireTime, lastExpireTime.Add(time.Hour))
		testRetentionHold(t, ctx, server.NewId(), now.Add(time.Hour), lastExpireTime.Add(time.Hour))
		checkHosted(produce(holdExpireTime, DefaultAbuseProductionSettings()))
		checkPlacementUnavailable(holdExpireTime)

		// Two holds expire before the worker runs. Their windows still prove coverage by the last one.
		checkHosted(produce(laterExpireTime, DefaultAbuseProductionSettings()))
		checkPlacementUnavailable(laterExpireTime)
		end(laterCase, laterExpireTime, ErrLegalHoldCopyPending)
		checkHosted(produce(laterExpireTime, DefaultAbuseProductionSettings()))
		end(firstCase, laterExpireTime, nil)
		end(laterCase, laterExpireTime, nil)
		checkHosted(produce(laterExpireTime, DefaultAbuseProductionSettings()))

		checkNoStore(produce(lastExpireTime, DefaultAbuseProductionSettings()))
		end(lastCase, lastExpireTime, nil)
		checkNoStore(produce(lastExpireTime, DefaultAbuseProductionSettings()))
	})
}

func TestAbuseProductionCommunityUnverifiedCustodyIsUnavailable(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := newTestProductionWorld(t, ctx)
		sockets := newTestAbuseProductionSockets(t, ctx, world)
		defer Testing_SetAbuseProductionSocketStore(sockets.store)()
		SetAbuseProductionPushHistorySource(&testAbuseProductionUnaskedPushHistory{t: t})
		defer SetAbuseProductionPushHistorySource(nil)
		produce := testAbuseProductionRequest(t, ctx, world)
		now := server.NowUtc()
		caseId := testRetentionHold(t, ctx, world.networkId, now.Add(-time.Hour), now.Add(time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO abuse_legal_hold (network_id, case_id, part, copied_rows)
				VALUES ($1, $2, 1, $3)`, world.networkId, caseId, []byte{holdCopyPartVersion}))
		})
		checkUnavailable := func(production *AbuseProduction) {
			t.Helper()
			for _, name := range testAbuseProductionStoreSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateUnavailable ||
					section.Reason != "the network's hosted storage custody could not be verified" || len(section.Records) != 0 {
					t.Errorf("%s: %+v", name, section)
				}
			}
			for _, name := range testAbuseProductionServerSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateExported {
					t.Errorf("%s: %+v", name, section)
				}
			}
			if records := testAbuseProductionSocketRecords(t, production); len(records) != 3 {
				t.Errorf("sock-1 lists %d leases", len(records))
			}
		}
		checkUnavailable(produce(now, DefaultAbuseProductionSettings()))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part = 1`, world.networkId, caseId))
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE network_acl_head RENAME COLUMN has_document TO head_read_unavailable_for_test`))
		})
		checkUnavailable(produce(now, DefaultAbuseProductionSettings()))

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_balance RENAME COLUMN pro TO tier_read_unavailable_for_test`))
		})
		reach := readAbuseProductionReach(ctx, world.networkId, now)
		for _, row := range AbuseProductionRows() {
			if row.Name == "socket_registrations" {
				section := exportAbuseProductionSection(ctx, row, world.networkId, reach, DefaultAbuseProductionSettings())
				if section.State != AbuseProductionStateUnavailable || section.Reason != "where the network keeps its storage could not be verified" || len(section.Records) != 0 {
					t.Errorf("sock-1 with its network's storage unknown: %+v", section)
				}
			}
		}
	})
}

// A compute plan's network and a Team's are unchanged with Community's rules on: their store's sections read as they
// always have, and sock-1 is not reached though the network's devices hold leases, so no lease of theirs reaches the
// file.
func TestAbuseProductionHostedPlansReadAsBefore(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestProductionWorld(t, ctx)
		sockets := newTestAbuseProductionSockets(t, ctx, world)
		defer Testing_SetAbuseProductionSocketStore(sockets.store)()
		produce := testAbuseProductionRequest(t, ctx, world)
		now := server.NowUtc()
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:             world.networkId,
			StartTime:             now.Add(-time.Hour),
			EndTime:               now.Add(30 * 24 * time.Hour),
			StartBalanceByteCount: 10 * Tib,
			BalanceByteCount:      10 * Tib,
			NetRevenue:            UsdToNanoCents(5),
			Pro:                   true,
		})
		Testing_SetNetworkComputePlan(ctx, world.networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))
		// Team's balances exist where the binary links MG6
		tiers := []NetworkTier{NetworkTierPro}
		if server.SidecarMg6Linked() {
			tiers = append(tiers, NetworkTierTeam)
		}
		t.Logf("tiers %v", tiers)
		for _, tier := range tiers {
			if tier == NetworkTierTeam {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE network_id = $1`, world.networkId))
				})
			}
			if read := NetworkTierOfFresh(ctx, world.networkId); read != tier {
				t.Fatalf("the network reads %s, want %s", read, tier)
			}
			production := produce(now, DefaultAbuseProductionSettings())
			for _, name := range testAbuseProductionStoreSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateUnavailable || section.Reason == "" {
					t.Errorf("%s on %s: %+v", name, tier, section)
				}
			}
			for _, name := range testAbuseProductionServerSections() {
				if section := testProductionSection(t, production, name); section.State != AbuseProductionStateExported {
					t.Errorf("%s on %s: %+v", name, tier, section)
				}
			}
			if section := testProductionSection(t, production, "socket_registrations"); section.State != AbuseProductionStateNotReached || len(section.Records) != 0 {
				t.Errorf("sock-1 on %s: %+v", tier, section)
			}
			productionBytes, err := json.Marshal(production)
			if err != nil {
				t.Fatal(err)
			}
			for _, absent := range []string{sidecar.SocketStoreName, "smtp/25/mx", hex.EncodeToString(sockets.nameToken), hex.EncodeToString(sockets.storeGenesis)} {
				if strings.Contains(string(productionBytes), absent) {
					t.Errorf("%q reached %s's production", absent, tier)
				}
			}
		}
	})
}

// A network with more clients than the bound has its contract section cut by client, and the section says so: no
// contract it lacks is told apart from one that never was.
func TestProduceLegalRequestContractsPastTheClientBoundSayTruncated(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestProductionWorld(t, ctx)
		request := world.signedRequest(t, ctx, false)
		reader, err := NewAbuseReader(server.NewId(), DefaultAbuseSettings())
		if err != nil {
			t.Fatal(err)
		}
		contracts := func(clientMaxCount int) *AbuseProductionSection {
			t.Helper()
			settings := DefaultAbuseProductionSettings()
			settings.ClientMaxCount = clientMaxCount
			production, err := reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), settings)
			if err != nil {
				t.Fatal(err)
			}
			return testProductionSection(t, production, "contracts")
		}
		// the world has one client, exactly the bound
		if section := contracts(1); section.State != AbuseProductionStateExported {
			t.Fatalf("at the bound: %+v", section)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client (client_id, network_id, active, description) VALUES ($1, $2, true, 'second')`,
				server.NewId(), world.networkId,
			))
		})
		if section := contracts(1); section.State != AbuseProductionStateTruncated {
			t.Fatalf("a client past the bound: %+v", section)
		}
		if section := contracts(2); section.State != AbuseProductionStateExported {
			t.Fatalf("a bound over both: %+v", section)
		}
	})
}

// A production never looks whole when rows it reaches went elsewhere. An account deleted under a hold may still be named
// by its order, and the sections whose rows the deletion moved into the hold say so; one deleted with no hold, between
// the sign-offs and the production, says that; and a standing network's section a hold copied rows of keeps its records
// and says the copies are not among them.
func TestProduceLegalRequestSaysWhereADeletedAccountsRowsAre(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		reader, err := NewAbuseReader(server.NewId(), DefaultAbuseSettings())
		if err != nil {
			t.Fatal(err)
		}
		produce := func(request *LegalRequest) *AbuseProduction {
			t.Helper()
			production, err := reader.ProduceLegalRequest(ctx, request.RequestId, server.NowUtc(), DefaultAbuseProductionSettings())
			if err != nil {
				t.Fatal(err)
			}
			return production
		}
		now := server.NowUtc()
		held := newTestProductionWorld(t, ctx)
		caseId := testRetentionHold(t, ctx, held.networkId, now.Add(-time.Hour), now.Add(80*24*time.Hour))
		body, err := encodeHoldCopyPart(&HoldCopyPartHeader{
			Version:  holdCopyPartVersion,
			CaseId:   caseId,
			Kind:     HoldCopyPartKindRows,
			Table:    tlsConnectionRecordTable,
			Columns:  []string{"connection_id"},
			Complete: true,
			RowCount: 1,
		}, [][]byte{[]byte(`["` + server.NewId().String() + `"]`)}, DefaultAbuseHoldCopySettings())
		if err != nil {
			t.Fatal(err)
		}
		testAbuseExec(t, ctx, `INSERT INTO abuse_legal_hold (network_id, case_id, part, copied_rows) VALUES ($1, $2, 1, $3)`, held.networkId, caseId, body)

		standing := produce(held.signedRequest(t, ctx, true))
		if section := testProductionSection(t, standing, "edge_connections"); section.State != AbuseProductionStateExported || !strings.Contains(section.Reason, "keeps copies") {
			t.Errorf("a standing account's copied rows: %+v", section)
		}
		for _, name := range []string{"accounts", "identities", "contracts", "abuse_cases"} {
			if section := testProductionSection(t, standing, name); section.State != AbuseProductionStateExported || section.Reason != "" {
				t.Errorf("a standing account's %s: %+v", name, section)
			}
		}

		unheld := newTestProductionWorld(t, ctx)
		unheldRequest := unheld.signedRequest(t, ctx, false)
		for _, networkId := range []server.Id{held.networkId, unheld.networkId} {
			if removed, _ := RemoveNetwork(ctx, networkId, nil); !removed {
				t.Fatal("the deletion was refused")
			}
		}

		// the order that comes after the deletion still names the held account
		deleted := produce(held.signedRequest(t, ctx, true))
		for _, name := range []string{"accounts", "identities"} {
			if section := testProductionSection(t, deleted, name); section.State != AbuseProductionStateUnavailable ||
				!strings.Contains(section.Reason, "keeps copies") || len(section.Records) != 0 {
				t.Errorf("the held account's %s: %+v", name, section)
			}
		}
		if section := testProductionSection(t, deleted, "abuse_cases"); section.State != AbuseProductionStateExported || len(section.Records) == 0 {
			t.Errorf("the held account's cases: %+v", section)
		}
		gone := produce(unheldRequest)
		for _, name := range []string{"accounts", "identities"} {
			if section := testProductionSection(t, gone, name); section.State != AbuseProductionStateUnavailable ||
				!strings.Contains(section.Reason, "no hold in force") || len(section.Records) != 0 {
				t.Errorf("the unheld account's %s: %+v", name, section)
			}
		}
		// and an account that no hold keeps, or that never was, is no account an order can name
		if _, _, err := FileLegalRequest(ctx, &LegalRequestArgs{
			RequestId: server.NewId(), Instrument: LegalInstrumentSubpoena, Country: "US", NetworkIds: []server.Id{unheld.networkId},
		}, now, DefaultLegalSettings()); !errors.Is(err, ErrLegalRequestInvalid) {
			t.Fatalf("a request naming a deleted account no hold keeps: %v", err)
		}
	})
}

// Runs a statement of the test's own.
func testAbuseExec(t testing.TB, ctx context.Context, sql string, args ...any) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, sql, args...))
	})
}
