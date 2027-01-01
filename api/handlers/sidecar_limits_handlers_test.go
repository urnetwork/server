package handlers

// GET /sidecar/limits over the router (sidecar_limits_handlers.go; QD-937, owner decision 520) on a
// private database and Redis: a client's bearer reads its network's plan, the same tier and limits
// whether enforce_sidecar_limits is on or off, with enforced following the switch, so a daemon's local
// pre-checks go dark with api's refusals while ur status still shows the limits; the plan's limit of
// devices and how many are connected are beside them (owner decision 1515); a call with no bearer is
// refused.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// One GET /sidecar/limits with authorization: its status, its decoded body, and the body's raw fields.
func testSidecarLimitsCall(t testing.TB, ctx context.Context, authorization string) (int, *sidecar.QuotaLimits, map[string]json.RawMessage) {
	t.Helper()
	return testSidecarLimitsCallAt(t, ctx, authorization, "/sidecar/limits")
}

// The same at url, the route with a query.
func testSidecarLimitsCallAt(t testing.TB, ctx context.Context, authorization string, url string) (int, *sidecar.QuotaLimits, map[string]json.RawMessage) {
	t.Helper()
	apiRouter := router.NewRouter(ctx, []*router.Route{
		router.NewRoute("GET", "/sidecar/limits", GetSidecarLimits),
	})
	request := httptest.NewRequest("GET", url, strings.NewReader(""))
	request.RemoteAddr = "127.0.0.1:54321"
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, request)
	if w.Code != http.StatusOK {
		return w.Code, nil, nil
	}
	limits := &sidecar.QuotaLimits{}
	if err := json.Unmarshal(w.Body.Bytes(), limits); err != nil {
		t.Fatalf("the limits answered no json: %q", w.Body.String())
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	return w.Code, limits, fields
}

func TestSidecarLimitsRouteAnswersEnforcedBesideThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{
			"directory_requests_pending": 20,
			"config_admissions":          50,
			"tls_endpoints":              1,
		})()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "limits-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
		byJwt := session.NewByJwt(networkId, userId, "limits", false, false)
		clientBearer := "Bearer " + byJwt.Client(deviceId, clientId).Testing_Sign()

		if status, _, _ := testSidecarLimitsCall(t, ctx, ""); status != http.StatusUnauthorized {
			t.Errorf("no bearer answered %d", status)
		}

		defer model.Testing_SetEnforceSidecarLimits(false)()
		status, dark, darkFields := testSidecarLimitsCall(t, ctx, clientBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, dark.Tier, "free")
		connect.AssertEqual(t, dark.Enforced, false)
		connect.AssertEqual(t, dark.Limits["directory_requests_pending"], int64(20))
		connect.AssertEqual(t, dark.Limits["config_admissions"], int64(50))
		connect.AssertEqual(t, dark.Limits["tls_endpoints"], int64(1))
		// the field is written while off too, so a daemon never reads its absence as this api's answer
		connect.AssertEqual(t, string(darkFields["enforced"]), "false")
		// and when the stored bytes were counted, in this call or the snapshot before it (QD-1240), which a binary that
		// keeps no count leaves out
		counted := time.Time{}
		if !server.SidecarMg2Linked() {
			if storedByteTime, sent := darkFields["stored_byte_time"]; sent {
				t.Errorf("stored bytes that nothing counts were counted at %s", storedByteTime)
			}
		} else if err := json.Unmarshal(darkFields["stored_byte_time"], &counted); err != nil || time.Since(counted) < 0 || time.Minute < time.Since(counted) {
			t.Errorf("the stored bytes were counted at %s: %v", darkFields["stored_byte_time"], err)
		}

		model.Testing_SetEnforceSidecarLimits(true)
		status, enforced, enforcedFields := testSidecarLimitsCall(t, ctx, clientBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, enforced.Enforced, true)
		connect.AssertEqual(t, string(enforcedFields["enforced"]), "true")
		connect.AssertEqual(t, enforced.Tier, dark.Tier)
		connect.AssertEqual(t, enforced.Limits, dark.Limits)
	})
}

// The body says how many devices the plan allows at once and how many are connected, a computer with
// `ur` alone among them, and no limit and no count while nothing counts them. sidecar_clients is still
// there for older programs and reads no limit, whatever number the file gives it.
func TestSidecarLimitsRouteAnswersTheDevices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{"sidecar_clients": 20})()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(4, 2000)()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "limits-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
		model.Testing_ClearNetworkPeersEnabledCache()
		clientBearer := "Bearer " + session.NewByJwt(networkId, userId, "limits", false, false).Client(deviceId, clientId).Testing_Sign()

		requireDevices := func(connected int64) {
			t.Helper()
			status, limits, fields := testSidecarLimitsCall(t, ctx, clientBearer)
			connect.AssertEqual(t, status, http.StatusOK)
			connect.AssertEqual(t, limits.Limits["concurrent_clients"], int64(4))
			connect.AssertEqual(t, limits.Limits["sidecar_clients"], int64(-1))
			connect.AssertEqual(t, string(fields["devices_connected"]), strconv.FormatInt(connected, 10))
			if limits.DevicesConnected == nil || *limits.DevicesConnected != connected {
				t.Fatalf("devices_connected = %v, want %d", limits.DevicesConnected, connected)
			}
		}
		requireDevices(0)
		model.AddNetworkPeer(ctx, networkId, &model.NetworkPeer{ClientId: clientId}, server.NewId(), time.Hour)
		requireDevices(1)
		model.AddNetworkSidecarPeer(ctx, networkId, server.NewId(), time.Hour)
		requireDevices(2)

		model.Testing_SetEnforceConcurrentClients(false)
		status, dark, darkFields := testSidecarLimitsCall(t, ctx, clientBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, dark.Limits["concurrent_clients"], int64(-1))
		_, told := darkFields["devices_connected"]
		connect.AssertEqual(t, told, false)
	})
}

// Once the database was restored the body says from which time it lacks what was written, and otherwise nothing of it.
func TestSidecarLimitsRouteAnswersSinceWhenItWasRestored(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "limits-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
		clientBearer := "Bearer " + session.NewByJwt(networkId, userId, "limits", false, false).Client(deviceId, clientId).Testing_Sign()

		status, _, fields := testSidecarLimitsCall(t, ctx, clientBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		if _, told := fields["restored_since_ms"]; told {
			t.Error("nothing was restored, and the body says since when")
		}
		defer server.Testing_PushSidecarConfig("sidecar:\n  restored_since: 2026-12-27T09:00:00Z\n")()
		status, limits, fields := testSidecarLimitsCall(t, ctx, clientBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, string(fields["restored_since_ms"]), strconv.FormatInt(time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC).UnixMilli(), 10))
		connect.AssertEqual(t, limits.Tier, "free")
	})
}
