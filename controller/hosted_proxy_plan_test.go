package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The auth-client refusal of a hosted proxy that needs Pro (model
// hosted_proxy_plan.go).
func hostedProxyTestResult() *model.AuthNetworkClientResult {
	return &model.AuthNetworkClientResult{
		Error: &model.AuthNetworkClientError{
			UpgradeRequired: true,
			Reason:          model.ReasonProxyProRequired,
			Message:         model.HostedProxyProRequiredMessage,
		},
	}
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
// would lose the proxy that Pro turns back on. A caller that asks is
// quoted a Pro month, which lifts the refusal.
func TestHostedProxyThatNeedsProIsNo402ToAnExtension(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "x402.example")
	x402ErrorTextConfig(t, "https://facilitator.x402.example")
	for _, caller := range x402UnaskedCallers() {
		w := httptest.NewRecorder()
		if WriteX402UpgradeRequired(w, newX402RefusalRequest(caller.header), hostedProxyTestResult()) || w.Body.Len() != 0 {
			t.Errorf("%s was answered %d with x402 terms: %s", caller.name, w.Code, w.Body.String())
		}
	}

	w := httptest.NewRecorder()
	asks := newX402RefusalRequest(map[string]string{x402QuoteRequestHeader: "1"})
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, asks, hostedProxyTestResult()), true)
	connect.AssertEqual(t, w.Code, http.StatusPaymentRequired)
	var paymentRequired X402PaymentRequired
	if err := json.Unmarshal(w.Body.Bytes(), &paymentRequired); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, strings.HasPrefix(paymentRequired.Error, model.HostedProxyProRequiredMessage), true)
	connect.AssertEqual(t, paymentRequired.Accepts[0].MaxAmountRequired, "5000000")
	connect.AssertEqual(t, paymentRequired.Reason, "proxy_pro_required")

	// a cap's terms carry no reason, as before
	w = httptest.NewRecorder()
	connect.AssertEqual(t, WriteX402UpgradeRequired(w, asks, x402FreeProxyCapRefusal()), true)
	connect.AssertEqual(t, strings.Contains(w.Body.String(), `"reason"`), false)
}

// The inline payment on /network/auth-client is never paid and then refused. It
// buys the Pro month and nothing else, so a network refused a hosted proxy for
// want of Pro pays once and its proxy is created. That is why this path settles
// before the plan is checked, while the mcp fetch tool, whose payments buy data,
// checks the plan first.
func TestX402InlineProMonthBuysTheHostedProxyThatNeededIt(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		t := tb
		facilitator := newX402OrderTestFacilitator(t)
		x402AgentTestDbConfig(t, facilitator.url)
		facilitator.settled("0x" + strings.Repeat("a7", 32))
		defer model.Testing_SetCommunityHostedProxiesLaunchTime(server.NowUtc().Add(-31 * 24 * time.Hour))()

		terms, err := X402TermsFor(x402AuthClientResource, X402SkuProMonth, "")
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
			t.Fatalf("the network paid for Pro and was refused: %+v", created.Error)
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
		{"in the grace", model.HostedProxies{State: model.HostedProxiesGrace, EndTime: graceEnd}, "Feb 19, 2027"},
		{"after the grace", model.HostedProxies{State: model.HostedProxiesProRequired}, "part of Pro"},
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
// filled.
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
