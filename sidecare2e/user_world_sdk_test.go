//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The private SDK fixture maps api, auth, evs, gkm, sockets and dns under s12.localhost
// to loopback. Keep the namespace boundary for the SDK's background network activity.
func requireUserSdkFixture(t *testing.T) {
	t.Helper()
	if os.Getenv("UR_S12_PUBLIC_SDK") != "1" {
		t.Skip("requires the private SDK loopback fixture")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("enumerate the SDK fixture's network interfaces: %v", err)
	}
	if len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the SDK fixture requires a network namespace with only loopback")
	}
}

// The SDK reaches the world's real API and service handlers through the fixture's TLS ingress.
func newUserSdkWorld(t testing.TB, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace) {
	t.Helper()
	const host = "s12.localhost"
	allowed := map[string]bool{
		"api." + host: true, "auth." + host: true, "evs." + host: true,
		"gkm." + host: true, "sockets." + host: true, "dns." + host: true,
	}

	var api http.RoundTripper
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, _, err := net.SplitHostPort(r.Host)
		if err != nil || !allowed[name] {
			http.NotFound(w, r)
			return
		}
		request := r.Clone(r.Context())
		request.RequestURI = ""
		request.URL.Scheme, request.URL.Host = "https", r.Host
		reply, err := api.RoundTrip(request)
		if err != nil {
			http.Error(w, "fixture request failed", http.StatusBadGateway)
			return
		}
		defer reply.Body.Close()
		for name, values := range reply.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(reply.StatusCode)
		if _, err := io.Copy(w, reply.Body); err != nil {
			t.Logf("fixture response write: %v", err)
		}
	}))
	t.Cleanup(ingress.Close)
	domain := fmt.Sprintf("%s:%d", host, ingress.Listener.Addr().(*net.TCPAddr).Port)
	certificate, root := s12SdkCertificate(t, allowed)
	t.Setenv(connect.ExtraRootCAFileEnv, root)

	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
	for _, adjust := range configure {
		adjust(settings)
	}
	settings.T3.Domain = domain
	settings.T3.Sidecar.ApiOrigin = "https://api." + domain
	settings.T3.Sidecar.AuthOrigin = "https://auth." + domain
	settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + domain
	world := NewWorld(t, settings)
	api = world.T3().Api().Transport()
	ingress.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	ingress.StartTLS()

	// URL-only spaces otherwise start extender discovery against external DNS.
	previousExtenders := sdk.SetExtenderNetworkClientEnabled(false)
	t.Cleanup(func() { sdk.SetExtenderNetworkClientEnabled(previousExtenders) })
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), settings.T3.Sidecar.ApiOrigin, world.T3().Exchange().PlatformUrl(), dial)
	t.Cleanup(space.Close)
	return world, space
}

// A phone's app and its platform-owned state. The key store outlives every SDK instance.
type userSdkPhone struct {
	app      *sdk.Sidecar
	device   *sdk.DeviceLocal
	space    *sdk.NetworkSpace
	settings *sdk.SidecarSettings
	keyStore *s12SdkKeyStore
}

// The network owner account already exists in the test world. Mint the phone's parent
// through the SDK API and let the app enroll its own child through the regular SDK path.
func openUserSdkPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, networkId, ownerUserId server.Id, components ...string) *userSdkPhone {
	t.Helper()
	root := session.NewByJwt(networkId, ownerUserId, "dana", false, false).Testing_Sign()
	return openUserSdkPhoneWithRoot(ctx, t, space, root, components...)
}

func openUserSdkPhoneWithRoot(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string, components ...string) *userSdkPhone {
	t.Helper()
	return openUserSdkPhoneWithApp(ctx, t, space, root, openUserSdkApp, components...)
}

// Enrolls a fixture phone using the supplied native app opener.
func openUserSdkPhoneWithApp(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar, components ...string) *userSdkPhone {
	t.Helper()
	phoneApi := space.GetApi()
	previous := phoneApi.GetByJwt()
	phoneApi.SetByJwt(root)
	parent, err := phoneApi.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: "Dana's phone",
		DeviceSpec:        "synthetic phone",
	})
	phoneApi.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
		t.Fatalf("the SDK could not register the phone's parent client: %v", err)
	}

	deviceSettings := sdk.DefaultDeviceLocalSettings()
	deviceSettings.AllowProvider = false
	deviceSettings.ProvideExtenderEnabled = false
	deviceSettings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Dana's phone", "synthetic phone", "user-e2e", sdk.NewId(), deviceSettings)
	if err != nil {
		t.Fatalf("open the SDK phone: %v", err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = t.TempDir()
	for _, component := range components {
		settings.Components.Add(component)
	}
	phone := &userSdkPhone{
		device: device, space: space, settings: settings,
		keyStore: &s12SdkKeyStore{values: map[string]string{}},
	}
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	phone.app = openApp(t, phone)
	s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
	if phone.app.GetSidecarId() != nil {
		t.Fatal("the new phone already exposes a sidecar ID")
	}
	s12SdkResult(ctx, t, "enroll", func(callback sdk.SidecarResultCallback) { phone.app.EnrollWithDevice(device, callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	opened = true
	return phone
}

func (self *userSdkPhone) close(t testing.TB) {
	t.Helper()
	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if self.app != nil {
		if err := self.app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close the SDK app: %v", err)
		}
	}
	if err := self.device.CloseAndWait(closeCtx); err != nil {
		t.Errorf("close the SDK device: %v", err)
	}
}

func openUserSdkApp(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocal(phone.space, phone.keyStore, nil, phone.settings)
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	return app
}

type userSdkEventListener func(*sdk.SidecarEvent)

func (self userSdkEventListener) SidecarEventReceived(event *sdk.SidecarEvent) {
	self(event)
}

// Subscribe before the first read so a state change during setup also wakes the assertion.
func awaitUserSdkState(ctx context.Context, t testing.TB, app *sdk.Sidecar, state sidecar.SidecarState, reason sidecar.SidecarStateReason) {
	t.Helper()
	changed := make(chan struct{}, 1)
	sub := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind == string(sidecar.SidecarEventState) {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}))
	defer sub.Close()
	for {
		gotState, gotReason := app.GetState(), app.GetStateReason()
		if gotState == string(state) && gotReason == string(reason) {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the SDK app stayed in %q (%q), waiting for %q (%q): %v", gotState, gotReason, state, reason, ctx.Err())
		}
	}
}
