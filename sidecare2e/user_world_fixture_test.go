//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && (linux || sidecar_testhooks)

// The Linux Home and Net Exit tests share these helpers with the SDK and
// passive search fixtures that run with test hooks.

package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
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
	requireLoopbackOnly(t, "the SDK fixture")
}

// The SDK reaches the world's real API and service handlers through the fixture's TLS ingress.
func newUserSdkWorld(t testing.TB, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace) {
	t.Helper()
	return newUserSdkWorldAt(t, 0, configure...)
}

// newUserSdkWorld with its ingress at port, 0 for any free one. At 443 the world's domain names no port, as a service's
// does: a policy's support line gives a host alone, which the token exchange has to find under the domain.
func newUserSdkWorldAt(t testing.TB, port int, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace) {
	t.Helper()
	const host = "s12.localhost"
	allowed := map[string]bool{
		"api." + host: true, "auth." + host: true, "evs." + host: true,
		"gkm." + host: true, "sockets." + host: true, "dns." + host: true,
		// A world that serves no compute answers here as its API does.
		"compute." + host: true,
	}

	var api http.RoundTripper
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			// https's own port, which a request leaves out
			name = r.Host
		}
		if !allowed[name] {
			http.NotFound(w, r)
			return
		}
		request, err := caseIngressRequest(w, r)
		if err != nil {
			t.Errorf("answer while the request is read: %v", err)
			http.Error(w, "fixture request failed", http.StatusInternalServerError)
			return
		}
		request.URL.Scheme, request.URL.Host = "https", r.Host
		reply, err := api.RoundTrip(request)
		if dial := (*net.OpError)(nil); errors.Is(err, http.ErrAbortHandler) || errors.As(err, &dial) && dial.Op == "dial" {
			// the service ended the connection before it answered, or no route led to it: the client gets no answer either
			panic(http.ErrAbortHandler)
		}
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
	if port != 0 {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			t.Fatalf("serve the world at port %d: %v", port, err)
		}
		ingress.Listener.Close()
		ingress.Listener = listener
		domain = strings.TrimSuffix(net.JoinHostPort(host, strconv.Itoa(port)), ":443")
	}
	authority, authorityKey := userSdkWorldAuthority(t)
	certificate, root := signS12SdkCertificate(t, allowed, authority, authorityKey)
	t.Setenv(connect.ExtraRootCAFileEnv, root)

	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	for _, adjust := range configure {
		adjust(settings)
	}
	// a device asks the compute service for its catalog now and then, and for its network's policy before it fetches: where
	// the world runs no block of it, what the device sends there is still that service's, not api's
	if !slices.Contains(settings.T3.Sidecar.ServiceNames, worldBlockComputeLedger) {
		settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, worldBlockComputeLedger)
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

type s12SdkCallback func(*sdk.SidecarResult, error)

func (self s12SdkCallback) Result(result *sdk.SidecarResult, err error) {
	self(result, err)
}

func s12SdkResult(ctx context.Context, t testing.TB, phase string, call func(sdk.SidecarResultCallback)) {
	t.Helper()
	answer := make(chan error, 1)
	call(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			if result == nil {
				err = fmt.Errorf("no terminal result")
			} else {
				err = fmt.Errorf("%s (%s)", result.Message, result.Code)
			}
		}
		answer <- err
	}))
	select {
	case err := <-answer:
		if err != nil {
			t.Fatalf("SDK %s: %v", phase, err)
		}
	case <-ctx.Done():
		t.Fatalf("SDK %s did not complete: %v", phase, ctx.Err())
	}
}

// On P-384, as the service's own chain: a sidecar refuses a service whose chain holds a P-256 key (service_tls.go).
func s12SdkCertificate(t testing.TB, hosts map[string]bool) (tls.Certificate, string) {
	t.Helper()
	root, rootKey, err := newS12SdkAuthority(pkix.Name{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return signS12SdkCertificate(t, hosts, root, rootKey)
}

// A certificate authority of the test's own, on P-384, good for lifetime from now.
func newS12SdkAuthority(subject pkix.Name, lifetime time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: subject, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(lifetime),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	if root, err = x509.ParseCertificate(der); err != nil {
		return nil, nil, err
	}
	return root, key, nil
}

// A certificate of root's for hosts, and a file that holds root.
func signS12SdkCertificate(t testing.TB, hosts map[string]bool, root *x509.Certificate, rootKey *ecdsa.PrivateKey) (tls.Certificate, string) {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for host := range hosts {
		leaf.DNSNames = append(leaf.DNSNames, host)
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leaf, root, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDer, root.Raw}, PrivateKey: leafKey}, path
}

var userSdkWorldRoot struct {
	once sync.Once
	root *x509.Certificate
	key  *ecdsa.PrivateKey
	err  error
}

// The authority of every SDK world's ingress, one a process: a device's broker
// client trusts the system's roots alone, and Go reads those once a process.
func userSdkWorldAuthority(t testing.TB) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	userSdkWorldRoot.once.Do(func() {
		userSdkWorldRoot.root, userSdkWorldRoot.key, userSdkWorldRoot.err = newS12SdkAuthority(
			pkix.Name{CommonName: "user sdk world ingress root"}, 24*time.Hour)
	})
	if userSdkWorldRoot.err != nil {
		t.Fatal(userSdkWorldRoot.err)
	}
	return userSdkWorldRoot.root, userSdkWorldRoot.key
}

func awaitPassiveVaultT3(t testing.TB, parent context.Context, what string, check func(context.Context) (bool, error)) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, parent, 30*time.Second, what, check)
}

// Waits until follower's device reads the vault a member's phone makes by itself once it may decide their requests
// (RecordApprovals.AskVault), so that what a case signs next stands after it in the network's log.
func awaitWorldMemberVault(ctx context.Context, t testing.TB, follower *sidecar.SidecarConfigFollower, memberId sidecar.Id) sidecar.Id {
	t.Helper()
	vaultId := sidecar.Id{}
	awaitPassiveVaultT3(t, ctx, "the vault the member's phone makes", func(context.Context) (bool, error) {
		var ok bool
		vaultId, ok = sidecar.NewRecordAuthView(follower.Client().State()).Vault(memberId)
		return ok, nil
	})
	return vaultId
}

// The same wait for work whose own size needs longer.
func awaitPassiveVaultWithinT3(t testing.TB, parent context.Context, limit time.Duration, what string, check func(context.Context) (bool, error)) {
	t.Helper()
	awaitPassiveVaultEveryT3(t, parent, limit, 20*time.Millisecond, what, check)
}

// The same wait for work of many seconds, which a check that reads the store without a pause would slow, since every
// process of a world shares the test's one: every passes between two looks, however long one takes.
func awaitPassiveVaultEveryT3(t testing.TB, parent context.Context, limit, every time.Duration, what string, check func(context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		ok, err := check(ctx)
		if err != nil {
			t.Fatalf("checking %s: %v", what, err)
		}
		if ok {
			return
		}
		tick.Reset(every)
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		}
	}
}
