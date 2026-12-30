package connect

// A known extender's address at the connect rate limit, through the real
// handler, its production settings and a Redis in memory (testFailureRedis).
// The directory's snapshot is synthetic (model.Testing_SetKnownExtenderAddresses)
// and every address is a documentation address.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The admissions of known extenders the transport counted with the outcome.
func testExtenderAdmissions(transport string, outcome string) float64 {
	return testutil.ToFloat64(connectExtenderAdmissionsCounter.WithLabelValues(transport, outcome))
}

// The people behind one extender reach the platform from its one address. Once
// 200 of them had connected in a minute, or were connected at once, the limits
// of one network refused everybody else behind it. Now the 201st is admitted,
// and so is every one up to the extenders' own limit, which still refuses with
// a wait; an address the directory doesn't know is refused as before.
func TestConnectH1RateLimitAdmitsTheClientsOfAKnownExtender(t *testing.T) {
	const extenderAddress = "192.0.2.10:40000"
	const otherAddress = "198.51.100.10:40000"
	settings := DefaultConnectionRateLimitSettings()
	burst := int64(settings.BurstConnectionCount)
	total := int64(settings.MaxTotalConnectionCount)
	fanOut := int64(settings.ExtenderLimitFanOut)
	for _, c := range []struct {
		what         string
		address      string
		preloadBurst int64
		preloadTotal int64
		want         int
		outcome      string
	}{
		{what: "an extender below the ordinary limits", address: extenderAddress, preloadBurst: burst - 1, preloadTotal: total - 1, want: http.StatusSwitchingProtocols, outcome: connectExtenderAdmitted},
		{what: "an extender past the ordinary burst", address: extenderAddress, preloadBurst: burst, want: http.StatusSwitchingProtocols, outcome: connectExtenderAdmittedAbove},
		{what: "an extender past the ordinary total", address: extenderAddress, preloadTotal: total, want: http.StatusSwitchingProtocols, outcome: connectExtenderAdmittedAbove},
		{what: "an extender's last of its own limits", address: extenderAddress, preloadBurst: fanOut*burst - 1, preloadTotal: fanOut*total - 1, want: http.StatusSwitchingProtocols, outcome: connectExtenderAdmittedAbove},
		{what: "an extender past its own burst", address: extenderAddress, preloadBurst: fanOut * burst, want: http.StatusTooManyRequests, outcome: connectExtenderRefusedBurst},
		{what: "an extender past its own total", address: extenderAddress, preloadTotal: fanOut * total, want: http.StatusTooManyRequests, outcome: connectExtenderRefusedTotal},
		{what: "another address past the ordinary burst", address: otherAddress, preloadBurst: burst, want: http.StatusTooManyRequests},
		{what: "another address past the ordinary total", address: otherAddress, preloadTotal: total, want: http.StatusTooManyRequests},
	} {
		runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
			defer model.Testing_SetKnownExtenderAddresses(netip.MustParseAddr("192.0.2.10"))()
			handler := connectH1RateLimitTestHandler()
			defer handler.Close()
			memoryRedis.preload(c.preloadBurst, c.preloadTotal)
			before := map[string]float64{}
			outcomes := []string{connectExtenderAdmitted, connectExtenderAdmittedAbove, connectExtenderRefusedBurst, connectExtenderRefusedTotal, connectExtenderEnded}
			for _, outcome := range outcomes {
				before[outcome] = testExtenderAdmissions(connectTransportH1, outcome)
			}
			answer := connectH1RateLimitTestAttempt(t, handler, c.address, 2*time.Second)
			if answer.status != c.want {
				t.Errorf("%s: answered %d, want %d", c.what, answer.status, c.want)
			}
			if (answer.retryAfter != "") != (c.want == http.StatusTooManyRequests) {
				t.Errorf("%s: answered %d with Retry-After %q", c.what, answer.status, answer.retryAfter)
			}
			for _, outcome := range outcomes {
				want := float64(0)
				if outcome == c.outcome {
					want = 1
				}
				if got := testExtenderAdmissions(connectTransportH1, outcome) - before[outcome]; got != want {
					t.Errorf("%s: %v admissions counted %s, want %v", c.what, got, outcome, want)
				}
			}
		})
	}
}

// The same over QUIC, whose refusal is a close: the 201st connection of an
// extender's address opens its session.
func TestConnectH3RateLimitAdmitsTheClientsOfAKnownExtender(t *testing.T) {
	settings := DefaultConnectionRateLimitSettings()
	burst := int64(settings.BurstConnectionCount)
	total := int64(settings.MaxTotalConnectionCount)
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		defer model.Testing_SetKnownExtenderAddresses(netip.MustParseAddr("192.0.2.10"))()
		env := newTestFailureEnv(t, memoryRedis, &testFailureOptions{mutateHandler: testFailureSessionSettings})
		memoryRedis.preload(burst, total)
		before := testExtenderAdmissions(connectTransportH3, connectExtenderAdmittedAbove)

		dial := env.dialConnect("192.0.2.10:40000")
		env.openSession(dial, false)
		if got := testExtenderAdmissions(connectTransportH3, connectExtenderAdmittedAbove) - before; got != 1 {
			t.Errorf("%v admissions counted above the ordinary limit, want 1", got)
		}
		dial.conn.CloseWithError(0, "")
		env.waitReleased("the extender's connection", time.Minute)
		dial.close()

		other := env.dialConnect("198.51.100.10:40000")
		expectTestFailureClose(t, "another address", other.conn, frontQuicErrorCodeRateLimited, "too many connections")
		env.waitReleased("the other address's connection", time.Minute)
		other.close()
	})
}

// The known extenders of one network share counters of their own: they leave
// the budget of the network's other clients alone, those leave theirs alone,
// two extenders of one network have one ceiling between them, and each release
// goes to the counter its admission charged, though the directory forgot the
// extender meanwhile.
func TestConnectionRateLimitCountsKnownExtendersApart(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		settings := DefaultConnectionRateLimitSettings()
		settings.BurstConnectionCount = 2
		settings.MaxTotalConnectionCount = 2
		settings.ExtenderLimitFanOut = 2
		// one /29
		firstExtender, secondExtender, neighbor := "192.0.2.10", "192.0.2.11", "192.0.2.12"
		known := map[netip.Addr]bool{netip.MustParseAddr(firstExtender): true, netip.MustParseAddr(secondExtender): true}
		settings.KnownExtender = func(addr netip.Addr) bool {
			return known[addr]
		}
		handlerId := server.NewId()
		admit := func(ip string) (error, func()) {
			rateLimit, err := NewConnectionRateLimit(context.Background(), ip+":40000", handlerId, settings)
			if err != nil {
				t.Fatal(err)
			}
			return rateLimit.Admit()
		}
		disconnects := []func(){}
		for i, ip := range []string{firstExtender, secondExtender, firstExtender, secondExtender, neighbor, neighbor} {
			err, disconnect := admit(ip)
			if err != nil {
				t.Fatalf("connection %d: %v", i+1, err)
			}
			disconnects = append(disconnects, disconnect)
		}
		expectTotals := func(what string, extenders int64, others int64) {
			t.Helper()
			// the four extender connections stay in their burst
			gotExtenders := memoryRedis.counterSum("{connect_extender_") - 4
			gotOthers := memoryRedis.counterSum("}total_") - gotExtenders
			if gotExtenders != extenders || gotOthers != others {
				t.Fatalf("%s: %d extender connections and %d others counted, want %d and %d", what, gotExtenders, gotOthers, extenders, others)
			}
		}
		expectTotals("six connections", 4, 2)
		for _, ip := range []string{firstExtender, secondExtender, neighbor} {
			err, disconnect := admit(ip)
			disconnect()
			var limitErr *server.ConnectionRateLimitError
			if !errors.As(err, &limitErr) {
				t.Fatalf("one more: %v, want a refusal", err)
			}
		}
		expectTotals("three refusals", 4, 2)
		clear(known)
		for _, disconnect := range disconnects[:3] {
			disconnect()
		}
		expectTotals("three extender connections less", 1, 2)
		for _, disconnect := range disconnects[3:] {
			disconnect()
		}
		expectTotals("none left", 0, 0)
	})
}

// An address in an extender's group that is not the extender's has the ordinary
// limits, in the ordinary counters: another address of its ipv4 /29, and another
// /64 of its ipv6 /56. Only the extender's own address, or for ipv6 any address
// of its own /64, counts in the extenders' counters.
func TestConnectionRateLimitLeavesAnExtendersNeighborsOrdinary(t *testing.T) {
	runTestFailure(t, func(t *testing.T, memoryRedis *testFailureRedis) {
		defer model.Testing_SetKnownExtenderAddresses(netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("2001:db8:80::10"))()
		settings := DefaultConnectionRateLimitSettings()
		settings.BurstConnectionCount = 1
		settings.MaxTotalConnectionCount = 1
		settings.ExtenderLimitFanOut = 3
		handlerId := server.NewId()
		for _, c := range []struct {
			address  string
			extender bool
			want     int
		}{
			{address: "192.0.2.10:40000", extender: true, want: 3},
			{address: "192.0.2.11:40000", want: 1},
			{address: "[2001:db8:80::9e:1]:40000", extender: true, want: 3},
			{address: "[2001:db8:80:1::10]:40000", want: 1},
		} {
			admitted := 0
			for range 5 {
				rateLimit, err := NewConnectionRateLimit(context.Background(), c.address, handlerId, settings)
				if err != nil {
					t.Fatal(err)
				}
				if rateLimit.Extender() != c.extender {
					t.Fatalf("%s: counted as an extender's %t, want %t", c.address, rateLimit.Extender(), c.extender)
				}
				if err, _ := rateLimit.Admit(); err == nil {
					admitted += 1
				}
			}
			if admitted != c.want {
				t.Errorf("%s: %d of 5 admitted, want %d", c.address, admitted, c.want)
			}
		}
	})
}

// The production settings know the directory's extenders and allow them the
// config's fan-out, 20 without a config that sets it.
func TestConnectHandlerSettingsKnowTheDirectorysExtenders(t *testing.T) {
	settings := DefaultConnectHandlerSettings().ConnectionRateLimitSettings
	if settings.ExtenderLimitFanOut != 20 || server.ExtenderLimitFanOut() != 20 {
		t.Errorf("extender limit fan-out %d, the process's %d, want 20", settings.ExtenderLimitFanOut, server.ExtenderLimitFanOut())
	}
	restore := model.Testing_SetKnownExtenderAddresses(netip.MustParseAddr("192.0.2.10"))
	defer restore()
	got := fmt.Sprint(settings.KnownExtender(netip.MustParseAddr("192.0.2.10")), settings.KnownExtender(netip.MustParseAddr("192.0.2.11")))
	if got != "true false" {
		t.Errorf("the directory's extender and another address are known: %s, want true false", got)
	}
}
