package controller

// An error from Stripe says nothing of a card, whichever way it came and
// wherever it is printed (subscription_stripe_error_text.go). A synthetic Stripe
// answers refusals with every object the real one puts beside them; no request
// leaves the machine and no card of anyone is used.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
)

// A payment method as Stripe answers it beside a refusal.
const stripeErrorTextTestPaymentMethod = `{
	"id": "pm_1SyntheticMethod000000001",
	"object": "payment_method",
	"type": "card",
	"billing_details": {"name": "Synthetic Cardholder", "email": "cardholder@example.com"},
	"card": {"brand": "visa", "country": "US", "exp_month": 11, "exp_year": 2037, "fingerprint": "SyntheticPrint01", "funding": "credit", "last4": "7391"}
}`

// What a declined card answers: the code, the decline code, and the card three
// times.
const stripeErrorTextTestDeclined = `{"error": {
	"type": "card_error",
	"code": "card_declined",
	"decline_code": "do_not_honor",
	"charge": "ch_synthetic",
	"message": "Your card ending in 7391 was declined.",
	"payment_method": ` + stripeErrorTextTestPaymentMethod + `,
	"payment_intent": {"id": "pi_synthetic", "object": "payment_intent", "status": "requires_payment_method", "client_secret": "pi_synthetic_secret_synthetic",
		"last_payment_error": {"type": "card_error", "code": "card_declined", "payment_method": ` + stripeErrorTextTestPaymentMethod + `}},
	"setup_intent": {"id": "seti_synthetic", "object": "setup_intent", "status": "requires_payment_method", "client_secret": "seti_synthetic_secret_synthetic",
		"last_setup_error": {"type": "card_error", "code": "card_declined", "payment_method": ` + stripeErrorTextTestPaymentMethod + `}}
}}`

// A refused request that is not about the card, with a payment that is.
const stripeErrorTextTestRefused = `{"error": {
	"type": "invalid_request_error",
	"code": "payment_intent_unexpected_state",
	"param": "intent",
	"message": "The payment method pm_1SyntheticMethod000000001 can not be used in this state.",
	"payment_intent": {"id": "pi_synthetic", "object": "payment_intent", "status": "canceled", "client_secret": "pi_synthetic_secret_synthetic",
		"payment_method": ` + stripeErrorTextTestPaymentMethod + `,
		"last_payment_error": {"type": "card_error", "code": "card_declined", "payment_method": ` + stripeErrorTextTestPaymentMethod + `}}
}}`

const stripeErrorTextTestRequestId = "req_synthetic01"

// Everything of the synthetic card and its owner.
var stripeErrorTextTestCard = []string{
	"SyntheticPrint01", "7391", "2037", "exp_month", "Synthetic Cardholder", "cardholder@example.com",
	"SyntheticMethod", "visa", "_secret_",
}

func requireNothingOfTheTestCard(t testing.TB, name string, text string) {
	t.Helper()
	for _, detail := range stripeErrorTextTestCard {
		if strings.Contains(text, detail) {
			t.Errorf("%s says %q of the card: %s", name, detail, text)
		}
	}
}

// installStripeErrorTextTestApi is a synthetic Stripe that answers every request
// with status and body. The backend is one stripe-go makes itself, with the
// logger the process gives it.
func installStripeErrorTextTestApi(t testing.TB, status int, body string) {
	t.Helper()
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", stripeErrorTextTestRequestId)
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	previousToken, previousBackend := stripeApiToken, stripe.GetBackend(stripe.APIBackend)
	stripeApiToken = func() string { return "sk_test_synthetic" }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(testServer.URL),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	t.Cleanup(func() {
		stripeApiToken = previousToken
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		testServer.Close()
	})
}

// captureStripeErrorTextTestLog is everything the process logs while f runs:
// glog's lines and stripe-go's own.
func captureStripeErrorTextTestLog(t testing.TB, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	connect.AssertEqual(t, err, nil)
	defer file.Close()
	toStderr := flag.Lookup("logtostderr")
	previousToStderr := toStderr.Value.String()
	connect.AssertEqual(t, toStderr.Value.Set("true"), nil)
	previousStderr := os.Stderr
	os.Stderr = file
	func() {
		defer func() {
			glog.Flush()
			os.Stderr = previousStderr
			toStderr.Value.Set(previousToStderr)
		}()
		f()
	}()
	contents, err := os.ReadFile(file.Name())
	connect.AssertEqual(t, err, nil)
	return stripeErrorTextTestLogHeader.ReplaceAllString(string(contents), "")
}

// What the logger puts before a line's text. Its time and its numbers can have
// the card's digits by chance.
var stripeErrorTextTestLogHeader = regexp.MustCompile(`(?m)^[IWEF]\d{4} \d\d:\d\d:\d\d\.\d+ +\d+ [^\s\]]+:\d+\] `)

// Each kind of call the server makes with a card, refused for the card and for
// the request: neither the error, as every log line of the server prints it, nor
// what stripe-go logs itself says anything of the card. The status, the codes and
// the request id stay, in the text and for the code that decides by them.
func TestAStripeErrorSaysNothingOfTheCard(t *testing.T) {
	calls := map[string]func() error{
		"subscription update": func() error {
			_, err := stripeClient().Subscriptions.Update("sub_synthetic", &stripe.SubscriptionParams{})
			return err
		},
		"payment intent": func() error {
			_, err := stripeClient().PaymentIntents.New(&stripe.PaymentIntentParams{})
			return err
		},
		"payment intent cancel": func() error {
			_, err := stripeClient().PaymentIntents.Cancel("pi_synthetic", nil)
			return err
		},
		"card detach": func() error {
			_, err := stripeClient().PaymentMethods.Detach("pm_1SyntheticMethod000000001", nil)
			return err
		},
		"plan change": func() error {
			change := &stripePlanChange{sub: &stripeCustomerSubscription{Id: "sub_synthetic"}, itemId: "si_synthetic", yearlyPriceId: "price_synthetic"}
			_, err := change.charge(context.Background(), time.Unix(1_800_000_000, 0), "synthetic")
			return err
		},
		"list": func() error {
			return stripeClient().Subscriptions.List(&stripe.SubscriptionListParams{}).Err()
		},
	}
	for _, refusal := range []struct {
		status      int
		body        string
		code        stripe.ErrorCode
		declineCode stripe.DeclineCode
	}{
		{status: http.StatusPaymentRequired, body: stripeErrorTextTestDeclined, code: stripe.ErrorCodeCardDeclined, declineCode: stripe.DeclineCodeDoNotHonor},
		{status: http.StatusBadRequest, body: stripeErrorTextTestRefused, code: stripe.ErrorCodePaymentIntentUnexpectedState},
	} {
		installStripeErrorTextTestApi(t, refusal.status, refusal.body)
		for name, call := range calls {
			var err error
			log := captureStripeErrorTextTestLog(t, func() {
				err = call()
				// the forms the server's log lines print an error in
				glog.Errorf("[stripe]synthetic: %s\n", err)
				glog.Warningf("[stripe]synthetic: %v\n", fmt.Errorf("wrapped: %w", err))
				glog.Infof("[stripe]synthetic: %+v\n", err)
			})
			requireNothingOfTheTestCard(t, name, log)
			for _, want := range []string{string(refusal.code), string(refusal.declineCode), stripeErrorTextTestRequestId, strconv.Itoa(refusal.status)} {
				if !strings.Contains(log, want) {
					t.Errorf("%s: the log lacks %q: %s", name, want, log)
				}
			}
			var stripeErr *stripe.Error
			if !errors.As(err, &stripeErr) || stripeErr.Code != refusal.code || stripeErr.DeclineCode != refusal.declineCode ||
				stripeErr.HTTPStatusCode != refusal.status || stripeErrorStatus(err) != refusal.status {
				t.Errorf("%s: the error is %v", name, err)
			}
		}
	}
}

// An answer that cannot be read: stripe-go puts a sample of it in the error, and
// logs it.
func TestAnUnreadableStripeAnswerSaysNothingOfTheCard(t *testing.T) {
	installStripeErrorTextTestApi(t, http.StatusOK, `{"created": "not a time", "card": {"last4": "7391", "exp_year": 2037, "fingerprint": "SyntheticPrint01"}}`)
	var err error
	log := captureStripeErrorTextTestLog(t, func() {
		_, err = stripeClient().PaymentMethods.Get("pm_1SyntheticMethod000000001", nil)
		glog.Errorf("[stripe]synthetic: %s\n", err)
	})
	if err == nil {
		t.Fatal("the answer was read")
	}
	requireNothingOfTheTestCard(t, "the unreadable answer", log)
	if !strings.Contains(err.Error(), "Couldn't deserialize JSON") {
		t.Fatalf("the error does not say what failed: %s", err)
	}
}

// A backend that fails every call with one error.
type stripeErrorTextTestBackend struct {
	err error
}

func (self *stripeErrorTextTestBackend) Call(method, path, key string, params stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	return self.err
}

func (self *stripeErrorTextTestBackend) CallStreaming(method, path, key string, params stripe.ParamsContainer, v stripe.StreamingLastResponseSetter) error {
	return self.err
}

func (self *stripeErrorTextTestBackend) CallRaw(method, path, key string, body []byte, params *stripe.Params, v stripe.LastResponseSetter) error {
	return self.err
}

func (self *stripeErrorTextTestBackend) CallMultipart(method, path, key, boundary string, body *bytes.Buffer, params *stripe.Params, v stripe.LastResponseSetter) error {
	return self.err
}

func (self *stripeErrorTextTestBackend) SetMaxNetworkRetries(maxNetworkRetries int64) {}

// stripe-go calls Stripe in four ways, and each answers with a quiet error. What
// no refusal caused keeps its cause.
func TestEveryWayToStripeAnswersQuietErrors(t *testing.T) {
	card := &stripe.PaymentMethod{ID: "pm_1SyntheticMethod000000001", Card: &stripe.PaymentMethodCard{Fingerprint: "SyntheticPrint01", Last4: "7391", ExpYear: 2037}}
	ways := func(err error) map[string]error {
		quiet := &stripeQuietBackend{backend: &stripeErrorTextTestBackend{err: err}}
		return map[string]error{
			"Call":          quiet.Call("GET", "/", "", nil, nil),
			"CallStreaming": quiet.CallStreaming("GET", "/", "", nil, nil),
			"CallRaw":       quiet.CallRaw("GET", "/", "", nil, nil, nil),
			"CallMultipart": quiet.CallMultipart("GET", "/", "", "", nil, nil, nil),
		}
	}
	for name, err := range ways(&stripe.Error{Type: stripe.ErrorTypeCard, Code: stripe.ErrorCodeExpiredCard, HTTPStatusCode: http.StatusPaymentRequired, PaymentMethod: card}) {
		requireNothingOfTheTestCard(t, name, fmt.Sprint(err))
		if stripeErrorStatus(err) != http.StatusPaymentRequired || !strings.Contains(fmt.Sprint(err), "expired_card") {
			t.Errorf("%s answered %v", name, err)
		}
	}
	lost := fmt.Errorf("Get \"https://stripe.example/v1/payment_methods/%s\": %w", card.ID, context.DeadlineExceeded)
	for name, err := range ways(lost) {
		requireNothingOfTheTestCard(t, name, fmt.Sprint(err))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s lost the cause of %v", name, err)
		}
	}
	for name, err := range ways(nil) {
		if err != nil {
			t.Errorf("%s made an error of none", name)
		}
	}
	// a code is no id
	connect.AssertEqual(t, stripeQuietText("card_declined card_decline_rate_limit_exceeded src_a"), "card_declined card_decline_rate_limit_exceeded src_a")
}

// The functions that write to Stripe without stripe-go: their errors hold
// Stripe's whole answer (server.HttpStatusError), so none of them may charge a
// card. A new one that does goes through stripeClient().
var stripeErrorTextRawWrites = []string{
	// a crypto payment's record
	"x402CreateStripeCryptoPaymentIntent",
	// moves the next charge
	"stripeMoveNextCharge",
	"stripeSetCancelAtPeriodEnd",
	"stripeCancelSubscriptionNow",
	"stripeCancelDeletionSubscriptions",
	// ends a Pro subscription that a Team replaces, and credits its unused time
	"stripeCreditTeamProSubscription",
}

// No service file makes a stripe-go client that answers with Stripe's own errors,
// and none writes to Stripe past the clients except where no card is charged.
func TestNoServiceFileHasALoudStripeClient(t *testing.T) {
	fileSet := token.NewFileSet()
	clients, writes := []string{}, []string{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "third_party" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") && name != ".." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(source, []byte("stripe")) {
			return nil
		}
		file, err := parser.ParseFile(fileSet, path, source, 0)
		if err != nil {
			return err
		}
		clientName := ""
		for _, spec := range file.Imports {
			if importPath, _ := strconv.Unquote(spec.Path.Value); strings.HasPrefix(importPath, "github.com/stripe/stripe-go/") && strings.HasSuffix(importPath, "/client") {
				clientName = "client"
				if spec.Name != nil {
					clientName = spec.Name.Name
				}
			}
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok {
				continue
			}
			toStripe, write := false, false
			ast.Inspect(function, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.Ident:
					toStripe = toStripe || node.Name == "stripeApiBaseUrl"
				case *ast.SelectorExpr:
					name, ok := node.X.(*ast.Ident)
					if !ok {
						break
					}
					if clientName != "" && name.Name == clientName && node.Sel.Name != "API" {
						clients = append(clients, function.Name.Name+" "+node.Sel.Name)
					}
					if name.Name == "server" && (strings.HasPrefix(node.Sel.Name, "HttpPost") || strings.HasPrefix(node.Sel.Name, "HttpDelete")) {
						write = true
					}
				}
				return true
			})
			if toStripe && write {
				writes = append(writes, function.Name.Name)
			}
		}
		return nil
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, clients, []string{"stripeClientForToken New"})
	for _, name := range writes {
		if !slices.Contains(stripeErrorTextRawWrites, name) {
			t.Errorf("%s writes to Stripe without stripeClient(): its errors hold Stripe's whole answer", name)
		}
	}
	connect.AssertEqual(t, len(writes), len(stripeErrorTextRawWrites))
}
