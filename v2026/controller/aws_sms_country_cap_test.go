package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The caps of each destination country (aws_sms_send_cap.go, owner 2026-12-05,
// Question 79): 3 texts an hour and 10 a day to one country, the US and Canada
// keeping their own, checked before the global caps of 30 an hour and 100 a
// day. Sent through the sign-up entry point by the production sender, pointed
// at the Pinpoint stand-in of aws_sms_blocked_country_test.go, with the
// production caps in the test Redis on a clock the tests move. No test calls
// AWS.
//
// Root cause: a country's caps were a third of the global ones (10 texts an
// hour and 30 a day), so a burst of SMS pumping to one country could spend a
// third of the global hourly cap and of the global daily cap by itself, and a
// few such countries spent all of them, refusing real people's codes
// everywhere.

// The owner's caps for one destination country other than the US and Canada
// (2026-12-05). The tests send these counts rather than follow the server's
// constants, so a server with other caps fails them.
const (
	smsCountryCapTestHourly = 3
	smsCountryCapTestDaily  = 10
)

// Fails the test unless sendError is the answer to a code a destination
// country's cap refused: its own code and message, which ask the client to
// try again later or use an email address, and the wait wantRetryAfter.
func requireSmsCountryCapSendError(t testing.TB, what string, sendError *AuthVerifySendError, wantRetryAfter time.Duration) {
	if sendError == nil {
		t.Fatalf("%s: the code was sent, want it refused by the country's cap", what)
	}
	wantRetryAfterSeconds := int((wantRetryAfter + time.Second - 1) / time.Second)
	if sendError.Code != model.AuthVerifySendErrorCodeSmsCountryRateLimited || sendError.Message != smsSendCountryCapRefusedMessage || sendError.RetryAfterSeconds != wantRetryAfterSeconds {
		t.Fatalf("%s: send error = %+v, want %q with the country message and a wait of %d s", what, sendError, model.AuthVerifySendErrorCodeSmsCountryRateLimited, wantRetryAfterSeconds)
	}
}

// Fails the test unless sendError is the answer to a code the global caps
// refused: the caps' rate limit, with their message.
func requireSmsGlobalCapSendError(t testing.TB, what string, sendError *AuthVerifySendError) {
	if sendError == nil || sendError.Code != model.AuthVerifySendErrorCodeRateLimited || sendError.Message != smsSendCapRefusedMessage || sendError.RetryAfterSeconds <= 0 {
		t.Fatalf("%s: send error = %+v, want %q with the caps' message and a wait", what, sendError, model.AuthVerifySendErrorCodeRateLimited)
	}
}

// The texts each global cap's window holds, by the cap's kind.
func smsCountryCapTestGlobalWindows(t testing.TB, ctx context.Context) (hourly int64, daily int64) {
	windows := smsBlockedTestCapWindows(t, ctx, smsUnknownCountry)
	return windows[smsSendCapGlobal], windows[smsSendCapGlobalDaily]
}

// The refusals a country's cap has counted for the country.
func smsCountryCapTestRefusals(capKind string, country string) float64 {
	return testutil.ToFloat64(smsSendCountryCapRefusalCounter.WithLabelValues(capKind, country))
}

// Codes to four new numbers in one country within the hour: the country's
// hourly cap sends 3 and refuses the 4th, with its own code, until the first
// is an hour old, and counts the refusal by the country; a code to another
// country in the same hour is still sent. Only the 4 codes sent hold a global
// slot.
func TestSmsCountryCapRefusesTheFourthTextInAnHour(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		refusedBefore := smsCountryCapTestRefusals(smsSendCapCountry, "BR")

		// the whole run first, then what reached AWS, then each answer
		numbers := smsSendCapTestNumbers(t, "BR", smsCountryCapTestHourly+1)
		sendErrors := []*AuthVerifySendError{}
		for _, number := range numbers {
			sendErrors = append(sendErrors, signUps.signUp(number))
		}
		otherSendError := signUps.signUp(smsSendCapTestNumbers(t, "IN", 1)[0])

		if calls := fake.calls(); len(calls) != smsCountryCapTestHourly+1 || calls[len(calls)-1] != "IN" {
			t.Fatalf("AWS was asked for texts to %v, want %d to BR and then one to IN", calls, smsCountryCapTestHourly)
		}
		if hourly, daily := smsCountryCapTestGlobalWindows(t, ctx); hourly != smsCountryCapTestHourly+1 || daily != smsCountryCapTestHourly+1 {
			t.Fatalf("the global windows hold %d texts in the hour and %d in the day, want the %d sent", hourly, daily, smsCountryCapTestHourly+1)
		}
		for i, sendError := range sendErrors[:smsCountryCapTestHourly] {
			if sendError != nil {
				t.Fatalf("code %d to BR: send error = %+v, want it sent", i, sendError)
			}
		}
		// room again when the first code, a second after the start, is an hour old
		requireSmsCountryCapSendError(t, "the 4th code to BR in the hour", sendErrors[smsCountryCapTestHourly], AccountSmsSendCapWindow-time.Duration(smsCountryCapTestHourly)*time.Second)
		if otherSendError != nil {
			t.Fatalf("a code to IN after BR's cap was spent: send error = %+v, want it sent", otherSendError)
		}
		if refused := smsCountryCapTestRefusals(smsSendCapCountry, "BR") - refusedBefore; refused != 1 {
			t.Fatalf("counted %v hourly refusals for BR, want 1", refused)
		}
	})
}

// A country's daily cap is its own: codes every 25 minutes to one country,
// under its hourly cap, send 10 and refuse the 11th by the daily cap, with the
// country's code, until the first is 24 hours old, and count it by the
// country; a code to another country at the same time is still sent, and
// each country's daily window holds only its own codes.
func TestSmsCountryDailyCapIsPerCountry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		refusedBefore := smsCountryCapTestRefusals(smsSendCapCountryDaily, "BR")

		const spacing = 25 * time.Minute
		if perHour := int(AccountSmsSendCapWindow / spacing); smsCountryCapTestHourly <= perHour {
			t.Fatalf("%d codes an hour reach the hourly country cap %d", perHour, smsCountryCapTestHourly)
		}
		// the whole run first, then what reached AWS, then each answer
		numbers := smsSendCapTestNumbers(t, "BR", smsCountryCapTestDaily+1)
		sentAt := []time.Time{}
		sendErrors := []*AuthVerifySendError{}
		for i, number := range numbers {
			at := smsSendCapTestStart.Add(time.Duration(i) * spacing)
			sentAt = append(sentAt, at)
			sendErrors = append(sendErrors, signUps.signUpAt(at, number))
		}
		otherSendError := signUps.signUp(smsSendCapTestNumbers(t, "IN", 1)[0])

		if calls := fake.calls(); len(calls) != smsCountryCapTestDaily+1 || calls[len(calls)-1] != "IN" {
			t.Fatalf("AWS was asked for texts to %v, want %d to BR and then one to IN", calls, smsCountryCapTestDaily)
		}
		if windows := smsBlockedTestCapWindows(t, ctx, "BR"); windows[smsSendCapCountryDaily] != smsCountryCapTestDaily {
			t.Fatalf("BR's daily window holds %d texts, want %d", windows[smsSendCapCountryDaily], smsCountryCapTestDaily)
		}
		if windows := smsBlockedTestCapWindows(t, ctx, "IN"); windows[smsSendCapCountryDaily] != 1 {
			t.Fatalf("IN's daily window holds %d texts, want its own 1", windows[smsSendCapCountryDaily])
		}
		for i, sendError := range sendErrors[:smsCountryCapTestDaily] {
			if sendError != nil {
				t.Fatalf("code %d to BR at +%s: send error = %+v, want it sent", i, sentAt[i].Sub(smsSendCapTestStart), sendError)
			}
		}
		last := len(numbers) - 1
		requireSmsCountryCapSendError(t, "the 11th code to BR in the day", sendErrors[last], sentAt[0].Add(AccountSmsSendDailyCapWindow).Sub(sentAt[last]))
		if otherSendError != nil {
			t.Fatalf("a code to IN after BR's daily cap was spent: send error = %+v, want it sent", otherSendError)
		}
		if refused := smsCountryCapTestRefusals(smsSendCapCountryDaily, "BR") - refusedBefore; refused != 1 {
			t.Fatalf("counted %v daily refusals for BR, want 1", refused)
		}
	})
}

// A burst of codes to one country, twice the global hourly cap of them, stops
// at the country's hourly cap, and the codes it refuses hold no global slot:
// the global windows hold only the 3 sent, then 3 codes to each of nine other
// countries fill the global hourly cap, and the next code, to a country with
// room of its own, is refused by the global cap.
func TestSmsCountryCapRefusalTakesNoGlobalSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		countries := smsSendCapTestOtherCountries
		burstCountry := countries[0]
		refusedBefore := smsCountryCapTestRefusals(smsSendCapCountry, burstCountry)

		// the burst first, then what its codes hold, then each answer
		burstCount := 2 * AccountSmsSendGlobalCap
		burstSendErrors := []*AuthVerifySendError{}
		for _, number := range smsSendCapTestNumbers(t, burstCountry, burstCount) {
			burstSendErrors = append(burstSendErrors, signUps.signUp(number))
		}
		if hourly, daily := smsCountryCapTestGlobalWindows(t, ctx); hourly != smsCountryCapTestHourly || daily != smsCountryCapTestHourly {
			t.Fatalf("after a burst of %d codes to %s the global windows hold %d texts in the hour and %d in the day, want the %d sent", burstCount, burstCountry, hourly, daily, smsCountryCapTestHourly)
		}

		// the rest of the global hourly cap, to other countries
		others := countries[1 : AccountSmsSendGlobalCap/smsCountryCapTestHourly]
		for _, country := range others {
			for i, number := range smsSendCapTestNumbers(t, country, smsCountryCapTestHourly) {
				if sendError := signUps.signUp(number); sendError != nil {
					t.Fatalf("code %d to %s after the burst to %s: send error = %+v, want it sent", i, country, burstCountry, sendError)
				}
			}
		}
		nextCountry := countries[AccountSmsSendGlobalCap/smsCountryCapTestHourly]
		requireSmsGlobalCapSendError(t, "a code to "+nextCountry+" past the global hourly cap", signUps.signUp(smsSendCapTestNumbers(t, nextCountry, 1)[0]))

		if calls := fake.calls(); len(calls) != AccountSmsSendGlobalCap {
			t.Fatalf("AWS was asked for %d texts, want the global cap %d", len(calls), AccountSmsSendGlobalCap)
		}
		for i, sendError := range burstSendErrors {
			if i < smsCountryCapTestHourly {
				if sendError != nil {
					t.Fatalf("burst code %d: send error = %+v, want it sent", i, sendError)
				}
				continue
			}
			// room again when the first code, a second after the start, is an
			// hour old
			requireSmsCountryCapSendError(t, fmt.Sprintf("burst code %d", i), sendError, AccountSmsSendCapWindow-time.Duration(i)*time.Second)
		}
		if refused := smsCountryCapTestRefusals(smsSendCapCountry, burstCountry) - refusedBefore; refused != float64(burstCount-smsCountryCapTestHourly) {
			t.Fatalf("counted %v hourly refusals for %s, want %d", refused, burstCountry, burstCount-smsCountryCapTestHourly)
		}
	})
}

// The global caps still bind across countries, each under its own cap: 3
// codes to each of ten countries fill the global hourly cap, and a code to an
// eleventh is refused by the global cap, with the caps' code and not counted
// by the country. A 4th code to the first country, whose own cap is full too,
// is refused by the country's cap, which is checked first.
func TestSmsGlobalCapsStillApplyAcrossCountries(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newSmsProtectFake(t, accountSmsBlockedCountries)
		clock := &smsSendCapTestClock{now: smsSendCapTestStart}
		fake.install(t, clock)
		signUps := &smsBlockedTestSignUps{t: t, ctx: ctx, clock: clock}
		countries := smsSendCapTestOtherCountries[:AccountSmsSendGlobalCap/smsCountryCapTestHourly]
		eleventh := smsSendCapTestOtherCountries[len(countries)]
		refusedBefore := map[string]float64{}
		for _, country := range []string{countries[0], eleventh} {
			refusedBefore[country] = smsCountryCapTestRefusals(smsSendCapCountry, country)
		}

		numbers := map[string][]string{}
		for _, country := range countries {
			numbers[country] = smsSendCapTestNumbers(t, country, smsCountryCapTestHourly+1)
		}
		for i := range smsCountryCapTestHourly {
			for _, country := range countries {
				if sendError := signUps.signUp(numbers[country][i]); sendError != nil {
					t.Fatalf("code %d to %s: send error = %+v, want it sent", i, country, sendError)
				}
			}
		}
		if hourly, _ := smsCountryCapTestGlobalWindows(t, ctx); hourly != AccountSmsSendGlobalCap {
			t.Fatalf("the global hourly window holds %d texts, want the global cap %d", hourly, AccountSmsSendGlobalCap)
		}

		requireSmsGlobalCapSendError(t, "a code to "+eleventh+" past the global hourly cap", signUps.signUp(smsSendCapTestNumbers(t, eleventh, 1)[0]))
		if refused := smsCountryCapTestRefusals(smsSendCapCountry, eleventh) - refusedBefore[eleventh]; refused != 0 {
			t.Fatalf("a global cap refusal was counted %v times by the country", refused)
		}

		// the first country's first code, sent a second after the start, is
		// the oldest text in both full windows
		sendError := signUps.signUp(numbers[countries[0]][smsCountryCapTestHourly])
		requireSmsCountryCapSendError(t, "a 4th code to "+countries[0], sendError, smsSendCapTestStart.Add(time.Second+AccountSmsSendCapWindow).Sub(clock.now))
		if refused := smsCountryCapTestRefusals(smsSendCapCountry, countries[0]) - refusedBefore[countries[0]]; refused != 1 {
			t.Fatalf("counted %v hourly refusals for %s, want 1", refused, countries[0])
		}

		if calls := fake.calls(); len(calls) != AccountSmsSendGlobalCap {
			t.Fatalf("AWS was asked for %d texts, want the global cap %d", len(calls), AccountSmsSendGlobalCap)
		}
	})
}
