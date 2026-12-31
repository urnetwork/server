package connect

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
	"github.com/urnetwork/server/v2026/session"
)

// The refusals this process counted under the revoked key cause.
func revokedKeyRefusals(t testing.TB) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_auth_jwt_rejections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "cause" && label.GetValue() == string(session.AuthRejectionRevokedKey) {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatal("the revoked key cause isn't exported")
	return 0
}

// A new key the process holds as revoked, for the test's duration.
func newRevokedTestKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Testing_RevokeByJwtPublicKey(&key.PublicKey, 1<<20))
	return key
}

func signRevokedTestToken(t testing.TB, key *ecdsa.PrivateKey, claims *session.ByJwt) string {
	t.Helper()
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodES256, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Connect's front identifies no request by a token that a revoked key signed,
// for the api or for connect, so the request keeps the limits of its address,
// and counts it under the revoked key's cause.
func TestFrontIdentifiesNothingByARevokedKeysToken(t *testing.T) {
	key := newRevokedTestKey(t)
	network := session.NewByJwt(server.NewId(), server.NewId(), "revoked-key", false, false)
	identifier := newFrontRequestIdentifier()
	for what, claims := range map[string]*session.ByJwt{
		"a network token": network,
		"a client token":  network.Client(server.NewId(), server.NewId()),
	} {
		token := signRevokedTestToken(t, key, claims)
		for _, upstream := range []nginx.NameClass{nginx.NameClassApi, nginx.NameClassConnect} {
			before := revokedKeyRefusals(t)
			if identity, identified := identifier.identify(newTestFrontIdentityRequest("Bearer "+token), upstream); identified {
				t.Errorf("%s to %v: identified as %+v", what, upstream, identity)
			}
			if count := revokedKeyRefusals(t) - before; count != 1 {
				t.Errorf("%s to %v: counted %.0f times under the revoked key, want 1", what, upstream, count)
			}
		}
	}
}

// Every transport refuses a token that a revoked key signed for a client that
// exists and is active, so nothing but the signature refuses it: the WebSocket
// with its token in the header or in the first frame, H1+ and H3.
func TestConnectTransportsRefuseARevokedKeysToken(t *testing.T) {
	environment := server.DefaultTestEnv()
	environment.RerunCount = 0
	environment.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()
		key := newRevokedTestKey(t)
		token := signRevokedTestToken(t, key, newConnectAuthenticationWorkClaims(ctx))
		counted := func(what string, before float64) {
			t.Helper()
			if count := revokedKeyRefusals(t) - before; count != 1 {
				t.Errorf("%s: counted %.0f times under the revoked key, want 1", what, count)
			}
		}

		for _, frameAuth := range []bool{false, true} {
			before := revokedKeyRefusals(t)
			_, _, closeErr := dialRefusedWebSocket(t, ctx, env, token, frameAuth)
			var closeError *websocket.CloseError
			if !errors.As(closeErr, &closeError) || closeError.Code != session.AuthorizationRejectedCloseCode {
				t.Errorf("WebSocket, frame auth = %t: did not close with %d: %v", frameAuth, session.AuthorizationRejectedCloseCode, closeErr)
			}
			counted(fmt.Sprintf("WebSocket, frame auth = %t", frameAuth), before)
		}

		before := revokedKeyRefusals(t)
		_, err := clientconnect.DialFramedUpgrade(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", env.port), authenticationDeadlineHeaders(token, server.NewId()), &websocket.Dialer{HandshakeTimeout: 5 * time.Second}, clientconnect.H1FramerProtocol)
		var rejection *clientconnect.HTTPUpgradeError
		if !errors.As(err, &rejection) || rejection.StatusCode != http.StatusUnauthorized {
			t.Errorf("H1+: not a 401: %v", err)
		}
		counted("H1+", before)

		before = revokedKeyRefusals(t)
		conn, err := quic.DialAddr(ctx, fmt.Sprintf("127.0.0.1:%d", env.h3Port), &tls.Config{InsecureSkipVerify: true, ServerName: "127.0.0.1"}, &quic.Config{MaxIdleTimeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseWithError(0, "")
		stream, err := conn.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SetDeadline(time.Now().Add(10 * time.Second))
		authBytes, err := clientconnect.EncodeFrame(&protocol.Auth{ByJwt: token, InstanceId: server.NewId().Bytes(), AppVersion: testingRefusalAppVersion}, clientconnect.DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		framer := clientconnect.NewFramer(env.handler.settings.FramerSettings)
		if err := framer.Write(stream, authBytes); err != nil {
			t.Fatal(err)
		}
		_, readErr := framer.Read(stream)
		var applicationErr *quic.ApplicationError
		if !errors.As(readErr, &applicationErr) || !applicationErr.Remote {
			t.Errorf("H3: the server did not close the connection: %v", readErr)
		}
		counted("H3", before)
	})
}
