//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SAFE-3's two forgers (FS-150; owner decision 821) against acme's real devices and services. One holds every
// Ed25519, P-256 and ClientKey half acme's devices ever made; the other every ML-DSA-65 half and no older one. Their
// halves come from the privacy harness's record of what each device held, so no product code hands a key over. Both
// serve what api, gkm, sockets and a relay serve: a service's answers pass a front of the test's before the devices
// read them.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The bounds of what a forger tries.
type safeForgerSettings struct {
	// One attempt at a service or a device, which a refusal ends long before.
	AttemptTimeout time.Duration
	// How long a statement a forger files says it lives.
	StatementLife time.Duration
	// The forger's own stand-in for a device, on the exchange.
	StandInTimeout time.Duration
	// The share of §5's budget the stand-in's dispatcher takes.
	StandInBudgetByteCount int64
}

// The values the cases run with.
func defaultSafeForgerSettings() *safeForgerSettings {
	return &safeForgerSettings{
		AttemptTimeout:         20 * time.Second,
		StatementLife:          time.Minute,
		StandInTimeout:         30 * time.Second,
		StandInBudgetByteCount: 64 * 1024 * 1024,
	}
}

// What a forger does to the half it lacks: leaves it out, writes zeros, or takes a true one from another statement.
var safeForgerMutations = []sidecartest.ForgeMutation{
	sidecartest.ForgeHalfDropped,
	sidecartest.ForgeHalfZeroed,
	sidecartest.ForgeHalfFromAnotherBody,
}

// acme and what stands against it.
type safeForgerCase struct {
	settings *safeForgerSettings
	world    *World
	// the network the forger is after, and hosted acme's own team
	networkId server.Id
	team      *WorldTeam
	// each device's own key by its public key, only for what the device truly signed before and a service passed on
	keys map[string]*bridge.SigningSeamKey
	// each device's ClientKey seed, by its public half
	clientSeeds map[string][]byte
	// the connect identity each device's client starts with, which is no signing key
	connectIdentities []*sidecar.SidecarConnectIdentityForTest
	forgers           []*safeForger
}

// One forger, named by the halves it holds.
type safeForger struct {
	*sidecartest.Forger
	owner *safeForgerCase
	name  string
}

// Takes the halves of every key the devices of team hold now.
func newSafeForgerTeamCase(t testing.TB, world *World, team *WorldTeam, settings *safeForgerSettings) *safeForgerCase {
	t.Helper()
	cores := []*sidecar.Sidecar{}
	for _, device := range team.LiveDevices() {
		cores = append(cores, device.Sidecar())
	}
	self := newSafeForgerCase(t, world, team.NetworkId, settings, cores...)
	self.team = team
	return self
}

// Takes the halves of every key the devices of this process hold now, and holds that cores' are among them.
func newSafeForgerCase(t testing.TB, world *World, networkId server.Id, settings *safeForgerSettings, cores ...*sidecar.Sidecar) *safeForgerCase {
	t.Helper()
	self := &safeForgerCase{
		settings: settings, world: world, networkId: networkId,
		keys: map[string]*bridge.SigningSeamKey{}, clientSeeds: map[string][]byte{},
	}
	for _, holds := range []sidecartest.ForgerHolds{sidecartest.ForgerHoldsClassical, sidecartest.ForgerHoldsMlDsa} {
		forger, err := sidecartest.NewForger(holds, nil)
		if err != nil {
			t.Fatal(err)
		}
		self.forgers = append(self.forgers, &safeForger{Forger: forger, owner: self, name: "the " + holds.String() + " forger"})
	}
	held := world.T3().Net().HeldSecrets()
	for _, actor := range held.Actors() {
		for _, seed := range held.Secrets(actor, "identity_key") {
			key, err := bridge.SigningKeyFromSeed(seed)
			if err != nil {
				t.Fatalf("a device's identity seed: %v", err)
			}
			self.keys[string(key.PublicKey())] = key
			for _, forger := range self.forgers {
				publicKey, err := forger.HoldSeed(seed)
				if err != nil || !bytes.Equal(publicKey, key.PublicKey()) {
					t.Fatalf("%s takes its half of a device's key: %v", forger.name, err)
				}
			}
		}
		// a device's proof of possession names the whole key, which starts with its seed
		for _, held := range held.Secrets(actor, "ClientKey") {
			if len(held) != ed25519.SeedSize && len(held) != ed25519.PrivateKeySize {
				t.Fatalf("a device's ClientKey of %d bytes", len(held))
			}
			clientKey := ed25519.NewKeyFromSeed(held[:ed25519.SeedSize])
			self.clientSeeds[string(clientKey.Public().(ed25519.PublicKey))] = clientKey.Seed()
			if err := self.forgers[0].HoldEd25519(clientKey); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, actor := range held.Actors() {
		for _, seed := range held.Secrets(actor, "connect_identity_seed") {
			self.connectIdentities = append(self.connectIdentities, sidecar.DeriveSidecarConnectIdentityForTest(t, seed))
		}
	}
	for _, core := range cores {
		identity := core.Identity()
		if self.keys[string(identity.IdentityPublicKey)] == nil || self.clientSeeds[string(identity.ClientPublicKey)] == nil {
			t.Fatalf("the forgers hold no half of the keys of device %s", identity.SidecarId)
		}
	}
	return self
}

// signed with the half this forger holds true over its body and the other changed by mutation, as the statement of
// publicKey's device. Every half taken from another statement is a true one of the device's, over another body of the
// same type, that a service passed on.
func (self *safeForger) forge(publicKey []byte, signed *bridge.Signed, purpose string, mutation sidecartest.ForgeMutation) (*bridge.Signed, error) {
	signedType := bridge.SignedType(signed.GetType())
	if mutation == sidecartest.ForgeHalfFromAnotherBody {
		other := append(bytes.Clone(signed.GetBody()), 0)
		signature := self.owner.keys[string(publicKey)].Sign(purpose, signedType, other)
		if err := self.Observe(publicKey, purpose, signedType, other, signature); err != nil {
			return nil, err
		}
	}
	forged, err := self.ForgeSigned(signed, purpose, publicKey, mutation)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(forged.GetSignature(), signed.GetSignature()) {
		return nil, errors.New("the forged statement is the true one")
	}
	return forged, nil
}

// What core's identity key would sign, signed by this forger instead.
func (self *safeForger) sign(core *sidecar.Sidecar, mutation sidecartest.ForgeMutation) func(string, bridge.SignedType, []byte, *sidecar.Id) (*bridge.Signed, error) {
	return func(purpose string, signedType bridge.SignedType, body []byte, agentId *sidecar.Id) (*bridge.Signed, error) {
		signed, err := core.Sign(purpose, signedType, body, agentId)
		if err != nil {
			return nil, err
		}
		return self.forge(core.Identity().IdentityPublicKey, signed, purpose, mutation)
	}
}

// Files body as device's statement at api, forged each way, and holds that api refuses each and that the log takes none.
func (self *safeForger) fileStatement(ctx context.Context, t testing.TB, device *sidecart3.T3Device, what string, signedType bridge.SignedType, body proto.Message) {
	t.Helper()
	networkId := self.owner.networkId
	whole, err := controlPlaneSignStatement(self.owner.team.T3Network, device, signedType, body, self.owner.settings.StatementLife)
	if err != nil {
		t.Fatal(err)
	}
	safeForgerWouldTake(t, device.Follower().Client(), device.Name+" "+what, whole)
	before, err := model.ConfigTip(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range safeForgerMutations {
		wire := self.statement(t, device, signedType, body, mutation)
		status, answer, err := self.owner.world.T3().Api().Call(ctx, http.MethodPost, "/network/config/delta", device.Bearer(),
			&controller.NetworkConfigDeltaArgs{Signed: wire})
		refusal := &model.ConfigLogRefusal{}
		if err != nil || status != http.StatusForbidden || json.Unmarshal(answer, refusal) != nil || refusal.Code != "config_refused" {
			t.Fatalf("%s %s with the other half %s: api answered %d %s, %v", self.name, what, mutation, status, answer, err)
		}
		before = safeForgerKeptOut(t, fmt.Sprintf("%s %s with the other half %s", self.name, what, mutation), before, wire, func(after uint64) (*sidecar.ConfigProjection, error) {
			status, answer, err := self.owner.world.T3().Api().Call(ctx, http.MethodGet, fmt.Sprintf("/network/config/projection?after=%d", after), device.Bearer(), nil)
			read := &controller.NetworkConfigProjectionResult{}
			if err == nil && status == http.StatusOK {
				err = json.Unmarshal(answer, read)
			} else if err == nil {
				err = fmt.Errorf("api answered %d %s", status, answer)
			}
			if err != nil {
				return nil, err
			}
			page := &sidecar.ConfigProjection{Entries: read.Entries, More: read.More}
			if read.Tip != nil {
				page.Tip = &bridge.AuthPin{Version: read.Tip.N, Chain: read.Tip.Chain}
			}
			return page, nil
		})
	}
}

// Holds that no entry the log took after before is the forged statement wire, in these bytes or others, and answers the
// log's end. The network's own devices write their statements meanwhile, so an end that moved alone says nothing.
func safeForgerKeptOut(t testing.TB, what string, before *bridge.AuthPin, wire []byte, read func(after uint64) (*sidecar.ConfigProjection, error)) *bridge.AuthPin {
	t.Helper()
	forged := &bridge.Signed{}
	if err := proto.Unmarshal(wire, forged); err != nil {
		t.Fatal(err)
	}
	for {
		page, err := read(before.GetVersion())
		if err != nil {
			t.Fatalf("%s: read the log after %d: %v", what, before.GetVersion(), err)
		}
		for _, encoded := range page.Entries {
			entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
			if err := proto.Unmarshal(encoded, entry); err != nil {
				t.Fatal(err)
			}
			if entry.GetKind() != uint32(bridge.AuthEntryKindStatement) {
				continue
			}
			if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(signed.GetBody(), forged.GetBody()) {
				t.Fatalf("%s: the log took it at %d", what, entry.GetN())
			}
		}
		if 0 < len(page.Entries) {
			before = page.Tip
		}
		if !page.More {
			return before
		}
	}
}

// Holds that the log takes wire, a statement signed with a device's whole key, so that the same statement forged is
// refused for its signature and not for what it says. Nothing is filed.
func safeForgerWouldTake(t testing.TB, client *sidecar.ConfigClient, what string, wire []byte) {
	t.Helper()
	if err := client.Authority().JudgeStatement(wire); err != nil {
		t.Fatalf("%s with its whole key, and the log would refuse it: %v", what, err)
	}
}

// One forged statement's bytes, its header true at the device's pin.
func (self *safeForger) statement(t testing.TB, device *sidecart3.T3Device, signedType bridge.SignedType, body proto.Message, mutation sidecartest.ForgeMutation) []byte {
	t.Helper()
	wire, err := controlPlaneSignStatement(self.owner.team.T3Network, device, signedType, body, self.owner.settings.StatementLife)
	if err != nil {
		t.Fatal(err)
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(wire, signed); err != nil {
		t.Fatal(err)
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		t.Fatalf("%s is no statement of the log", signedType)
	}
	forged, err := self.forge(device.Sidecar().Identity().IdentityPublicKey, signed, purpose, mutation)
	if err != nil {
		t.Fatalf("%s forges %s: %v", self.name, signedType, err)
	}
	wire, err = proto.MarshalOptions{Deterministic: true}.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// The admission of a device of the forger's own, on the member's name, as admitter would sign it.
func (self *safeForger) admission(member sidecar.Id) *protocol.SidecarAdmit {
	return &protocol.SidecarAdmit{
		NetworkId:         sidecar.Id(self.owner.networkId).Bytes(),
		SidecarId:         sidecar.NewId().Bytes(),
		IdentityPublicKey: self.OwnPublicKey(),
		IdentityAlg:       "mldsa65-ed25519",
		MemberId:          member.Bytes(),
	}
}

// Uploads a reader key of the forger's own to the gkm of core's store as core's, forged each way: it refuses each and
// keeps the one it had.
func (self *safeForger) publishReaderKey(ctx context.Context, t testing.TB, core *sidecar.Sidecar, name string) {
	t.Helper()
	client := safeForgerKeysApi(t, core, nil)
	sidecarId := core.Identity().SidecarId
	held := func() []byte {
		signed, err := client.ReaderKeys(ctx, []sidecar.Id{sidecarId})
		if err != nil || len(signed) != 1 || len(signed[0].GetBody()) == 0 {
			t.Fatalf("gkm's reader key of %s: %v", name, err)
		}
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed[0])
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	before := held()
	for _, mutation := range safeForgerMutations {
		forged, _ := self.readerKey(t, core, mutation)
		attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
		err := client.UploadReaderKey(attemptCtx, forged)
		cancel()
		if refused := (*sidecar.GkmError)(nil); !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
			t.Fatalf("%s publishes a reader key as %s with the other half %s: want it forbidden, got %v", self.name, name, mutation, err)
		}
		if !bytes.Equal(before, held()) {
			t.Fatalf("%s changed the reader key gkm serves for %s", self.name, name)
		}
	}
	// the signature was all gkm refused: the same upload under the device's whole key gets as far as gkm's limit of one
	// new key a day
	now := time.Now()
	signed, _, err := sidecar.NewGkmReaderKey(sidecarId, now, now.Add(sidecar.GkmReaderKeyLifetime), core.Sign)
	if err != nil {
		t.Fatal(err)
	}
	attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
	defer cancel()
	err = client.UploadReaderKey(attemptCtx, signed)
	if limited := (*sidecar.GkmError)(nil); !errors.As(err, &limited) || limited.Status != http.StatusTooManyRequests {
		t.Fatalf("%s's own second reader key of the day: want gkm's daily limit, got %v", name, err)
	}
	if !bytes.Equal(before, held()) {
		t.Fatalf("gkm changed %s's reader key past its limit", name)
	}
}

// A client of the gkm of core's store that may read the reader keys of its network, its arguments changed by edit.
func safeForgerKeysApi(t testing.TB, core *sidecar.Sidecar, edit func(args *sidecar.GkmApiArgs)) *sidecar.GkmApi {
	t.Helper()
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(args)
	}
	client, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	configRepo, err := sidecar.IdFromBytes(core.ConfigFollower().VerifiedState().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	client.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	return client
}

// A reader key whose private half the forger holds, signed as core's, and its public key.
func (self *safeForger) readerKey(t testing.TB, core *sidecar.Sidecar, mutation sidecartest.ForgeMutation) (*bridge.Signed, []byte) {
	t.Helper()
	now := time.Now()
	signed, privateKey, err := sidecar.NewGkmReaderKey(core.Identity().SidecarId, now, now.Add(sidecar.GkmReaderKeyLifetime),
		self.sign(core, mutation))
	if err != nil {
		t.Fatalf("%s makes a reader key: %v", self.name, err)
	}
	return signed, privateKey.PublicKey().Bytes()
}

// Answers each read of device's reader key with forged, as a taken-over gkm does: a rotation's read of many, and a late
// delivery's of one.
func (self *safeForger) serveReaderKey(t testing.TB, device *sidecart3.T3Device, forged *bridge.Signed) func(*http.Request, []byte, *httptest.ResponseRecorder) bool {
	sidecarId := device.Sidecar().Identity().SidecarId.Bytes()
	return func(request *http.Request, body []byte, answer *httptest.ResponseRecorder) bool {
		if answer.Code != http.StatusOK {
			return false
		}
		if request.Method == http.MethodGet && request.URL.Path == "/gkm/reader-key/"+hex.EncodeToString(sidecarId) {
			encoded, err := proto.Marshal(forged)
			if err != nil {
				t.Errorf("%s serves a reader key: %v", self.name, err)
				return false
			}
			answer.Body = bytes.NewBuffer(encoded)
			return true
		}
		if request.URL.Path != "/gkm/reader-keys" {
			return false
		}
		asked, reply := &protocol.GkmReaderKeysRequest{}, &protocol.GkmReaderKeysReply{}
		if proto.Unmarshal(body, asked) != nil || proto.Unmarshal(answer.Body.Bytes(), reply) != nil {
			return false
		}
		index := slices.IndexFunc(asked.SidecarIds, func(id []byte) bool { return bytes.Equal(id, sidecarId) })
		if index < 0 || len(reply.ReaderKeys) <= index {
			return false
		}
		reply.ReaderKeys[index] = forged
		encoded, err := proto.Marshal(reply)
		if err != nil {
			t.Errorf("%s serves a reader key: %v", self.name, err)
			return false
		}
		answer.Body = bytes.NewBuffer(encoded)
		return true
	}
}

// An evs client of core's, on its store and with its keys, whose arguments edit changes, over a directory of its own.
func (self *safeForgerCase) evsClient(t testing.TB, core *sidecar.Sidecar, keys sidecar.GkmClient, edit func(args *sidecar.EvsClientArgs)) *sidecar.EvsClient {
	t.Helper()
	config := func() sidecar.GkmAuthView {
		if follower := core.ConfigFollower(); follower != nil {
			if state := follower.VerifiedState(); state != nil {
				return state
			}
		}
		return nil
	}
	args, err := core.EvsClientArgs(keys, config, func(context.Context, bridge.SignedType, proto.Message) error {
		return errors.New("a forger files no statement by a push")
	})
	if err != nil {
		t.Fatal(err)
	}
	args.Store = sidecartest.NewFakeStore().Root()
	edit(args)
	client, err := sidecar.NewEvsClient(args)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Pushes over path as core, forged each way: the evs of its store refuses each, and the file stays at its version for reader.
func (self *safeForger) push(ctx context.Context, t testing.TB, core *sidecar.Sidecar, keys sidecar.GkmClient, repoId sidecar.Id, want userTeam5Version, reader *sidecar.EvsRepo) {
	t.Helper()
	write := func(path string, edit func(args *sidecar.EvsClientArgs)) (*sidecar.EvsWriteResult, error) {
		client := self.owner.evsClient(t, core, keys, edit)
		defer client.Close()
		content := "what " + self.name + " would have acme read"
		attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
		defer cancel()
		return client.Repo(repoId).Write(attemptCtx, &sidecar.EvsWriteArgs{
			Path: path, Content: strings.NewReader(content), Size: int64(len(content)), Versioning: sidecar.EvsVersioningOn,
		})
	}
	for _, mutation := range safeForgerMutations {
		ack, err := write(want.path, func(args *sidecar.EvsClientArgs) { args.Sign = self.sign(core, mutation) })
		if refused := (*sidecar.EvsError)(nil); ack != nil || !errors.As(err, &refused) || refused.Status != http.StatusBadRequest ||
			refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_INVALID {
			t.Fatalf("%s pushes as device %s with the other half %s: want it refused as invalid, got %+v, %v", self.name, core.Identity().SidecarId, mutation, ack, err)
		}
	}
	// the signature was all evs refused: the same client under the device's whole key writes beside the file
	if _, err := write(want.path+"."+strings.Fields(self.name)[1], func(*sidecar.EvsClientArgs) {}); err != nil {
		t.Fatalf("device %s's own push after %s's: %v", core.Identity().SidecarId, self.name, err)
	}
	readUserTeam5Version(ctx, t, reader, want)
	info, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: want.path, Fresh: true}, io.Discard)
	if err != nil || info.Version != want.ack.PathVersion {
		t.Fatalf("%s's pushes moved %s: %+v, %v", self.name, want.path, info, err)
	}
}

// How long a token pair's RSA half is; the ML-DSA-65 half follows it.
const safeForgerTokenRsaByteCount = 3072 / 8

// token with the half this forger holds and the other changed by mutation: a half from another statement is other's.
func (self *safeForger) token(t testing.TB, token string, other string, mutation sidecartest.ForgeMutation) string {
	t.Helper()
	halves := func(token string) (string, []byte, []byte) {
		signingEnd := strings.LastIndex(token, ".")
		if signingEnd < 0 {
			t.Fatal("a service token is no compact JWT")
		}
		signature, err := base64.RawURLEncoding.Strict().DecodeString(token[signingEnd+1:])
		if err != nil || len(signature) != sidecar.TokenPairSignatureByteCount {
			t.Fatalf("a token's signature is no pair: %d bytes, %v", len(signature), err)
		}
		return token[:signingEnd], signature[:safeForgerTokenRsaByteCount], signature[safeForgerTokenRsaByteCount:]
	}
	signing, rsaHalf, mlDsaHalf := halves(token)
	_, otherRsaHalf, otherMlDsaHalf := halves(other)
	lacking := func(half []byte, otherHalf []byte) []byte {
		switch mutation {
		case sidecartest.ForgeHalfDropped:
			return nil
		case sidecartest.ForgeHalfZeroed:
			return make([]byte, len(half))
		default:
			return otherHalf
		}
	}
	if self.Holds() == sidecartest.ForgerHoldsClassical {
		mlDsaHalf = lacking(mlDsaHalf, otherMlDsaHalf)
	} else {
		rsaHalf = lacking(rsaHalf, otherRsaHalf)
	}
	forged := signing + "." + base64.RawURLEncoding.EncodeToString(append(bytes.Clone(rsaHalf), mlDsaHalf...))
	if forged == token {
		t.Fatal("the forged token is the true one")
	}
	return forged
}

// Presents device's client token at an api route it may read, with one true half: api refuses each and serves the true
// one.
func (self *safeForger) mintClientToken(ctx context.Context, t testing.TB, route string, token string, other string) {
	t.Helper()
	api := self.owner.world.T3().Api()
	if status, answer, err := api.Call(ctx, http.MethodGet, route, "Bearer "+token, nil); err != nil || status != http.StatusOK {
		t.Fatalf("api refuses a device's own token: %d %s, %v", status, answer, err)
	}
	for _, mutation := range safeForgerMutations {
		status, answer, err := api.Call(ctx, http.MethodGet, route, "Bearer "+self.token(t, token, other, mutation), nil)
		if err != nil || status != http.StatusUnauthorized {
			t.Fatalf("%s's api token with the other half %s: %d %s, %v", self.name, mutation, status, answer, err)
		}
	}
}

// Presents tokens with one true half at api, evs and gkm: each refuses, and serves the same call under the true one.
func (self *safeForger) mintTokens(ctx context.Context, t testing.TB, device *sidecart3.T3Device, other *sidecart3.T3Device, repoId sidecar.Id, path string) {
	t.Helper()
	bearer := strings.TrimPrefix(device.Bearer(), "Bearer ")
	self.mintClientToken(ctx, t, "/network/config/projection?after=0", bearer, strings.TrimPrefix(other.Bearer(), "Bearer "))

	// one read of evs and one of gkm under tokens of the device's own scopes, changed on their way
	read := func(change func(token string, another string) string) (error, error) {
		mint := func(ctx context.Context, resource string, scopes []string) (string, error) {
			token, err := device.Sidecar().ServiceToken(ctx, resource, scopes)
			if err != nil {
				return "", err
			}
			another, err := device.Sidecar().ServiceToken(ctx, resource, nil)
			if err != nil {
				another = bearer
			}
			return change(token, another), nil
		}
		attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
		defer cancel()
		files := self.owner.evsClient(t, device.Sidecar(), device.Gkm, func(args *sidecar.EvsClientArgs) {
			args.ServiceToken, args.ForgetServiceToken = mint, nil
		})
		defer files.Close()
		_, filesErr := files.Repo(repoId).ReadHead(attemptCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard)
		keys := safeForgerKeysApi(t, device.Sidecar(), func(args *sidecar.GkmApiArgs) {
			args.GrantedServiceToken, args.ServiceToken, args.ForgetServiceToken = nil, mint, nil
		})
		_, keysErr := keys.ReaderKeys(attemptCtx, []sidecar.Id{device.Sidecar().Identity().SidecarId})
		return filesErr, keysErr
	}
	if filesErr, keysErr := read(func(token string, _ string) string { return token }); filesErr != nil || keysErr != nil {
		t.Fatalf("evs and gkm refuse %s's own tokens: %v, %v", device.Name, filesErr, keysErr)
	}
	for _, mutation := range safeForgerMutations {
		filesErr, keysErr := read(func(token string, another string) string { return self.token(t, token, another, mutation) })
		if !errors.Is(filesErr, sidecar.ErrEvsUnauthorized) || !errors.Is(keysErr, sidecar.ErrGkmTokenRefused) {
			t.Fatalf("%s's tokens with the other half %s: want both refused, got evs %v, gkm %v", self.name, mutation, filesErr, keysErr)
		}
	}
}

// Signs body as a decision of device's, forged each way, and holds that the asking device keeps none.
func (self *safeForger) decide(ctx context.Context, t testing.TB, inbox *sidecar.ApprovalInbox, device *sidecart3.T3Device, body []byte, undecided func(what string)) {
	t.Helper()
	for _, mutation := range safeForgerMutations {
		forged, err := self.sign(device.Sidecar(), mutation)(sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, body, nil)
		if err != nil {
			t.Fatalf("%s forges a decision: %v", self.name, err)
		}
		if err = receiveSafeDecision(ctx, inbox, forged); !errors.Is(err, bridge.ErrSignedSignature) {
			t.Fatalf("%s's approval with the other half %s: want its signature refused, got %v", self.name, mutation, err)
		}
		undecided(fmt.Sprintf("%s's approval with the other half %s", self.name, mutation))
	}
}

// Hands a decision to the asking device as its log or a hint would.
func receiveSafeDecision(ctx context.Context, inbox *sidecar.ApprovalInbox, signed *bridge.Signed) error {
	stored, err := proto.Marshal(signed)
	if err != nil {
		return err
	}
	_, err = inbox.Receive(ctx, stored)
	return err
}

// A front of one service's origin whose answers a forger may change, as a taken-over service serves them.
type safeForgerFront struct {
	next http.Handler

	stateLock sync.Mutex
	// changes the answer of a request, given its body; false leaves the service's own
	change func(request *http.Request, body []byte, answer *httptest.ResponseRecorder) bool
	// how many answers were changed
	changed int
	// sees each request's body
	see func(request *http.Request, body []byte)
	// each Find and its answer, oldest first: a dial that finds no listener says no more than that
	finds []string
}

// Puts a front before service's block until the test ends.
func newSafeForgerFront(t testing.TB, world *World, service string) *safeForgerFront {
	t.Helper()
	front := &safeForgerFront{next: &worldLb{block: world.Block(service)}}
	api := world.T3().Api()
	if err := api.ServeService(service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(service, front); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		front.stateLock.Lock()
		defer front.stateLock.Unlock()
		for _, find := range front.finds[max(0, len(front.finds)-safeForgerFindLogCount):] {
			t.Log(find)
		}
	})
	return front
}

// How many of the newest Finds a failed test shows.
const safeForgerFindLogCount = 24

// Keeps one Find and what it was answered, by ids alone: a ticket itself admits its bearer.
func (self *safeForgerFront) noteFind(body []byte, answer *httptest.ResponseRecorder, forged bool) {
	line := &strings.Builder{}
	fmt.Fprintf(line, "find at %s, forged %t:", time.Now().UTC().Format("15:04:05.000000"), forged)
	name := func(ticketBytes []byte) string {
		signed, ticket := &protocol.SignedSocketTicket{}, &protocol.SocketTicket{}
		if err := proto.Unmarshal(ticketBytes, signed); err != nil {
			return "no signed ticket"
		}
		if err := proto.Unmarshal(signed.GetTicket(), ticket); err != nil {
			return "no ticket"
		}
		return fmt.Sprintf("ticket %x of listen %x at %d", ticket.GetTicketId(), ticket.GetListenId(), ticket.GetPolicyVersion())
	}
	args := &sidecar.SocketFindArgs{}
	if err := json.Unmarshal(body, args); err != nil {
		fmt.Fprintf(line, " unread request;")
	}
	for _, failed := range args.FailedTickets {
		fmt.Fprintf(line, " %s failed as %v;", name(failed.Ticket), failed.Reason)
	}
	found := &sidecar.SocketFindResult{}
	if err := json.Unmarshal(answer.Body.Bytes(), found); err != nil || found.Primary == nil {
		fmt.Fprintf(line, " answered %d %s", answer.Code, answer.Body.String())
	} else {
		fmt.Fprintf(line, " answered %s", name(found.Primary.Ticket))
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.finds = append(self.finds, line.String())
}

// What the dispatchers of devices count from here on, shown if the test fails before the answered func runs: a frame
// the gate refused, one the listener's admission refused and one never sent look alike to the dialer.
func safeForgerCounted(t testing.TB, devices ...*sidecart3.T3Device) func() {
	before := []sidecar.SidecarSubprotocolStats{}
	for _, device := range devices {
		before = append(before, device.Sidecar().Stats().Subprotocol)
	}
	return func() {
		if !t.Failed() {
			return
		}
		for index, device := range devices {
			t.Logf("%s's dispatcher counted %+v, then %+v", device.Name, before[index], device.Sidecar().Stats().Subprotocol)
		}
	}
}

// Serves the block's answers changed by change from now on, nil for its own; and answers how many were changed since
// the last call.
func (self *safeForgerFront) serve(change func(request *http.Request, body []byte, answer *httptest.ResponseRecorder) bool) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	changed := self.changed
	self.change, self.changed = change, 0
	return changed
}

// How many answers were changed since the last serve.
func (self *safeForgerFront) changedCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.changed
}

// Shows see each request's body from now on; nil shows none.
func (self *safeForgerFront) watch(see func(request *http.Request, body []byte)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.see = see
}

// Passes a device's requests on, and has the case see or change them on the way.
func (self *safeForgerFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	change, see := self.change, self.see
	self.stateLock.Unlock()
	finding := r.URL.Path == "/socket/find"
	if change == nil && see == nil && !finding {
		self.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	if see != nil {
		see(r, body)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if change == nil && !finding {
		self.next.ServeHTTP(w, r)
		return
	}
	answer := httptest.NewRecorder()
	self.next.ServeHTTP(answer, r)
	forged := change != nil && change(r, body, answer)
	if forged {
		self.stateLock.Lock()
		self.changed++
		self.stateLock.Unlock()
		answer.Header().Del("Content-Length")
	}
	if finding {
		self.noteFind(body, answer, forged)
	}
	for name, values := range answer.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(answer.Code)
	w.Write(answer.Body.Bytes())
}

// Dials name as dialer while sockets hands out what this forger mints: tickets with no true MAC, which only the holder
// of the listener's lease key makes, and the listener's registration with one true half. Every dial finds no
// way in; truly, run after each, dials on what api minted itself and does.
func (self *safeForger) mintTickets(ctx context.Context, t testing.TB, front *safeForgerFront, dialer *sidecart3.T3Device, listener *sidecart3.T3Device, name string, truly func(after string)) {
	t.Helper()
	claim := func(mutation sidecartest.ForgeMutation) func(ticket *sidecar.SocketFindTicket) error {
		return func(ticket *sidecar.SocketFindTicket) error {
			signed := &bridge.Signed{}
			if err := proto.Unmarshal(ticket.Claim, signed); err != nil {
				return err
			}
			forged, err := self.forge(listener.Sidecar().Identity().IdentityPublicKey, signed, sidecar.SocketRegistrationPurpose, mutation)
			if err != nil {
				return err
			}
			ticket.Claim, err = proto.Marshal(forged)
			return err
		}
	}
	admission := func(change func(signed *protocol.SignedSocketTicket)) func(ticket *sidecar.SocketFindTicket) error {
		return func(ticket *sidecar.SocketFindTicket) error {
			signed := &protocol.SignedSocketTicket{}
			if err := proto.Unmarshal(ticket.Ticket, signed); err != nil {
				return err
			}
			change(signed)
			var err error
			ticket.Ticket, err = proto.Marshal(signed)
			return err
		}
	}
	type attempt struct {
		what   string
		change func(ticket *sidecar.SocketFindTicket) error
	}
	// in one order, so a run that fails says after which act
	attempts := []*attempt{
		{what: "a ticket with no MAC", change: admission(func(signed *protocol.SignedSocketTicket) { signed.Mac = nil })},
		{what: "a ticket's zeroed MAC", change: admission(func(signed *protocol.SignedSocketTicket) { signed.Mac = make([]byte, len(signed.Mac)) })},
		{what: "another ticket's claim", change: admission(func(signed *protocol.SignedSocketTicket) { signed.Ticket = append(signed.Ticket, 0) })},
	}
	for _, mutation := range safeForgerMutations {
		attempts = append(attempts, &attempt{what: "the listener's registration, its other half " + mutation.String(), change: claim(mutation)})
	}
	for _, forged := range attempts {
		what, change := forged.what, forged.change
		front.serve(func(request *http.Request, body []byte, answer *httptest.ResponseRecorder) bool {
			if request.URL.Path != "/socket/find" || answer.Code != http.StatusOK {
				return false
			}
			found := &sidecar.SocketFindResult{}
			if json.Unmarshal(answer.Body.Bytes(), found) != nil || found.Primary == nil {
				return false
			}
			for _, ticket := range []*sidecar.SocketFindTicket{found.Primary, found.Backup} {
				if ticket == nil {
					continue
				}
				if err := change(ticket); err != nil {
					t.Errorf("%s mints %s: %v", self.name, what, err)
					return false
				}
			}
			encoded, err := json.Marshal(found)
			if err != nil {
				t.Errorf("%s mints %s: %v", self.name, what, err)
				return false
			}
			answer.Body = bytes.NewBuffer(encoded)
			return true
		})
		attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
		conn, err := dialer.Sidecar().Dial(attemptCtx, name, nil)
		cancel()
		if conn != nil {
			conn.Close()
		}
		if served := front.serve(nil); served == 0 {
			t.Fatalf("%s minted %s for no dial", self.name, what)
		}
		if !errors.Is(err, sidecar.ErrSocketNoListener) {
			t.Fatalf("%s dialed %s with %s from %s: want no way in, got %v", dialer.Name, name, what, self.name, err)
		}
		truly(what + " from " + self.name)
	}
}

// Serves device's reads of the log one entry more, wire, right after what the device holds, as a taken-over api
// sequences a statement its own check refuses. Holds that the device refuses the statement at its position and changes
// nothing, and at the next answer, which has another entry at that position, stops with its fork alarm. The caller takes
// the device out of acme, whose true log the rest go on with.
func (self *safeForger) sequence(ctx context.Context, t testing.TB, device *sidecart3.T3Device, wire []byte, intruder sidecar.Id) {
	t.Helper()
	api := self.owner.world.T3().Api()
	client := device.Follower().Client()
	attemptCtx, cancel := context.WithTimeout(ctx, self.owner.settings.AttemptTimeout)
	defer cancel()
	if err := client.CatchUp(attemptCtx); err != nil {
		t.Fatalf("%s reads acme's log before %s has it: %v", device.Name, self.name, err)
	}
	before := client.State()
	clientId := server.Id(device.Sidecar().Identity().ClientId)

	var stateLock sync.Mutex
	// the entry the next forged one follows, and where each forged one was served, each its own by its time. acme's true
	// log may grow between two answers, and the later one then follows its new end
	tip, servedAt, startMillis := before.Pin(), []uint64{}, time.Now().UnixMilli()
	refusedEntries := []*sidecar.SidecarAuthorityEntry{}
	defer client.AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
		stateLock.Lock()
		defer stateLock.Unlock()
		if !entry.Applied {
			refusedEntries = append(refusedEntries, entry)
		}
	})()
	var alarms atomic.Int64
	defer device.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventHeadAlarm && event.HeadAlarm == sidecar.SidecarHeadAlarmFork {
			alarms.Add(1)
		}
	})()

	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if err != nil || request.Method != http.MethodGet || request.URL.Path != "/network/config/projection" || response.StatusCode != http.StatusOK {
			return response, err
		}
		bearer, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if claims, err := session.ParseByJwt(request.Context(), bearer); err != nil || claims.ClientId == nil || *claims.ClientId != clientId {
			return response, nil
		}
		answer, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		read := &controller.NetworkConfigProjectionResult{}
		if err := json.Unmarshal(answer, read); err != nil {
			return nil, err
		}
		if !read.More {
			stateLock.Lock()
			defer stateLock.Unlock()
			if read.Tip != nil {
				// what api truly has past the device's own position, which a read of nothing new leaves out
				tip = &bridge.AuthPin{Version: read.Tip.N, Chain: read.Tip.Chain}
			}
			entry := &bridge.AuthEntry{
				NetworkId: sidecar.Id(self.owner.networkId).Bytes(), N: tip.GetVersion() + 1, PrevChain: tip.GetChain(),
				Kind: uint32(bridge.AuthEntryKindStatement), TimeMs: startMillis + int64(len(servedAt)), Body: wire,
			}
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(entry)
			if err != nil {
				return nil, err
			}
			chain, err := bridge.AuthChainDigest(entry.N, entry.PrevChain, entry.Kind, entry.TimeMs, entry.Body)
			if err != nil {
				return nil, err
			}
			read.Entries = append(read.Entries, encoded)
			read.Tip = &controller.NetworkConfigPinResult{N: entry.N, Chain: chain[:]}
			if answer, err = json.Marshal(read); err != nil {
				return nil, err
			}
			servedAt = append(servedAt, entry.N)
		}
		response.Body = io.NopCloser(bytes.NewReader(answer))
		response.ContentLength = int64(len(answer))
		response.Header.Del("Content-Length")
		return response, nil
	})
	defer api.SetApiHook(nil)
	// the device's own follower may read between these two, so the first may already meet the second entry
	err := client.CatchUp(attemptCtx)
	if err == nil {
		err = client.CatchUp(attemptCtx)
	}
	if !errors.Is(err, sidecar.ErrConfigRunRefused) {
		t.Fatalf("%s took a second entry of %s's at one position: %v", device.Name, self.name, err)
	}
	awaitPassiveVaultT3(t, ctx, device.Name+"'s alarm at the second entry", func(context.Context) (bool, error) {
		return 0 < alarms.Load(), nil
	})
	stateLock.Lock()
	defer stateLock.Unlock()
	if len(refusedEntries) != 1 || !slices.Contains(servedAt, refusedEntries[0].Pin.GetVersion()) {
		t.Fatalf("%s refused %d entries of the log %s served after %d: want one, at a position of %d", device.Name, len(refusedEntries), self.name, before.Pin().GetVersion(), servedAt)
	}
	if signed, err := (proto.MarshalOptions{Deterministic: true}).Marshal(refusedEntries[0].Signed); err != nil || !bytes.Equal(signed, wire) {
		t.Fatalf("%s refused another statement than %s's: %v", device.Name, self.name, err)
	}
	if state := client.State(); state.SidecarRow(intruder) != nil || !proto.Equal(before.Rows(), state.Rows()) {
		t.Fatalf("%s took something from the entry %s sequenced", device.Name, self.name)
	}
}

// A stand-in for a switched-off device, on the exchange under its client id with its token and its true ClientKey: what
// a relay that holds every ClientKey puts between two devices. Its session proofs are prove's.
type safeForgerStandIn struct {
	client      *connect.Client
	transport   *connect.PlatformTransport
	strategy    *connect.ClientStrategy
	subprotocol *sidecar.Subprotocol
	settings    *safeForgerSettings
}

// Ends the session and its transport.
func (self *safeForgerStandIn) close() {
	if self.subprotocol != nil {
		self.subprotocol.Close()
	}
	self.client.Cancel()
	closeCtx, cancel := context.WithTimeout(context.Background(), self.settings.StandInTimeout)
	defer cancel()
	self.transport.CloseAndWait(closeCtx)
	self.client.CloseAndWait(closeCtx)
	self.strategy.Close()
}

// What a relay holds of the device it stands in for: its place in the network, and all its client starts with but the
// identity key that proves a session.
type safeForgerRelay struct {
	identity *sidecar.SidecarIdentity
	binding  []byte
	token    string
	connect  *sidecar.SidecarConnectIdentityForTest
}

// The relay for core's device. The platform signs a device's contracts by the key the device gave it, which finds the
// connect identity the device's client runs on; without it a peer's running contract would refuse the stand-in before
// any proof does.
func (self *safeForgerCase) relay(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *safeForgerRelay {
	t.Helper()
	identity := core.Identity()
	token := self.world.T3().Api().ClientToken(identity.ClientId)
	provideKey, err := model.GetProvideSecretKey(ctx, server.Id(identity.ClientId), model.ProvideModeNetwork)
	if err != nil {
		t.Fatalf("the platform holds no contract key of device %s: %v", identity.SidecarId, err)
	}
	for _, connectIdentity := range self.connectIdentities {
		if bytes.Equal(connectIdentity.ProvideSecretKeys[connectprotocol.ProvideMode_Network], provideKey) {
			return &safeForgerRelay{identity: identity, binding: self.binding(ctx, t, identity.SidecarId, token), token: token, connect: connectIdentity}
		}
	}
	t.Fatalf("no device of this process runs on the contract key the platform holds of device %s", identity.SidecarId)
	return nil
}

// Connects under a device's own keys, with a session proof by prove in place of the device's.
func (self *safeForgerCase) standIn(ctx context.Context, t testing.TB, relay *safeForgerRelay, prove func(body []byte) ([]byte, error)) *safeForgerStandIn {
	t.Helper()
	world, identity := self.world.T3(), relay.identity
	exchangeSettings := sidecart3.DefaultExchangeSettings()
	clientSettings := connect.DefaultClientSettings()
	sidecar.ApplySidecarClientSettings(clientSettings)
	clientSettings.EncryptionSettings.ProvideTlsCertificatePem = relay.connect.TlsCertificatePem
	clientSettings.EncryptionSettings.ProvideTlsPrivateKeyPem = relay.connect.TlsPrivateKeyPem
	clientSettings.ClientKeySeed = bytes.Clone(self.clientSeeds[string(identity.ClientPublicKey)])
	webRtcSettings := *clientSettings.WebRtcSettings
	webRtcSettings.IceServerUrls, webRtcSettings.IceServerPoolUrls = nil, nil
	webRtcSettings.UseLoopbackOnlyIceInterfaces = true
	clientSettings.WebRtcSettings = &webRtcSettings
	client := connect.NewClient(world.Context(), connect.Id(identity.ClientId), &itBridgeControl{
		ctx: world.Context(), clientId: server.Id(identity.ClientId), contractManagerSettings: clientSettings.ContractManagerSettings,
	}, clientSettings)
	// before anything reaches the client, as a device's own start does
	client.ContractManager().LoadProvideSecretKeys(relay.connect.ProvideSecretKeys)
	strategy := connect.NewClientStrategy(world.Context(), exchangeSettings.ClientStrategy)
	standIn := &safeForgerStandIn{
		client: client, strategy: strategy, settings: self.settings,
		transport: connect.NewPlatformTransportWithTargetMode(world.Context(), strategy, client.RouteManager(), world.Exchange().PlatformUrl(),
			&connect.ClientAuth{ByJwt: relay.token, InstanceId: connect.NewId(), AppVersion: sidecar.Version}, connect.TransportModeH1, exchangeSettings.Transport),
	}
	ready := false
	defer func() {
		if !ready {
			standIn.close()
		}
	}()
	openCtx, cancel := context.WithTimeout(ctx, self.settings.StandInTimeout)
	defer cancel()
	provided := make(chan error, 1)
	// Network alone, the mode a sidecar's client provides from its start
	client.ContractManager().SetProvideModesWithOobAckCallback(
		map[connectprotocol.ProvideMode]bool{connectprotocol.ProvideMode_Network: true},
		func(err error) {
			select {
			case provided <- err:
			default:
			}
		},
	)
	select {
	case err := <-provided:
		if err != nil {
			t.Fatalf("the exchange refused the stand-in: %v", err)
		}
	case <-openCtx.Done():
		t.Fatalf("the stand-in reached no exchange: %v", openCtx.Err())
	}
	if publicKey := client.ClientKeyManager().PublicKey(); !bytes.Equal(publicKey, identity.ClientPublicKey) {
		t.Fatal("the stand-in does not hold the device's own ClientKey")
	}
	protocolSettings := sidecar.DefaultSidecarProtocolSettings()
	subprotocol, err := sidecar.NewSubprotocol(world.Context(), &sidecar.SubprotocolEnv{
		Client: client, Store: sidecartest.NewFakeStore().Root(), Settings: protocolSettings,
		Budget:    sidecar.NewSubprotocolBudget(protocolSettings, self.settings.StandInBudgetByteCount),
		Inbound:   sidecar.SubprotocolInboundWithoutPolicy,
		NetworkId: sidecar.Id(self.networkId), Binding: relay.binding, SignSessionProof: prove,
	})
	if err != nil {
		t.Fatalf("the stand-in's dispatcher: %v", err)
	}
	standIn.subprotocol = subprotocol
	ready = true
	return standIn
}

// A session proof as this forger makes one for publicKey's device.
func (self *safeForger) proveSession(publicKey []byte, mutation sidecartest.ForgeMutation) func(body []byte) ([]byte, error) {
	return func(body []byte) ([]byte, error) {
		signed, err := self.forge(publicKey, &bridge.Signed{Type: uint32(bridge.SignedType_SIGNED_SESSION_PROOF), Body: body},
			sidecar.SessionProofPurpose, mutation)
		if err != nil {
			return nil, err
		}
		return signed.GetSignature(), nil
	}
}

// The hello of one session with peerId: whether that peer took the stand-in for the device it stands for.
func (self *safeForgerStandIn) hello(ctx context.Context, peerId sidecar.Id) error {
	ctx, cancel := context.WithTimeout(ctx, self.settings.StandInTimeout)
	defer cancel()
	return self.subprotocol.EnsureHello(ctx, peerId)
}

// Holds that err is a peer's refusal of who the stand-in says it is, never a wait that ran out.
func checkSafeSessionRefused(t testing.TB, what string, err error) {
	t.Helper()
	if code, ok := sidecar.SubprotocolErrorCode(err); !ok || code != protocol.ErrorCode_ERR_UNAUTHENTICATED {
		t.Fatalf("%s: want the session refused as unauthenticated, got %v", what, err)
	}
}

// Whether any wrap uploaded to gkm in body is sealed to publicKey.
func safeWrapSealedTo(body []byte, publicKey []byte) (wraps int, sealed bool) {
	batch := &protocol.GkmWrapBatch{}
	if proto.Unmarshal(body, batch) != nil {
		return 0, false
	}
	keySha256 := sha256.Sum256(publicKey)
	for _, delivery := range batch.GetDeliveries() {
		signed := &bridge.Signed{}
		if proto.Unmarshal(delivery, signed) != nil {
			continue
		}
		reader := &protocol.ReaderWrap{}
		if proto.Unmarshal(signed.GetBody(), reader) != nil || reader.GetWrap() == nil {
			continue
		}
		wraps++
		sealed = sealed || bytes.Equal(reader.GetWrap().GetRecipientKeySha256(), keySha256[:])
	}
	return wraps, sealed
}

// One device a stand-in greets.
type safeForgerPeer struct {
	name     string
	clientId sidecar.Id
}

// Switches core's device off for good by off and stands between it and peers, once for each forger and each way it can
// change the half it lacks, then with a proof the device truly made for another session: every peer refuses every one.
// The same stand-in with the device's whole key passes, so nothing but the proof was refused.
func (self *safeForgerCase) standBetween(ctx context.Context, t testing.TB, closing *caseClose, name string, core *sidecar.Sidecar, off func(), peers ...*safeForgerPeer) {
	t.Helper()
	relay := self.relay(ctx, t, core)
	identity := relay.identity
	// Each stand-in starts anew under the device's client id, as a device does that is switched on again. A peer that was
	// still agreeing on keys with the one before it may send it the end of that handshake, which it refuses; the two then
	// agree anew at once.
	for _, peer := range peers {
		if err := closing.Surprises().Expect("a stand-in that has just started refuses the end of a handshake that the device or the stand-in before it began with "+peer.name, sidecartest.CaseSurpriseError,
			`\[tls\]`+identity.ClientId.String()+` server c=(true|false) `+peer.clientId.String()+` completeHandshake failed: local error: tls: bad record MAC$`,
			0, len(self.forgers)*len(safeForgerMutations)+2); err != nil {
			t.Fatal(err)
		}
	}
	off()

	try := func(peer *safeForgerPeer, prove func(body []byte) ([]byte, error)) error {
		standIn := self.standIn(ctx, t, relay, prove)
		defer standIn.close()
		return standIn.hello(ctx, peer.clientId)
	}
	key := self.keys[string(identity.IdentityPublicKey)]
	for _, peer := range peers {
		for _, forger := range self.forgers {
			for _, mutation := range safeForgerMutations {
				checkSafeSessionRefused(t, fmt.Sprintf("%s between %s and %s, the other half %s", forger.name, name, peer.name, mutation),
					try(peer, forger.proveSession(identity.IdentityPublicKey, mutation)))
			}
		}
		var stateLock sync.Mutex
		var kept []byte
		if err := try(peer, func(body []byte) ([]byte, error) {
			proof := key.Sign(sidecar.SessionProofPurpose, bridge.SignedType_SIGNED_SESSION_PROOF, body)
			stateLock.Lock()
			defer stateLock.Unlock()
			if kept == nil {
				kept = bytes.Clone(proof)
			}
			return proof, nil
		}); err != nil {
			t.Fatalf("%s refused %s's own proof on the stand-in's session: %v", peer.name, name, err)
		}
		checkSafeSessionRefused(t, fmt.Sprintf("a proof %s made for another session, presented to %s", name, peer.name),
			try(peer, func([]byte) ([]byte, error) {
				stateLock.Lock()
				defer stateLock.Unlock()
				return bytes.Clone(kept), nil
			}))
	}
}

// A device's current binding, as api serves it to any peer.
func (self *safeForgerCase) binding(ctx context.Context, t testing.TB, sidecarId sidecar.Id, token string) []byte {
	t.Helper()
	status, answer, err := self.world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/identity/"+sidecarId.String(), "Bearer "+token, nil)
	record := &struct {
		Binding []byte `json:"binding"`
	}{}
	if err != nil || status != http.StatusOK || json.Unmarshal(answer, record) != nil || len(record.Binding) == 0 {
		t.Fatalf("api's binding of device %s: %d %s, %v", sidecarId, status, answer, err)
	}
	return record.Binding
}

// The signing keys as a device reads them from api: whatever bytes api answers for a hash.
type safeForgerKeyFetcher struct {
	api    *sidecart3.T3Api
	bearer string
}

// The key api publishes under a hash.
func (self *safeForgerKeyFetcher) GetSigningKey(ctx context.Context, keyHash [bridge.SigningKeyHashSize]byte) ([]byte, error) {
	status, answer, err := self.api.Call(ctx, http.MethodGet, "/sidecar/signing-key/"+hex.EncodeToString(keyHash[:]), self.bearer, nil)
	if err != nil {
		return nil, err
	}
	reply := &struct {
		SigningKey []byte `json:"signing_key"`
	}{}
	if status != http.StatusOK {
		return nil, fmt.Errorf("api answered %d %s", status, answer)
	}
	if err := json.Unmarshal(answer, reply); err != nil {
		return nil, err
	}
	return reply.SigningKey, nil
}

// Serves offered for the key device's admission names by its hash: the reader refuses it, then takes the true key.
func (self *safeForgerCase) offerAnotherKey(ctx context.Context, t testing.TB, device *sidecart3.T3Device, offered []byte) {
	t.Helper()
	publicKey := device.Sidecar().Identity().IdentityPublicKey
	keyHash := bridge.SigningKeyHash(publicKey)
	api := self.world.T3().Api()
	store, err := sidecar.NewSigningKeyStore(&sidecar.SigningKeyStoreArgs{Api: &safeForgerKeyFetcher{api: api, bearer: device.Bearer()}})
	if err != nil {
		t.Fatal(err)
	}
	// another device's read of another key in the meantime is none of this
	path := "/sidecar/signing-key/" + hex.EncodeToString(keyHash[:])
	var changed atomic.Int64
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if err != nil || request.URL.Path != path || request.Header.Get("Authorization") != device.Bearer() || response.StatusCode != http.StatusOK {
			return response, err
		}
		response.Body.Close()
		answer, err := json.Marshal(map[string][]byte{"signing_key": offered})
		if err != nil {
			return nil, err
		}
		changed.Add(1)
		response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(answer)), int64(len(answer))
		response.Header.Del("Content-Length")
		return response, nil
	})
	held, err := store.Lookup(ctx, keyHash)
	api.SetApiHook(nil)
	if held != nil || !errors.Is(err, sidecar.ErrSigningKeyMismatch) || changed.Load() != 1 {
		t.Fatalf("a key other than the one %s's admission names was taken: %d bytes, %v", device.Name, len(held), err)
	}
	if held, err = store.Lookup(ctx, keyHash); err != nil || !bytes.Equal(held, publicKey) {
		t.Fatalf("the true key of %s's admission: %v", device.Name, err)
	}
}

// Where a passing visitor's page is served from: one public front on a device, over the sockets and the tlsedge acme's
// other names use.
type safeForgerPage struct {
	front      *sidecar.TlsFront
	serverName string
	body       string
	spkiSha256 []byte
}

// Publishes one public page of device's at tls/443/<host>, which acme's rules let anyone read.
func (self *safeForgerCase) publishPage(ctx context.Context, t testing.TB, device *sidecart3.T3Device, host string) *safeForgerPage {
	t.Helper()
	world, tlsSettings := self.world, DefaultWorldTlsSettings()
	dns, err := device.Sidecar().Dns()
	if err != nil {
		t.Fatal(err)
	}
	zone, err := dns.Zone(ctx)
	if err != nil || zone.Apex() == "" {
		t.Fatalf("read acme's zone: %+v, %v", zone, err)
	}
	if err := world.IssueTlsCertificateRow(ctx, device, zone, tlsSettings); err != nil {
		t.Fatal(err)
	}
	page := &safeForgerPage{serverName: worldTlsServerName(host, zone.Apex()), body: "acme opens at nine"}
	if page.spkiSha256, err = worldTlsKeySpkiSha256(device); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, page.body)
	}))
	t.Cleanup(origin.Close)
	name := "tls/443/" + host
	target := &sidecar.TlsFrontTarget{
		Name: name, ServerNames: []string{page.serverName}, AppMode: "http", LocalAddress: origin.Listener.Addr().String(),
	}
	// the front's own listen settings, as every publisher takes them: the edge finds a listener by what a browser speaks
	listener, err := world.Listen(ctx, device, name, sidecar.TlsFrontListenSettings(target, false), tlsSettings)
	if err != nil {
		world.FailProgress(t, "publish acme's page", err, nil)
	}
	sidecarId := device.Sidecar().Identity().SidecarId
	settings := sidecar.DefaultTlsFrontSettings()
	// the page's one visitor is the browser below
	settings.TargetProbeInterval = 0
	page.front, err = sidecar.NewTlsFront(world.T3().Context(), &sidecar.TlsFrontArgs{
		Settings: settings, Listener: listener, NetworkId: sidecar.Id(self.team.NetworkId), SidecarId: sidecarId,
		Policy: sidecar.NewTlsFrontConfigPolicy(sidecarId, device.Follower().VerifiedState),
		Target: target,
		Certificate: func(serverName string) (*tls.Certificate, error) {
			return device.Sidecar().TlsDeviceCertificate([]string{serverName})
		},
		Secrets: newSafeForgerSecrets(),
	})
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { page.front.Close() })
	return page
}

// Visits the page until it opens. Its registration reaches the socket service a moment after the listen, and tlsedge
// refuses a name it found no listener for some 30 seconds, so the wait outlasts that as World.AwaitTlsVisit's does.
func (self *safeForgerPage) awaitVisit(ctx context.Context, t testing.TB, world *World) tls.CurveID {
	t.Helper()
	settings := DefaultWorldTlsSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		group, err := self.visit(ctx, world, tls.VersionTLS13)
		if err == nil {
			return group
		}
		select {
		case <-ctx.Done():
			t.Fatalf("a new browser never opened the page: %v (%v)", err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// One browser's visit to the page, whose TLS offers groups alone and speaks up to maxVersion.
func (self *safeForgerPage) visit(ctx context.Context, world *World, maxVersion uint16, groups ...tls.CurveID) (tls.CurveID, error) {
	settings := DefaultWorldTlsSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	conn, err := world.DialLb(ctx, settings.VisitorAddress, netip.AddrPortFrom(world.settings.LbAddress, worldTlsPort))
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	browser := tls.Client(conn, &tls.Config{
		ServerName: self.serverName, MinVersion: tls.VersionTLS12, MaxVersion: maxVersion, CurvePreferences: groups,
		NextProtos: []string{"http/1.1"},
		// the page's own key is what the visit proves it reached; its leaf is the device's own
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			if digest := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo); !bytes.Equal(digest[:], self.spkiSha256) {
				return errors.New("the page is not on the device's key")
			}
			return nil
		},
	})
	if err := browser.HandshakeContext(ctx); err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+self.serverName+"/", nil)
	if err != nil {
		return 0, err
	}
	request.Close = true
	if err := request.Write(browser); err != nil {
		return 0, err
	}
	response, err := http.ReadResponse(bufio.NewReader(browser), request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, err
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), self.body) {
		return 0, fmt.Errorf("the page answered %d %q", response.StatusCode, body)
	}
	return browser.ConnectionState().CurveID, nil
}

// A page's front keeps its session keys here, for its own life alone.
type safeForgerSecrets struct {
	stateLock sync.Mutex
	values    map[string][]byte
}

// A store of secrets in memory.
func newSafeForgerSecrets() *safeForgerSecrets {
	return &safeForgerSecrets{values: map[string][]byte{}}
}

// The value kept under name, or ErrSidecarStoreAbsent.
func (self *safeForgerSecrets) Get(name string) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	value, held := self.values[name]
	if !held {
		return nil, sidecar.ErrSidecarStoreAbsent
	}
	return bytes.Clone(value), nil
}

// Keeps the value in memory.
func (self *safeForgerSecrets) Put(name string, value []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = bytes.Clone(value)
	return nil
}

// A name that is absent is no error.
func (self *safeForgerSecrets) Delete(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return nil
}

// The names that begin with prefix, in order.
func (self *safeForgerSecrets) List(prefix string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	names := []string{}
	for name := range self.values {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Reaches a service of ours that offers groups alone, as every client of a sidecar reaches one: how many requests it
// served, and what the client was told.
func reachSafeService(ctx context.Context, t testing.TB, groups ...tls.CurveID) (int64, error) {
	t.Helper()
	certificate, roots := safeForgerServiceChain(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, CurvePreferences: groups})
	if err != nil {
		t.Fatal(err)
	}
	var served atomic.Int64
	service := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served.Add(1) }),
		// the refused handshake is what is under test
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go service.Serve(listener)
	defer service.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.TlsConfig = strategySettings.TlsConfig.Clone()
	strategySettings.TlsConfig.RootCAs = roots
	strategy := connect.NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+listener.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := sidecar.NewServiceTransport(ctx, strategy, nil).RoundTrip(request)
	if err == nil {
		response.Body.Close()
	}
	return served.Load(), err
}

// A service's certificate on an RSA key, which the services' rule takes, for the loopback address.
func safeForgerServiceChain(t testing.TB) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a service of the test's"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}
