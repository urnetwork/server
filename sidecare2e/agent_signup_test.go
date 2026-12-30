//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// AGENT-1's first step, for its wallet (sidecar DESIGN-MCP.md §51.5; CO-148, owner decision 821): an agent signs itself
// up with `ur signup --agent` and no person, on a computer with no keyring, and mints its key. Its network's wallet is
// a Solana key, so api asks for the double key's signature beside it. The wallet's exported secret alone brings the
// network back on another computer. Mallory found the wallet's private key from its address and has no seed: every way
// in by that wallet refuses her. An agent that calls api without ur, whose wallet registered no double key, signs in as
// it always did.
//
// The rest of AGENT-1, the `agent_only` mark, the paid sign-up and its budget, is on server's main and not here.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Where each caller without `ur` calls from, a /29 apart, since api counts refused sign-ins by it.
const (
	agentSignupPlainSource      = "198.51.100.8:50443"
	agentSignupMallorySource    = "198.51.100.16:50443"
	agentSignupMalloryKeySource = "198.51.100.24:50443"
	agentSignupAgentSource      = "198.51.100.32:50443"
)

// A wallet's file. A computer with a keyring keeps the wallet's key there and names the item. One without, as the agent's
// here, keeps the key itself, and so does the file an agent brings to another computer.
type agentSignupWallet struct {
	Blockchain    string `json:"blockchain"`
	WalletAddress string `json:"wallet_address"`
	KeyStoreItem  string `json:"key_store_item,omitempty"`
	SecretKey     string `json:"secret_key,omitempty"`
}

// One computer an agent runs `ur` on, with nothing of URnetwork's on it.
type agentSignupComputer struct {
	*s5NativeUr
	world *World
	name  string
	state string
}

// A computer of the agent's with nothing of URnetwork's on it, in a home folder of its own.
func newAgentSignupComputer(t testing.TB, world *userVariantWorld, name string) *agentSignupComputer {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-agent-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	return &agentSignupComputer{world: world.World, name: name, state: filepath.Join(dir, "ur", "agent"), s5NativeUr: &s5NativeUr{binary: world.binary, dir: dir, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "UR_INSTANCE=agent", "TERM=dumb",
		"XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"HTTPS_PROXY=" + world.Ingress.proxyFor(t, name), connect.ExtraRootCAFileEnv + "=" + world.Ingress.RootPath,
		// the sign-up calls api on Go's own client, before anything of URnetwork's is on the computer
		"SSL_CERT_FILE=" + world.Ingress.RootPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "no-session-bus"),
	}}}
}

func (self *agentSignupComputer) walletPath() string {
	return filepath.Join(self.state, "agent", "wallet.json")
}

// The wallet file the sign-up left and the secret key in it. A computer with no keyring keeps the key in one file of the
// person's alone (DESIGN 2.6), the wallet's own, which opens the network on another computer too: in no second file
// beside it, `ur`'s own key file included, and under no key store's name.
func (self *agentSignupComputer) wallet(t testing.TB) (*agentSignupWallet, ed25519.PrivateKey) {
	t.Helper()
	info, err := os.Lstat(self.walletPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o600 {
		t.Fatalf("the wallet's file has the mode %v, want 0600", info.Mode())
	}
	content, err := os.ReadFile(self.walletPath())
	if err != nil {
		t.Fatal(err)
	}
	wallet := &agentSignupWallet{}
	if err := json.Unmarshal(content, wallet); err != nil {
		t.Fatal(err)
	}
	secret, err := base64.StdEncoding.DecodeString(wallet.SecretKey)
	if err != nil || len(secret) != ed25519.PrivateKeySize || wallet.KeyStoreItem != "" {
		t.Fatalf("the wallet's file on a computer with no keyring: %d bytes of key, item %q, %v", len(secret), wallet.KeyStoreItem, err)
	}
	if solana.PrivateKey(secret).PublicKey().String() != wallet.WalletAddress {
		t.Fatalf("the wallet's file holds a key which is not the key of %s", wallet.WalletAddress)
	}
	if err := filepath.WalkDir(self.state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || path == self.walletPath() {
			return err
		}
		content, err := os.ReadFile(path)
		if bytes.Contains(content, secret) || bytes.Contains(content, []byte(wallet.SecretKey)) {
			t.Errorf("the wallet's key is in %s too", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return wallet, secret
}

var agentSignupNetworkPattern = regexp.MustCompile(`(?m)^network: (\S+) \(([0-9a-f-]{36})\), agent only: no person needed$`)

// `ur signup --agent`: the network it names, and the agent's own key.
func (self *agentSignupComputer) signUp(ctx context.Context, t testing.TB, screens *sidecartest.CaseScreens) (networkId server.Id, apiKey string) {
	t.Helper()
	output, err := self.run(ctx, "signup", "--agent")
	if err != nil {
		t.Fatalf("ur signup --agent on %s: %v", self.name, err)
	}
	// what `ur` wrote is all the log this computer has, so the close scans it for the wallet's secret as one
	self.world.T3().Net().Capture().Add(sidecartest.PrivacyClassLog, self.name+"'s ur signup --agent", []byte(output))
	screens.Showed(self.name, "ur signup --agent", output)
	screens.Says(self.name, "ur signup --agent", "agent only: no person needed", "wallet: ", "agent key: ")
	network := agentSignupNetworkPattern.FindStringSubmatch(output)
	if network == nil {
		t.Fatalf("ur signup --agent on %s names no network: %q", self.name, output)
	}
	if networkId, err = server.ParseId(network[2]); err != nil {
		t.Fatal(err)
	}
	// the only way into the network is where `ur` says it is, for whoever keeps a copy of it
	if want := "its key in " + self.walletPath() + "\n"; !strings.Contains(output, want) {
		t.Fatalf("ur signup --agent on %s says %q, want %q", self.name, output, want)
	}
	key, err := os.ReadFile(filepath.Join(self.state, "agent", "key"))
	if err != nil {
		t.Fatal(err)
	}
	if apiKey = strings.TrimSpace(string(key)); apiKey == "" || strings.Contains(output, apiKey) {
		t.Fatalf("ur signup --agent on %s left no key of the agent's, or printed it", self.name)
	}
	return networkId, apiKey
}

// Whoever calls api with a wallet's key and no `ur`.
type agentSignupCaller struct {
	world   *World
	address string
	// where the caller calls from, as the lb in front of api writes it: api counts refused sign-ins by its /29
	source string
	// signs as the wallet's chain does
	sign func(message []byte) []byte
	// signs beside it, nil for a caller with none
	doubleKey *bridge.SigningKey
}

// Has the close look for the addresses these callers call from in all that api keeps and logs: a sign-up and a sign-in
// leave their address nowhere (AGENT-1's recorder). api reads it in the head the lb writes, in memory alone, and call
// holds each answer to it.
func plantAgentSignupSources(t testing.TB, closing *caseClose, capture *sidecartest.PrivacyCapture, sources ...string) {
	t.Helper()
	const kind = "a caller's address"
	if err := capture.Declare("connect-3", kind, sidecartest.PrivacyClassHandler); err != nil {
		t.Fatal(err)
	}
	closing.settings.Privacy.UnshownKindReasons[kind] = "no surface shows an agent the address it called from"
	for _, source := range sources {
		address, _, _ := net.SplitHostPort(source)
		closing.Plant(capture, kind, address)
	}
}

// A wallet_auth over a fresh challenge to sign in, which api issues to anybody.
func (self *agentSignupCaller) walletAuth(ctx context.Context, t testing.TB) *model.WalletAuthArgs {
	t.Helper()
	return self.signChallenge(ctx, t, "", model.WalletAuthChallengePurposeSignIn)
}

// A wallet_auth over a fresh challenge to add the wallet to the account of credential, which api issues to that account
// alone. The apps and ur.io ask for it like this.
func (self *agentSignupCaller) addWalletAuth(ctx context.Context, t testing.TB, credential string) *model.WalletAuthArgs {
	t.Helper()
	return self.signChallenge(ctx, t, credential, model.WalletAuthChallengePurposeAddSignIn)
}

// The caller's signatures over a fresh challenge for purpose.
func (self *agentSignupCaller) signChallenge(ctx context.Context, t testing.TB, credential string, purpose string) *model.WalletAuthArgs {
	t.Helper()
	blockchain := "solana"
	challenge := &model.WalletAuthChallengeResult{}
	self.require(ctx, t, "/auth/wallet-challenge", credential,
		&model.WalletAuthChallengeArgs{WalletAddress: &self.address, Blockchain: &blockchain, Purpose: &purpose}, challenge)
	if challenge.MessageTemplate == "" || !challenge.DoubleKey {
		t.Fatalf("the challenge says it takes a double key: %v", challenge.DoubleKey)
	}
	walletAuth := &model.WalletAuthArgs{
		PublicKey: self.address, Blockchain: blockchain, Message: challenge.MessageTemplate,
		Signature: base64.StdEncoding.EncodeToString(self.sign([]byte(challenge.MessageTemplate))),
	}
	if self.doubleKey != nil {
		signature, err := self.doubleKey.SignWalletSignIn(self.address, challenge.MessageTemplate)
		if err != nil {
			t.Fatal(err)
		}
		walletAuth.DoublePublicKey = base64.StdEncoding.EncodeToString(self.doubleKey.PublicKey())
		walletAuth.DoubleSignature = base64.StdEncoding.EncodeToString(signature)
	}
	return walletAuth
}

// The answer to one call from the caller's address: its status and its text.
func (self *agentSignupCaller) call(ctx context.Context, t testing.TB, path string, credential string, body any) (int, []byte) {
	t.Helper()
	content, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	api := self.world.T3().Api()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api."+server.RequireDomain()+path, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-UR-Forwarded-For", self.source)
	if credential != "" {
		request.Header.Set("Authorization", credential)
	}
	response, err := api.Transport().RoundTrip(request)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	if address, _, _ := net.SplitHostPort(self.source); bytes.Contains(answer, []byte(address)) {
		t.Errorf("POST %s answers with the address it was called from", path)
	}
	return response.StatusCode, answer
}

// A call that api answers, read into result.
func (self *agentSignupCaller) require(ctx context.Context, t testing.TB, path string, credential string, body any, result any) {
	t.Helper()
	status, answer := self.call(ctx, t, path, credential, body)
	if status != http.StatusOK {
		t.Fatalf("POST %s: status %d", path, status)
	}
	if err := json.Unmarshal(answer, result); err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
}

// Asks each way in by the wallet, and requires each refused with want and no token in the answer.
func (self *agentSignupCaller) requireRefused(ctx context.Context, t testing.TB, who string, credential string, want string) {
	t.Helper()
	for _, way := range []struct {
		path       string
		credential string
		body       any
	}{
		{path: "/auth/login", body: &model.AuthLoginArgs{WalletAuth: self.walletAuth(ctx, t)}},
		{path: "/auth/network-create", body: &model.NetworkCreateArgs{NetworkName: "mallorysnetwork", Terms: true, WalletAuth: self.walletAuth(ctx, t)}},
		{path: "/auth/add-auth", credential: credential, body: &model.AddAuthMethod{WalletAuth: self.addWalletAuth(ctx, t, credential)}},
	} {
		status, answer := self.call(ctx, t, way.path, way.credential, way.body)
		if strings.Contains(string(answer), "by_jwt") || !strings.Contains(string(answer), want) {
			t.Errorf("%s at %s: status %d, %q, want a refusal that says %q", who, way.path, status, answer, want)
		}
	}
}

// Requires a wallet_auth whose challenge was issued for another use, or to another account, to be refused as that at
// the add to credential's account, with no word of what the wallet's network holds.
func (self *agentSignupCaller) requireNotIssued(ctx context.Context, t testing.TB, what string, credential string, walletAuth *model.WalletAuthArgs) {
	t.Helper()
	status, answer := self.call(ctx, t, "/auth/add-auth", credential, &model.AddAuthMethod{WalletAuth: walletAuth})
	if !strings.Contains(string(answer), "was not issued to this account") || strings.Contains(string(answer), "double") {
		t.Errorf("%s at /auth/add-auth: status %d, %q, want a refusal of the challenge alone", what, status, answer)
	}
}

// The networks a wallet signs in to, and the double key held with it.
func agentSignupWalletRows(ctx context.Context, t testing.TB, address string) (networkIds []server.Id, doublePublicKey []byte) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT network.network_id, wallet.double_public_key FROM network_user_auth_wallet wallet
			JOIN network ON network.admin_user_id = wallet.user_id WHERE wallet.wallet_address = $1
		`, address)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId, &doublePublicKey))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// The wallet and its double key from the sign-up on one computer to the same network on another, and what Mallory gets
// with the wallet alone.
func TestE2eAgentSignsUpWithTwoSignatures(t *testing.T) {
	requireLoopbackOnly(t, "AGENT-1")
	closing := newCaseClose(t, "AGENT-1", nil)
	closing.leaveOut("the case counts the wallet's networks in the step that would make another", sidecartest.CaseCheckOnce)
	closing.leaveOut("nobody buys or moves anything", sidecartest.CaseCheckMoney)
	closing.leaveOut("no device enrolls, so no network has a log", sidecartest.CaseCheckRecord)
	closing.settings.Close.NoObjectsReason = "an agent that only signs up has no device yet, and stores nothing"
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		// the agent's computers run the stock `ur`
		settings.Laptop = true
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		// api's own name, which a sign-in challenge is bound to: a deployment's WARP_DOMAIN has no port, and the world's
		// carries its front's
		domain, _, err := net.SplitHostPort(server.RequireDomain())
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("WARP_DOMAIN", domain)

		// the agent signs up, and no step asks a person
		first := newAgentSignupComputer(t, world, "the agent's computer")
		networkId, apiKey := first.signUp(ctx, t, closing.Screens())
		wallet, secret := first.wallet(t)
		capture := world.World.T3().Net().Capture()
		closing.settings.Privacy.UnshownKindReasons["the wallet's secret"] = "ur prints where the wallet's key is kept and never the key"
		exportedSecret := base64.StdEncoding.EncodeToString(secret)
		closing.Plant(capture, "the wallet's secret", exportedSecret)
		doubleKey, err := bridge.NewWalletSignInKey(secret.Seed())
		if err != nil {
			t.Fatal(err)
		}
		requireHeld := func(step string) {
			t.Helper()
			networkIds, doublePublicKey := agentSignupWalletRows(ctx, t, wallet.WalletAddress)
			if len(networkIds) != 1 || networkIds[0] != networkId || string(doublePublicKey) != string(doubleKey.PublicKey()) {
				t.Fatalf("%s: the wallet opens %v and holds a double key of %d bytes", step, networkIds, len(doublePublicKey))
			}
		}
		requireHeld("after the sign-up")

		// its own key works on the routes that take an agent's key, and on no other of the network's (server/AUTHZ1.md
		// section 13)
		usage := &model.GetApiKeyUsageResult{}
		userTeamIdpApi(t, ctx, world.World, http.MethodGet, "/account/usage", "Bearer "+apiKey, nil, http.StatusOK, usage)
		if usage.Error != nil || usage.From == "" {
			t.Fatalf("the agent's key reads its own usage as %+v", usage)
		}
		userTeamIdpApi(t, ctx, world.World, http.MethodGet, "/network/clients", "Bearer "+apiKey, nil, http.StatusForbidden, nil)

		// another computer, with the exported wallet alone
		second := newAgentSignupComputer(t, world, "the agent's next computer")
		if err := os.MkdirAll(filepath.Dir(second.walletPath()), 0o700); err != nil {
			t.Fatal(err)
		}
		exported, err := json.Marshal(&agentSignupWallet{Blockchain: wallet.Blockchain, WalletAddress: wallet.WalletAddress, SecretKey: exportedSecret})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(second.walletPath(), exported, 0o600); err != nil {
			t.Fatal(err)
		}
		if recoveredId, _ := second.signUp(ctx, t, closing.Screens()); recoveredId != networkId {
			t.Fatalf("the exported wallet opened the network %s, not %s", recoveredId, networkId)
		}
		requireHeld("after the recovery")

		plantAgentSignupSources(t, closing, capture, agentSignupPlainSource, agentSignupMallorySource, agentSignupMalloryKeySource, agentSignupAgentSource)

		// an agent with no ur: its wallet registered no double key, and it signs in by its chain's key
		_, plainSecret, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		plain := &agentSignupCaller{world: world.World, source: agentSignupPlainSource, address: solana.PrivateKey(plainSecret).PublicKey().String(),
			sign: func(message []byte) []byte { return ed25519.Sign(plainSecret, message) }}
		created := &model.NetworkCreateResult{}
		plain.require(ctx, t, "/auth/network-create", "", &model.NetworkCreateArgs{NetworkName: "plainagent", Terms: true, WalletAuth: plain.walletAuth(ctx, t)}, created)
		login := &model.AuthLoginResult{}
		plain.require(ctx, t, "/auth/login", "", &model.AuthLoginArgs{WalletAuth: plain.walletAuth(ctx, t)}, login)
		if created.Network == nil || login.Network == nil || login.Network.ByJwt == "" {
			t.Fatal("a wallet that registered no double key does not sign in by its own signature")
		}

		// Mallory has the wallet's private key and not its seed: she signs as the wallet, on its own or beside a double
		// key of hers, and has a network of her own to add the wallet to
		mallorySeed := make([]byte, bridge.SigningKeySeedSize)
		if _, err := rand.Read(mallorySeed); err != nil {
			t.Fatal(err)
		}
		malloryKey, err := bridge.NewSigningKey(mallorySeed)
		if err != nil {
			t.Fatal(err)
		}
		mallory := &agentSignupCaller{world: world.World, source: agentSignupMallorySource, address: wallet.WalletAddress,
			sign: func(message []byte) []byte { return ed25519.Sign(secret, message) }}
		credential := "Bearer " + login.Network.ByJwt
		mallory.requireRefused(ctx, t, "the wallet's signature alone", credential, "wallet_auth.double_signature")
		mallory.requireNotIssued(ctx, t, "a sign-in's challenge", credential, mallory.walletAuth(ctx, t))
		mallory.source, mallory.doubleKey = agentSignupMalloryKeySource, malloryKey
		mallory.requireRefused(ctx, t, "the wallet's signature and another double key", credential, "The double signature is not this wallet's")
		requireHeld("after Mallory")

		// the agent's own two signatures still open it
		agent := &agentSignupCaller{world: world.World, source: agentSignupAgentSource, address: wallet.WalletAddress, sign: mallory.sign, doubleKey: doubleKey}
		opened := &model.AuthLoginResult{}
		agent.require(ctx, t, "/auth/login", "", &model.AuthLoginArgs{WalletAuth: agent.walletAuth(ctx, t)}, opened)
		if opened.Network == nil || opened.Network.ByJwt == "" {
			t.Fatal("the agent's own two signatures do not open its network")
		}

		// and what they sign for its own account adds the wallet to no other
		mallory.requireNotIssued(ctx, t, "a challenge of the agent's account", credential, agent.addWalletAuth(ctx, t, "Bearer "+opened.Network.ByJwt))
		requireHeld("after a challenge of the agent's account at another")
		closing.finish(ctx, t)
	})
}
