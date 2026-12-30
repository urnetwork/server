package controller

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A refused companion request counts under the version its app declared and
// under its stream flag, whether it is answered before the client state query
// or after it. Another refusal doesn't count, and neither does a request that
// didn't ask for a companion. No database: the refusals are recorded ones.
func TestCompanionOriginRefusalsCountByVersionAndStream(t *testing.T) {
	ownerCtx := newRefusalReplayOwnerContext(t)
	owner := model.GetContractOriginNotifications(ownerCtx)
	clientId, exitId, retiredId := server.NewId(), server.NewId(), server.NewId()
	owner.RecordRouteRejection(clientId, exitId, true, refusalReplayMissingOrigin(), nil)
	owner.RecordRouteRejection(clientId, exitId, false, refusalReplayMissingOrigin(), nil)
	owner.RecordRouteRejection(clientId, retiredId, true, refusalReplayInactive(), nil)

	release := time.Now().UTC().AddDate(0, 0, -3)
	version := fmt.Sprintf("%d.%d.%d", release.Year(), release.Month(), release.Day())
	req, err := http.NewRequestWithContext(ownerCtx, http.MethodPost, "/connect/control", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.RemoteAddr = "192.0.2.1:1000"
	req.Header.Set(session.ClientInfoHeader, session.ClientInfo{Version: 1, DeviceType: "android", AppVersion: version + "-1134702700"}.Json())
	clientSession, err := session.NewClientSessionFromRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Cancel()
	clientSession.ByJwt = &session.ByJwt{NetworkId: server.NewId(), ClientId: &clientId}

	counts := func() [3]float64 {
		var values [3]float64
		for i, stream := range []string{"true", "false", "unset"} {
			values[i] = refusalReplayCounter(t, "urnetwork_connect_companion_origin_refusals_total", map[string]string{"version": version, "stream": stream})
		}
		return values
	}
	request := func(destinationId server.Id, companion bool, stream *bool) *ConnectControlArgs {
		createContract := refusalReplayCreate(destinationId, companion)
		createContract.ForceStream = stream
		return refusalReplayArgs(t, createContract)
	}
	replayed := func(args *ConnectControlArgs) error {
		refusals, ok := PrepareConnectControlRefusals(clientSession.Ctx, clientId, args)
		if !ok {
			t.Fatal("the recorded refusal was not prepared")
		}
		_, err := ReplyConnectControl(clientSession.Ctx, &ConnectControlAnswer{refusals: refusals})
		return err
	}
	authenticated := func(args *ConnectControlArgs) error {
		_, err := ConnectControl(args, clientSession)
		return err
	}
	for _, path := range []struct {
		name   string
		answer func(*ConnectControlArgs) error
	}{
		{name: "before the client state query", answer: replayed},
		{name: "after the client state query", answer: authenticated},
	} {
		for _, asked := range []struct {
			name          string
			destinationId server.Id
			companion     bool
			stream        *bool
			added         [3]float64
		}{
			{name: "with a stream", destinationId: exitId, companion: true, stream: proto.Bool(true), added: [3]float64{1, 0, 0}},
			{name: "without a stream", destinationId: exitId, companion: true, stream: proto.Bool(false), added: [3]float64{0, 1, 0}},
			{name: "from an app that doesn't say", destinationId: exitId, companion: true, added: [3]float64{0, 0, 1}},
			{name: "not a companion", destinationId: exitId, stream: proto.Bool(true)},
			{name: "another refusal", destinationId: retiredId, companion: true, stream: proto.Bool(true)},
		} {
			before := counts()
			if err := path.answer(request(asked.destinationId, asked.companion, asked.stream)); err != nil {
				t.Fatalf("%s, %s: %v", path.name, asked.name, err)
			}
			after := counts()
			added := [3]float64{after[0] - before[0], after[1] - before[1], after[2] - before[2]}
			if added != asked.added {
				t.Errorf("%s, %s: counted %v, want %v", path.name, asked.name, added, asked.added)
			}
		}
	}
}

// The versions stay few whatever clients send: past the limit a new month is
// other, one already counted keeps its name, and any other text is never a
// label. A release day gets its name also once the months are used up.
func TestCompanionOriginRefusalVersionsStayFew(t *testing.T) {
	now := time.Date(2030, 6, 30, 12, 0, 0, 0, time.UTC)
	counts := newCompanionOriginRefusalCounts(prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_refusals_total"}, []string{"version", "stream"}), 2)
	for _, asked := range []struct{ appVersion, label string }{
		{"2030.1.5-1", "2030.1"},
		{"2030.2.5-1", "2030.2"},
		{"2030.3.5-1", server.AppVersionLabelOther},
		{"2030.1.20-1", "2030.1"},
		{"2030.6.28-1", "2030.6.28"},
		{"2030.6.29-1", "2030.6.29"},
		{"2030.6.30-1", "2030.6.30"},
		{"", server.AppVersionLabelUnknown},
		{"01a2b68f-962d-8a06-58fd-d232cb05de56", server.AppVersionLabelOther},
	} {
		if label := counts.versionLabel(asked.appVersion, now); label != asked.label {
			t.Errorf("%q counts as %q, want %q", asked.appVersion, label, asked.label)
		}
	}
}
