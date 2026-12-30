//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What Dana does on a variant's world beyond opening it, the same on every variant: sign in to `ur` through her
// browser, file a signed statement or save the config from her phone wherever the network's log is, grant a repo, name
// a device. T3Network's own Grant, FileStatement and Sync read api's log, which only hosted has.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// `ur login --device` on the device, consented in Dana's browser after she matched the code it shows. Answers what the
// login printed. Its world needs installSite1DeviceGrant.
func (self *userVariantWorld) LoginNative(ctx context.Context, t testing.TB, native *userVariantNative) string {
	t.Helper()
	terminal, userCode, shown := self.deviceTerminal(ctx, t, native, "login")
	self.ConsentLogin(ctx, t, native.Name, userCode, shown)
	words := terminal.FinishDeclining(userOffLoginOffers...)
	native.Binding = readUserStartSelectionBinding(ctx, t, native.s5NativeUr, self.Network.NetworkId, native.Name)
	requireCaseAuthKeys(ctx, t, self.World.T3().Net().Capture())
	return words
}

// `ur <arguments> --device` on the device, waiting for Dana's yes, with the code she types on the page and the one she
// matches there.
func (self *userVariantWorld) deviceTerminal(ctx context.Context, t testing.TB, native *userVariantNative, arguments ...string) (terminal *userVariantTerminal, userCode string, shown string) {
	t.Helper()
	native.trustIngress()
	terminal = native.Terminal(ctx, t, append(slices.Clone(arguments), "--device")...)
	userCode, shown = terminal.awaitDeviceCodes()
	return terminal, userCode, shown
}

// The code Dana types on the page and the one she matches there, once the terminal shows both.
func (self *userVariantTerminal) awaitDeviceCodes() (userCode string, shown string) {
	self.t.Helper()
	prompt := userVariantLoginPrompt.FindStringSubmatch(self.Await(userVariantLoginShows) + self.Await("\r\n\r\n"))
	if prompt == nil || prompt[1] != oauth.DeviceVerificationUri() {
		self.t.Fatalf("%s shows no page and codes: %q", self.name, self.screen())
	}
	return prompt[2], prompt[3]
}

// `ur <arguments>` on the device, which does one act on her network's money with Dana's own sign-in: POST of path with
// body, which her browser shows her whole. question is what the terminal asks her first, "" for nothing. Answers what
// ur printed after her yes.
func (self *userVariantWorld) RunConsentedAct(ctx context.Context, t testing.TB, native *userVariantNative, path string, body map[string]string, question string, arguments ...string) string {
	t.Helper()
	native.trustIngress()
	terminal := native.Terminal(ctx, t, append(slices.Clone(arguments), "--device")...)
	if question != "" {
		terminal.Await(question)
		terminal.Answer("yes")
	}
	userCode, shown := terminal.awaitDeviceCodes()
	want := maps.Clone(body)
	want["network"] = self.Network.NetworkId.String()
	self.consentDevice(ctx, t, native.Name, userCode, shown, func(command *oauth.UrcliConsent) bool {
		held := map[string]string{}
		if command.Method != http.MethodPost || command.Path != path || json.Unmarshal(command.Body, &held) != nil {
			return false
		}
		for name, value := range want {
			// an empty value stands for one the case cannot know, which the page shows all the same
			if held[name] != value && (value != "" || held[name] == "") {
				return false
			}
		}
		return len(held) == len(want)
	})
	return terminal.Finish()
}

// `ur <arguments>` on the device, which buys for her network once Dana signed in to ur's terminal, as the network's own
// devices may not where they keep its files. She presses Enter there and signs in on ur.io's page, whose yes lets the
// terminal ask for its own commands for a quarter of an hour. before is what the terminal asks her first, and question
// what it asks once she signed in, each "" for nothing. Answers what ur printed after the last of them.
func (self *userVariantWorld) RunSignedIn(ctx context.Context, t testing.TB, native *userVariantNative, before string, question string, arguments ...string) string {
	t.Helper()
	native.trustIngress()
	terminal := native.Terminal(ctx, t, append(slices.Clone(arguments), "--device")...)
	if before != "" {
		terminal.Await(before)
		terminal.Answer("yes")
	}
	terminal.Await("Or press Enter to sign in on ur.io, ")
	terminal.Await("Sign in: ")
	terminal.Answer("")
	userCode, shown := terminal.awaitDeviceCodes()
	self.consentDevice(ctx, t, native.Name, userCode, shown, func(command *oauth.UrcliConsent) bool {
		held := map[string]int{}
		return command.Method == http.MethodPost && command.Path == "/auth/terminal-sign-in" && json.Unmarshal(command.Body, &held) == nil &&
			maps.Equal(held, map[string]int{"minutes": 15})
	})
	if question != "" {
		terminal.Await(question)
		terminal.Answer("yes")
	}
	return terminal.Finish()
}

// `ur <arguments>` on the device, which runs one command with Dana's own sign-in: GET of path for her network, with
// query. She allows it in her browser. Answers what ur printed after it.
func (self *userVariantWorld) RunConsented(ctx context.Context, t testing.TB, native *userVariantNative, path string, query map[string]string, arguments ...string) string {
	t.Helper()
	terminal, userCode, shown := self.deviceTerminal(ctx, t, native, arguments...)
	want := maps.Clone(query)
	want["network"] = self.Network.NetworkId.String()
	self.consentDevice(ctx, t, native.Name, userCode, shown, func(command *oauth.UrcliConsent) bool {
		body := map[string]string{}
		return command.Method == http.MethodGet && command.Path == path && json.Unmarshal(command.Body, &body) == nil && maps.Equal(body, want)
	})
	return terminal.Finish()
}

// Dana's yes in her browser to the login whose terminal shows both codes: the one she types there and the one she matches.
func (self *userVariantWorld) ConsentLogin(ctx context.Context, t testing.TB, name string, userCode string, shown string) {
	t.Helper()
	self.answerLogin(ctx, t, name, userCode, shown, true)
}

// Dana's yes or no in her browser to that login.
func (self *userVariantWorld) answerLogin(ctx context.Context, t testing.TB, name string, userCode string, shown string, approve bool) {
	t.Helper()
	self.answerDevice(ctx, t, name, userCode, shown, approve, func(command *oauth.UrcliConsent) bool {
		var key model.CreateAuthKeyArgs
		return command.Path == "/network/auth-keys" && json.Unmarshal(command.Body, &key) == nil && key.MaxUses == 1 && key.DurationSeconds == 300
	})
}

// The yes of credential's person to the one command at path that name's terminal waits with, at the page where they type
// the terminal's code: ur's way on a computer that has no browser (cli/urcli_where.go).
func (self *userVariantWorld) consentCommand(ctx context.Context, t testing.TB, name string, terminal *userVariantTerminal, credential string, path string) {
	t.Helper()
	userCode, shown := terminal.awaitDeviceCodes()
	signedIn := *self
	signedIn.Credential = credential
	signedIn.consentDevice(ctx, t, name, userCode, shown, func(command *oauth.UrcliConsent) bool { return command.Path == path })
}

// Dana's yes in her browser to the command name's terminal shows both codes of, once the page shows the one she expects.
func (self *userVariantWorld) consentDevice(ctx context.Context, t testing.TB, name string, userCode string, shown string, expected func(command *oauth.UrcliConsent) bool) {
	t.Helper()
	self.answerDevice(ctx, t, name, userCode, shown, true, expected)
}

// consentDevice with her yes or her no.
func (self *userVariantWorld) answerDevice(ctx context.Context, t testing.TB, name string, userCode string, shown string, approve bool, expected func(command *oauth.UrcliConsent) bool) {
	t.Helper()
	api, credential := self.World.T3().Api(), "Bearer "+self.Credential
	request := &oauth.DeviceConsentRequest{UserCode: userCode}
	var consent oauth.DeviceConsentResult
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_consent", credential, request, &consent)
	command := consent.AdminCommand
	if consent.ReauthenticationRequired || command == nil || command.ConsentCode != shown || !expected(command) {
		t.Fatalf("Dana's browser shows another command than %s's: %+v", name, command)
	}
	request.ConsentReceipt, request.Approve = command.Receipt, approve
	var decision struct {
		Approved bool `json:"approved"`
	}
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_approve", credential, request, &decision)
	if decision.Approved != approve {
		t.Fatalf("Dana's answer %t was not taken", approve)
	}
}

// ur is an OAuth client of its own here, which trusts Go's system roots alone.
func (self *userVariantNative) trustIngress() {
	if root := "SSL_CERT_FILE=" + self.world.Ingress.RootPath; !slices.Contains(self.profile.env, root) {
		self.profile.env = append(slices.Clone(self.profile.env), root)
		self.env = self.profile.env
	}
}

// What a terminal shows before the code that a sign-in by another device's page has the person match. ur signs in so with
// --device, and by itself on a computer that has no browser in front of the person (cli/urcli_where.go).
const userVariantLoginShows = "Approve only if it shows this code:\r\n\r\n"

// The page, the code Dana types there and the code she matches, as a terminal shows them.
var userVariantLoginPrompt = regexp.MustCompile(`open:\r\n\r\n  (\S+)\r\n\r\nand enter the code:\r\n\r\n  ([A-Z]{4}-[A-Z]{4})\r\n\r\n` +
	`Or on another terminal of yours, where ur runs: ur approve login [A-Z]{4}-[A-Z]{4}\r\n\r\nApprove only if it shows this code:\r\n\r\n  (\S+)\r\n`)

// Files a signed statement of the phone's in the network's log, wherever the variant keeps it, and waits until the
// phone verified it. Answers its position.
func (self *userVariantWorld) FileStatement(ctx context.Context, t testing.TB, signedType bridge.SignedType, body proto.Message) uint64 {
	t.Helper()
	core := self.Phone.app.Core()
	config, err := core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("the phone's configuration does not stand: %v", err)
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		t.Fatalf("%s is no statement of the log", signedType)
	}
	header := &bridge.StatementHeader{
		NetworkId:  self.NetworkId().Bytes(),
		At:         proto.Clone(config.Pin()).(*bridge.AuthPin),
		Nonce:      make([]byte, 16),
		NotAfterMs: self.Now().Add(self.Settings.StatementLife).UnixMilli(),
	}
	if _, err := rand.Read(header.Nonce); err != nil {
		t.Fatal(err)
	}
	statement := proto.Clone(body)
	message := statement.ProtoReflect()
	field := message.Descriptor().Fields().ByName("header")
	if field == nil {
		t.Fatalf("%s carries no header", signedType)
	}
	message.Set(field, protoreflect.ValueOfMessage(header.ProtoReflect()))
	bodyBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := core.Sign(purpose, signedType, bodyBytes, nil)
	if err != nil {
		t.Fatalf("sign %s on the phone: %v", signedType, err)
	}
	signedBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	log, err := core.CurrentStore().LogClient()
	if err != nil {
		t.Fatalf("the phone cannot reach the network's log: %v", err)
	}
	pin, err := log.PostConfigDelta(ctx, signedBytes)
	if err != nil {
		t.Fatalf("file %s: %v", signedType, err)
	}
	if _, err := config.WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("the phone did not verify %s at %d: %v", signedType, pin.GetVersion(), err)
	}
	return pin.GetVersion()
}

// Grants subject, a member or a device, role on a repo the phone administers.
func (self *userVariantWorld) Grant(ctx context.Context, t testing.TB, repoId *sdk.Id, subject sidecar.Id, role protocol.RepoGrantRole) uint64 {
	t.Helper()
	return self.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_GRANT, &protocol.RepoGrant{RepoId: repoId.Bytes(), Subject: subject.Bytes(), Role: role})
}

// Saves an edit of the network's config head from the phone and answers its position.
func (self *userVariantWorld) SaveHead(ctx context.Context, t testing.TB, what string, edit func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error)) uint64 {
	t.Helper()
	config, err := self.Phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("the phone's configuration does not stand: %v", err)
	}
	writer := config.ConfirmedWriter()
	if writer == nil {
		t.Fatal("the phone writes no config")
	}
	pin, err := writer.SaveHead(ctx, edit)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if _, err := config.WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("the phone did not verify %s at %d: %v", what, pin.GetVersion(), err)
	}
	return pin.GetVersion()
}

// Names one of Dana's devices in her phone's app, which its private name comes from, and answers a position of the
// network's log at which the phone holds it.
func (self *userVariantWorld) NameDevice(ctx context.Context, t testing.TB, sidecarId sidecar.Id, name string) uint64 {
	t.Helper()
	deviceId, err := sdk.ParseId(sidecarId.String())
	if err != nil {
		t.Fatal(err)
	}
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	self.Phone.app.GetApprovals().NameDevice(deviceId, name, callback)
	select {
	case answer := <-results:
		if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || !strings.HasPrefix(answer.Result.Value, name) {
			t.Fatalf("the phone names a device %s: %+v, %v", name, answer.Result, answer.Error)
		}
	case <-ctx.Done():
		t.Fatalf("name a device %s: %v", name, ctx.Err())
	}
	config := self.Phone.app.Core().ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("the phone did not verify the name %s: %v", name, err)
	}
	return config.State().Pin().GetVersion()
}
