//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// The WEB-1 checks for the publisher's certificate and the member device's
// confirmed SDK sign-in both use the live private publishing fixture.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// The approved lease and local CA's issued leaf identify the same enrolled
// publisher. The visitor later checks that exact leaf on the TLS connection.
func checkUserWeb1Publisher(t testing.TB, ctx context.Context, binding *sidecar.SidecarIdentityBinding,
	certId sidecar.Id, apex, serverName, host string, roots *x509.CertPool) *x509.Certificate {
	t.Helper()
	issued, err := model.NewCertsStore(nil).GetCert(ctx, certId)
	if err != nil || issued == nil || issued.State != sidecar.TlsCertStateIssued || issued.NetworkId != binding.NetworkId ||
		issued.SidecarId != binding.SidecarId || issued.ClientId != binding.ClientId {
		t.Fatalf("read the issued certificate of Dana's approved publisher: %v", err)
	}
	leaf, err := dnsCertsVerifyChain(issued.Chain, roots, []string{strings.TrimSuffix(apex, "."), serverName}, time.Now())
	if err != nil {
		t.Fatalf("verify the issued leaf against the private issuer: %v", err)
	}
	request, err := x509.ParseCertificateRequest(issued.Csr)
	if err != nil || request.CheckSignature() != nil || !bytes.Equal(request.RawSubjectPublicKeyInfo, leaf.RawSubjectPublicKeyInfo) {
		t.Fatalf("the published leaf did not carry Dana's signed CSR key: %v", err)
	}
	identifiers, err := sidecar.TlsIdentifierSetHash(request.DNSNames)
	if err != nil {
		t.Fatal(err)
	}
	leafIdentifiers, err := sidecar.TlsIdentifierSetHash(leaf.DNSNames)
	if err != nil || leafIdentifiers != identifiers {
		t.Fatalf("the issued leaf's DNS names differ from the signed CSR's exact set: %v", err)
	}
	spki := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	if !bytes.Equal(issued.SpkiSha256, spki[:]) || !bytes.Equal(issued.IdentifierSetSha256, identifiers[:]) {
		t.Fatal("the certificate store describes a different key or identifier set from the issued leaf")
	}
	if _, err := sidecar.VerifyTlsKeyAttestation(issued.Attestation, binding.IdentityPublicKey, binding.NetworkId, binding.SidecarId, spki, identifiers); err != nil {
		t.Fatalf("verify the native publisher's key attestation: %v", err)
	}
	leaseCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	store := model.NewSocketStore(nil, nil)
	if err := s5Wait(leaseCtx, func() error {
		leases, err := store.ListListeners(leaseCtx, connect.Id(binding.NetworkId), []byte("tls/443/"+host))
		if err != nil {
			return err
		}
		if len(leases) != 1 {
			return fmt.Errorf("the app has %d admitted listener leases, want one", len(leases))
		}
		lease := leases[0]
		if lease.SidecarId == nil || *lease.SidecarId != connect.Id(binding.SidecarId) || lease.Candidate.ListenerClientId != connect.Id(binding.ClientId) {
			return errors.New("the live listener does not belong to Dana's approved publishing device")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return leaf
}

// Gives Cleo's enrolled T3 device the stock confirmed signing method over
// the SDK's local control socket.
func newUserWeb1DeviceApp(t testing.TB, ctx context.Context, device *sidecar.Sidecar) (*sdk.Sidecar, func()) {
	t.Helper()
	const instance = "web1-cleo"
	directory, err := os.MkdirTemp("", "ur-web1-")
	if err != nil {
		t.Fatal(err)
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: directory, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance)), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		os.RemoveAll(directory)
		t.Fatalf("start Cleo's private device daemon: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	var app *sdk.Sidecar
	closeApp := func() {
		if app != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := app.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Cleo's signing app: %v", err)
			}
		}
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Cleo's private device daemon: %v", err)
		}
		if err := os.RemoveAll(directory); err != nil {
			t.Errorf("remove Cleo's socket directory: %v", err)
		}
	}
	opened := false
	defer func() {
		if !opened {
			closeApp()
		}
	}()
	identity := device.Identity()
	if identity == nil {
		t.Fatal("Cleo's signing device has no enrolled identity")
	}
	// what the device tells its person reaches the app as `ur` sends it; the status names the network the app follows,
	// and it takes no other network's events
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status := device.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	for _, method := range append(sidecar.DaemonTlsEdgeLoginMethods(), status, sidecar.DaemonEventsMethod(daemon.Events())) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	if err := daemon.AddSidecar(identity.NetworkId, device); err != nil {
		t.Fatal(err)
	}
	daemon.Events().Attach(device)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = instance
	settings.DaemonSocketDir = directory
	app, err = sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatalf("open Cleo's enrolled device through the SDK: %v", err)
	}
	opened = true
	return app, closeApp
}

// Receives the SDK's asynchronous terminal result on the case's buffered channel.
type userWeb1SignResult func(*sdk.SidecarResult, error)

// Passes the signing outcome to that channel.
func (self userWeb1SignResult) Result(result *sdk.SidecarResult, err error) {
	self(result, err)
}

// Follows the publisher's account callback, then signs its fresh device step
// and posts the returned statement from the visitor's real origin.
func finishUserWeb1DeviceLogin(t testing.TB, parent context.Context, browser *http.Client, app *sdk.Sidecar,
	identity *sidecar.SidecarIdentity, origin, destination string, callback *url.URL) {
	t.Helper()
	const devicePath = "/.well-known/ur/device"
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	response, err := userWebNavigate(ctx, browser, callback.String(), "cross-site")
	if err != nil {
		t.Fatalf("return from account sign-in to the device step: %v", err)
	}
	response.Body.Close()
	cookies := response.Cookies()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != devicePath || !slices.ContainsFunc(cookies, func(cookie *http.Cookie) bool {
		return cookie.Name == "__Host-ur-device-pre" && cookie.Secure && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode
	}) || slices.ContainsFunc(cookies, func(cookie *http.Cookie) bool { return cookie.Name == "__Host-ur-session" && cookie.Value != "" }) {
		t.Fatalf("account sign-in did not stop at the fresh device challenge, HTTP %d", response.StatusCode)
	}
	download, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+destination, nil)
	if err != nil {
		t.Fatal(err)
	}
	download.Header.Set("Sec-Fetch-Site", "same-origin")
	download.Header.Set("Sec-Fetch-Mode", "cors")
	download.Header.Set("Accept", "application/octet-stream")
	before, err := browser.Do(download)
	if err != nil {
		t.Fatalf("read the app's download state while device confirmation is pending: %v", err)
	}
	before.Body.Close()
	if before.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the members-device app answered a download before device confirmation, HTTP %d", before.StatusCode)
	}
	challenge, err := userWebNavigate(ctx, browser, origin+devicePath, "same-origin")
	if err != nil {
		t.Fatalf("open the publisher's device challenge: %v", err)
	}
	var step struct {
		Origin string `json:"origin"`
		Nonce  string `json:"nonce"`
	}
	err = json.NewDecoder(io.LimitReader(challenge.Body, 4096)).Decode(&step)
	challenge.Body.Close()
	if err != nil || challenge.StatusCode != http.StatusOK || step.Origin != origin || step.Nonce == "" {
		t.Fatalf("the verified HTTPS publisher did not issue a challenge for its own origin, HTTP %d", challenge.StatusCode)
	}
	type signingOutcome struct {
		result *sdk.SidecarResult
		err    error
	}
	answer := make(chan signingOutcome, 1)
	app.SignEdgeLogin(origin, step.Nonce, userWeb1SignResult(func(result *sdk.SidecarResult, err error) {
		answer <- signingOutcome{result: result, err: err}
	}))
	var outcome signingOutcome
	select {
	case outcome = <-answer:
	case <-ctx.Done():
		t.Fatalf("Cleo's enrolled device did not answer its own sign-in challenge: %v", ctx.Err())
	}
	if outcome.err != nil || outcome.result == nil || !outcome.result.Ok || outcome.result.Value == "" {
		t.Fatal("the SDK did not sign the publisher's challenge with Cleo's enrolled device")
	}
	encoded, err := base64.RawURLEncoding.DecodeString(outcome.result.Value)
	if err != nil {
		t.Fatal("the SDK returned a device statement with invalid encoding")
	}
	defer clear(encoded)
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(encoded, signed); err != nil || !bytes.Equal(signed.GetSignerId(), identity.SidecarId.Bytes()) ||
		bridge.VerifySigned(signed, sidecar.TlsEdgeLoginPurpose, bridge.SignedType_SIGNED_TLS_EDGE_LOGIN, bridge.SignedKeyAlgDouble, identity.IdentityPublicKey) != nil {
		t.Fatal("the SDK's device statement was missing Cleo's signed identity")
	}
	login := &protocol.TlsEdgeLogin{}
	nonce, err := base64.RawURLEncoding.DecodeString(step.Nonce)
	if err != nil || proto.Unmarshal(signed.GetBody(), login) != nil || login.GetOrigin() != origin || !bytes.Equal(login.GetNonce(), nonce) {
		t.Fatal("Cleo's signed device statement did not bind the publisher's current challenge")
	}
	defer clear(nonce)
	form := url.Values{"s": {outcome.result.Value}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+devicePath, strings.NewReader(form))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", origin)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	completed, err := browser.Do(request)
	if err != nil {
		t.Fatalf("complete Cleo's device sign-in at the publisher: %v", err)
	}
	defer completed.Body.Close()
	if completed.StatusCode != http.StatusSeeOther || completed.Header.Get("Location") != destination ||
		!slices.ContainsFunc(completed.Cookies(), func(cookie *http.Cookie) bool {
			return cookie.Name == "__Host-ur-session" && cookie.Value != "" && cookie.Secure && cookie.HttpOnly &&
				cookie.Path == "/" && cookie.Domain == "" && cookie.SameSite == http.SameSiteLaxMode
		}) {
		t.Fatalf("Cleo's verified device did not establish an app session, HTTP %d", completed.StatusCode)
	}
}
