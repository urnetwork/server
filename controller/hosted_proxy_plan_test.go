package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/session"
)

// The auth-client refusal of a hosted proxy that needs Pro (model
// hosted_proxy_plan.go).
func hostedProxyTestResult() *model.AuthNetworkClientResult {
	return &model.AuthNetworkClientResult{Error: model.Testing_HostedProxyProRequiredRefusal()}
}

// A hosted proxy that needs Pro never starts an automatic gamma purchase: the
// plan changed, and Pro is then its person's own choice. A free account at one
// of its limits is upgraded as before.
func TestHostedProxyThatNeedsProIsNoGammaSeatDemand(t *testing.T) {
	connect.AssertEqual(t, gammaSeatDemandRefusal(hostedProxyTestResult().Error), false)
	connect.AssertEqual(t, gammaSeatDemandRefusal(x402FreeProxyCapRefusal().Error), true)
	connect.AssertEqual(t, gammaSeatDemandRefusal(&model.AuthNetworkClientError{ClientLimitExceeded: true}), false)
	connect.AssertEqual(t, gammaSeatDemandRefusal(nil), false)
}

// No caller that did not ask for payment terms is answered 402 for a hosted
// proxy that needs Pro, the published browser extensions among them. They read a
// 402 as a full plan and remove their hosted proxy on the server to free its
// slot (their api client sets client_limit_exceeded for any 402), so the person
// would lose the proxy that Pro turns back on. A caller that asks is an agent: it
// is quoted a Team month, which lifts the refusal, and where x402 sells none it is
// quoted nothing and told that a person can add a plan. It is never offered Pro.
func TestHostedProxyThatNeedsProIsNo402ToAnExtension(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "x402.example")
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	for _, caller := range x402UnaskedCallers() {
		w := httptest.NewRecorder()
		if WriteX402UpgradeRequired(w, newX402RefusalRequest(caller.header), hostedProxyTestResult()) || w.Body.Len() != 0 {
			t.Errorf("%s was answered %d with x402 terms: %s", caller.name, w.Code, w.Body.String())
		}
	}

	// no Team month on sale: no terms, and the JSON refusal an agent is worded
	t.Cleanup(model.Testing_SetTeamX402Prices(&model.TeamX402Prices{}))
	asks := newX402RefusalRequest(map[string]string{x402QuoteRequestHeader: "1"})
	worded := func() *model.AuthNetworkClientError {
		result := hostedProxyTestResult()
		AnswerAgentRefusal(asks.Header, nil, result)
		requireNoProOffer(t, "the refusal", result.Error.Message)
		connect.AssertEqual(t, strings.HasPrefix(result.Error.Message, model.HostedProxyAgentMessage), true)
		connect.AssertEqual(t, strings.Contains(result.Error.Message, "A person can add a plan at https://ur.io."), true)
		connect.AssertEqual(t, result.Error.Reason, "proxy_pro_required")
		connect.AssertEqual(t, result.Error.ClientLimitExceeded, false)
		return result.Error
	}
	w := httptest.NewRecorder()
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, asks, hostedProxyTestResult()), false)
	connect.AssertEqual(t, w.Body.Len(), 0)
	connect.AssertEqual(t, strings.Contains(worded().Message, "Team month"), false)
	// a person's client is told as it was
	person := hostedProxyTestResult()
	AnswerAgentRefusal(http.Header{}, nil, person)
	connect.AssertEqual(t, person.Error.Message, model.HostedProxyProRequiredMessage)

	x402AgentTestTeamPrices(t)
	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, model.TeamX402SkuMonth))
	w = httptest.NewRecorder()
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, asks, hostedProxyTestResult()), true)
	requireNoProOffer(t, "the 402", x402OfferText(t, w))
	var paymentRequired X402PaymentRequired
	if err := json.Unmarshal(w.Body.Bytes(), &paymentRequired); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, strings.HasPrefix(paymentRequired.Error, model.HostedProxyAgentMessage+"\n"), true)
	connect.AssertEqual(t, paymentRequired.Accepts[0].MaxAmountRequired, "10000000")
	connect.AssertEqual(t, paymentRequired.Reason, "proxy_pro_required")
	// on a line of its own, so the address the message ends with stays whole
	connect.AssertEqual(t, worded().Message, model.HostedProxyAgentMessage+
		"\nAn agent can buy a Team month over x402, which includes this: POST /x402/purchase, sku_id "+model.TeamX402SkuMonth+".")

	// a cap is quoted the Team month too, and its terms carry no reason
	w = httptest.NewRecorder()
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, asks, x402FreeProxyCapRefusal()), true)
	paymentRequired = X402PaymentRequired{}
	if err := json.Unmarshal(w.Body.Bytes(), &paymentRequired); err != nil {
		t.Fatal(err)
	}
	requireNoProOffer(t, "the cap's 402", x402OfferText(t, w))
	connect.AssertEqual(t, paymentRequired.Accepts[0].MaxAmountRequired, "10000000")
	connect.AssertEqual(t, paymentRequired.Reason, "")
}

// The inline payment on /network/auth-client is never paid and then refused. It
// buys the Team month, or the Pro month an earlier version quoted, and nothing
// else, so a network refused a hosted proxy for want of Pro pays once, for
// either, and its proxy is created.
// That is why this path settles before the plan is checked, while the mcp fetch
// tool, whose payments buy data, checks the plan first.
func TestX402InlineTeamOrProMonthBuysTheHostedProxyThatNeededIt(t *testing.T) {
	installSyntheticPro(t)
	for _, skuId := range []string{model.TeamX402SkuMonth, X402SkuProMonth} {
		x402InlineMonthTestBuysAHostedProxy(t, skuId)
	}
}

func x402InlineMonthTestBuysAHostedProxy(t *testing.T, skuId string) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		t := tb
		facilitator := newX402OrderTestFacilitator(t)
		x402AgentTestDbConfig(t, facilitator.url)
		facilitator.settled("0x" + strings.Repeat("a7", 32))
		defer model.Testing_SetCommunityHostedProxiesLaunchTime(server.NowUtc().Add(-31 * 24 * time.Hour))()

		// the Pro month's terms as an earlier version quoted them
		terms, err := x402TermsForSku(X402(), x402AuthClientResource, x402PaymentSkuById(skuId, server.NowUtc()), "")
		connect.AssertEqual(t, err, nil)
		payment, _ := x402CdpTestEvmPayment(t, "base", x402CdpTestPayToBase, terms.V1.Accepts[0].MaxAmountRequired)
		request := newX402V2RouteRequest(t, "/network/auth-client", `{}`, map[string]string{X402V1PaymentHeader: payment})
		clientSession, err := session.NewClientSessionFromRequest(request)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, clientSession.Auth(request), nil)
		create := func() *model.AuthNetworkClientResult {
			result, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{
				Description: "proxy",
				DeviceSpec:  "proxy",
				ProxyConfig: &model.ProxyConfig{
					InitialDeviceState: &model.ExtendedProxyDeviceState{
						ProxyDeviceState: model.ProxyDeviceState{
							Location: &sdk.ConnectLocation{
								ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
							},
						},
					},
				},
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}

		refused := create()
		connect.AssertEqual(t, refused.Error != nil && refused.Error.Reason == model.ReasonProxyProRequired, true)

		w := httptest.NewRecorder()
		if !X402SettleInlineUpgrade(w, request) {
			t.Fatalf("the payment was refused: %d %s", w.Code, w.Body.String())
		}
		connect.AssertEqual(t, facilitator.settleCalls.Load(), int64(1))
		connect.AssertEqual(t, model.IsProFresh(clientSession.Ctx, &clientSession.ByJwt.NetworkId), true)
		created := create()
		if created.Error != nil {
			t.Fatalf("the network paid for %s and was refused: %+v", skuId, created.Error)
		}
		connect.AssertEqual(t, created.ProxyConfigResult != nil, true)
	})
}

// What the trial's end says of the reader's hosted proxies is true whenever it
// is sent: before the launch they keep working, in the 30 days they work until a
// date, and after them they need Pro. The first line was sent in every case.
func TestTrialEndedMailSaysWhatHostedProxiesDo(t *testing.T) {
	trialEnd := time.Date(2027, 1, 25, 15, 0, 0, 0, time.UTC)
	graceEnd := time.Date(2027, 2, 19, 17, 0, 0, 0, time.UTC)
	keepWorking := "Hosted proxies you already have keep working."
	for _, c := range []struct {
		name          string
		hostedProxies model.HostedProxies
		says          string
	}{
		{"before the launch", model.HostedProxies{}, keepWorking},
		{"in the grace", model.HostedProxies{State: model.HostedProxiesGrace, EndTime: graceEnd}, "The hosted proxies you have work until Feb 19, 2027. Keep them with UR Pro."},
		{"after the grace", model.HostedProxies{State: model.HostedProxiesProRequired}, "Hosted proxies come with UR Pro. Get UR Pro to keep using them."},
	} {
		// the template as the outbox stores it
		stored, err := json.Marshal(&TrialEndedTemplate{
			Lang: "en", Store: model.OnboardingStoreStripe, TrialEndTime: trialEnd, DailyDataGb: "30 GiB",
			HostedProxies: c.hostedProxies.State, HostedProxiesEndTime: c.hostedProxies.EndTime,
		})
		if err != nil {
			t.Fatal(err)
		}
		template := &TrialEndedTemplate{}
		if err := json.Unmarshal(stored, template); err != nil {
			t.Fatal(err)
		}
		_, html, text, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatalf("%s: %s", c.name, err)
		}
		for part, body := range map[string]string{"html": html, "text": strings.Join(strings.Fields(text), " ")} {
			if !strings.Contains(body, c.says) {
				t.Errorf("%s: the %s lacks %q", c.name, part, c.says)
			}
			if c.says != keepWorking && strings.Contains(body, keepWorking) {
				t.Errorf("%s: the %s says that proxies keep working", c.name, part)
			}
		}
	}
}

// Each of the three lines is there in every language of the mail, with its date
// filled. The two since the launch offer UR Pro by its name.
func TestTrialEndedMailProxiesLineInEveryLanguage(t *testing.T) {
	placeholder := regexp.MustCompile(`\{[a-z_]+\}`)
	graceEnd := time.Date(2027, 2, 19, 17, 0, 0, 0, time.UTC)
	for _, locale := range trialMailLocales {
		lines := map[string]string{}
		for _, state := range []string{"", model.HostedProxiesGrace, model.HostedProxiesProRequired} {
			template := &TrialEndedTemplate{Lang: locale, HostedProxies: state, HostedProxiesEndTime: graceEnd}
			line := template.ProxiesLine()
			if line == "" || placeholder.MatchString(line) {
				t.Errorf("%s %q: the line is %q", locale, state, line)
			}
			if other, found := lines[line]; found {
				t.Errorf("%s: %q and %q say the same", locale, state, other)
			}
			lines[line] = state
		}
		for line, state := range lines {
			if offers := strings.Contains(line, "UR Pro"); offers != (state != "") {
				t.Errorf("%s %q: the line names UR Pro = %t: %q", locale, state, offers, line)
			}
		}
		if locale == "en" {
			continue
		}
		for _, state := range []string{model.HostedProxiesGrace, model.HostedProxiesProRequired} {
			local := (&TrialEndedTemplate{Lang: locale, HostedProxies: state, HostedProxiesEndTime: graceEnd}).ProxiesLine()
			english := (&TrialEndedTemplate{Lang: "en", HostedProxies: state, HostedProxiesEndTime: graceEnd}).ProxiesLine()
			if local == english {
				t.Errorf("%s: the %s line is English", locale, state)
			}
		}
	}
}

// Before an agent pays for a data pack or compute credit with no account, the
// quote says that it brings no hosted proxy and that a Team month does, once that
// is so: an agent that paid used to learn it from the refusal of its first page.
// The catalog, the discovery list and the paid sign-up say the same, and so does
// what the buyer is told after. The Team month carries no such note, and until
// the launch nothing does.
func TestX402DataPackSaysBeforeItIsPaidThatItAddsNoHostedProxy(t *testing.T) {
	x402CdpTestPrices(t)
	x402AgentTestTeamPrices(t)
	t.Setenv("WARP_DOMAIN", "x402.example")
	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, X402SkuData1Tib, model.TeamX402SkuMonth, X402SkuComputeCreditConfigKey))
	t.Cleanup(func() { SetX402Config(nil) })
	// a network that isn't made yet can spend credit, else it is quoted none
	testComputeSpendableOnce.Do(func() {
		sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
	})
	newNetworkId := server.Id(sidecarcontroller.ComputeSalesNewNetworkId)
	testComputeSpendableSale.open(newNetworkId)
	t.Cleanup(func() { testComputeSpendableSale.close(newNetworkId) })

	note := "It adds no hosted proxy, and the MCP fetch tool needs one: both come with a Team month (sku_id team_1month)."
	quote := func(skuId string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, x402AgentRoutePrefix+skuId, nil)
		r.RemoteAddr = "192.0.2.61:4500"
		clientSession, ok := x402PurchaseSession(w, r)
		connect.AssertEqual(t, ok, true)
		x402UnauthenticatedPurchase(w, r, clientSession, &X402PurchaseArgs{SkuId: skuId}, x402AgentRoutePrefix+skuId)
		connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
		return w.Body.String()
	}
	signupSession := session.NewLocalClientSession(t.Context(), "192.0.2.61:4500", nil)
	defer signupSession.Cancel()
	signup := func(skuId string) string {
		_, err := prepareAgentPaidSignup(&model.NetworkCreateArgs{
			Agent:        true,
			AgentPayment: &model.NetworkCreateAgentPayment{SkuId: skuId},
		}, signupSession)
		refusal := &agentSignupRefusal{}
		connect.AssertEqual(t, errors.As(err, &refusal), true)
		return refusal.body.Error
	}
	get := func(handler http.HandlerFunc) string {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
		connect.AssertEqual(t, w.Code, http.StatusOK)
		return w.Body.String()
	}

	for _, c := range []struct {
		name            string
		launchTime      time.Time
		newNetworksTime time.Time
		launched        bool
	}{
		{"launch absent", time.Time{}, time.Time{}, false},
		{"launch ahead", server.NowUtc().Add(time.Hour), time.Time{}, false},
		{"launched", server.NowUtc().Add(-time.Hour), time.Time{}, true},
		// the network such a purchase makes is a new one
		{"new networks ahead", time.Time{}, server.NowUtc().Add(time.Hour), false},
		{"new networks need Pro", time.Time{}, server.NowUtc().Add(-time.Hour), true},
	} {
		func() {
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(c.launchTime)()
			defer model.Testing_SetCommunityHostedProxiesNewNetworksTime(c.newNetworksTime)()
			for skuId, noted := range map[string]bool{
				X402SkuData1Tib:        c.launched,
				"compute_credit_5":     c.launched,
				model.TeamX402SkuMonth: false,
			} {
				for place, text := range map[string]string{
					"the quote":   quote(skuId),
					"the sign-up": signup(skuId),
					"the answer":  x402AgentNextStep(X402SkuById(skuId)),
				} {
					if says := strings.Contains(text, note); says != noted {
						t.Errorf("%s: %s of %s says so %t, want %t: %s", c.name, place, skuId, says, noted, text)
					}
				}
			}

			catalog := &X402SkusResult{}
			connect.AssertEqual(t, json.Unmarshal([]byte(get(X402SkusHandler)), catalog), nil)
			for _, sku := range catalog.Skus {
				noted := c.launched && (sku.Kind == X402SkuKindData || sku.Kind == X402SkuKindComputeCredit)
				if (sku.Note == note) != noted || (!noted && sku.Note != "") {
					t.Errorf("%s: the catalog's note of %s is %q", c.name, sku.SkuId, sku.Note)
				}
			}
			connect.AssertEqual(t, strings.Contains(get(X402WellKnownHandler), "come with a Team month"), c.launched)
		}()
	}

	// no Team month on sale: a person adds a plan
	defer model.Testing_SetCommunityHostedProxiesLaunchTime(server.NowUtc().Add(-time.Hour))()
	SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, X402SkuData1Tib))
	withoutTeam := x402HostedProxyNote(X402SkuById(X402SkuData1Tib), server.NowUtc())
	connect.AssertEqual(t, strings.HasSuffix(withoutTeam, "both need a plan, which a person can add at https://ur.io."), true)
	requireNoProOffer(t, "the note", withoutTeam)
}

// The facts of an onboarding email say whether the browser extension needs a
// plan the network does not have.
func TestOnboardingFactsSayWhetherTheExtensionNeedsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "extensionneedspro", userId)
		nextSendTime := now.Add(time.Hour)
		outcomes, priceTier := model.MailOutcomesForCountry("JP")
		model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
			NetworkId: networkId, CreatedAt: now.Add(-day), Email: true, Outcomes: outcomes, PriceTier: priceTier,
			NextStep: onboarding.StepE2, NextSendAt: &nextSendTime,
		})
		needsPro := func(launchTime time.Time) bool {
			defer model.Testing_SetCommunityHostedProxiesLaunchTime(launchTime)()
			facts, _ := loadOnboardingFacts(ctx, model.GetNetworkOnboarding(ctx, networkId), now)
			return facts.ExtensionNeedsPro
		}
		connect.AssertEqual(t, needsPro(time.Time{}), false)
		connect.AssertEqual(t, needsPro(now.Add(time.Hour)), false)
		// in the 30 days and after them
		connect.AssertEqual(t, needsPro(now.Add(-time.Hour)), true)
		connect.AssertEqual(t, needsPro(now.Add(-31*day)), true)
		server.Raise(model.SetNetworkTopLevelClientLimit(ctx, networkId, 100))
		defer model.Testing_ClearNetworkClientLimitCache()
		connect.AssertEqual(t, needsPro(now.Add(-31*day)), false)
	})
}

// A network that buys a data pack signed in is told that it brings no hosted
// proxy once the network's own need Pro, and an older one that keeps its hosted
// proxies is not told so before the launch.
func TestX402NetworkQuoteFollowsTheNetworksOwnHostedProxies(t *testing.T) {
	x402CdpTestPrices(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		SetX402Config(x402AgentTestConfig(t, X402SkuProMonth, X402SkuData1Tib))
		t.Cleanup(func() { SetX402Config(nil) })
		ctx := context.Background()
		now := server.NowUtc()
		newNetworksTime := now.Add(-time.Hour)
		network := func(name string, createTime time.Time) server.Id {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, createTime))
				// its address is as old: a sign-up writes both at once
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET create_time = $2 WHERE user_id = $1`, userId, createTime))
			})
			return networkId
		}
		olderNetworkId := network("quoteoldernetwork", newNetworksTime.Add(-time.Hour))
		newNetworkId := network("quotenewnetwork", newNetworksTime.Add(time.Minute))
		check := func(name string, networkId server.Id, want bool) {
			t.Helper()
			text := x402NetworkQuoteText(ctx, networkId, X402SkuData1Tib, now)
			if says := strings.Contains(text, "It adds no hosted proxy"); says != want || !strings.HasPrefix(text, "payment required for "+X402SkuData1Tib) {
				t.Errorf("%s: the quote says so %t, want %t: %s", name, says, want, text)
			}
		}

		check("neither time, older", olderNetworkId, false)
		check("neither time, new", newNetworkId, false)
		defer model.Testing_SetCommunityHostedProxiesNewNetworksTime(newNetworksTime)()
		check("new networks need Pro, older", olderNetworkId, false)
		check("new networks need Pro, new", newNetworkId, true)
		defer model.Testing_SetCommunityHostedProxiesLaunchTime(now.Add(-time.Minute))()
		check("launched, older", olderNetworkId, true)
		check("launched, new", newNetworkId, true)
	})
}
