package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Texts to blocked destination countries (aws_sms_blocked_country.go), sent
// through the sign-up, login and code send entry points by the production
// sender. The sender is pointed at a local stand-in for Pinpoint whose protect
// configuration blocks countries as AWS does, and its texts pass the
// production send caps in the test Redis, on a clock the tests move. No test
// calls AWS.
//
// Root cause: every text spent a slot of the send caps before AWS was asked to
// send it, and AWS's refusal of a text to a country its protect configuration
// blocks never gave the slot back. Pumping to blocked countries filled the
// global caps (30 texts an hour, 100 a day) with texts that were never sent,
// and the caps refused real people's codes (2026-12-05).
//
// The phone numbers are synthetic: in the US and Canada the 555-01xx range set
// aside for fiction, and in the blocked countries zeros after the calling
// code, which no country assigns. China's national prefix is a 0, which
// normalizing strips, so its numbers are a 9 and zeros, a range China's
// numbering plan does not assign either.

// Zeros replace the national number, with two digits for %02d, as a phone
// user auth in each blocked country.
var smsBlockedTestNumberFormats = map[string]string{
	"AF": "+93 0000000%02d",
	"AO": "+244 0000000%02d",
	"AW": "+297 00000%02d",
	"BJ": "+229 00000000%02d",
	"CF": "+236 000000%02d",
	"CI": "+225 00000000%02d",
	"CN": "+86 900000000%02d",
	"DZ": "+213 0000000%02d",
	"HT": "+509 000000%02d",
	"IR": "+98 00000000%02d",
	"KM": "+269 00000%02d",
	"MC": "+377 000000%02d",
	"MG": "+261 0000000%02d",
	"MM": "+95 00000%02d",
	"MZ": "+258 0000000%02d",
	"SN": "+221 0000000%02d",
	"TG": "+228 000000%02d",
	"TJ": "+992 0000000%02d",
	"TL": "+670 000000%02d",
	"TN": "+216 000000%02d",
}

// count distinct phone user auths in country: a blocked country, the US or
// Canada. Each is checked to be a phone whose texts go to country, and whose
// normal form is its own normal form, as a sign-up stores it and a code send
// looks it up.
func smsBlockedTestNumbers(t testing.TB, country string, count int) []string {
	format, ok := smsBlockedTestNumberFormats[country]
	if !ok {
		switch country {
		case "US":
			format = "+1 201-555-01%02d"
		case "CA":
			format = "+1 613-555-01%02d"
		default:
			t.Fatalf("no test numbers in %s", country)
		}
	}
	if 100 < count {
		t.Fatalf("no %d test numbers in %s", count, country)
	}
	numbers := []string{}
	for i := range count {
		number := fmt.Sprintf(format, i)
		normalUserAuth, userAuthType := model.NormalUserAuth(number)
		if userAuthType != model.UserAuthTypePhone || smsDestinationCountry(normalUserAuth) != country {
			t.Fatalf("test number %s is %s %q in %q, want a phone in %s", number, userAuthType, normalUserAuth, smsDestinationCountry(normalUserAuth), country)
		}
		if again, _ := model.NormalUserAuth(normalUserAuth); again != normalUserAuth {
			t.Fatalf("test number %s normalizes to %q and then to %q", number, normalUserAuth, again)
		}
		numbers = append(numbers, number)
	}
	return numbers
}

// The blocked countries in a fixed order.
func smsBlockedTestCountries() []string {
	return slices.Sorted(maps.Keys(accountSmsBlockedCountries))
}

// The answer of the Pinpoint stand-in to a text: its http status and body.
type smsProtectFakeAnswer struct {
	status int
	body   string
}

// AWS's answer to a text to a country the protect configuration blocks.
var smsProtectFakeBlockedAnswer = &smsProtectFakeAnswer{
	status: http.StatusBadRequest,
	body:   `{"__type":"ConflictException","Message":"Conflict Occurred","Reason":"DESTINATION_COUNTRY_BLOCKED_BY_PROTECT_CONFIGURATION","ResourceId":"synthetic-protect-configuration","ResourceType":"protect-configuration"}`,
}

// AWS's answer to a text to a number that opted out.
var smsProtectFakeOptedOutAnswer = &smsProtectFakeAnswer{
	status: http.StatusBadRequest,
	body:   `{"__type":"ConflictException","Message":"Conflict Occurred","Reason":"DESTINATION_PHONE_NUMBER_OPTED_OUT"}`,
}

// AWS's answer to a text over its send rate. The SDK asks again, three times.
var smsProtectFakeThrottledAnswer = &smsProtectFakeAnswer{
	status: http.StatusBadRequest,
	body:   `{"__type":"ThrottlingException","Message":"Rate exceeded"}`,
}

// A local stand-in for Pinpoint SMS with a protect configuration. A text to a
// country it blocks is refused as AWS refuses it, unsent; any other text is
// sent, or answered with refusal when one is set. Safe for concurrent use.
type smsProtectFake struct {
	server *httptest.Server
	// never changed after the fake is made
	blockedCountries map[string]bool

	stateLock sync.Mutex
	// the destination country of every SendTextMessage call, in order
	callCountries []string
	// the answer to every text the protect configuration allows; nil sends it
	refusal *smsProtectFakeAnswer
}

func newSmsProtectFake(t testing.TB, blockedCountries map[string]bool) *smsProtectFake {
	fake := &smsProtectFake{
		blockedCountries: maps.Clone(blockedCountries),
	}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestBody, _ := io.ReadAll(r.Body)
		var input struct {
			DestinationPhoneNumber string
		}
		if r.Header.Get("X-Amz-Target") != "PinpointSMSVoiceV2.SendTextMessage" || json.Unmarshal(requestBody, &input) != nil {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		country := smsDestinationCountry(input.DestinationPhoneNumber)
		fake.stateLock.Lock()
		fake.callCountries = append(fake.callCountries, country)
		answer := fake.refusal
		fake.stateLock.Unlock()
		if fake.blockedCountries[country] {
			answer = smsProtectFakeBlockedAnswer
		}
		if answer == nil {
			answer = &smsProtectFakeAnswer{
				status: http.StatusOK,
				body:   `{"MessageId":"synthetic-message-id"}`,
			}
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.WriteHeader(answer.status)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (self *smsProtectFake) setRefusal(refusal *smsProtectFakeAnswer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusal = refusal
}

// The destination countries of the calls so far, in order.
func (self *smsProtectFake) calls() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.callCountries)
}

// The production sender pointed at the fake with synthetic credentials, whose
// texts pass the production caps in the test Redis on clock. The send timeout
// outlasts the SDK's own retries of a throttled call.
func (self *smsProtectFake) sender(clock *smsSendCapTestClock) *AWSMessageSender {
	return &AWSMessageSender{
		sendTimeout: 30 * time.Second,
		endpoint:    self.server.URL,
		credentials: credentials.NewStaticCredentials("synthetic-access-key", "synthetic-secret-key", ""),
		smsCaps:     &redisSmsSendCaps{now: clock.Now},
	}
}

// Makes the fake's sender the one every controller entry point sends with,
// until the test ends.
func (self *smsProtectFake) install(t testing.TB, clock *smsSendCapTestClock) {
	previousSender := GetAWSMessageSender()
	SetMessageSender(self.sender(clock))
	t.Cleanup(func() {
		SetMessageSender(previousSender)
	})
}

// Sign-ups through the sign-up endpoint, each from a client address of its own
// so that no per-address attempt limit binds, as pumping from many addresses.
type smsBlockedTestSignUps struct {
	t     testing.TB
	ctx   context.Context
	clock *smsSendCapTestClock
	count int
}

// A client session from an address no other session of the test has.
func (self *smsBlockedTestSignUps) clientSession() *session.ClientSession {
	self.count += 1
	clientSession := session.Testing_CreateClientSession(self.ctx, nil)
	clientSession.ClientAddress = fmt.Sprintf("[2001:db8:%x::1]:443", self.count)
	return clientSession
}

// Signs up with phone and a password a second of the test clock after the last
// text, and returns the error of the verification code's send, nil when the
// code was sent.
func (self *smsBlockedTestSignUps) signUp(phone string) *AuthVerifySendError {
	return self.signUpAt(self.clock.now.Add(time.Second), phone)
}

// Signs up as signUp does, with the test clock at at.
func (self *smsBlockedTestSignUps) signUpAt(at time.Time, phone string) *AuthVerifySendError {
	// a code send looks up the user auth the sign-up stored
	normalPhone, _ := model.NormalUserAuth(phone)
	if again, _ := model.NormalUserAuth(normalPhone); again != normalPhone {
		self.t.Fatalf("test number %s normalizes to %q and then to %q", phone, normalPhone, again)
	}
	self.clock.now = at
	password := "bar123456789Foo!"
	networkName := "smsblocked-" + strings.ToLower(server.NewId().String()[16:])
	result, err := NetworkCreate(model.NetworkCreateArgs{
		UserAuth:    &phone,
		Password:    &password,
		NetworkName: networkName,
		Terms:       true,
	}, self.clientSession())
	if err != nil {
		self.t.Fatalf("sign-up with %s: %v", phone, err)
	}
	if result.Error != nil || result.Network == nil || result.VerificationRequired == nil {
		self.t.Fatalf("sign-up with %s did not wait on its verification: %+v", phone, result)
	}
	return result.VerificationRequired.SendError
}

// The texts each cap's window holds for texts to country, by the cap's kind.
func smsBlockedTestCapWindows(t testing.TB, ctx context.Context, country string) map[string]int64 {
	windows := map[string]int64{}
	var err error
	server.Redis(ctx, func(r server.RedisClient) {
		for i := range accountSmsSendCaps {
			sendCap := &accountSmsSendCaps[i]
			var count int64
			count, err = r.ZCard(ctx, sendCap.key(country)).Result()
			if err != nil {
				return
			}
			windows[sendCap.kind] = count
		}
	})
	if err != nil {
		t.Fatalf("the cap windows of %s could not be read: %v", country, err)
	}
	return windows
}

// Fails the test unless every cap's window for texts to country holds want.
func requireSmsBlockedTestCapWindows(t testing.TB, ctx context.Context, what string, country string, want int64) {
	for kind, count := range smsBlockedTestCapWindows(t, ctx, country) {
		if count != want {
			t.Fatalf("%s: the %s cap's window, read for texts to %s, holds %d texts, want %d", what, kind, country, count, want)
		}
	}
}

// Fails the test unless sendError is the answer to a code for a phone in a
// blocked country: its own code, a message that asks for another sign-in
// method, and no wait, since waiting does not help.
func requireSmsBlockedSendError(t testing.TB, what string, sendError *AuthVerifySendError) {
	if sendError == nil {
		t.Fatalf("%s: the code was sent, want it refused for a blocked country", what)
	}
	if sendError.Code != model.AuthVerifySendErrorCodeSmsCountryBlocked || sendError.Message != smsBlockedCountryMessage || sendError.RetryAfterSeconds != 0 {
		t.Fatalf("%s: send error = %+v, want %q with the blocked country message and no wait", what, sendError, model.AuthVerifySendErrorCodeSmsCountryBlocked)
	}
}

// The refusals of every send cap so far, summed.
func smsBlockedTestCapRefusals() float64 {
	refusals := 0.0
	for i := range accountSmsSendCaps {
		refusals += testutil.ToFloat64(smsSendCapRefusalCounter.WithLabelValues(accountSmsSendCaps[i].kind))
	}
	return refusals
}

// A code for a phone in a blocked country, at sign-up, at login and when asked
// again, is refused before the send caps: no cap's window holds it, AWS is
// asked for nothing, and the client is told to use another sign-in method.
// Each refusal is counted as blocked by the list and none by a cap.
func TestSmsToABlockedCountryTakesNoCapSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		listRefusalsBefore := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceList))
		capRefusalsBefore := smsBlockedTestCapRefusals()

		// each sign-up's windows first, then its answer
		countries := smsBlockedTestCountries()
		for _, country := range countries {
			phone := smsBlockedTestNumbers(t, country, 1)[0]
			sendError := signUps.signUp(phone)
			requireSmsBlockedTestCapWindows(t, ctx, "after a sign-up in "+country, country, 0)
			requireSmsBlockedSendError(t, "sign-up in "+country, sendError)
		}

		// the same phone at login, and asking for the code again
		phone := smsBlockedTestNumbers(t, "TG", 1)[0]
		password := "bar123456789Foo!"
		loginResult, err := AuthLoginWithPassword(model.AuthLoginWithPasswordArgs{
			UserAuth: phone,
			Password: password,
		}, signUps.clientSession())
		if err != nil || loginResult.VerificationRequired == nil {
			t.Fatalf("login with the unverified phone: result = %+v, err = %v", loginResult, err)
		}
		requireSmsBlockedSendError(t, "login", loginResult.VerificationRequired.SendError)
		verifyResult, err := AuthVerifySend(AuthVerifySendArgs{
			UserAuth:     phone,
			ResultErrors: true,
		}, signUps.clientSession())
		if err != nil {
			t.Fatalf("verify send: %v", err)
		}
		requireSmsBlockedSendError(t, "/auth/verify-send", verifyResult.Error)

		if calls := fake.calls(); len(calls) != 0 {
			t.Fatalf("AWS was asked for %d texts to blocked countries (%v), want none", len(calls), calls)
		}
		requireSmsBlockedTestCapWindows(t, ctx, "after every refusal", "TG", 0)
		if refused, want := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceList))-listRefusalsBefore, len(countries)+2; refused != float64(want) {
			t.Fatalf("counted %v texts refused by the blocked list, want %d", refused, want)
		}
		if refused := smsBlockedTestCapRefusals() - capRefusalsBefore; refused != 0 {
			t.Fatalf("counted %v cap refusals, want none", refused)
		}
	})
}

// Sign-ups in blocked countries, twice the global hourly cap of them, leave the
// global cap its whole room: then exactly the global cap of codes to real
// numbers in the US and Canada are sent, and the next is refused by the global
// cap, so the caps hold only the codes that reached AWS.
func TestSmsCapStaysFreeForRealSendsAfterManyBlockedSignUps(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}

		countries := smsBlockedTestCountries()
		blockedCount := 2 * AccountSmsSendGlobalCap
		numbers := map[string][]string{}
		for _, country := range countries {
			numbers[country] = smsBlockedTestNumbers(t, country, (blockedCount+len(countries)-1)/len(countries))
		}
		// the whole run first: the blocked sign-ups, then the real ones; then
		// what reached AWS, then each answer
		blockedSendErrors := []*AuthVerifySendError{}
		for i := range blockedCount {
			country := countries[i%len(countries)]
			blockedSendErrors = append(blockedSendErrors, signUps.signUp(numbers[country][i/len(countries)]))
		}

		// the global hourly cap's whole room, half to each country, each under
		// its own cap
		realNumbers := map[string][]string{
			"US": smsBlockedTestNumbers(t, "US", AccountSmsSendGlobalCap/2+1),
			"CA": smsBlockedTestNumbers(t, "CA", AccountSmsSendGlobalCap/2),
		}
		for i := range AccountSmsSendGlobalCap {
			country := []string{"US", "CA"}[i%2]
			if sendError := signUps.signUp(realNumbers[country][i/2]); sendError != nil {
				t.Fatalf("real sign-up %d in %s after %d blocked sign-ups: send error = %+v, want the code sent", i, country, blockedCount, sendError)
			}
		}
		sendError := signUps.signUp(realNumbers["US"][AccountSmsSendGlobalCap/2])
		if sendError == nil || sendError.Code != model.AuthVerifySendErrorCodeRateLimited {
			t.Fatalf("a real sign-up past the global cap: send error = %+v, want %q", sendError, model.AuthVerifySendErrorCodeRateLimited)
		}

		calls := fake.calls()
		if len(calls) != AccountSmsSendGlobalCap {
			t.Fatalf("AWS was asked for %d texts, want the global cap %d", len(calls), AccountSmsSendGlobalCap)
		}
		for _, country := range calls {
			if country != "US" && country != "CA" {
				t.Fatalf("AWS was asked for a text to %s", country)
			}
		}
		if windows := smsBlockedTestCapWindows(t, ctx, "US"); windows[smsSendCapGlobal] != AccountSmsSendGlobalCap || windows[smsSendCapGlobalDaily] != AccountSmsSendGlobalCap {
			t.Fatalf("the global windows hold %d texts in the hour and %d in the day, want the %d sent", windows[smsSendCapGlobal], windows[smsSendCapGlobalDaily], AccountSmsSendGlobalCap)
		}
		for i, sendError := range blockedSendErrors {
			requireSmsBlockedSendError(t, fmt.Sprintf("blocked sign-up %d in %s", i, countries[i%len(countries)]), sendError)
		}
	})
}

// A code that reaches AWS keeps its cap slot whatever AWS answers, except a
// refusal as blocked: a code sent, and codes AWS refused for an opted-out
// number and for its send rate (after the SDK's own retries), each fill every
// window of their country and the global ones by one, and the client sees a
// sent code or a failed send.
func TestSmsSendsThatReachAwsKeepTheirCapSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		sentBefore := testutil.ToFloat64(accountMessageSendCounter.WithLabelValues(accountMessageChannelSms, "sent"))
		blockedBefore := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws))

		numbers := smsBlockedTestNumbers(t, "US", 3)
		if sendError := signUps.signUp(numbers[0]); sendError != nil {
			t.Fatalf("a sign-up in the US: send error = %+v, want the code sent", sendError)
		}
		requireSmsBlockedTestCapWindows(t, ctx, "after a code was sent", "US", 1)
		if sent := testutil.ToFloat64(accountMessageSendCounter.WithLabelValues(accountMessageChannelSms, "sent")) - sentBefore; sent != 1 {
			t.Fatalf("counted %v sent texts, want 1", sent)
		}

		for i, refusal := range []*smsProtectFakeAnswer{smsProtectFakeOptedOutAnswer, smsProtectFakeThrottledAnswer} {
			fake.setRefusal(refusal)
			sendError := signUps.signUp(numbers[1+i])
			if sendError == nil || sendError.Code != model.AuthVerifySendErrorCodeSendFailed {
				t.Fatalf("AWS answered %s: send error = %+v, want %q", refusal.body, sendError, model.AuthVerifySendErrorCodeSendFailed)
			}
			requireSmsBlockedTestCapWindows(t, ctx, "after AWS answered "+refusal.body, "US", int64(2+i))
		}
		if calls := fake.calls(); len(calls) < 3 {
			t.Fatalf("AWS was asked for %d texts, want every code", len(calls))
		}
		if blocked := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws)) - blockedBefore; blocked != 0 {
			t.Fatalf("counted %v texts AWS refused as blocked, want none", blocked)
		}
	})
}

// A code to a country AWS blocks that the list does not name (the protect
// configuration changed and the list did not) reaches AWS, and AWS's refusal
// gives its slot back to every cap: more such codes than the global hourly
// cap each reach AWS and leave every window empty, each is counted as blocked
// by AWS, the drift the alert warns on, and the client is told to use another
// sign-in method. A real code is then still sent.
func TestSmsAwsBlockedCountryOffTheListGivesItsSlotBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if accountSmsBlockedCountries["CA"] {
			t.Fatal("Canada is on the blocked list; the test needs a country AWS blocks and the list does not")
		}
		awsBlockedCountries := maps.Clone(accountSmsBlockedCountries)
		awsBlockedCountries["CA"] = true
		fake := newSmsProtectFake(t, awsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		awsBlockedBefore := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws))
		capRefusalsBefore := smsBlockedTestCapRefusals()

		attempts := AccountSmsSendGlobalCap + 5
		// each sign-up's windows first, then its answer
		for i, phone := range smsBlockedTestNumbers(t, "CA", attempts) {
			sendError := signUps.signUp(phone)
			requireSmsBlockedTestCapWindows(t, ctx, fmt.Sprintf("after AWS refused sign-up %d as blocked", i), "CA", 0)
			requireSmsBlockedSendError(t, fmt.Sprintf("sign-up %d in a country AWS blocks", i), sendError)
		}
		if calls := fake.calls(); len(calls) != attempts {
			t.Fatalf("AWS was asked for %d of %d texts to a country off the list, want every one", len(calls), attempts)
		}
		if blocked := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws)) - awsBlockedBefore; blocked != float64(attempts) {
			t.Fatalf("counted %v texts AWS refused as blocked, want %d", blocked, attempts)
		}
		if refused := smsBlockedTestCapRefusals() - capRefusalsBefore; refused != 0 {
			t.Fatalf("counted %v cap refusals, want none", refused)
		}

		if sendError := signUps.signUp(smsBlockedTestNumbers(t, "US", 1)[0]); sendError != nil {
			t.Fatalf("a real sign-up after the codes AWS refused as blocked: send error = %+v, want the code sent", sendError)
		}
		requireSmsBlockedTestCapWindows(t, ctx, "after the real code", "US", 1)
	})
}

// Send caps that fail the test when asked: a text to a blocked country must not
// reach them.
type smsBlockedTestUnreachedCaps struct {
	t testing.TB
}

func (self *smsBlockedTestUnreachedCaps) admitSms(ctx context.Context, phoneNumber string) (smsSendCapSlot, error) {
	self.t.Errorf("the send caps were asked to admit a text to %s", smsDestinationCountry(phoneNumber))
	return nil, errors.New("unreached caps")
}

// What a client sees for a code to a phone in a blocked country, on every path
// that sends one, with the production sender: the code
// verify_sms_country_blocked and a message that asks for another sign-in
// method, with no wait; in the result json, `{"code", "message"}`. A client
// that asked for no result errors gets the message with the 502 a failed send
// has. Apps that do not know the code show the message. No database or Redis:
// a text to a blocked country never reaches the caps.
func TestSmsBlockedCountryErrorAsksForAnotherSignInMethod(t *testing.T) {
	fake := newSmsProtectFake(t, accountSmsBlockedCountries)
	sender := fake.sender(&smsSendCapTestClock{now: smsSendCapTestStart})
	sender.smsCaps = &smsBlockedTestUnreachedCaps{t: t}
	phone := smsBlockedTestNumbers(t, "CI", 1)[0]
	normalPhone, _ := model.NormalUserAuth(phone)

	if !strings.Contains(smsBlockedCountryMessage, "another sign-in method") {
		t.Fatalf("the message %q does not suggest another sign-in method", smsBlockedCountryMessage)
	}

	verifyResult, err := authVerifySend(
		AuthVerifySendArgs{UserAuth: phone, ResultErrors: true},
		verifySendTestSession(),
		createCodeOk,
		sender,
	)
	if err != nil {
		t.Fatalf("verify send: %v", err)
	}
	requireSmsBlockedSendError(t, "/auth/verify-send", verifyResult.Error)
	resultJson, err := json.Marshal(verifyResult)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(resultJson, &wire); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"user_auth": normalPhone,
		"error": map[string]any{
			"code":    "verify_sms_country_blocked",
			"message": smsBlockedCountryMessage,
		},
	}
	if !reflect.DeepEqual(wire, want) {
		t.Fatalf("/auth/verify-send result json = %s, want %v", resultJson, want)
	}

	// older clients, which asked for no result errors
	legacyErr := legacyAuthVerifySendError(verifyResult.Error)
	if legacyErr.Error() != "502 "+smsBlockedCountryMessage {
		t.Fatalf("older clients are answered %q, want the message with a 502", legacyErr)
	}

	verifySend := func(args AuthVerifySendArgs, clientSession *session.ClientSession) (*AuthVerifySendResult, error) {
		return authVerifySend(args, clientSession, createCodeOk, sender)
	}
	loginResult, err := authLoginWithPassword(
		model.AuthLoginWithPasswordArgs{UserAuth: phone, Password: "password"},
		verifySendTestSession(),
		verificationRequiredLogin,
		verifySend,
	)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	requireSmsBlockedSendError(t, "login verification_required.send_error", loginResult.VerificationRequired.SendError)

	resetCode := strings.Repeat("ab", 64)
	resetResult, err := authPasswordReset(
		AuthPasswordResetArgs{UserAuth: phone, ResultErrors: true},
		verifySendTestSession(),
		func(model.AuthPasswordResetCreateCodeArgs, *session.ClientSession) (*model.AuthPasswordResetCreateCodeResult, error) {
			return &model.AuthPasswordResetCreateCodeResult{ResetCode: &resetCode}, nil
		},
		sender,
	)
	if err != nil {
		t.Fatalf("password reset: %v", err)
	}
	requireSmsBlockedSendError(t, "/auth/password-reset", resetResult.Error)

	// the password-changed notice, sent from the outbox
	var blocked *smsBlockedCountryRefusal
	if err := sender.SendAccountMessageTemplate(phone, &AuthPasswordSetTemplate{}); !errors.As(err, &blocked) || blocked.country != "CI" {
		t.Fatalf("password-changed notice: send error = %v, want refused for a blocked country", err)
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Fatalf("AWS was asked for %d texts to a blocked country, want none", len(calls))
	}
}

// The countries the owner blocked in the protect configuration: on 2026-11-25
// BJ, CF, CI, DZ, MC, MG, TG and TJ, and on 2026-12-05 AF, AO, AW, HT, KM and
// TN, then MM, MZ, SN and TL; and since 2026-12-19 CN and IR, which AWS sends
// no texts to. Each is a country a text's destination can be, and the
// countries most normal codes go to are never blocked.
func TestAccountSmsBlockedCountriesAreTheOwnersList(t *testing.T) {
	want := []string{
		"AF", "AO", "AW", "BJ", "CF", "CI", "CN", "DZ", "HT", "IR", "KM",
		"MC", "MG", "MM", "MZ", "SN", "TG", "TJ", "TL", "TN",
	}
	if got := smsBlockedTestCountries(); !slices.Equal(got, want) {
		t.Fatalf("blocked countries %v, want %v", got, want)
	}
	for _, country := range want {
		if !accountSmsBlockedCountries[country] || !smsCountryPattern.MatchString(country) || country == smsUnknownCountry {
			t.Errorf("blocked country %q is not a region code a text's destination can be", country)
		}
		smsBlockedTestNumbers(t, country, 1)
	}
	for _, country := range []string{"US", "CA", smsUnknownCountry} {
		if accountSmsBlockedCountries[country] {
			t.Errorf("%s is blocked", country)
		}
	}
}

// AWS's answer to a text to a country it sends no texts to at all: the
// country has no rule in the protect configuration, and the send is refused
// as a validation error, unsent and unbilled.
var smsAwsUnservedCountryAnswer = &smsProtectFakeAnswer{
	status: http.StatusBadRequest,
	body:   `{"__type":"ValidationException","Message":"Destination country blocked","Reason":"DESTINATION_COUNTRY_BLOCKED"}`,
}

// A code to a country AWS sends no texts to (CN, IR) is refused by the list
// before the send caps, on every account text, and never reaches AWS: counted
// with source list, never as drift. No database or Redis: the text never
// reaches the caps.
//
// Root cause: the list named only the countries the protect configuration
// blocks. A country AWS does not send to at all has no rule there, so a code
// to it passed the caps on its way to AWS, and AWS's refusal
// (DESTINATION_COUNTRY_BLOCKED) was counted as drift, which
// AccountSmsBlockedCountryDrift warned on (2026-12-19).
func TestSmsToACountryAwsSendsNoTextsToIsRefusedBeforeTheCaps(t *testing.T) {
	fake := newSmsProtectFake(t, accountSmsBlockedCountries)
	// AWS refuses every text the protect configuration lets through, as it
	// does each text to these countries
	fake.setRefusal(smsAwsUnservedCountryAnswer)
	sender := fake.sender(&smsSendCapTestClock{now: smsSendCapTestStart})
	sender.smsCaps = &smsBlockedTestUnreachedCaps{t: t}
	listBefore := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceList))
	awsBefore := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws))

	countries := []string{"CN", "IR"}
	templates := []Template{
		&AuthVerifyTemplate{VerifyCode: "SYNTH1"},
		&AuthPasswordResetTemplate{ResetCode: strings.Repeat("ab", 64)},
		&AuthPasswordSetTemplate{},
	}
	for _, country := range countries {
		phone := smsBlockedTestNumbers(t, country, 1)[0]
		for _, template := range templates {
			err := sender.SendAccountMessageTemplate(phone, template)
			var blocked *smsBlockedCountryRefusal
			if !errors.As(err, &blocked) || blocked.country != country || blocked.source != smsBlockedSourceList {
				t.Fatalf("%s text to %s: send error = %v, want refused by the list as a blocked country", template.Name(), country, err)
			}
		}
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Fatalf("AWS was asked for texts to %v, want none", calls)
	}
	want := float64(len(countries) * len(templates))
	if refused := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceList)) - listBefore; refused != want {
		t.Fatalf("counted %v refusals by the list, want %v", refused, want)
	}
	if drift := testutil.ToFloat64(smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws)) - awsBefore; drift != 0 {
		t.Fatalf("counted %v refusals as drift, want none", drift)
	}
}
