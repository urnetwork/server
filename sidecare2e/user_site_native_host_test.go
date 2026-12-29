//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-4: Sam's browser extension beside the laptop's daemon. The test speaks native messaging to the shipped
// `ur native-host` as a browser does for URnetwork's extension, one process a browser profile, while the desktop app on
// the same laptop and the phone use the vault: a burner made for a new form shows on the phone, and its login, code and
// passkey come from the laptop's daemon.
//
// The extension's own fill is not built: the native host relays no vault method (nativeHostRelayedMethods; DESIGN §18.8,
// D-SDK-30) and extension/src has no fill, so what holds here is that the extension gets no secret at all.
// TestE2eUserSite4Fill names what is missing.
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
	// the relying party's key of Sam's passkey
	key *ecdsa.PublicKey
}

// Sam saves the shop's password and code in the desktop app and makes a passkey there, all in the laptop's daemon.
func saveSiteShop(ctx context.Context, t testing.TB, native *userVariantNative, entryId string) *siteShopVault {
	t.Helper()
	self := &siteShopVault{entryId: entryId, password: "a synthetic shop password " + sidecar.NewId().String(), secret: []byte("12345678901234567890")}
	if err := native.callConfirmed(ctx, "mail.vault.put", map[string]any{
		"entry_id": entryId, "password": self.password, "urls": []string{userSite4Shop},
		"totp": map[string]any{"secret": self.secret, "algorithm": "sha1", "digits": 6, "period": 30},
	}, nil); err != nil {
		t.Fatalf("save the shop's login: %v", err)
	}
	made := struct {
		RpId      string `json:"rp_id"`
		PublicKey []byte `json:"public_key"`
	}{}
	if err := native.callConfirmed(ctx, "mail.vault.passkey.create", map[string]any{
		"entry_id": entryId, "rp_id": userSite4RpId, "user_handle": []byte("sam"), "user_name": "sam",
		"challenge": []byte("a synthetic shop challenge"), "origin": "https://" + userSite4RpId, "user_verified": true,
	}, &made); err != nil {
		t.Fatalf("make the shop's passkey: %v", err)
	}
	key, err := x509.ParsePKIXPublicKey(made.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var ok bool
	if self.key, ok = key.(*ecdsa.PublicKey); !ok || made.RpId != userSite4RpId {
		t.Fatalf("the shop's passkey is a %T for %s", key, made.RpId)
	}
	return self
}

// The laptop's daemon signs the shop in with the passkey, and no other name: a look-alike's page gets no signature.
func (self *siteShopVault) checkPasskey(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	signed := struct {
		AuthenticatorData []byte `json:"authenticator_data"`
		ClientDataJson    []byte `json:"client_data_json"`
		Signature         []byte `json:"signature"`
	}{}
	ask := func(rpId string, origin string) error {
		return native.callConfirmed(ctx, "mail.vault.passkey.assert", map[string]any{
			"entry_id": self.entryId, "rp_id": rpId, "challenge": []byte("another synthetic challenge"), "origin": origin, "user_verified": true,
		}, &signed)
	}
	if err := ask(userSite4RpId, "https://"+userSite4RpId); err != nil {
		t.Fatalf("sign in to the shop with the passkey: %v", err)
	}
	client := sha256.Sum256(signed.ClientDataJson)
	digest := sha256.Sum256(slices.Concat(signed.AuthenticatorData, client[:]))
	if !ecdsa.VerifyASN1(self.key, digest[:], signed.Signature) {
		t.Fatal("the shop does not take the passkey's signature")
	}
	for _, other := range []struct{ rpId, origin string }{
		{"shop.example.look-alike.example", "https://shop.example.look-alike.example"},
		{userSite4RpId, "https://look-alike.example"},
		{"books.example", "https://books.example"},
	} {
		signed.Signature = nil
		if err := ask(other.rpId, other.origin); err == nil || signed.Signature != nil {
			t.Errorf("%s got a signature of the shop's passkey as %s", other.origin, other.rpId)
		}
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
		if err != nil || entry == nil || entry.Address != burner.Address || entry.Password != shop.password || !entry.HasTotp || !entry.HasPasskey || entry.Urls == nil {
			return false, err
		}
		closing.Screens().Showed(userVariantPhone, "the shop's entry", strings.Join([]string{entry.Address, entry.Password, entry.Urls.Get(0)}, "\n"))
		return true, nil
	})
	undisturb()
	closing.Screens().Says(userVariantPhone, "the shop's entry", burner.Address, shop.password, userSite4Shop)
	if entry, err := siteVaultEntry(ctx, desktop, shop.entryId); err != nil || entry == nil || entry.Password != shop.password {
		t.Fatalf("the desktop app reads no login of the shop's from the daemon: %v", err)
	}
	codes := struct {
		Codes []struct {
			Code    string `json:"code"`
			EntryId string `json:"entry_id"`
		} `json:"codes"`
	}{}
	if err := laptop.callConfirmed(ctx, "mail.codes", map[string]any{}, &codes); err != nil || len(codes.Codes) == 0 || codes.Codes[0].EntryId != shop.entryId || len(codes.Codes[0].Code) != 6 {
		t.Fatalf("the daemon gives the shop's code as %+v: %v", codes.Codes, err)
	}
	shop.checkPasskey(ctx, t, laptop)

	// The extension's host relays none of it, whoever asks and however.
	for _, method := range []string{"mail.vault.ls", "mail.vault.get", "mail.vault.put", "mail.codes", "mail.vault.passkey.create", "mail.vault.passkey.assert",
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
		"mail.vault.passkey.assert": {"entry_id": shop.entryId, "rp_id": userSite4RpId, "challenge": []byte("a challenge after the loss"),
			"origin": "https://" + userSite4RpId, "user_verified": true},
	} {
		if err := laptop.callConfirmed(ctx, method, params, nil); err == nil {
			t.Errorf("a revoked laptop still answers %s", method)
		}
		if reply := second.ask(method, params); reply.Error == nil || len(reply.Result) != 0 {
			t.Errorf("the extension on a revoked laptop got %s", reply.Result)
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

// What SITE-4 asks of the extension itself: a page's login, code and passkey filled, and a burner made on its form.
func TestE2eUserSite4Fill(t *testing.T) {
	t.Skip("not run: URnetwork's extension has no fill. extension/src opens no native port and has no vault, code, passkey or burner code, " +
		"and ur native-host relays no vault method to it (sidecar/cli/cmd_native_host.go's nativeHostRelayedMethods; DESIGN.md 18.8, D-SDK-30)")
}
