//go:build sidecar_pending

package api

// POST /tls/cert-order for a network that keeps its own log (owner decision 816), through the router the API serves
// and the certs install as api's process builds it (controller.NewTlsCertsInstall with its own names, its own store,
// Postgres' identities and standing), over api's own gate cache and its store, which holds no log of the network:
// never a source a test puts in its place. Its bound sidecar's order is queued for the network's own set; a Team
// scope's set and an unbound client's order are refused; the same network with its log at api answers 503 until that
// log is read.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

func TestTlsCertOrderOfANetworkThatKeepsItsOwnLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		self := newRouteAccessDbFixture(tb, ctx)
		root := fmt.Sprintf("c%s.example", strings.ReplaceAll(self.networkId.String(), "-", "")[20:])
		if err := model.EnsureDnsRoot(ctx, root+"."); err != nil {
			tb.Fatal(err)
		}

		fakeHost := sidecartest.NewFakeHost(ctx, nil, nil, nil, nil)
		sidecartest.RegisterCertsBudgetTwins(fakeHost.Redis)
		cache, closeCache, err := sidecarhost.WatchAclGate(ctx, fakeHost.ServiceHost(), nil, nil)
		if err != nil {
			tb.Fatal(err)
		}
		defer closeCache()
		abuse := model.NewAbuseGate(ctx, nil, nil)
		defer abuse.Close()
		settings := controller.DefaultTlsCertsInstallSettings()
		settings.SubjectLoadWait = 0
		install := controller.NewTlsCertsInstall(&controller.TlsCertsInstallDeps{
			SwitchOn: func() bool {
				return true
			},
			ReadConfigFile: func(name string) ([]byte, error) {
				return []byte("root: " + root + "\n"), nil
			},
			Gate: func(ctx context.Context) (*controller.TlsCertsGate, error) {
				return &controller.TlsCertsGate{Host: fakeHost.ServiceHost(), States: cache, Abuse: abuse}, nil
			},
		}, settings)
		defer install.Close()
		if !install.Sync(ctx) {
			tb.Fatal("certs is not installed")
		}

		bound, unbound := newSidecarRouteClient(t, self, nil, nil), newSidecarRouteClient(t, self, nil, nil)
		if status, code, _ := bound.bind(bound.binding(1)); status != http.StatusOK {
			tb.Fatalf("bind: %d %s", status, code)
		}
		tlsKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			tb.Fatal(err)
		}
		// an order for scope's pair, or the network's own, attested by the client's identity key
		order := func(client *sidecarRouteClient, scope string) (int, []byte) {
			tb.Helper()
			label, err := model.EnsureNetworkLabel(ctx, self.networkId, root+".")
			if err != nil {
				tb.Fatal(err)
			}
			names, err := sidecar.TlsIdentifierSet(root, label, scope, nil)
			if err != nil {
				tb.Fatal(err)
			}
			csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: names}, tlsKey)
			if err != nil {
				tb.Fatal(err)
			}
			spki, err := x509.MarshalPKIXPublicKey(&tlsKey.PublicKey)
			if err != nil {
				tb.Fatal(err)
			}
			spkiSha256 := sha256.Sum256(spki)
			setSha256, err := sidecar.TlsIdentifierSetHash(names)
			if err != nil {
				tb.Fatal(err)
			}
			now := fakeHost.Clock.Now()
			attestation, err := sidecar.SignTlsKeyAttestation(&protocol.TlsKeyAttestation{
				NetworkId:           self.networkId.Bytes(),
				SidecarId:           client.sidecarId.Bytes(),
				SpkiSha256:          spkiSha256[:],
				IdentifierSetSha256: setSha256[:],
				IssueTimeMillis:     uint64(now.UnixMilli()),
			}, func(purpose string, signedType bridge.SignedType, body []byte, agentId *sidecar.Id) (*bridge.Signed, error) {
				return &bridge.Signed{
					Body:      body,
					SignerId:  client.sidecarId.Bytes(),
					Signature: client.identityKey.Sign(purpose, signedType, body),
					Type:      uint32(signedType),
				}, nil
			})
			if err != nil {
				tb.Fatal(err)
			}
			sidecarId := connect.Id(client.sidecarId)
			token := fakeHost.Authenticator.Issue(&sidecar.Principal{
				NetworkId: connect.Id(self.networkId),
				ClientId:  connect.Id(client.clientId),
				SidecarId: &sidecarId,
				Audience:  controller.TlsCertsAudience,
				IssuedAt:  now,
				ExpiresAt: now.Add(time.Hour),
			})
			w := self.serve(http.MethodPost, "/tls/cert-order", "Bearer "+token, &sidecar.TlsCertOrderArgs{Csr: csr, Attestation: attestation})
			return w.Code, w.Body.Bytes()
		}
		count := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_tls_cert WHERE network_id = $1`, self.networkId).Scan(&count))
			})
			return
		}

		// the standing loads on the first ask
		status, body := order(bound, "")
		for deadline := time.Now().Add(time.Minute); status == http.StatusServiceUnavailable && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			status, body = order(bound, "")
		}
		result := &sidecar.TlsCertOrderResult{}
		if status != http.StatusOK || json.Unmarshal(body, result) != nil || result.State != sidecar.TlsCertStateQueued || count() != 1 {
			tb.Fatalf("an order of a network that keeps its own log: %d %s, %d rows", status, body, count())
		}
		if status, body := order(bound, "sales"); status != http.StatusBadRequest {
			tb.Errorf("an order for a Team scope's set: %d %s", status, body)
		}
		if status, body := order(unbound, ""); status != http.StatusForbidden {
			tb.Errorf("an order of a client with no binding: %d %s", status, body)
		}

		// the same network, its log at api and not read there yet
		testNetworkLogHosted(ctx, self.networkId)
		if status, body := order(bound, ""); status != http.StatusServiceUnavailable {
			tb.Errorf("an order before the hosted log is read: %d %s", status, body)
		}
		if count() != 1 {
			tb.Errorf("%d rows after the refused orders", count())
		}
	})
}
