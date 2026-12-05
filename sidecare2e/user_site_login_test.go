//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// SITE-1 pairs the signed installer with the native daemon and Server's
// device grant. Go plays the second device's consent page on private ingress.
package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const site1LoginKeyPath = "/network/auth-keys"

// The code and command shown to the owner originate at independent endpoints.
// An approved login enrolls the installed CLI's fresh daemon and uses one key.
func TestE2eUserSite1InstalledLogin(t *testing.T) {
	installed := installSite1Cli(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		table, err := sidecar.SidecarHostListV1()
		if err != nil {
			t.Fatal(err)
		}
		clientSettings := sidecar.DefaultSidecarSettings()
		if err := table.ApplyServiceUrls(clientSettings); err != nil {
			t.Fatal(err)
		}
		apiOrigin, err := url.Parse(clientSettings.ApiUrl)
		if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") {
			t.Fatalf("invalid API origin in the native host list %q", clientSettings.ApiUrl)
		}
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.Hosts.TlsEdgeRoot = clientSettings.UserRoot
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		settings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
		world := NewWorld(t, settings)
		defer world.Close()
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sitecli", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		api := world.T3().Api()
		name, userAuth, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
		if !ok {
			t.Fatal("the fixture network has no owner")
		}
		var signIn model.AuthLoginWithPasswordResult
		site1LoginCall(t, ctx, api, http.MethodPost, "/auth/login-with-password", "", &model.AuthLoginWithPasswordArgs{
			UserAuth: userAuth, Password: "password", // Private T3 account fixture.
		}, &signIn)
		if signIn.Network == nil || signIn.Network.ByJwt == nil || signIn.Error != nil {
			t.Fatal("the private account could not sign in for device consent")
		}
		credential := "Bearer " + *signIn.Network.ByJwt
		var before model.GetNetworkAuthKeysResult
		site1LoginCall(t, ctx, api, http.MethodGet, site1LoginKeyPath, credential, nil, &before)

		native := startS5NativeUr(t, ctx, installed, world, clientSettings)
		defer native.close()
		if err := native.waitReady(ctx); err != nil {
			t.Fatalf("the installed CLI's daemon did not start: %v", err)
		}
		var keyRequests atomic.Int32
		accepted := make(chan site1LoginCommand, 1)
		bound := make(chan *sidecar.SidecarIdentityBinding, 1)
		phases := make(chan site1LoginPhase, 16)
		defer func() {
			for 0 < len(phases) {
				phase := <-phases
				t.Logf("installed login POST %s returned %d", phase.path, phase.status)
			}
		}()
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			response, err := serve()
			if err != nil || request.Method != http.MethodPost {
				return response, err
			}
			switch request.URL.Path {
			case "/oauth/device_authorization", "/oauth/device_consent", "/oauth/device_approve", "/oauth/token", site1LoginKeyPath:
				select {
				case phases <- site1LoginPhase{path: request.URL.Path, status: response.StatusCode}:
				default:
				}
			}
			switch request.URL.Path {
			case site1LoginKeyPath:
				keyRequests.Add(1)
				if response.StatusCode == http.StatusOK {
					token, _ := strings.CutPrefix(request.Header.Get("Authorization"), "DPoP ")
					claims, verifyErr := oauth.VerifyAdminToken(token)
					select {
					case accepted <- site1LoginCommand{claims, verifyErr, len(request.Header.Values(session.DpopHeader))}:
					default:
					}
				}
			case "/sidecar/bind":
				if response.StatusCode == http.StatusOK {
					args := &controller.SidecarBindArgs{}
					if json.NewDecoder(request.Body).Decode(args) == nil {
						binding, verifyErr := sidecar.VerifySidecarIdentityBinding(args.Binding)
						if verifyErr == nil && binding.NetworkId == sidecar.Id(network.NetworkId) {
							select {
							case bound <- binding:
							default:
							}
						}
					}
				}
			}
			return response, err
		})
		defer api.SetApiHook(nil)

		loginCtx, stopLogin := context.WithTimeout(ctx, 45*time.Second)
		defer stopLogin()
		// The standalone OAuth client uses Go's system roots. The daemon's
		// own transport already received this loopback CA from startS5NativeUr.
		native.env = append(native.env, "SSL_CERT_FILE="+filepath.Join(native.dir, "platform-ca.pem"))
		login := native.command(loginCtx, "login", "--device")
		terminal, err := os.CreateTemp(native.dir, "login-output-")
		if err != nil {
			t.Fatal(err)
		}
		defer terminal.Close()
		login.Stdout, login.Stderr = terminal, terminal
		if err := login.Start(); err != nil {
			t.Fatal(err)
		}
		loginDone := make(chan struct{})
		var loginErr error
		go func() {
			loginErr = login.Wait()
			close(loginDone)
		}()
		defer func() {
			stopLogin()
			<-loginDone
		}()
		prompt, err := awaitSite1LoginPrompt(loginCtx, terminal.Name(), loginDone)
		if err != nil {
			t.Fatalf("the installed CLI did not prompt for consent: %v", err)
		}
		if prompt[1] != oauth.DeviceVerificationUri() || keyRequests.Load() != 0 {
			t.Fatal("the CLI did not wait for approval at the private verification page")
		}
		consentRequest := &oauth.DeviceConsentRequest{UserCode: prompt[2]}
		var consent oauth.DeviceConsentResult
		site1LoginCall(t, loginCtx, api, http.MethodPost, "/oauth/device_consent", credential, consentRequest, &consent)
		command := consent.AdminCommand
		var keyArgs model.CreateAuthKeyArgs
		if consent.ReauthenticationRequired || consent.NetworkName != name || command == nil ||
			command.ConsentCode != prompt[3] || command.Receipt == "" || command.Method != http.MethodPost ||
			command.Path != site1LoginKeyPath || json.Unmarshal(command.Body, &keyArgs) != nil ||
			keyArgs.DurationSeconds != 300 || keyArgs.MaxUses != 1 || len(keyArgs.Tags) != 0 || keyArgs.Ephemeral || keyArgs.PreApproved {
			t.Fatal("the signed-in owner's consent did not match the CLI code and one-use key command")
		}
		digest, err := sidecar.AdminCommandDigest(command.Method, command.Path, command.Body)
		if err != nil {
			t.Fatal(err)
		}
		consentRequest.ConsentReceipt, consentRequest.Approve = command.Receipt, true
		var decision struct {
			Approved bool `json:"approved"`
		}
		site1LoginCall(t, loginCtx, api, http.MethodPost, "/oauth/device_approve", credential, consentRequest, &decision)
		if !decision.Approved {
			t.Fatal("the private signed-in owner's consent was not approved")
		}
		<-loginDone
		output, err := os.ReadFile(terminal.Name())
		if err != nil {
			t.Fatal(err)
		}
		if loginErr != nil || !strings.Contains(string(output), "enrolled: generation ") {
			t.Fatalf("login from the signed installation did not enroll: %v\n%s", loginErr, site1LoginPrompt.ReplaceAllString(string(output), ""))
		}
		if keyRequests.Load() != 1 {
			t.Fatalf("the login sent %d auth-key commands, wanted one", keyRequests.Load())
		}
		select {
		case observed := <-accepted:
			claims := observed.claims
			if observed.err != nil || claims == nil || observed.proofCount != 1 || claims.Scope != oauth.UrcliScopeAuthKeys || claims.Cmd != digest ||
				claims.NetworkId != network.NetworkId || claims.MemberId != network.OwnerUserId {
				t.Fatalf("the accepted admin command did not carry the consented DPoP scope: %v", observed.err)
			}
		default:
			t.Fatal("the API did not accept an OAuth-authorized key command")
		}
		var binding *sidecar.SidecarIdentityBinding
		select {
		case binding = <-bound:
		case <-loginCtx.Done():
			t.Fatalf("the installed device did not register its signed binding: %v", loginCtx.Err())
		}
		if binding.SidecarId == network.Owner().Sidecar().Identity().SidecarId {
			t.Fatal("login reused the approving device instead of binding the newly installed device")
		}
		var after model.GetNetworkAuthKeysResult
		site1LoginCall(t, ctx, api, http.MethodGet, site1LoginKeyPath, credential, nil, &after)
		verifySite1LoginKey(t, network.OwnerUserId, before.AuthKeys, after.AuthKeys)
		awaitSite1LoginAdmission(t, ctx, native, network, binding)
		t.Log("the installed ur login --device enrolled a separate native device after matching the consent code and consuming one untagged five-minute key")
	})
}

// Consent receipts and admin tokens use their own local OAuth signer.
func installSite1DeviceGrant(t testing.TB) func() {
	t.Helper()
	serviceKey, err := oauth.SigningKeyOf(oauth.SignerKeySetService)
	if err != nil {
		t.Fatal(err)
	}
	accessKey, err := oauth.SigningKeyOf(oauth.SignerKeySetMcp)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := oauth.SignerKid(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	set := oauth.SignerKeySetAdmin
	restoreKeys := oauth.Testing_SetSignerKeys(serviceKey, accessKey, &oauth.SignerKey{
		Kid: set.KidPrefix() + thumbprint, Alg: "ES256", Set: set, PrivateKey: privateKey,
	})
	restoreStore := oauth.InstallDeviceAuthorizationStore()
	return func() {
		restoreStore()
		restoreKeys()
	}
}

// The independently verified claims observed on the API's successful command.
type site1LoginCommand struct {
	claims     *oauth.AdminTokenClaims
	err        error
	proofCount int
}

// The installed login's private route outcomes, recorded without credentials.
type site1LoginPhase struct {
	path   string
	status int
}

var site1LoginPrompt = regexp.MustCompile(`On a device with a browser, open:\n\n  (\S+)\n\nand enter the code:\n\n  ([A-Z]{4}-[A-Z]{4})\n\nApprove only if the page shows this code:\n\n  (\S+)\n`)

// Wait for the terminal to show both codes, with an early exit on process failure.
func awaitSite1LoginPrompt(ctx context.Context, path string, done <-chan struct{}) ([]string, error) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		output, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if match := site1LoginPrompt.FindStringSubmatch(string(output)); match != nil {
			return match, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return nil, fmt.Errorf("login ended before its consent prompt: %s", strings.TrimSpace(string(output)))
		case <-tick.C:
		}
	}
}

// Calls the production routes as the consenting owner.
func site1LoginCall(t testing.TB, ctx context.Context, api *sidecart3.T3Api, method, path, credential string, request, result any) {
	t.Helper()
	status, body, err := api.Call(ctx, method, path, credential, request)
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s %s returned status %d: %v", method, path, status, err)
	}
	if err := json.Unmarshal(body, result); err != nil {
		t.Fatalf("%s %s returned invalid JSON: %v", method, path, err)
	}
}

// The auth-key list's new row binds the command to a single consumed owner key.
func verifySite1LoginKey(t testing.TB, ownerUserId server.Id, before, after []*model.PublicNetworkAuthKey) {
	t.Helper()
	existingIds := map[server.Id]bool{}
	for _, key := range before {
		existingIds[key.AuthKeyId] = true
	}
	var added []*model.PublicNetworkAuthKey
	for _, key := range after {
		if !existingIds[key.AuthKeyId] {
			added = append(added, key)
		}
	}
	if len(added) != 1 {
		t.Fatalf("the owner gained %d auth keys, wanted one", len(added))
	}
	key := added[0]
	if key.Creator != ownerUserId || key.Uses != 1 || key.MaxUses != 1 || len(key.Tags) != 0 || key.Ephemeral || key.PreApproved ||
		key.ExpireTime.Sub(key.CreateTime) != 5*time.Minute {
		t.Fatalf("the enrolled device did not consume its one ordinary five-minute owner key: %+v", key)
	}
}

// The owner's already enrolled device admits the signed identity. The
// installed daemon must then follow the approved configuration as that device.
func awaitSite1LoginAdmission(t testing.TB, ctx context.Context, native *s5NativeUr, network *WorldNetwork, binding *sidecar.SidecarIdentityBinding) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	owner := network.Owner()
	follower := owner.Follower().Client()
	previousPin := follower.Pin().GetVersion()
	admission, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: binding.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: binding.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Sidecar().DecideApproval(ctx, admission, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	if err := s5Wait(ctx, func() error {
		approvedPin := follower.Pin().GetVersion()
		if approvedPin <= previousPin {
			return errors.New("the owner has not followed the admission")
		}
		if err := native.status(ctx, approvedPin); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("the installed daemon did not follow the admitted network: %v", err)
	}
}
