//go:build sidecar_localstack && sidecar_pending && sidecar_testhooks

package smtpedgehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/mailworld"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

// Runs the same mail submission and MX wire checks as T2 using server enrollment, the SMTP block, and private stores.
// The socket handoff uses the block's test listener with the enrolled device's ticket identity.
func TestScenarioS6ProofGatedReleaseOnT3(t *testing.T) {
	runScenarioS6OnT3(t, mailworld.S6ProofGatedRelease)
}

func TestScenarioS6UnauthenticatedMxOnT3(t *testing.T) {
	runScenarioS6OnT3(t, mailworld.S6UnauthenticatedMx)
}

func TestScenarioS6DataCeilingOnT3(t *testing.T) {
	runScenarioS6OnT3(t, mailworld.S6DataCeiling)
}

func TestScenarioS6ForwardingOnT3(t *testing.T) {
	runScenarioS6OnT3(t, mailworld.S6Forwarding)
}

func runScenarioS6OnT3(t *testing.T, scenario func(testing.TB, *mailworld.S6SendSettings) *sidecartest.Scenario) {
	t.Helper()
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		settings := sidecart3.ScenarioSettings(tb, nil)
		settings.Net.ClockStart = time.Now().UTC().Truncate(time.Second)
		var stores *sidecart3.CaptureStoresReport
		settings.CaptureStores = func(net *sidecartest.Net) (err error) {
			stores, err = sidecart3.CaptureStores(net, nil)
			return err
		}
		built := scenario(tb, &mailworld.S6SendSettings{
			Enroll: enrollS6OnT3,
			Edge:   s6BlockOnT3,
		})
		report := sidecartest.RunScenario(tb, built, settings)
		if len(report.RefusedRoutes) != 0 {
			tb.Errorf("S6 used refused routes %v", report.RefusedRoutes)
		}
		if stores != nil {
			objects, redisKeys, rows := stores.Counts()
			if objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 || slices.Contains(stores.TablesNotRead(), "smtp_send") {
				tb.Errorf("store capture read %d objects, %d keys and %d rows, failed %v, and did not read %q",
					objects, redisKeys, rows, stores.Errors(), stores.TablesNotRead())
			}
		}
	})
}

func enrollS6OnT3(ctx context.Context, t testing.TB, run *sidecartest.ScenarioRun, networkId sidecar.Id) (*mailworld.S6SendDevice, error) {
	userId := server.NewId()
	name := "smtp-" + strings.ReplaceAll(networkId.String(), "-", "")[:12]
	model.Testing_CreateNetwork(ctx, server.Id(networkId), name, userId)
	root, label := newT3SendZone(t, ctx, server.Id(networkId), run.Net.Clock().Now())

	features := strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ")
	restore := server.Testing_PushSidecarConfig(fmt.Sprintf(
		"sidecar:\n  preview_networks: [%q]\n  auth_features:\n    api: [%s]\n", networkId, features))
	exchange, err := sidecart3.NewT3SidecarExchange(ctx, t, nil)
	if err != nil {
		restore()
		return nil, err
	}
	closeFixture := func() {
		exchange.Close()
		restore()
	}
	ready := false
	defer func() {
		if !ready {
			closeFixture()
		}
	}()

	api := sidecart3.NewT3Api(ctx, run.Net, nil)
	owner := session.NewByJwt(server.Id(networkId), userId, name, false, false).Testing_Sign()
	status, body, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", "Bearer "+owner,
		&model.CreateAuthKeyArgs{DurationSeconds: 600, MaxUses: 1})
	if err != nil {
		return nil, err
	}
	key := &model.CreateAuthKeyResult{}
	if status != http.StatusOK || json.Unmarshal(body, key) != nil || key.AuthKey == "" {
		return nil, fmt.Errorf("create an enrollment key: HTTP %d", status)
	}
	var enrolls, binds atomic.Int32
	var outsideAllowlist atomic.Bool
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.Header.Get("Authorization") != "" && !sidecart3.ServerRouteAllowed(request.Method, request.URL.Path) {
			outsideAllowlist.Store(true)
		}
		response, err := serve()
		if err == nil && response != nil && 200 <= response.StatusCode && response.StatusCode < 300 && request.Method == http.MethodPost {
			switch request.URL.Path {
			case "/network/enroll":
				enrolls.Add(1)
			case "/sidecar/bind":
				binds.Add(1)
			}
		}
		return response, err
	})
	deviceSettings := sidecar.DefaultSidecarSettings()
	deviceSettings.UserRoot = root
	device, err := sidecart3.StartT3Sidecar(ctx, run.Net, "S6 sender", api, exchange, deviceSettings)
	if err != nil {
		return nil, err
	}
	closeResources := func() {
		device.Close()
		closeFixture()
		if outsideAllowlist.Load() {
			t.Error("the enrolled sender used a route outside the server's allowlist")
		}
	}
	if err := device.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: key.AuthKey}); err != nil {
		device.Close()
		return nil, err
	}
	if enrolls.Load() != 1 || binds.Load() != 1 {
		device.Close()
		return nil, fmt.Errorf("server returned success for %d enrollments and %d identity binds", enrolls.Load(), binds.Load())
	}
	if outsideAllowlist.Load() {
		device.Close()
		return nil, errors.New("the enrolled sender used a route outside the server's allowlist")
	}
	ready = true
	return &mailworld.S6SendDevice{Sidecar: device.Sidecar(), Root: root, Label: label, Close: closeResources}, nil
}

func s6BlockOnT3(ctx context.Context, t testing.TB, run *sidecartest.ScenarioRun, device *mailworld.S6SendDevice,
	world *sidecartest.SmtpSendWorld, mxDialer sidecar.SmtpMxDialer, targets []mailworld.S6SendTarget) (sidecar.SmtpEdgeDialer, func() error, error) {
	clock := run.Net.Clock()
	identity := device.Sidecar.Identity()
	blockCtx, cancel := context.WithCancel(ctx)
	block := &t3SendBlock{
		t: t, ctx: blockCtx, cancel: cancel, clock: clock, start: clock.Now(), world: world,
		networkId: identity.NetworkId, edgeNetworkId: sidecar.NewId(), edgeClientId: sidecar.NewId(),
	}
	edgeHost := run.Host("smtpedge")
	if err := block.startBlock(device.Root, device.Label, run.Net.Fakes(), edgeHost.Redis, mxDialer,
		func(sidecarId sidecar.Id) bool { return sidecarId == identity.SidecarId }, run.Net.Capture()); err != nil {
		block.close()
		return nil, nil, err
	}
	finish := func() error {
		block.close()
		sends, err := block.store.FindSends(ctx, &smtpedgeservice.SmtpJoinKey{NetworkId: identity.NetworkId})
		if err != nil {
			return err
		}
		return checkS6Sends(sends, world.Verifier.Sessions(), identity, targets)
	}
	return block.deviceDialer(identity.SidecarId, identity.ClientId), finish, nil
}

func checkS6Sends(sends []*smtpedgeservice.SmtpSendRecord, sessions []*sidecartest.FakeSmtpProofSession,
	identity *sidecar.SidecarIdentity, targets []mailworld.S6SendTarget) error {
	if len(sends) != len(targets) || len(sessions) != len(targets) {
		return fmt.Errorf("smtp_send holds %d rows and the block opened %d sessions for %d target domains",
			len(sends), len(sessions), len(targets))
	}
	for _, target := range targets {
		domain := target.Domain
		sessionIndex := slices.IndexFunc(sessions, func(session *sidecartest.FakeSmtpProofSession) bool {
			return session.Preamble().RecipientDomain == domain
		})
		if sessionIndex < 0 {
			return fmt.Errorf("no remaining SMTP preamble names %s", domain)
		}
		preamble := sessions[sessionIndex].Preamble()
		idHash := smtpedgeservice.SmtpMessageIdHash(preamble.MessageId)
		sendIndex := slices.IndexFunc(sends, func(send *smtpedgeservice.SmtpSendRecord) bool {
			return send.RecipientDomain == domain && bytes.Equal(send.MessageIdHash, idHash)
		})
		if sendIndex < 0 {
			return fmt.Errorf("no durable send record matches the live SMTP preamble for %s", domain)
		}
		send := sends[sendIndex]
		sessions = slices.Delete(sessions, sessionIndex, sessionIndex+1)
		sends = slices.Delete(sends, sendIndex, sendIndex+1)
		if send.NetworkId != identity.NetworkId || send.ClientId != identity.ClientId || send.MxHost != "mx."+domain ||
			send.ByteCount == 0 || send.TlsVersion == 0 {
			return fmt.Errorf("the durable SMTP record for %s does not match the enrolled sender and the live attempt", domain)
		}
		if target.Outcome == sidecar.SmtpOutcomeSent {
			if send.Result != "sent" || send.RecipientCount != 1 {
				return fmt.Errorf("smtp_send records %s with %d recipients for the delivered domain %s", send.Result, send.RecipientCount, domain)
			}
		} else if (send.Result != "refused" && send.Result != "ended") || send.RecipientCount != 0 {
			return fmt.Errorf("smtp_send records %s with %d recipients for the refused domain %s", send.Result, send.RecipientCount, domain)
		}
	}
	return nil
}
