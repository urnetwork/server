//go:build sidecar_pending

package api

// The compute acts an admin token makes for the owner of a network whose devices api cannot tell for its owner's
// (compute_act_command.go), through api's route set on Postgres with MG1 and MG-C1. The routes' own handlers are
// replaced by a count of their runs: TIER-19's Pro network runs them with the real `ur`.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// The owner's admin token runs each compute act once on Community, and on Pro with the log on its own devices. A network
// on a compute plan has devices that api can tell for its owner's, so it takes none this way.
func TestComputeActsByTheOwnersAdminToken(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		const domain = "compute-act-command.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		defer oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin))()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		defer model.Testing_SetNetworkStoragePlanRules(true)()
		if !server.SidecarMg1Linked() || !server.SidecarMgC1Linked() {
			tb.Fatal("the compute ledger's or the admin tokens' tables are not linked")
		}
		// a Community network, a Pro one with its log on its own devices, and one on a compute plan
		networkIds, ownerIds := []server.Id{}, []server.Id{}
		for range 3 {
			networkId, ownerId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "compute-act-"+networkId.String(), ownerId)
			networkIds, ownerIds = append(networkIds, networkId), append(ownerIds, ownerId)
		}
		communityId, localId, hostedId := networkIds[0], networkIds[1], networkIds[2]
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, proId := range []server.Id{localId, hostedId} {
				model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
					NetworkId: proId, Pro: true, StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour),
					StartBalanceByteCount: 1024, BalanceByteCount: 1024,
				})
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, 'act-plan', $4, $5, $6, $4)
			`, hostedId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe), now,
				now.Add(30*24*time.Hour), int16(sidecarmodel.ComputeTierStateActive)))
		})

		// each run of a route, and what the plan sheet says
		runsLock := sync.Mutex{}
		runs := []string{}
		refuse := false
		var failure error
		monthNanoUsd := int64(29_990_000_000)
		setComputeApiRead(t, &computeApiServeRoute, func(ctx context.Context, route *handler.ComputeApiRoute, caller *handler.ComputeApiCaller, body []byte) *handler.ComputeApiAnswer {
			runsLock.Lock()
			defer runsLock.Unlock()
			if route.Path == "/compute/tiers" {
				sheet, err := json.Marshal(&sidecar.ComputeTiers{SalesOpen: true, MayBuy: caller.MayBuy(), NetworkPlan: "community",
					Plans: []*sidecar.ComputePlan{{Plan: "pro", Tier: "pro", MonthNanoUsd: monthNanoUsd}}})
				server.Raise(err)
				return &handler.ComputeApiAnswer{Status: http.StatusOK, Body: sheet}
			}
			if caller.MemberId == nil || !caller.MayBuy() || caller.CryptoInvoice == nil {
				tb.Errorf("%s ran for %+v", route.Path, caller)
			}
			runs = append(runs, route.Path+" "+string(body))
			if failure != nil {
				return &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Body: []byte(`{"code":"internal","retry_after_ms":0}`), Err: failure}
			}
			if refuse {
				return &handler.ComputeApiAnswer{Status: http.StatusConflict, Body: []byte(`{"code":"daily_limit","retry_after_ms":0}`)}
			}
			return &handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"run":"` + server.NewId().String() + `"}`)}
		})

		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			tb.Fatal(err)
		}
		defer dpopKey.Erase()
		routes := router.NewRouter(ctx, Routes())
		mint := func(command *sidecar.AdminCommand, networkId server.Id, memberId server.Id, scope string) string {
			digest, err := sidecar.AdminCommandDigest(command.Method, command.Path, command.Body)
			if err != nil {
				tb.Fatal(err)
			}
			token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
				NetworkId: networkId, MemberId: memberId, Scopes: []string{scope}, Jkt: dpopKey.Thumbprint, Cmd: digest, Duration: time.Minute,
			})
			if err != nil {
				tb.Fatal(err)
			}
			return token
		}
		serve := func(command *sidecar.AdminCommand, token string, opening string) *httptest.ResponseRecorder {
			response := httptest.NewRecorder()
			proof, err := dpopKey.Sign(command.Method, "https://api."+domain+command.Path, token)
			if err != nil {
				tb.Error(err)
				return response
			}
			request := httptest.NewRequestWithContext(ctx, command.Method, command.Path, bytes.NewReader(command.Body))
			request.RemoteAddr = "198.51.100.46:4000"
			request.Header.Set("Authorization", "DPoP "+token)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(session.DpopHeader, proof)
			request.Header.Set(sidecar.ComputePromoOpeningHeader, opening)
			routes.ServeHTTP(response, request)
			return response
		}
		useCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM admin_token_use`).Scan(&count))
			})
			return
		}
		type act struct {
			command *sidecar.AdminCommand
			opening string
			run     string
		}
		lotId := sidecar.NewId()
		const code = "SYNTHETIC2026"
		actsOf := func(networkId server.Id) []*act {
			id := sidecar.Id(networkId)
			credits, creditsErr := sidecar.ComputeCreditsCommand(id, 35)
			tier, tierErr := sidecar.ComputeTierCommand(&sidecar.ComputeTierReview{NetworkId: id, NetworkPlan: "community", Tier: sidecar.ComputeTierPro, MonthNanoUsd: 29_990_000_000})
			invoice, invoiceErr := sidecar.ComputeInvoiceCommand(id, sidecar.ComputeInvoiceAssets()[0], 5)
			refund, refundErr := sidecar.ComputeRefundCommand(id, lotId)
			redeem, opening, redeemErr := sidecar.ComputeRedeemCommand(id, code, rand.Reader)
			accept, acceptErr := sidecar.ComputeAcceptTermsCommand(id, 3)
			for _, err := range []error{creditsErr, tierErr, invoiceErr, refundErr, redeemErr, acceptErr} {
				if err != nil {
					tb.Fatal(err)
				}
			}
			return []*act{
				{command: credits, run: `/compute/checkout {"credits":35}`},
				{command: tier, run: `/compute/checkout {"tier":2}`},
				{command: invoice, run: `/compute/credits/crypto {"asset":"` + sidecar.ComputeInvoiceAssets()[0] + `","quantity":5}`},
				{command: refund, run: `/compute/refund {"lot_id":"` + lotId.String() + `"}`},
				{command: redeem, opening: opening, run: `/compute/promo/redeem {"code":"` + code + `"}`},
				{command: accept, run: `/compute/terms {"clause":"web_search","version":3}`},
			}
		}

		// One token runs its act once: uses sent together and again later all get the first run's answer.
		for i, networkId := range []server.Id{communityId, localId} {
			for _, act := range actsOf(networkId) {
				if !session.AdminCommandRouteRegistered(act.command.Method, act.command.Path) || session.CheckAdminCommandBody(act.command.Method, act.command.Path, act.command.Body) != nil {
					tb.Errorf("no consent shows %s of %s", act.command.Path, act.command.Body)
				}
				ran, spent := len(runs), useCount()
				token := mint(act.command, networkId, ownerIds[i], oauth.UrcliScopeAll)
				answers := make([]*httptest.ResponseRecorder, 3)
				together := sync.WaitGroup{}
				for j := range answers[:2] {
					together.Go(func() { answers[j] = serve(act.command, token, act.opening) })
				}
				together.Wait()
				answers[2] = serve(act.command, token, act.opening)
				for _, answer := range answers {
					if answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), `"run"`) || answer.Body.String() != answers[0].Body.String() {
						tb.Errorf("%s of %s: %d %s", act.command.Path, act.command.Body, answer.Code, answer.Body.String())
					}
				}
				if len(runs) != ran+1 || runs[len(runs)-1] != act.run || useCount() != spent+1 {
					tb.Errorf("%s ran %v and spent %d uses", act.command.Path, runs[ran:], useCount()-spent)
				}
			}
		}

		// A refused act gives its use back, so the same consent may try again.
		ran, spent := len(runs), useCount()
		bought := actsOf(communityId)[0]
		token := mint(bought.command, communityId, ownerIds[0], oauth.UrcliScopeAll)
		refuse = true
		if answer := serve(bought.command, token, ""); answer.Code != http.StatusConflict || !strings.Contains(answer.Body.String(), "daily_limit") || useCount() != spent {
			tb.Errorf("a refused act: %d %s, %d uses", answer.Code, answer.Body.String(), useCount()-spent)
		}
		refuse = false

		// nor does one that failed, whose reason is in api's log and not in its answer
		logged := []string{}
		setComputeApiRead(t, &computeApiFailureLog, func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) })
		failure = errors.New("a synthetic ledger failure")
		if answer := serve(bought.command, token, ""); answer.Code != http.StatusInternalServerError || strings.Contains(answer.Body.String(), "ledger") ||
			useCount() != spent || len(logged) != 1 || !strings.Contains(logged[0], failure.Error()) {
			tb.Errorf("a failed act: %d %s, %d uses, logged %q", answer.Code, answer.Body.String(), useCount()-spent, logged)
		}
		failure = nil
		if answer := serve(bought.command, token, ""); answer.Code != http.StatusOK || len(runs) != ran+3 || useCount() != spent+1 {
			tb.Errorf("the act after its refusal: %d %s, %d runs", answer.Code, answer.Body.String(), len(runs)-ran)
		}

		// Nothing runs and nothing is spent for anyone but the owner, and for a network whose log api holds, whose
		// devices act themselves.
		ran, spent = len(runs), useCount()
		for _, refused := range []struct {
			name      string
			commandOf server.Id
			networkId server.Id
			memberId  server.Id
			scope     string
		}{
			{name: "another network's command", commandOf: localId, networkId: communityId, memberId: ownerIds[0], scope: oauth.UrcliScopeAll},
			{name: "a person who owns another network", commandOf: communityId, networkId: communityId, memberId: ownerIds[1], scope: oauth.UrcliScopeAll},
			{name: "a person who owns another network, on Pro", commandOf: localId, networkId: localId, memberId: ownerIds[0], scope: oauth.UrcliScopeAll},
			{name: "the auth_keys scope", commandOf: communityId, networkId: communityId, memberId: ownerIds[0], scope: oauth.UrcliScopeAuthKeys},
			{name: "a network on a compute plan", commandOf: hostedId, networkId: hostedId, memberId: ownerIds[2], scope: oauth.UrcliScopeAll},
		} {
			for _, act := range actsOf(refused.commandOf) {
				if answer := serve(act.command, mint(act.command, refused.networkId, refused.memberId, refused.scope), act.opening); answer.Code != http.StatusForbidden ||
					!strings.Contains(answer.Body.String(), "credential_refused") {
					tb.Errorf("%s ran %s: %d %s", refused.name, act.command.Path, answer.Code, answer.Body.String())
				}
			}
		}
		// Nor for a code the command does not commit to, a body its consent would not have shown, and a tier whose price
		// has changed since its person confirmed it.
		acts := actsOf(communityId)
		redeem := acts[4].command
		for _, opening := range []string{"", code, actsOf(communityId)[4].opening} {
			if answer := serve(redeem, mint(redeem, communityId, ownerIds[0], oauth.UrcliScopeAll), opening); answer.Code != http.StatusBadRequest {
				tb.Errorf("a code its command does not name: %d %s", answer.Code, answer.Body.String())
			}
		}
		unshown := &sidecar.AdminCommand{Method: http.MethodPost, Path: "/compute/promo/redeem", Body: []byte(`{"code":"` + code + `","network":"` + communityId.String() + `"}`)}
		if answer := serve(unshown, mint(unshown, communityId, ownerIds[0], oauth.UrcliScopeAll), ""); answer.Code != http.StatusBadRequest ||
			session.CheckAdminCommandBody(unshown.Method, unshown.Path, unshown.Body) == nil {
			tb.Errorf("a command that shows its code: %d %s", answer.Code, answer.Body.String())
		}
		monthNanoUsd += 1
		tier := acts[1].command
		if answer := serve(tier, mint(tier, communityId, ownerIds[0], oauth.UrcliScopeAll), ""); answer.Code != http.StatusConflict || !strings.Contains(answer.Body.String(), "plan_changed") {
			tb.Errorf("a tier at another price: %d %s", answer.Code, answer.Body.String())
		}
		if len(runs) != ran || useCount() != spent {
			tb.Errorf("the refused acts ran %v and spent %d uses", runs[ran:], useCount()-spent)
		}
	})
}
