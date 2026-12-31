package controller

// The pages and the counts of GET /network/provider-status without a
// database: which queries answer a page, what a page leaves out, which are
// refused, and that the providers are answered with and without counts. The
// reads are faked (newProviderStatusQueryTestReads).

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// The answer to args in the form they ask for, as JSON.
func testingProviderStatusArgsJson(t *testing.T, args GetProviderStatusArgs, clientSession *session.ClientSession) string {
	t.Helper()
	var answer any
	var err error
	if args.Format == ProviderStatusFormatCompact {
		answer, err = GetProviderStatusCompact(&args, clientSession)
	} else {
		answer, err = GetProviderStatusWithArgs(&args, clientSession)
	}
	if err != nil {
		t.Fatal(err)
	}
	return testingProviderStatusQueryJson(t, answer)
}

// limit or cursor answers a page: the providers in the page's own order, the
// caller's client not first, with fresh appearances and next_cursor, and
// without truncated, total_clients or the network's data, which are the
// network's answer's. No limit is the default page, and the cursor names the
// client the page starts after. The compact form is the same page.
func TestProviderStatusQueryAnswersAPage(t *testing.T) {
	reads := newProviderStatusQueryTestReads(t)
	network := newProviderStatusQueryTestNetwork(reads)
	callerSession := testingProviderStatusQuerySession(network.networkId, &network.callerClientId)
	afterClientId := server.NewId()
	cursor := model.EncodeProviderStatusCursor(network.networkId, afterClientId)
	nextCursor := model.EncodeProviderStatusCursor(network.networkId, network.callerClientId)

	for _, test := range []struct {
		args GetProviderStatusArgs
		page providerStatusPageArgs
	}{
		{GetProviderStatusArgs{Limit: "2"}, providerStatusPageArgs{Limit: 2}},
		{GetProviderStatusArgs{Limit: "1"}, providerStatusPageArgs{Limit: 1}},
		{GetProviderStatusArgs{Limit: "100", Cursor: cursor}, providerStatusPageArgs{AfterClientId: afterClientId, Limit: 100}},
		{GetProviderStatusArgs{Cursor: cursor}, providerStatusPageArgs{AfterClientId: afterClientId, Limit: model.DefaultListPageLimit}},
		{GetProviderStatusArgs{Limit: "2", Counts: "false"}, providerStatusPageArgs{Limit: 2}},
	} {
		for _, last := range []bool{false, true} {
			reads.page = &model.ProviderStatusesPage{
				Providers: []*model.ProviderStatus{
					testingQueryProviderStatus(network.providerClientId, model.ProviderStatusReasonNone),
					testingQueryProviderStatus(network.callerClientId, model.ProviderStatusReasonEgressWarmingUp),
				},
				NextCursor: nextCursor,
			}
			if last {
				reads.page.NextCursor = ""
			}
			reads.pageReads = nil
			reads.histogramReads = nil
			result, err := GetProviderStatusWithArgs(&test.args, callerSession)
			if err != nil {
				t.Fatal(err)
			}
			clientIds := []server.Id{}
			for _, status := range result.Providers {
				clientIds = append(clientIds, status.ClientId)
				if status.Appearances == nil {
					t.Fatalf("%+v: no appearances", test.args)
				}
			}
			if !slices.Equal(clientIds, []server.Id{network.providerClientId, network.callerClientId}) || result.NextCursor != reads.page.NextCursor {
				t.Fatalf("%+v: providers %v, next_cursor %q", test.args, clientIds, result.NextCursor)
			}
			if !slices.Equal(reads.pageReads, []providerStatusPageArgs{test.page}) || len(reads.histogramReads) != 1 {
				t.Fatalf("%+v: pages read %+v, want %+v; %d histogram reads", test.args, reads.pageReads, test.page, len(reads.histogramReads))
			}
			compactArgs := test.args
			compactArgs.Format = ProviderStatusFormatCompact
			for _, args := range []GetProviderStatusArgs{test.args, compactArgs} {
				pageJson := testingProviderStatusArgsJson(t, args, callerSession)
				for _, key := range []string{`"truncated"`, `"total_clients"`, `"provided"`, `"counts"`, `"error"`} {
					if strings.Contains(pageJson, key) {
						t.Fatalf("%+v: a page has %s: %s", args, key, pageJson)
					}
				}
				if strings.Contains(pageJson, `"next_cursor":"`+nextCursor+`"`) == last || strings.Contains(pageJson, `"next_cursor"`) == last {
					t.Fatalf("%+v: last page %t: %s", args, last, pageJson)
				}
			}
		}
	}
	if reads.networkReads != 0 || reads.countReads != 0 {
		t.Fatalf("a page read the network's answer %d times and the counts %d times", reads.networkReads, reads.countReads)
	}
}

// A limit out of its range, a cursor of another network, counts other than
// true and false, and one client with any of them are refused with no
// providers, and read nothing.
func TestProviderStatusQueryRefusesPagesAndCounts(t *testing.T) {
	reads := newProviderStatusQueryTestReads(t)
	network := newProviderStatusQueryTestNetwork(reads)
	callerSession := testingProviderStatusQuerySession(network.networkId, &network.callerClientId)
	clientId := network.callerClientId.String()
	cursor := model.EncodeProviderStatusCursor(network.networkId, network.callerClientId)
	otherCursor := model.EncodeProviderStatusCursor(network.otherNetworkId, network.callerClientId)

	for _, test := range []struct {
		args    GetProviderStatusArgs
		message string
	}{
		{GetProviderStatusArgs{Limit: "0"}, "Invalid limit."},
		{GetProviderStatusArgs{Limit: "-1"}, "Invalid limit."},
		{GetProviderStatusArgs{Limit: "101"}, "Invalid limit."},
		{GetProviderStatusArgs{Limit: "10000000000000000000"}, "Invalid limit."},
		{GetProviderStatusArgs{Limit: "all", Cursor: cursor}, "Invalid limit."},
		{GetProviderStatusArgs{Cursor: otherCursor}, "Invalid cursor."},
		{GetProviderStatusArgs{Limit: "10", Cursor: otherCursor, Counts: "true"}, "Invalid cursor."},
		{GetProviderStatusArgs{Cursor: clientId}, "Invalid cursor."},
		{GetProviderStatusArgs{Counts: "1"}, "Invalid counts."},
		{GetProviderStatusArgs{Counts: "TRUE", Limit: "10"}, "Invalid counts."},
		{GetProviderStatusArgs{ClientId: clientId, Limit: "10"}, "client_id can't be combined with limit, cursor or counts."},
		{GetProviderStatusArgs{ClientId: clientId, Cursor: cursor}, "client_id can't be combined with limit, cursor or counts."},
		{GetProviderStatusArgs{ClientId: clientId, Counts: "true"}, "client_id can't be combined with limit, cursor or counts."},
	} {
		compactArgs := test.args
		compactArgs.Format = ProviderStatusFormatCompact
		for _, args := range []GetProviderStatusArgs{test.args, compactArgs} {
			if answerJson, want := testingProviderStatusArgsJson(t, args, callerSession), `{"providers":[],"error":{"message":"`+test.message+`"}}`; answerJson != want {
				t.Errorf("%+v: %s, want %s", args, answerJson, want)
			}
		}
	}
	if reads.networkReads != 0 || len(reads.pageReads) != 0 || reads.countReads != 0 || len(reads.clientReads) != 0 {
		t.Fatalf("refused queries read the network %d times, pages %v, counts %d times, clients %v", reads.networkReads, reads.pageReads, reads.countReads, reads.clientReads)
	}

	// counts=false is no counts, for one client too
	if answerJson := testingProviderStatusArgsJson(t, GetProviderStatusArgs{ClientId: clientId, Counts: "false"}, callerSession); strings.Contains(answerJson, `"error"`) || !strings.Contains(answerJson, clientId) {
		t.Fatalf("one client with counts=false: %s", answerJson)
	}
}

// counts=true adds the counts to the network's answer and to a page, in both
// forms, and changes nothing else of them. While no count is ready the same
// answer comes without them, never an error.
func TestProviderStatusCountsComeBesideTheProviders(t *testing.T) {
	reads := newProviderStatusQueryTestReads(t)
	network := newProviderStatusQueryTestNetwork(reads)
	callerSession := testingProviderStatusQuerySession(network.networkId, &network.callerClientId)
	totalClients := 40
	networkResult := &GetProviderStatusResult{
		Providers:    []*model.ProviderStatus{testingQueryProviderStatus(network.callerClientId, model.ProviderStatusReasonNone)},
		Truncated:    true,
		TotalClients: &totalClients,
	}
	reads.networkResult = networkResult
	reads.page = &model.ProviderStatusesPage{
		Providers:  []*model.ProviderStatus{testingQueryProviderStatus(network.providerClientId, model.ProviderStatusReasonNone)},
		NextCursor: "next",
	}
	countsJson := `,"counts":{"providers":40,"truncated":false,"reason_codes":{"none":30,"withheld":10},"evaluate_time":"2026-10-28T12:00:00Z"}`

	for _, args := range []GetProviderStatusArgs{
		{},
		{Format: ProviderStatusFormatCompact},
		{Limit: "1"},
		{Limit: "1", Format: ProviderStatusFormatCompact},
	} {
		without := testingProviderStatusArgsJson(t, args, callerSession)
		args.Counts = "true"

		reads.countReads = 0
		reads.counts = &model.ProviderStatusCounts{
			Providers: 40,
			ReasonCodes: map[string]int{
				model.ProviderStatusCodeNone:     30,
				model.ProviderStatusCodeWithheld: 10,
			},
			EvaluateTime: providerStatusQueryTestNow,
		}
		reads.countsErr = nil
		with := testingProviderStatusArgsJson(t, args, callerSession)
		if strings.Count(with, countsJson) != 1 || strings.Replace(with, countsJson, "", 1) != without {
			t.Fatalf("%+v: with counts %s, without %s", args, with, without)
		}

		reads.counts = nil
		reads.countsErr = errors.New("no count is ready")
		if notReady := testingProviderStatusArgsJson(t, args, callerSession); notReady != without {
			t.Fatalf("%+v: while no count is ready %s, want %s", args, notReady, without)
		}
		if reads.countReads != 2 {
			t.Fatalf("%+v: %d count reads", args, reads.countReads)
		}
	}
	if networkResult.Counts != nil {
		t.Fatal("the counts were written to the network's own answer")
	}
}

// The counts are bounded as documented: an answer waits longer for them than
// the cache waits before it answers the last count, and far less than a count
// may take; and what the cache is told of a count that did not finish makes it
// answer the last count, 503 without one.
func TestProviderStatusCountsFillErrorsAnswerTheLastCount(t *testing.T) {
	if providerStatusCountsWaitLimit <= 5*time.Second || model.ProviderStatusCountTimeout <= providerStatusCountsWaitLimit {
		t.Fatalf("an answer waits %s for a count of up to %s", providerStatusCountsWaitLimit, model.ProviderStatusCountTimeout)
	}
	for _, test := range []struct {
		err  error
		want error
	}{
		{model.ErrProviderStatusCountTimeout, router.NewCacheFillEndedError()},
		{model.ErrProviderStatusCountBusy, router.NewCacheFillUnavailableError()},
		{errors.New("a lost connection"), router.NewCacheFillUnavailableError()},
	} {
		if err := providerStatusCountsFillError(test.err); !reflect.DeepEqual(err, test.want) || !strings.HasPrefix(err.Error(), "503 ") {
			t.Errorf("%v: %#v, want %#v", test.err, err, test.want)
		}
	}
}

// A page, its place and its size, and the counts are each part of the scope
// of an answer's entity tag, and a query without them keeps the scope it had
// before they existed.
func TestProviderStatusEntityScopeOfPagesAndCounts(t *testing.T) {
	networkId := server.NewId()
	cursor := model.EncodeProviderStatusCursor(networkId, server.NewId())
	otherCursor := model.EncodeProviderStatusCursor(networkId, server.NewId())
	scopes := map[string]GetProviderStatusArgs{}
	for _, args := range []GetProviderStatusArgs{
		{},
		{Format: ProviderStatusFormatCompact},
		{Counts: "true"},
		{Counts: "true", Format: ProviderStatusFormatCompact},
		{Limit: "10"},
		{Limit: "20"},
		{Limit: "10", Counts: "true"},
		{Limit: "10", Format: ProviderStatusFormatCompact},
		{Cursor: cursor},
		{Cursor: otherCursor},
		{Cursor: cursor, Limit: "10"},
		{Cursor: "10"},
		{Counts: "10"},
		{ClientId: "10"},
	} {
		scope := ProviderStatusEntityScope(&args)
		if other, ok := scopes[scope]; ok {
			t.Errorf("%+v and %+v share the scope %q", args, other, scope)
		}
		scopes[scope] = args
	}
	for _, args := range []GetProviderStatusArgs{{}, {Counts: "false"}} {
		if scope := ProviderStatusEntityScope(&args); scope != "client_id=&format=full" {
			t.Errorf("%+v: scope %q", args, scope)
		}
	}
}
