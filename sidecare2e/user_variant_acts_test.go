//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What Dana does on a variant's world beyond opening it, the same on every variant: sign in to `ur` through her
// browser, file a signed statement or save the config from her phone wherever the network's log is, grant a repo, name
// a device. T3Network's own Grant, FileStatement and Sync read api's log, which only hosted has.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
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
	// the login is an OAuth client of its own, which trusts Go's system roots alone
	native.profile.env = append(slices.Clone(native.profile.env), "SSL_CERT_FILE="+self.Ingress.RootPath)
	native.env = native.profile.env
	terminal := native.Terminal(ctx, t, "login", "--device")
	prompt := userVariantLoginPrompt.FindStringSubmatch(terminal.Await("Approve only if the page shows this code:\r\n\r\n") + terminal.Await("\r\n\r\n"))
	if prompt == nil || prompt[1] != oauth.DeviceVerificationUri() {
		t.Fatalf("%s's login shows no page and codes: %q", native.Name, terminal.screen())
	}
	self.ConsentLogin(ctx, t, native.Name, prompt[2], prompt[3])
	words := terminal.FinishDeclining(userOffLoginOffers...)
	native.Binding = readUserStartSelectionBinding(ctx, t, native.s5NativeUr, self.Network.NetworkId, native.Name)
	requireCaseAuthKeys(ctx, t, self.World.T3().Net().Capture())
	return words
}

// Dana's yes in her browser to the login whose terminal shows both codes: the one she types there and the one she matches.
func (self *userVariantWorld) ConsentLogin(ctx context.Context, t testing.TB, name string, userCode string, shown string) {
	t.Helper()
	api, credential := self.World.T3().Api(), "Bearer "+self.Credential
	request := &oauth.DeviceConsentRequest{UserCode: userCode}
	var consent oauth.DeviceConsentResult
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_consent", credential, request, &consent)
	var key model.CreateAuthKeyArgs
	command := consent.AdminCommand
	if consent.ReauthenticationRequired || command == nil || command.ConsentCode != shown || command.Path != "/network/auth-keys" ||
		json.Unmarshal(command.Body, &key) != nil || key.MaxUses != 1 || key.DurationSeconds != 300 {
		t.Fatalf("Dana's browser shows another command than %s's: %+v", name, command)
	}
	request.ConsentReceipt, request.Approve = command.Receipt, true
	var decision struct {
		Approved bool `json:"approved"`
	}
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_approve", credential, request, &decision)
	if !decision.Approved {
		t.Fatal("Dana's consent was not taken")
	}
}

// The page, the code Dana types there and the code she matches, as a terminal shows them.
var userVariantLoginPrompt = regexp.MustCompile(`open:\r\n\r\n  (\S+)\r\n\r\nand enter the code:\r\n\r\n  ([A-Z]{4}-[A-Z]{4})\r\n\r\nApprove only if the page shows this code:\r\n\r\n  (\S+)\r\n`)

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
