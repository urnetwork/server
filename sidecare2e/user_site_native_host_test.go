//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-4: Sam's browser extension beside the laptop's daemon. The test speaks native messaging to the shipped
// `ur native-host` as a browser does for URnetwork's extension, one process a browser profile, while the desktop app on
// the same laptop and the phone use the vault: a burner made for a new form shows on the phone, whose app holds the vault
// itself, so that Sam makes the shop's passkey there and signs in with it.
//
// The laptop's daemon gives a login's password, code, notes and passkey only to Sam's own app, and only once Sam
// unlocked the computer for that one use (owner decision 1102; DESIGN §15.8). The worker has no part that asks for an
// unlock (cli/unlock_linux.go: ur's packages install it), so what holds here is that nothing secret leaves the daemon
// without one, whoever asks: the desktop app, or the extension, which may ask to be paired (owner decision 1593; DESIGN
// §18.8) and gets nothing before Sam allows it. TestE2eUserSite4Fill names what the fill itself needs.
//
// The release's `ur` embeds the published extension's ids (sidecar/nativehost/ids.json). UR_SITE4_UR names one built with
// the test's in their place (testdata/native_host/build.sh), and the stock one refuses those.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

const (
	userSite4BinaryEnv = "UR_SITE4_UR"
	// testdata/native_host/ids.json's
	userSite4Chrome  = "abcdefghijklmnopabcdefghijklmnop"
	userSite4Firefox = "extension@urnetwork.example"
	userSite4Shop    = "https://shop.example/signup"
	userSite4RpId    = "shop.example"
	// what the native host answers a method it does not relay, and a revocation
	userSite4NotRelayed = -32601
	userSite4NoRevoke   = "REVOKE_NOT_CAPABLE"
	userSite4Away       = "the daemon did not answer"
)

// One browser profile's end of native messaging.
type siteExtension struct {
	t       testing.TB
	native  *userVariantNative
	command *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	stderr  bytes.Buffer
	asked   int
	// each message the host gave the browser
	heard [][]byte
}

// The daemon's answer to one request of the browser extension.
type siteExtensionReply struct {
	Id     json.RawMessage         `json:"id"`
	Result json.RawMessage         `json:"result"`
	Error  *sidecar.DaemonRpcError `json:"error"`
}

// Starts `ur native-host` as a browser starts it for the caller arguments name.
func openSiteExtension(ctx context.Context, t testing.TB, native *userVariantNative, arguments ...string) *siteExtension {
	t.Helper()
	self := &siteExtension{t: t, native: native, command: native.command(ctx, append([]string{"native-host"}, arguments...)...)}
	self.command.Stderr = &self.stderr
	stdin, err := self.command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := self.command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	self.stdin, self.stdout = stdin, bufio.NewReader(stdout)
	if err := self.command.Start(); err != nil {
		t.Fatal(err)
	}
	return self
}

// Sends one request as the extension does, with fields beside JSON-RPC's own where a case tries one.
func (self *siteExtension) send(method string, params any, fields map[string]any) {
	self.t.Helper()
	self.asked += 1
	request := map[string]any{"jsonrpc": "2.0", "id": self.asked, "method": method}
	if params != nil {
		request["params"] = params
	}
	for name, value := range fields {
		request[name] = value
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		self.t.Fatal(err)
	}
	frame := binary.NativeEndian.AppendUint32(nil, uint32(len(encoded)))
	if _, err := self.stdin.Write(append(frame, encoded...)); err != nil {
		self.t.Fatalf("send %s to the native host: %v\n%s", method, err, self.stderr.String())
	}
}

// One message of the host's, io.EOF once it ended.
func (self *siteExtension) read() ([]byte, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(self.stdout, header); err != nil {
		return nil, err
	}
	message := make([]byte, binary.NativeEndian.Uint32(header))
	if _, err := io.ReadFull(self.stdout, message); err != nil {
		return nil, err
	}
	self.heard = append(self.heard, message)
	return message, nil
}

// Asks the native host with the method's own parameters alone.
func (self *siteExtension) ask(method string, params any) *siteExtensionReply {
	self.t.Helper()
	return self.askWith(method, params, nil)
}

// Asks with further fields, and reads the one answer.
func (self *siteExtension) askWith(method string, params any, fields map[string]any) *siteExtensionReply {
	self.t.Helper()
	self.send(method, params, fields)
	message, err := self.read()
	if err != nil {
		self.t.Fatalf("the native host's answer to %s: %v\n%s", method, err, self.stderr.String())
	}
	reply := &siteExtensionReply{}
	if err := json.Unmarshal(message, reply); err != nil {
		self.t.Fatalf("the native host answered %s with %s: %v", method, message, err)
	}
	return reply
}

// The daemon's status as the extension reads it.
type siteExtensionStatus struct {
	State    string `json:"state"`
	Networks []struct {
		SidecarId *sidecar.Id `json:"sidecar_id"`
		State     string      `json:"state"`
	} `json:"networks"`
}

// What the extension's bar shows of the laptop.
func (self *siteExtension) status() *siteExtensionStatus {
	self.t.Helper()
	reply := self.ask("status", nil)
	status := &siteExtensionStatus{}
	if reply.Error != nil || json.Unmarshal(reply.Result, status) != nil {
		self.t.Fatalf("the extension reads no status: %+v %s", reply.Error, reply.Result)
	}
	return status
}

// The browser closes the profile. It answers the host's exit once stdout ended with no more to read.
func (self *siteExtension) close() error {
	self.t.Helper()
	if err := self.stdin.Close(); err != nil {
		self.t.Fatal(err)
	}
	if message, err := self.read(); !errors.Is(err, io.EOF) {
		self.t.Errorf("the native host answered a browser that is gone: %s (%v)", message, err)
	}
	return self.command.Wait()
}

// The desktop app on the laptop, over the laptop's daemon.
func openSiteDesktopApp(t testing.TB, native *userVariantNative) *sdk.Sidecar {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", native.dir)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = "s5"
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := app.CloseAndWait(ctx); err != nil {
			t.Errorf("close the desktop app: %v", err)
		}
	})
	return app
}

// One call of the desktop app's to the daemon that Sam confirmed in it.
func (self *userVariantNative) callConfirmed(ctx context.Context, method string, params any, reply any) error {
	client, err := self.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Call(ctx, method, params, true, reply)
}

// Sam makes a burner for the form the browser shows, in the desktop app, and says yes to it on the phone.
func makeSiteBurner(ctx context.Context, t testing.TB, desktop *sdk.Sidecar, phone *sdk.Sidecar, site string) *sdk.SidecarBurner {
	t.Helper()
	// the burner, or the approval it waits for
	ask := func() (*sdk.SidecarBurner, string) {
		answers := make(chan *sdk.SidecarBurner, 1)
		desktop.GetMail().CreateBurner(site, siteBurnerCallback(func(burner *sdk.SidecarBurner, err error) {
			if err != nil {
				burner = &sdk.SidecarBurner{Message: err.Error()}
			}
			answers <- burner
		}))
		select {
		case burner := <-answers:
			if burner != nil && burner.Ok {
				return burner, ""
			}
			if burner != nil {
				if approvalId, waits := strings.CutPrefix(burner.Value, "approval_pending:"); waits {
					return nil, approvalId
				}
			}
			t.Fatalf("make a burner for %s: %+v", site, burner)
		case <-ctx.Done():
			t.Fatalf("make a burner for %s: %v", site, ctx.Err())
		}
		return nil, ""
	}
	burner, waiting := ask()
	if burner != nil {
		return burner
	}
	id, err := sdk.ParseId(waiting)
	if err != nil {
		t.Fatal(err)
	}
	awaitUserStart1Approval(ctx, t, phone, waiting)
	userVariantResult(ctx, t, "approve the burner", func(callback sdk.SidecarResultCallback) {
		decideListedApproval(phone.GetApprovals(), id, sdk.SidecarDecisionApprove, callback)
	})
	// the laptop reads the phone's yes from the network's record in its own time
	userRecoveryWait(ctx, t, "the burner Sam said yes to", func() (bool, error) {
		again := ""
		if burner, again = ask(); burner != nil {
			return true, nil
		}
		if again != waiting {
			t.Fatalf("the burner Sam said yes to asks for another approval, %s", again)
		}
		return false, errSiteNotShown
	})
	return burner
}

// Lets a func take the burner the app answers.
type siteBurnerCallback func(burner *sdk.SidecarBurner, err error)

// Hands the burner to the function.
func (self siteBurnerCallback) Result(burner *sdk.SidecarBurner, err error) { self(burner, err) }

// Lets a func take the vault's entries the app answers.
type siteVaultCallback func(entries *sdk.SidecarVaultEntries, err error)

// Hands the entries to the function.
func (self siteVaultCallback) Result(entries *sdk.SidecarVaultEntries, err error) { self(entries, err) }

// The vault entry of id as app shows it, nil while it shows none.
func siteVaultEntry(ctx context.Context, app *sdk.Sidecar, id string) (*sdk.SidecarVaultEntry, error) {
	answers := make(chan *sdk.SidecarVaultEntries, 1)
	app.GetMail().GetVaultEntries(siteVaultCallback(func(entries *sdk.SidecarVaultEntries, err error) {
		if err != nil {
			entries = &sdk.SidecarVaultEntries{Message: err.Error()}
		}
		answers <- entries
	}))
	select {
	case entries := <-answers:
		if !entries.Ok {
			return nil, errors.New(entries.Code + " " + entries.Message)
		}
		for index := range entries.Entries.Len() {
			if entry := entries.Entries.Get(index); entry.EntryId != nil && entry.EntryId.String() == id {
				return entry, nil
			}
		}
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// What a fill would put in the shop's page: SITE-4's login, code and passkey.
type siteShopVault struct {
	entryId  string
	password string
	secret   []byte
}

// Sam saves the shop's password and code in the desktop app, which hands them to the laptop's daemon.
func saveSiteShop(ctx context.Context, t testing.TB, native *userVariantNative, entryId string) *siteShopVault {
	t.Helper()
	self := &siteShopVault{entryId: entryId, password: "a synthetic shop password " + sidecar.NewId().String(), secret: []byte("12345678901234567890")}
	if err := native.callConfirmed(ctx, "mail.vault.put", map[string]any{
		"entry_id": entryId, "password": self.password, "urls": []string{userSite4Shop},
		"totp": map[string]any{"secret": self.secret, "algorithm": "sha1", "digits": 6, "period": 30},
	}, nil); err != nil {
		t.Fatalf("save the shop's login: %v", err)
	}
	return self
}

// What the app answers a site's passkey request (sdk/sidecar_mail_passkeys.go), as far as the shop reads it. Each text is
// base64url without padding.
type sitePasskeyAnswer struct {
	Ok           bool                   `json:"ok"`
	Code         string                 `json:"code"`
	Message      string                 `json:"message"`
	Registration *sitePasskeyCredential `json:"registration"`
	Assertion    *sitePasskeyCredential `json:"assertion"`
}

// The credential of either answer.
type sitePasskeyCredential struct {
	Response struct {
		ClientDataJson    string `json:"clientDataJSON"`
		AuthenticatorData string `json:"authenticatorData"`
		PublicKey         string `json:"publicKey"`
		Signature         string `json:"signature"`
	} `json:"response"`
}

// Asks app with one of its passkey calls for the shop's entry.
func (self *siteShopVault) askApp(t testing.TB, call func(requestJson string) (string, error), rpId string, origin string, more map[string]any) *sitePasskeyAnswer {
	t.Helper()
	request := map[string]any{
		"entry_id": self.entryId, "rp_id": rpId, "origin": origin, "user_verified": true,
		"challenge": base64.RawURLEncoding.EncodeToString([]byte("a synthetic shop challenge " + sidecar.NewId().String())),
	}
	for name, value := range more {
		request[name] = value
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	text, err := call(string(encoded))
	if err != nil {
		t.Fatalf("ask the app for %s's passkey: %v", rpId, err)
	}
	answer := &sitePasskeyAnswer{}
	if err := json.Unmarshal([]byte(text), answer); err != nil {
		t.Fatalf("the app answers a passkey request with %s: %v", text, err)
	}
	return answer
}

// The bytes that text spells.
func sitePasskeyBytes(t testing.TB, text string) []byte {
	t.Helper()
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(decoded) == 0 {
		t.Fatalf("a passkey's answer holds %q: %v", text, err)
	}
	return decoded
}

// Sam makes the shop's passkey on the phone and signs in with it there. No other name gets one: a look-alike's page gets
// no signature.
func (self *siteShopVault) usePasskey(t testing.TB, phone *sdk.Sidecar) {
	t.Helper()
	book, shop := phone.GetMail().Book(), "https://"+userSite4RpId
	made := self.askApp(t, book.CreatePasskey, userSite4RpId, shop, map[string]any{
		"user_handle": base64.RawURLEncoding.EncodeToString([]byte("sam")), "user_name": "sam",
	})
	if !made.Ok || made.Registration == nil {
		t.Fatalf("make the shop's passkey: %s %s", made.Code, made.Message)
	}
	parsed, err := x509.ParsePKIXPublicKey(sitePasskeyBytes(t, made.Registration.Response.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("the shop's passkey is a %T", parsed)
	}
	signed := self.askApp(t, book.GetPasskeyAssertion, userSite4RpId, shop, nil)
	if !signed.Ok || signed.Assertion == nil {
		t.Fatalf("sign in to the shop with the passkey: %s %s", signed.Code, signed.Message)
	}
	response := signed.Assertion.Response
	client := sha256.Sum256(sitePasskeyBytes(t, response.ClientDataJson))
	digest := sha256.Sum256(slices.Concat(sitePasskeyBytes(t, response.AuthenticatorData), client[:]))
	if !ecdsa.VerifyASN1(key, digest[:], sitePasskeyBytes(t, response.Signature)) {
		t.Fatal("the shop does not take the passkey's signature")
	}
	for _, other := range []struct{ rpId, origin string }{
		{"shop.example.look-alike.example", "https://shop.example.look-alike.example"},
		{userSite4RpId, "https://look-alike.example"},
		{"books.example", "https://books.example"},
	} {
		if refused := self.askApp(t, book.GetPasskeyAssertion, other.rpId, other.origin, nil); refused.Ok || refused.Assertion != nil || refused.Code == "" {
			t.Errorf("%s got a signature of the shop's passkey as %s: %+v", other.origin, other.rpId, refused)
		}
	}
}

// What the laptop's daemon answers a call for one of a login's secrets: why it gave none, and whatever it gave.
type siteSecretReply struct {
	Refused   string `json:"refused"`
	Value     []byte `json:"value"`
	Signature []byte `json:"signature"`
}

// The laptop's own app of Sam's asks the daemon for the shop's password, its code and a sign-in with its passkey. Each
// takes the computer's unlock, which this computer can't ask for, so it gets none; and what it reads without one names no
// secret.
func (self *siteShopVault) checkUnlocks(ctx context.Context, t testing.TB, native *userVariantNative, scope *sidecar.MemberReviewScope) {
	t.Helper()
	entryId, err := sidecar.ParseId(self.entryId)
	if err != nil {
		t.Fatal(err)
	}
	for name, ask := range map[string]struct {
		method string
		params any
	}{
		"password": {sidecar.DaemonMethodMailSecretReveal, &sidecar.DaemonMailSecretRevealParams{MemberReviewScope: *scope, EntryId: entryId, Field: sidecar.MailSecretPassword}},
		"code":     {sidecar.DaemonMethodMailSecretReveal, &sidecar.DaemonMailSecretRevealParams{MemberReviewScope: *scope, EntryId: entryId, Field: sidecar.MailSecretCode}},
		"passkey": {sidecar.DaemonMethodMailPasskeyAssert, &sidecar.DaemonMailPasskeyAssertParams{
			MemberReviewScope: *scope, EntryId: entryId, RpId: userSite4RpId,
			DaemonMailPasskeyClient: sidecar.DaemonMailPasskeyClient{Challenge: []byte("another synthetic challenge"), Origin: "https://" + userSite4RpId},
		}},
	} {
		reply := &siteSecretReply{}
		if err := native.callConfirmed(ctx, ask.method, ask.params, reply); err != nil {
			t.Fatalf("ask the laptop's daemon for the shop's %s: %v", name, err)
		}
		if reply.Refused != string(sidecar.PersonUnlockNotInstalled) || len(reply.Value) != 0 || len(reply.Signature) != 0 {
			t.Errorf("without an unlock the laptop's daemon answers for the shop's %s %+v", name, reply)
		}
	}
	for method, params := range map[string]map[string]any{"mail.vault.get": {"entry_id": self.entryId}, "mail.vault.ls": {}, "mail.codes": {}} {
		reply := json.RawMessage{}
		if err := native.callConfirmed(ctx, method, params, &reply); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		// mail.codes answers the codes that mail brought, none of a login's own
		if method != "mail.codes" && !bytes.Contains(reply, []byte(self.entryId)) || method == "mail.codes" && bytes.Contains(reply, []byte(self.entryId)) {
			t.Errorf("%s answers of the shop's login %s", method, reply)
		}
		if bytes.Contains(reply, []byte(self.password)) || bytes.Contains(reply, []byte(base64.StdEncoding.EncodeToString(self.secret))) {
			t.Errorf("%s answers with a secret of the shop's login", method)
		}
	}
}

// Asks one of Burner's calls for the browser, whose refusal is a reply too.
func (self *siteExtension) askBurner(method string, request *sidecar.MailBrowserRequest, reply any) {
	self.t.Helper()
	answer := self.ask(method, request)
	if answer.Error != nil {
		self.t.Fatalf("%s: %+v", method, answer.Error)
	}
	if err := json.Unmarshal(answer.Result, reply); err != nil {
		self.t.Fatalf("%s answers %s: %v", method, answer.Result, err)
	}
}

// Every way to fill the shop's page gets the browser browserId a refusal of code, and nothing else: no login's name, no
// password, code or passkey, and no new address.
func (self *siteExtension) fillsNothing(shop *siteShopVault, browserId string, code string) {
	self.t.Helper()
	entryId, err := sidecar.ParseId(shop.entryId)
	if err != nil {
		self.t.Fatal(err)
	}
	origin := "https://" + userSite4RpId
	for name, ask := range map[string]struct {
		method  string
		request *sidecar.MailBrowserRequest
	}{
		"its logins":    {sidecar.DaemonMethodMailBrowserLogins, &sidecar.MailBrowserRequest{}},
		"a password":    {sidecar.DaemonMethodMailBrowserFill, &sidecar.MailBrowserRequest{EntryId: entryId, Field: sidecar.MailBrowserPassword}},
		"a code":        {sidecar.DaemonMethodMailBrowserFill, &sidecar.MailBrowserRequest{EntryId: entryId, Field: sidecar.MailBrowserCode}},
		"an address":    {sidecar.DaemonMethodMailBrowserAddress, &sidecar.MailBrowserRequest{}},
		"a passkey":     {sidecar.DaemonMethodMailBrowserPasskeyGet, &sidecar.MailBrowserRequest{EntryId: entryId, RpId: userSite4RpId, Challenge: []byte("a page's challenge")}},
		"a new passkey": {sidecar.DaemonMethodMailBrowserPasskeyCreate, &sidecar.MailBrowserRequest{RpId: userSite4RpId, Challenge: []byte("a page's challenge"), UserHandle: []byte("sam"), UserName: "sam", Algorithms: []int64{-7}}},
	} {
		ask.request.BrowserId, ask.request.Origin = browserId, origin
		reply := map[string]any{}
		self.askBurner(ask.method, ask.request, &reply)
		refused := reply["refused"]
		// the sentence that the person reads
		delete(reply, "refused")
		delete(reply, "text")
		if refused != code || len(reply) != 0 {
			self.t.Errorf("the shop's page asked for %s and got %v with %v, want %s alone", name, refused, reply, code)
		}
	}
}

// The browser asks to be paired and shows a number, and Sam's app shows the same one. Allowing it takes the computer's
// unlock, so here it stays unanswered and no page gets anything; and Sam turns it down.
func checkSitePairing(ctx context.Context, t testing.TB, native *userVariantNative, profile *siteExtension, shop *siteShopVault, scope *sidecar.MemberReviewScope) {
	t.Helper()
	browsers := func(method string, id string) *sidecar.DaemonMailBrowsersReply {
		reply := &sidecar.DaemonMailBrowsersReply{}
		if err := native.callConfirmed(ctx, method, &sidecar.DaemonMailBrowsersParams{MemberReviewScope: *scope, Id: id}, reply); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return reply
	}
	state := func(browserId string) *sidecar.MailBrowserState {
		reply := &sidecar.MailBrowserState{}
		profile.askBurner(sidecar.DaemonMethodMailBrowserState, &sidecar.MailBrowserRequest{BrowserId: browserId}, reply)
		return reply
	}
	if before := state(""); before.State != sidecar.MailBrowserUnpaired || before.Action != sidecar.MailBrowserActionPair || before.Offers {
		t.Errorf("a browser that nobody paired shows %+v", before)
	}
	profile.fillsNothing(shop, "", sidecar.MailBrowserRefusedUnpaired)
	asked := &sidecar.MailBrowserState{}
	profile.askBurner(sidecar.DaemonMethodMailBrowserPair, &sidecar.MailBrowserRequest{}, asked)
	if asked.State != sidecar.MailBrowserWaiting || asked.BrowserId == "" || len(asked.Code) != len("123 456") {
		t.Fatalf("a browser that asks to be paired shows %+v", asked)
	}
	shown := browsers(sidecar.DaemonMethodMailBrowsers, "")
	if len(shown.Browsers) != 0 || len(shown.Waiting) != 1 || shown.Waiting[0].Id != asked.BrowserId || shown.Waiting[0].Code != asked.Code || shown.Waiting[0].Name == "" {
		t.Fatalf("the browser shows %s and Sam's app %+v", asked.Code, shown)
	}
	allowed := browsers(sidecar.DaemonMethodMailBrowsersAllow, asked.BrowserId)
	if allowed.Refused != sidecar.PersonUnlockNotInstalled || len(allowed.Browsers) != 0 || len(allowed.Waiting) != 1 {
		t.Errorf("without an unlock a browser was allowed: %+v", allowed)
	}
	if waits := state(asked.BrowserId); waits.State != sidecar.MailBrowserWaiting || waits.Code != asked.Code || waits.Offers {
		t.Errorf("a browser that Sam did not unlock for shows %+v", waits)
	}
	profile.fillsNothing(shop, asked.BrowserId, sidecar.MailBrowserRefusedUnpaired)
	if refused := browsers(sidecar.DaemonMethodMailBrowsersRefuse, asked.BrowserId); len(refused.Waiting) != 0 || len(refused.Browsers) != 0 {
		t.Errorf("a browser that Sam turned down still asks: %+v", refused)
	}
	if after := state(asked.BrowserId); after.State != sidecar.MailBrowserUnpaired {
		t.Errorf("a browser that Sam turned down shows %+v", after)
	}
}

// See the file's comment.
func TestE2eUserSite4(t *testing.T) {
	run := newUserVariantRun(t, "SITE-4", "fixture")
	binary := os.Getenv(userSite4BinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur built with the test's extension ids via %s (testdata/native_host/build.sh)", userSite4BinaryEnv)
	}
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "SITE-4", nil)
	stock := os.Getenv(nativePublicTlsBinaryEnv)
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserSite4(t, run, closing, stock) })
	run.Complete()
}

// See the file's comment.
func runUserSite4(t testing.TB, run *userVariantRun, closing *caseClose, stock string) {
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Configure = append(settings.Configure, closing.join)
	settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentMail)
	world := newUserVariantMailWorld(t, settings)
	ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
	defer cancel()
	// taskworker's part, which the world does not run: a removal ends the removed device's sign-in
	defer worldRunConfigLogEffects(world.World.T3().Context())()
	laptop, phone := world.Laptop, world.Phone.app
	address := makeUserStart1Address(ctx, t, phone, "sam")
	if address == "" {
		t.Fatal("Sam has no address")
	}

	// the laptop's keychain has a pass, which neither the extension nor a server may come to know
	changeUserStartReturnPass(ctx, t, laptop.s5NativeUr, "", world.Settings.Pass)

	// Sam installs the extension: the browsers learn of ur's host and of no caller but URnetwork's extension.
	checkSiteHostInstall(ctx, t, laptop, stock)
	first := openSiteExtension(ctx, t, laptop, "chrome-extension://"+userSite4Chrome+"/")
	second := openSiteExtension(ctx, t, laptop, filepath.Join(laptop.dir, "network.ur.ur.json"), userSite4Firefox)
	for _, profile := range []*siteExtension{first, second} {
		status := profile.status()
		if status.State != string(sidecar.SidecarStateOnline) || len(status.Networks) != 1 ||
			status.Networks[0].SidecarId == nil || *status.Networks[0].SidecarId != laptop.Binding.SidecarId {
			t.Fatalf("the extension shows the laptop as %+v", status)
		}
	}

	// The form's burner and its entry, made on the laptop and shown on the phone, whose first read of them may be lost.
	desktop := openSiteDesktopApp(t, laptop)
	userRecoveryWait(ctx, t, "Sam's address in the desktop app", func() (bool, error) { return userStart1HoldsAddress(desktop, address), nil })
	undisturb := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: userVariantPhone, Service: "evs"})
	burner := makeSiteBurner(ctx, t, desktop, phone, userSite4Shop)
	if burner.EntryId == nil || burner.Address == "" {
		t.Fatalf("the form's burner has no vault entry: %+v", burner)
	}
	shop := saveSiteShop(ctx, t, laptop, burner.EntryId.String())
	userRecoveryWait(ctx, t, "the shop's new entry on the phone", func() (bool, error) {
		entry, err := siteVaultEntry(ctx, phone, shop.entryId)
		if err != nil || entry == nil || entry.Address != burner.Address || entry.Password != shop.password || !entry.HasTotp || entry.Urls == nil {
			return false, err
		}
		closing.Screens().Showed(userVariantPhone, "the shop's entry", strings.Join([]string{entry.Address, entry.Password, entry.Urls.Get(0)}, "\n"))
		return true, nil
	})
	undisturb()
	closing.Screens().Says(userVariantPhone, "the shop's entry", burner.Address, shop.password, userSite4Shop)
	shop.usePasskey(t, phone)
	userRecoveryWait(ctx, t, "the shop's passkey in the desktop app", func() (bool, error) {
		entry, err := siteVaultEntry(ctx, desktop, shop.entryId)
		if err != nil || entry == nil || !entry.HasPasskey {
			return false, err
		}
		if !entry.HasPassword || !entry.HasTotp || entry.PasskeyRpId != userSite4RpId || entry.Password != "" {
			t.Fatalf("the desktop app shows the shop's login with a password: %t, a code: %t, a passkey of %q, the password itself: %t",
				entry.HasPassword, entry.HasTotp, entry.PasskeyRpId, entry.Password != "")
		}
		return true, nil
	})
	scope := &sidecar.MemberReviewScope{
		Network: laptop.Binding.NetworkId.String(), SidecarId: laptop.Binding.SidecarId, Generation: laptop.Binding.Generation, MemberId: world.Network.MemberId(),
	}
	shop.checkUnlocks(ctx, t, laptop, scope)
	checkSitePairing(ctx, t, laptop, first, shop, scope)

	// The extension's host relays none of it, whoever asks and however.
	for _, method := range []string{"mail.vault.ls", "mail.vault.get", "mail.vault.put", "mail.codes", "mail.vault.passkey.create", "mail.vault.passkey.assert",
		sidecar.DaemonMethodMailSecretReveal, sidecar.DaemonMethodMailBrowsers, sidecar.DaemonMethodMailBrowsersAllow,
		"burner.create", "approvals.decide", "login", "logout", "unlock"} {
		params := map[string]any{"entry_id": shop.entryId}
		if reply := first.ask(method, params); reply.Error == nil || reply.Error.Code != userSite4NotRelayed || len(reply.Result) != 0 {
			t.Errorf("the native host answered the extension's %s: %+v %s", method, reply.Error, reply.Result)
		}
		if reply := first.askWith(method, params, map[string]any{"ur_confirmed": true}); reply.Error == nil || len(reply.Result) != 0 {
			t.Errorf("the native host took the extension's word for Sam's yes to %s", method)
		}
	}
	for _, method := range []string{"devices.revoke", "sidecar.revoke"} {
		if reply := first.ask(method, map[string]any{"sidecar_id": laptop.Binding.SidecarId}); reply.Error == nil || reply.Error.Message != userSite4NoRevoke {
			t.Errorf("the native host answered the extension's %s: %+v %s", method, reply.Error, reply.Result)
		}
	}

	// One profile closes while the host waits for its next event. The other goes on.
	cursor := siteExtensionEvents(t, second, "", 0).Cursor
	first.send(sidecar.DaemonMethodEvents, &sidecar.DaemonEventsParams{After: siteExtensionEvents(t, first, "", 0).Cursor, WaitMs: time.Minute.Milliseconds()}, nil)
	closed := time.Now()
	if err := first.close(); err != nil {
		t.Errorf("the closed profile's host ended with %v: %s", err, first.stderr.String())
	}
	if took := time.Since(closed); time.Minute/2 < took {
		t.Errorf("the closed profile's host waited %s for an event nobody reads", took)
	}
	if status := second.status(); status.State != string(sidecar.SidecarStateOnline) {
		t.Fatalf("the other profile shows %+v", status)
	}

	// The daemon stops, and the extension says so. Its host then starts one again, as any ur does (§5.9), which opens
	// itself with the key file of a computer that has no keychain: whatever it shows by then is Sam's own laptop.
	laptop.Stop()
	if reply := second.ask("status", nil); reply.Error == nil || reply.Error.Message != userSite4Away || len(reply.Result) != 0 {
		t.Fatalf("the extension shows a stopped daemon as %+v %s", reply.Error, reply.Result)
	}
	if reply := second.ask("status", nil); reply.Error == nil {
		status := &siteExtensionStatus{}
		if err := json.Unmarshal(reply.Result, status); err != nil || len(status.Networks) != 1 ||
			status.Networks[0].SidecarId == nil || *status.Networks[0].SidecarId != laptop.Binding.SidecarId {
			t.Errorf("the extension shows the daemon its host started as %s", reply.Result)
		}
	}
	laptop.EndSpawned(ctx, t)
	laptop.Start(ctx, t)
	laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	// the session the stopped daemon left is dialed again
	userRecoveryWait(ctx, t, "the extension to show the laptop again", func() (bool, error) {
		reply := second.ask("status", nil)
		status := &siteExtensionStatus{}
		return reply.Error == nil && json.Unmarshal(reply.Result, status) == nil && status.State == string(sidecar.SidecarStateOnline), nil
	})
	if again := siteExtensionEvents(t, second, cursor, 0); !again.Gap {
		t.Errorf("the extension goes on from the stopped daemon's events: %+v", again)
	}

	// Sam loses the laptop and takes it out on the phone. The extension shows it, and the laptop's vault is shut.
	cursor = siteExtensionEvents(t, second, "", 0).Cursor
	takeSiteDeviceOut(ctx, t, phone, laptop.Binding.SidecarId)
	// connect ends the transports of a device taken out when its lease next lapses, and the sign-in the device then tries
	// is refused: it says that it was revoked, or no more than that it is out (parent_lost), as its own reading of the
	// network's log came first or not (§5.6)
	heard, out := []string{}, []string{string(sidecar.SidecarStateRevoked), string(sidecar.SidecarStateUnenrolled)}
	defer func() {
		if t.Failed() {
			t.Logf("the extension heard %q\n%s", heard, laptop.recentLogs())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, session.AuthorizationLeaseDuration+35*time.Second, "the extension to hear of the revocation", func(context.Context) (bool, error) {
		events := siteExtensionEvents(t, second, cursor, time.Second)
		cursor = events.Cursor
		for _, event := range events.Events {
			if event.Kind == string(sidecar.SidecarEventState) {
				heard = append(heard, event.State)
			}
		}
		return len(heard) != 0 && slices.Contains(out, heard[len(heard)-1]), nil
	})
	shown := second.status().State
	if !slices.Contains(out, shown) {
		t.Errorf("the extension shows a laptop that was taken out as %s", shown)
	}
	t.Logf("the extension shows the laptop that was taken out as %s, having heard %q", shown, heard)
	if entry, err := siteVaultEntry(ctx, desktop, shop.entryId); err == nil && entry != nil {
		t.Error("a revoked laptop still shows the shop's login")
	}
	for method, params := range map[string]map[string]any{
		"mail.vault.get": {"entry_id": shop.entryId},
		sidecar.DaemonMethodMailSecretReveal: {"network": scope.Network, "sidecar_id": scope.SidecarId, "generation": scope.Generation, "member_id": scope.MemberId,
			"entry_id": shop.entryId, "field": sidecar.MailSecretPassword},
		sidecar.DaemonMethodMailPasskeyAssert: {"network": scope.Network, "sidecar_id": scope.SidecarId, "generation": scope.Generation, "member_id": scope.MemberId,
			"entry_id": shop.entryId, "rp_id": userSite4RpId, "challenge": []byte("a challenge after the loss"), "origin": "https://" + userSite4RpId},
	} {
		reply := json.RawMessage{}
		if err := laptop.callConfirmed(ctx, method, params, &reply); err == nil {
			t.Errorf("a revoked laptop still answers %s with %s", method, reply)
		}
		if reply := second.ask(method, params); reply.Error == nil || len(reply.Result) != 0 {
			t.Errorf("the extension on a revoked laptop got %s", reply.Result)
		}
	}
	if state := second.ask(sidecar.DaemonMethodMailBrowserState, nil); state.Error == nil {
		shows := &sidecar.MailBrowserState{}
		if err := json.Unmarshal(state.Result, shows); err != nil || shows.State != sidecar.MailBrowserUnpaired || shows.Offers {
			t.Errorf("the extension on a revoked laptop shows %s", state.Result)
		}
	}
	if err := second.close(); err != nil {
		t.Errorf("the native host ended with %v: %s", err, second.stderr.String())
	}

	// Nothing the extension heard holds a secret of Sam's.
	totp := base64.StdEncoding.EncodeToString(shop.secret)
	for name, secret := range map[string]string{
		"the shop's password": shop.password, "the shop's code secret": totp, "the shop's code secret as hex": hex.EncodeToString(shop.secret),
		"the laptop's pass": world.Settings.Pass, "Sam's session": world.Credential, "a private key": "PRIVATE KEY",
	} {
		for _, profile := range []*siteExtension{first, second} {
			for _, message := range append(slices.Clone(profile.heard), profile.stderr.Bytes()) {
				if bytes.Contains(message, []byte(secret)) {
					t.Errorf("the extension heard %s: %.300s", name, message)
				}
			}
		}
	}

	// Each step was signed once, by the device Sam took it on, and no server learned the shop's login.
	capture := closing.currentCapture()
	closing.Plant(capture, "a site's password", shop.password)
	closing.Plant(capture, "a site", userSite4Shop)
	capture.Forbid("the shop's code secret", shop.secret)
	capture.Forbid("the laptop's pass", []byte(world.Settings.Pass))
	closing.Screens().Showed(userVariantLaptop, "the extension's bar", shown)
	closing.Screens().Says(userVariantLaptop, "the extension's bar", shown)
	const burners = "burner made in the app"
	closing.Effects().Did(burners, burner.Label)
	closing.Effects().Read(burners, func(ctx context.Context) ([]string, error) { return siteBurners(ctx, phone) })
	record := holdSiteNetwork(closing, world.Network, world.Owner.Follower().Client(), map[sidecar.Id]string{
		world.Owner.Sidecar().Identity().SidecarId: "first device", laptop.Binding.SidecarId: userVariantLaptop, phone.Core().Identity().SidecarId: userVariantPhone,
	})
	for _, signed := range [][2]string{
		{"sidecar_admit", "by first device"}, {"sidecar_admit", "by first device"}, {"key_register", "by phone"},
		{"repo_create(mailcfg)", "by phone"}, {"repo_create(mailbox)", "by phone"}, {"sidecar_revoke", "by phone"},
	} {
		record.Holds(signed[0], signed[1])
	}
	record.MayHold("repo_create(vault)", "the first device to need the network's vault makes it, in its own time")
	ledger := closing.transferLedger(world.Network)
	ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name, siteVaultByteCount)
	ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)
	closing.finish(ctx, t)
}

// The most SITE-4's three devices may draw of the store's meter: they keep Sam's mail and vault there, and the meter
// counts each request's head, some 6 KB with its proof and token, over about a thousand requests.
const siteVaultByteCount = 32 * 1024 * 1024

// The label of each burner the app's mail lists.
func siteBurners(ctx context.Context, app *sdk.Sidecar) ([]string, error) {
	mail, err := app.Core().Mail()
	if err != nil {
		return nil, err
	}
	burners, err := mail.Burners(ctx)
	if err != nil {
		return nil, err
	}
	labels := []string{}
	for _, burner := range burners {
		labels = append(labels, burner.Label)
	}
	return labels, nil
}

// Sam takes a lost device out in the app, which shows what the removal does before Sam says yes.
func takeSiteDeviceOut(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) {
	t.Helper()
	lost, err := sdk.ParseId(sidecarId.String())
	if err != nil {
		t.Fatal(err)
	}
	approvals := app.GetApprovals()
	plans := make(chan *sdk.SidecarRevokePlan, 1)
	approvals.PreviewRevokeDevice(lost, sdk.SidecarRevokeLost, 0, 0, siteRevokePlanCallback(func(plan *sdk.SidecarRevokePlan, err error) {
		if err != nil {
			plan = &sdk.SidecarRevokePlan{Code: err.Error()}
		}
		plans <- plan
	}))
	select {
	case plan := <-plans:
		if plan == nil || plan.Code != "" || plan.SidecarId == nil || plan.SidecarId.String() != sidecarId.String() {
			t.Fatalf("the app plans to take out %+v", plan)
		}
		userVariantResult(ctx, t, "take the laptop out", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
	case <-ctx.Done():
		t.Fatalf("plan the laptop's removal: %v", ctx.Err())
	}
}

// Lets a func take the plan of a revocation the app answers.
type siteRevokePlanCallback func(plan *sdk.SidecarRevokePlan, err error)

// Hands the plan to the function.
func (self siteRevokePlanCallback) Result(plan *sdk.SidecarRevokePlan, err error) { self(plan, err) }

// The events past after, waiting up to wait for one.
func siteExtensionEvents(t testing.TB, profile *siteExtension, after string, wait time.Duration) *sidecar.DaemonEventsReply {
	t.Helper()
	reply := profile.ask(sidecar.DaemonMethodEvents, &sidecar.DaemonEventsParams{After: after, WaitMs: wait.Milliseconds()})
	events := &sidecar.DaemonEventsReply{}
	if reply.Error != nil || json.Unmarshal(reply.Result, events) != nil || events.Cursor == "" {
		t.Fatalf("the extension reads no events: %+v %s", reply.Error, reply.Result)
	}
	return events
}

// `ur install-daemon` of the default instance, whose daemon a browser reaches, writes each browser's manifest for
// URnetwork's extension alone and takes them away again. The host gives any other caller not one byte, and a `ur` a
// release gave no ids serves nobody.
func checkSiteHostInstall(ctx context.Context, t testing.TB, native *userVariantNative, stock string) {
	t.Helper()
	home := ""
	for _, variable := range native.env {
		if value, ok := strings.CutPrefix(variable, "HOME="); ok {
			home = value
		}
	}
	if installed, err := native.run(ctx, "--instance", "default", "install-daemon"); err != nil || !strings.Contains(installed, "URnetwork's extension reaches it through ur native-host") {
		t.Fatalf("install ur's host for the browsers: %v %s", err, installed)
	}
	folders := []string{filepath.Join(home, ".mozilla", "native-messaging-hosts")}
	for _, browser := range []string{"google-chrome", "chromium", "microsoft-edge", "BraveSoftware/Brave-Browser"} {
		folders = append(folders, filepath.Join(native.dir, filepath.FromSlash(browser), "NativeMessagingHosts"))
	}
	for index, folder := range folders {
		written, err := os.ReadFile(filepath.Join(folder, "network.ur.ur.json"))
		if err != nil {
			t.Fatalf("a browser finds no host: %v", err)
		}
		manifest := struct {
			Path              string   `json:"path"`
			Type              string   `json:"type"`
			AllowedOrigins    []string `json:"allowed_origins"`
			AllowedExtensions []string `json:"allowed_extensions"`
		}{}
		if err := json.Unmarshal(written, &manifest); err != nil {
			t.Fatal(err)
		}
		origins, extensions := []string{"chrome-extension://" + userSite4Chrome + "/"}, []string(nil)
		if index == 0 {
			origins, extensions = nil, []string{userSite4Firefox}
		}
		if manifest.Type != "stdio" || !slices.Equal(manifest.AllowedOrigins, origins) || !slices.Equal(manifest.AllowedExtensions, extensions) {
			t.Errorf("a browser's manifest lets in more than URnetwork's extension: %s", written)
		}
		launcher, err := os.Stat(manifest.Path)
		if err != nil || launcher.Mode().Perm() != 0o700 {
			t.Errorf("the host's launcher is not Sam's alone: %v %v", launcher, err)
		}
	}
	if _, err := native.run(ctx, "--instance", "default", "uninstall-daemon"); err != nil {
		t.Fatalf("take ur's host from the browsers: %v", err)
	}
	for _, folder := range folders {
		if _, err := os.Stat(filepath.Join(folder, "network.ur.ur.json")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a browser still finds the host after it was removed: %v", err)
		}
	}

	for _, caller := range []struct {
		binary    string
		arguments []string
	}{
		{native.binary, []string{"chrome-extension://ponmlkjihgfedcbaponmlkjihgfedcba/"}},
		{native.binary, []string{"network.ur.ur.json", "other@look-alike.example"}},
		{native.binary, nil},
		{stock, []string{"chrome-extension://" + userSite4Chrome + "/"}},
	} {
		command := native.command(ctx, append([]string{"native-host"}, caller.arguments...)...)
		command.Path, command.Args[0] = caller.binary, caller.binary
		request := []byte(`{"jsonrpc":"2.0","id":1,"method":"status"}`)
		command.Stdin = bytes.NewReader(append(binary.NativeEndian.AppendUint32(nil, uint32(len(request))), request...))
		if output, err := command.Output(); err == nil || len(output) != 0 {
			t.Errorf("the native host served a caller that is not URnetwork's extension, %v: %q (%v)", caller.arguments, output, err)
		}
	}
}

// What SITE-4 asks of the extension itself: a page's login, code and passkey filled, and a burner made on its form. ur's half
// stands (sidecar/mail_browser.go, whose own tests fill with a scripted unlock).
func TestE2eUserSite4Fill(t *testing.T) {
	t.Skip("not run: a pairing and each fill take the computer's unlock (owner decisions 1102, 1593; DESIGN.md 18.8), which on Linux polkit and " +
		"ur's installed helper ask with the account's password. This worker has none of the three, and the extension checkout beside it opens no native port")
}
