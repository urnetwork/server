//go:build sidecar_pending

// Provider questions on real ledger, projection, booking and replay paths.
package computet3

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The view reads operations while pending, then exactly one booked row per
// settlement, and the same provider totals regardless of the booking handoff.
func (self *computeT3Direct) checkOverrunView(memberId *operator.Id, want int) {
	self.t3.t.Helper()
	db, err := self.t3.env.Db()
	if err != nil {
		self.t3.t.Fatal(err)
	}
	err = db.Tx(self.t3.ctx, func(tx operator.DbTx) error {
		cutoff := time.Now().UTC().Add(-24 * time.Hour)
		items, counts, sums, err := model.ComputeOverrunItemsInTx(self.t3.ctx, tx, &model.ComputeOverrunFilter{
			NetworkId: self.networkId, MemberId: memberId, Since: cutoff, WindowStart: cutoff, Limit: 10,
		})
		if err != nil {
			return err
		}
		if len(items) != want || counts[2] != int64(want) || sums[2] != int64(want)*computeT3Usd(1) {
			self.t3.t.Fatalf("items %d counts %v sums %v", len(items), counts, sums)
		}
		for _, item := range items {
			if item.BindingBudget != "agent_day" || item.AmountNanoUsd != computeT3Usd(4) || item.OverrunNanoUsd != computeT3Usd(1) || item.AgentId == nil || item.MemberId == nil || *item.MemberId != self.memberId || item.DeclaredId != self.catalogId || item.CatalogId != "engy-glm-5.2-pro" {
				self.t3.t.Fatalf("overrun %+v", item)
			}
		}
		return nil
	}, operator.DbIsolationRepeatableRead, operator.DbReadOnly)
	if err != nil {
		self.t3.t.Fatal(err)
	}
}

// A missing cache cannot lift a pause. A delayed update cannot undo Keep.
func TestDirectOverrunQuestionSurvivesBookingAndRebuild(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		clocked := newComputeT3Clocked(t3, time.Now().UTC())
		t3.env = clocked.env
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(30))
		receipt := computeT3DirectReceipt{servedModelId: "glm-5.2-pro", chargeNanoUsd: computeT3Usd(4)}
		// The daily limit binds at $3, below the provider's $4 worst case.
		admit := func() *controller.ComputeHoldAnswer {
			agentId := server.NewId()
			request := direct.request(computeT3Usd(.05), computeT3Usd(4), []*model.ComputeBudgetLine{
				{SubjectId: agentId, Budget: model.ComputeBudgetAgent, Period: model.ComputeBudgetPeriodDay, CapNanoUsd: computeT3Usd(3)},
			})
			request.AgentId = &agentId
			return direct.admitDirect(request)
		}
		first := admit()
		direct.settleDirect(first.OpKey, receipt)
		direct.settleDirect(first.OpKey, receipt)
		direct.checkOverrunView(&direct.memberId, 1)
		if !direct.allowed() {
			t.Fatal("paused after replay")
		}
		second := admit()
		direct.settleDirect(second.OpKey, receipt)
		if direct.allowed() {
			t.Fatal("provider was not paused")
		}
		if allowed, err := controller.ComputeDirectAllowed(t3.env, t3.ctx, direct.settings, direct.networkId, 3); err != nil || !allowed {
			t.Fatalf("other provider allowed %v: %v", allowed, err)
		}
		direct.dropCache()
		if direct.allowed() {
			t.Fatal("cache loss lifted pause")
		}
		if rebuilt, err := controller.ComputeRebuild(t3.env, t3.ctx, direct.settings, direct.networkId, direct.budgets()); err != nil || !rebuilt {
			t.Fatalf("rebuild %v: %v", rebuilt, err)
		}
		checkProjection := func(paused string) {
			t.Helper()
			fields, err := t3.redis.HashGetAll(t3.ctx, model.ComputeProjectionKey(direct.networkId))
			if err != nil || string(fields["provider_paused:2"]) != paused {
				t.Fatalf("projected pause %q: %v", fields["provider_paused:2"], err)
			}
		}
		checkProjection("1")
		// a device that asks again is told the same overrun and the budget it ran past while the row stands (QD-1976,
		// QD-1979); the booking deletes the row, and the charge then names both
		replay := func(hold *controller.ComputeHoldAnswer) *controller.ComputeSettleAnswer {
			t.Helper()
			answer, err := controller.ComputeSettle(t3.env, t3.ctx, direct.settings, &controller.ComputeSettleRequest{
				NetworkId: direct.networkId, OpKey: hold.OpKey, Path: model.ComputeHoldPathDirect, Outcome: computeT3Outcome(receipt.chargeNanoUsd),
			})
			if err != nil {
				t.Fatalf("replay a settlement: %v", err)
			}
			return answer
		}
		for _, hold := range []*controller.ComputeHoldAnswer{first, second} {
			if answer := replay(hold); answer.State != controller.ComputeSettleRepeat || answer.OverrunNanoUsd != computeT3Usd(1) || answer.BindingBudget != "agent_day" {
				t.Fatalf("the replay before the booking: %+v", answer)
			}
		}
		if result := direct.book(); result.BookedCount != 2 {
			t.Fatalf("booked %+v", result)
		}
		for _, hold := range []*controller.ComputeHoldAnswer{first, second} {
			if answer := replay(hold); answer.State != controller.ComputeSettleGone {
				t.Fatalf("the replay after the booking: %+v", answer)
			}
		}
		direct.checkOverrunView(&direct.memberId, 2)
		if got := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id=$1 AND binding_budget='agent_day'`, direct.networkId); got != 2 {
			t.Fatalf("booked %d limiting budgets", got)
		}
		other := server.NewId()
		direct.checkOverrunView(&other, 0)
		coretest.SetGlobalEnv(t, t3.env)
		owner := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: direct.networkId, SidecarId: &direct.sidecarId, MemberId: &direct.memberId, Consented: true, Role: bridge.MemberRole_MEMBER_ROLE_OWNER}
		member := *owner
		member.Role = bridge.MemberRole_MEMBER_ROLE_MEMBER
		member.MemberId = &other
		action := func(caller *handler.ComputeApiCaller, method string, body string, want int) *sidecar.ComputeOverrunsView {
			t.Helper()
			for _, route := range handler.ComputeApiRoutes(nil) {
				if route.Method != method || route.Path != "/compute/overruns" {
					continue
				}
				answer := route.Serve(t3.ctx, caller, nil, []byte(body))
				if answer.Status != want {
					t.Fatalf("%s expected %d got %d: %s", method, want, answer.Status, answer.Body)
				}
				view := &sidecar.ComputeOverrunsView{}
				if err := json.Unmarshal(answer.Body, view); err != nil {
					t.Fatal(err)
				}
				return view
			}
			t.Fatal("missing provider questions route")
			return nil
		}
		if view := action(owner, http.MethodGet, "", http.StatusOK); !view.CanAnswer || len(view.Overruns) != 2 || len(view.Providers) != 2 || !view.Providers[0].Open || view.Providers[0].State != "paused" {
			t.Fatalf("owner view %+v", view)
		}
		if view := action(&member, http.MethodGet, "", http.StatusOK); view.CanAnswer || len(view.Overruns) != 0 || len(view.Providers) != 2 || !view.Providers[0].Open || view.Providers[0].Count != 0 {
			t.Fatalf("other member view %+v", view)
		}
		// Without a membership projection the authenticated binding scopes charges.
		community := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: direct.networkId, SidecarId: &direct.sidecarId, Community: true}
		if view := action(community, http.MethodGet, "", http.StatusOK); !view.CanAnswer || len(view.Overruns) != 2 || view.Providers[0].Count != 2 {
			t.Fatalf("Community caller's own overruns %+v", view)
		}
		community.SidecarId = &other
		if view := action(community, http.MethodGet, "", http.StatusOK); len(view.Overruns) != 0 || view.Providers[0].Count != 0 || view.Providers[0].OverrunNanoUsd != 0 || view.Providers[0].State != "paused" {
			t.Fatalf("another Community binding saw charges %+v", view)
		}
		const keep = `{"provider":"engy","revision":2,"answer":"keep"}`
		community.Tagged = true
		action(community, http.MethodGet, "", http.StatusForbidden)
		action(community, http.MethodPost, keep, http.StatusForbidden)
		action(&member, http.MethodPost, keep, http.StatusForbidden)
		action(owner, http.MethodPost, keep, http.StatusOK)
		action(owner, http.MethodPost, keep, http.StatusOK)
		action(owner, http.MethodPost, `{"provider":"engy","revision":2,"answer":"stop"}`, http.StatusConflict)
		if view := action(&member, http.MethodGet, "", http.StatusOK); view.Providers[0].State != "kept" || view.Providers[0].AnsweredBy != nil {
			t.Fatalf("member sees private answer %+v", view)
		}
		decision := &model.ComputeOverrunDecision{NetworkId: direct.networkId, Provider: 2, SidecarId: direct.sidecarId, Revision: 2, Answer: "keep"}
		for range 2 {
			if err := controller.ComputeAnswerOverrun(t3.env, t3.ctx, decision); err != nil {
				t.Fatal(err)
			}
		}
		if !direct.allowed() {
			t.Fatal("kept provider paused")
		}
		if err := model.ComputeOverrunProject(t3.env, t3.ctx, direct.networkId, 2, 2, true); err != nil {
			t.Fatal(err)
		}
		checkProjection("")
		for _, metric := range []struct {
			name  string
			label string
			want  float64
		}{
			{name: "settled_total", label: "engy-glm-5.2-pro", want: 2},
			{name: "mismatches_total", label: "engy-glm-5.2-pro", want: 2},
			{name: "overruns_total", label: "engy-glm-5.2-pro", want: 2},
			{name: "overrun_nano_usd_total", label: "engy-glm-5.2-pro", want: 2_000_000_000},
			{name: "overrun_answers_total", label: "pause", want: 1},
			{name: "overrun_answers_total", label: "keep", want: 1},
		} {
			if got := clocked.metrics.Value("urnetwork_compute_direct_"+metric.name, "engy", metric.label); got != metric.want {
				t.Errorf("%s %s got %v want %v", metric.name, metric.label, got, metric.want)
			}
		}
		if violations := clocked.metrics.Violations(); len(violations) > 0 {
			t.Errorf("metric violations %v", violations)
		}
		decision.Answer = "stop"
		if err := controller.ComputeAnswerOverrun(t3.env, t3.ctx, decision); !errors.Is(err, model.ErrComputeOverrunConflict) {
			t.Fatalf("stale stop: %v", err)
		}
		if got := t3.queryInt(`SELECT overrun_count FROM compute_overrun_question WHERE network_id=$1 AND provider=2`, direct.networkId); got != 2 {
			t.Fatalf("durable count %d", got)
		}
	})
}
