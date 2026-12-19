package api

// A referral links two networks, and a referral code is shared widely: any
// network may link to the code with POST /account/set-referral. What the
// linked networks read about each other must name no network id: GET
// /account/referral-network names the referring network by its name only, and
// GET /account/points carries no linked network on the rows a referral earns.
// Through the router the API serves, against the database, with synthetic
// names, ids and addresses.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A network of the test, with its network credential.
type referralIdsTestNetwork struct {
	networkId   server.Id
	networkName string
	token       string
}

func newReferralIdsTestNetwork(t testing.TB, ctx context.Context, prefix string) *referralIdsTestNetwork {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("%s%s", prefix, strings.ReplaceAll(networkId.String(), "-", "")[:12])
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	if model.GetOrCreateNetworkReferralCode(ctx, networkId) == nil {
		t.Fatalf("no referral code for %s", networkName)
	}
	return &referralIdsTestNetwork{
		networkId:   networkId,
		networkName: networkName,
		token:       session.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign(),
	}
}

// referralIdsTestServe serves one request through the API router and requires
// a 200.
func referralIdsTestServe(t testing.TB, apiRouter *router.Router, method string, path string, token string, body any) []byte {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	r.RemoteAddr = "198.51.100.43:4000"
	r.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", method, path, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

// A network that links to another network's referral code reads the referring
// network's name, and not its id.
func TestReferralNetworkAnswersNoReferrerId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		referrer := newReferralIdsTestNetwork(t, ctx, "referrer")
		linker := newReferralIdsTestNetwork(t, ctx, "linker")

		// the referrer's code, as its share link hands it out
		referralCode := model.GetNetworkReferralCode(ctx, referrer.networkId).ReferralCode
		var set struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		answer := referralIdsTestServe(t, apiRouter, http.MethodPost, "/account/set-referral", linker.token, map[string]any{"referral_code": referralCode})
		if err := json.Unmarshal(answer, &set); err != nil || set.Error != nil {
			t.Fatalf("set-referral = %s (%v)", answer, err)
		}

		answer = referralIdsTestServe(t, apiRouter, http.MethodGet, "/account/referral-network", linker.token, nil)
		var linked struct {
			Network map[string]any `json:"network"`
		}
		if err := json.Unmarshal(answer, &linked); err != nil {
			t.Fatalf("%s: %s", err, answer)
		}
		// the account still shows who referred it
		if linked.Network == nil || linked.Network["name"] != referrer.networkName {
			t.Fatalf("referral-network = %s", answer)
		}
		if _, ok := linked.Network["id"]; ok {
			t.Fatalf("the referral network carries the referrer's id: %s", answer)
		}
		if strings.Contains(strings.ToLower(string(answer)), strings.ToLower(referrer.networkId.String())) {
			t.Fatalf("the referral network names the referrer's network id: %s", answer)
		}
	})
}

// The points a referral earns each network, read by either, name no network
// id but the reader's own.
func TestAccountPointsAnswerNoLinkedNetworkId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		parent := newReferralIdsTestNetwork(t, ctx, "pointsparent")
		child := newReferralIdsTestNetwork(t, ctx, "pointschild")

		// the rows a payout writes for a referral: the parent's share of the
		// child's payout, and the child's share of the parent's
		paymentPlanId := server.NewId()
		for _, args := range []model.ApplyAccountPointsArgs{
			{NetworkId: parent.networkId, Event: model.AccountPointEventPayoutLinkedAccount, PointValue: 500, LinkedNetworkId: &child.networkId, PaymentPlanId: &paymentPlanId},
			{NetworkId: child.networkId, Event: model.AccountPointEventPayoutLinkedAccount, PointValue: 300, LinkedNetworkId: &parent.networkId, PaymentPlanId: &paymentPlanId},
		} {
			if err := model.ApplyAccountPoints(ctx, args); err != nil {
				t.Fatal(err)
			}
		}

		for _, c := range []struct {
			reader *referralIdsTestNetwork
			other  *referralIdsTestNetwork
		}{
			{reader: parent, other: child},
			{reader: child, other: parent},
		} {
			answer := referralIdsTestServe(t, apiRouter, http.MethodGet, "/account/points", c.reader.token, nil)
			var points struct {
				NetworkPoints []map[string]any `json:"network_points"`
			}
			if err := json.Unmarshal(answer, &points); err != nil {
				t.Fatalf("%s: %s", err, answer)
			}
			// the reader still reads its referral points
			if len(points.NetworkPoints) != 1 || points.NetworkPoints[0]["event"] != string(model.AccountPointEventPayoutLinkedAccount) {
				t.Fatalf("%s: points = %s", c.reader.networkName, answer)
			}
			if _, ok := points.NetworkPoints[0]["linked_network_id"]; ok {
				t.Fatalf("%s: a referral point carries linked_network_id: %s", c.reader.networkName, answer)
			}
			if strings.Contains(strings.ToLower(string(answer)), strings.ToLower(c.other.networkId.String())) {
				t.Fatalf("%s: the points name the other network's id: %s", c.reader.networkName, answer)
			}
		}
	})
}
