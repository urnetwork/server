package controller

// The compute staff kinds (CARCH-M12-01): compute_suspend, compute_resume and compute_hold read their bodies strictly, refuse what
// they cannot take before any act, run for a reviewer alone, carry the reviewer's id, and refuse in a binary without
// MG-C1. The acts themselves run on the private stores in computet3's compute_abuse_hold_t3_test.go.

import (
	"context"
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The acts a test sees, and what they answer.
type testAbuseComputeHoldActs struct {
	requests []*sidecarcontroller.ComputeAbuseHoldRequest
	kinds    []string
	reads    []operator.Id
	answer   *sidecarcontroller.ComputeAbuseHoldAnswer
	err      error
	// whether a chargeback suspends each network read, and the reviews asked with what they answer
	chargeback bool
	reviews    []*sidecarcontroller.ComputeChargebackReviewRequest
	reviewed   *sidecarcontroller.ComputeChargebackReviewAnswer
}

// Replaces the kinds' deps for the test, linked, with acts that record and answer as acts says.
func installTestAbuseComputeHoldActs(t *testing.T, linked bool) *testAbuseComputeHoldActs {
	saved := abuseComputeHoldDeps
	t.Cleanup(func() { abuseComputeHoldDeps = saved })
	acts := &testAbuseComputeHoldActs{}
	record := func(kind string) func(env operator.Env, ctx context.Context, settings *sidecarmodel.ComputeAbuseHoldSettings, request *sidecarcontroller.ComputeAbuseHoldRequest) (*sidecarcontroller.ComputeAbuseHoldAnswer, error) {
		return func(env operator.Env, ctx context.Context, settings *sidecarmodel.ComputeAbuseHoldSettings, request *sidecarcontroller.ComputeAbuseHoldRequest) (*sidecarcontroller.ComputeAbuseHoldAnswer, error) {
			if settings == nil || settings.ProjectionMaxAge <= 0 {
				t.Errorf("%s ran with settings %+v", kind, settings)
			}
			copied := *request
			acts.requests = append(acts.requests, &copied)
			acts.kinds = append(acts.kinds, kind)
			return acts.answer, acts.err
		}
	}
	abuseComputeHoldDeps.linked = func() bool { return linked }
	abuseComputeHoldDeps.env = func() operator.Env { return nil }
	abuseComputeHoldDeps.suspend = record("suspend")
	abuseComputeHoldDeps.resume = record("resume")
	abuseComputeHoldDeps.read = func(env operator.Env, ctx context.Context, networkId operator.Id) (*sidecarmodel.ComputeAbuseHold, error) {
		acts.reads = append(acts.reads, networkId)
		if acts.answer == nil {
			return nil, acts.err
		}
		return acts.answer.Hold, acts.err
	}
	abuseComputeHoldDeps.chargebackSuspended = func(env operator.Env, ctx context.Context, networkId operator.Id) (bool, error) {
		return acts.chargeback, acts.err
	}
	abuseComputeHoldDeps.chargebackReview = func(env operator.Env, ctx context.Context, settings *sidecarmodel.ComputeLedgerSettings, request *sidecarcontroller.ComputeChargebackReviewRequest) (*sidecarcontroller.ComputeChargebackReviewAnswer, error) {
		if settings == nil {
			t.Error("a review ran with no settings")
		}
		copied := *request
		acts.reviews = append(acts.reviews, &copied)
		return acts.reviewed, acts.err
	}
	return acts
}

// compute_suspend holds the network named for the reason named, as the reviewer; compute_resume ends it; each answers
// the hold's view, with no field the network's own.
func TestAbuseComputeKindsRunTheirActs(t *testing.T) {
	ctx := context.Background()
	acts := installTestAbuseComputeHoldActs(t, true)
	reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
	networkId := server.NewId()
	holdTime := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	acts.answer = &sidecarcontroller.ComputeAbuseHoldAnswer{
		Hold: &sidecarmodel.ComputeAbuseHold{
			NetworkId: operator.Id(networkId), Reason: sidecarmodel.ComputeAbuseHoldReasonMining,
			HoldStaffId: operator.Id(reviewer.ReviewerId), HoldTime: holdTime, Version: 1,
		},
		Changed: true, Projected: true, Enclaves: sidecarcontroller.ComputeAbuseHoldEnclavesNone,
	}
	result, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_suspend","network_id":"`+networkId.String()+`","reason":"mining"}`))
	if err != nil {
		t.Fatal(err)
	}
	view, ok := result.Result.(*AbuseStaffComputeHoldView)
	if result.Kind != AbuseStaffKindComputeSuspend || !ok || view.NetworkId != networkId || !view.Held || view.Reason != "mining" ||
		view.Version != 1 || view.HoldTimeMs != holdTime.UnixMilli() || view.ResumeTimeMs != 0 || !view.Changed || !view.Projected || view.Enclaves != "none" {
		t.Fatalf("the suspension answered %+v %+v", result, view)
	}
	request := acts.requests[0]
	if acts.kinds[0] != "suspend" || request.NetworkId != operator.Id(networkId) || request.Reason != sidecarmodel.ComputeAbuseHoldReasonMining ||
		request.StaffId != operator.Id(reviewer.ReviewerId) {
		t.Fatalf("the act was asked %+v", request)
	}

	resumeTime := holdTime.Add(time.Hour)
	resumeStaffId := operator.Id(reviewer.ReviewerId)
	acts.answer.Hold.ResumeTime, acts.answer.Hold.ResumeStaffId, acts.answer.Hold.Version = &resumeTime, &resumeStaffId, 2
	acts.answer.Enclaves = sidecarcontroller.ComputeAbuseHoldEnclavesUntouched
	result, err = AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_resume","network_id":"`+networkId.String()+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	view = result.Result.(*AbuseStaffComputeHoldView)
	if view.Held || view.Version != 2 || view.ResumeTimeMs != resumeTime.UnixMilli() || view.Enclaves != "untouched" || acts.kinds[1] != "resume" ||
		acts.requests[1].StaffId != operator.Id(reviewer.ReviewerId) {
		t.Fatalf("the resume answered %+v, asked %+v", view, acts.requests[1])
	}

	// a resume of a network never held answers no hold
	acts.answer = &sidecarcontroller.ComputeAbuseHoldAnswer{Projected: true, Enclaves: sidecarcontroller.ComputeAbuseHoldEnclavesUntouched}
	result, err = AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_resume","network_id":"`+server.NewId().String()+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if view := result.Result.(*AbuseStaffComputeHoldView); view.Held || view.Reason != "" || view.Version != 0 || view.Changed {
		t.Fatalf("a network never held answered %+v", view)
	}
}

// compute_hold, which support asks when a person's card sent them there, answers the hold as it stands with its reason
// and since when, for a network held, one whose hold ended and one never held, and acts on none.
func TestAbuseComputeHoldKindOnlyReads(t *testing.T) {
	ctx := context.Background()
	acts := installTestAbuseComputeHoldActs(t, true)
	reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
	networkId := server.NewId()
	holdTime := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	hold := &sidecarmodel.ComputeAbuseHold{
		NetworkId: operator.Id(networkId), Reason: sidecarmodel.ComputeAbuseHoldReasonSpam, HoldTime: holdTime, Version: 3,
	}
	ask := func() *AbuseStaffComputeHoldRead {
		t.Helper()
		result, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_hold","network_id":"`+networkId.String()+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return result.Result.(*AbuseStaffComputeHoldRead)
	}
	if view := ask(); *view != (AbuseStaffComputeHoldRead{NetworkId: networkId}) {
		t.Fatalf("a network never held answered %+v", view)
	}
	acts.answer = &sidecarcontroller.ComputeAbuseHoldAnswer{Hold: hold}
	want := AbuseStaffComputeHoldRead{NetworkId: networkId, Held: true, Reason: "spam", Version: 3, HoldTimeMs: holdTime.UnixMilli()}
	if view := ask(); *view != want {
		t.Fatalf("a held network answered %+v", view)
	}
	resumeTime := holdTime.Add(time.Hour)
	hold.ResumeTime = &resumeTime
	want.Held, want.ResumeTimeMs = false, resumeTime.UnixMilli()
	if view := ask(); *view != want {
		t.Fatalf("a network whose hold ended answered %+v", view)
	}
	acts.chargeback, want.ChargebackSuspended = true, true
	if view := ask(); *view != want {
		t.Fatalf("a network a chargeback suspends answered %+v", view)
	}
	if len(acts.requests) != 0 || len(acts.reads) != 4 || acts.reads[0] != operator.Id(networkId) {
		t.Fatalf("the reads asked %v and acted %v", acts.reads, acts.kinds)
	}
	acts.err = errors.New("the store did not answer")
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_hold","network_id":"`+networkId.String()+`"}`)); err == nil {
		t.Fatal("a store that did not answer was read as no hold")
	}
}

// What the kinds cannot take is refused invalid before any act; a role other than reviewer is refused; a binary
// without MG-C1 refuses, as does an act's own refusal of its arguments.
func TestAbuseComputeKindsRefuseBeforeActing(t *testing.T) {
	ctx := context.Background()
	acts := installTestAbuseComputeHoldActs(t, true)
	reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
	networkId := server.NewId().String()
	for _, body := range []string{
		`{"kind":"compute_suspend","network_id":"` + networkId + `"}`,
		`{"kind":"compute_suspend","network_id":"` + networkId + `","reason":"none"}`,
		`{"kind":"compute_suspend","network_id":"` + networkId + `","reason":"Mining"}`,
		`{"kind":"compute_suspend","network_id":"not an id","reason":"mining"}`,
		`{"kind":"compute_suspend","network_id":"00000000-0000-0000-0000-000000000000","reason":"mining"}`,
		`{"kind":"compute_suspend","reason":"mining"}`,
		`{"kind":"compute_suspend","network_id":"` + networkId + `","reason":"mining","enclaves":"keep"}`,
		`{"kind":"compute_resume"}`,
		`{"kind":"compute_resume","network_id":"` + networkId + `","reason":"mining"}`,
		`{"kind":"compute_resume","network_id":"` + networkId + `","review":"case-17"}`,
		`{"kind":"compute_resume","network_id":"` + networkId + `","chargeback":"yes","review":"case-17"}`,
		`{"kind":"compute_resume","network_id":"not an id","chargeback":true,"review":"case-17"}`,
		`{"kind":"compute_hold"}`,
		`{"kind":"compute_hold","network_id":"` + networkId + `","chargeback":true}`,
		`{"kind":"compute_hold","network_id":"` + networkId + `","reason":"mining"}`,
	} {
		if _, err := AbuseStaffAction(ctx, reviewer, []byte(body)); !errors.Is(err, ErrAbuseStaffRequestInvalid) {
			t.Errorf("%s: %v", body, err)
		}
	}
	legal := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleLegal, AbuseStaffRoleEngineering}}
	for _, body := range []string{
		`{"kind":"compute_suspend","network_id":"` + networkId + `","reason":"takedown"}`,
		`{"kind":"compute_resume","network_id":"` + networkId + `"}`,
		`{"kind":"compute_resume","network_id":"` + networkId + `","chargeback":true,"review":"case-17"}`,
		`{"kind":"compute_hold","network_id":"` + networkId + `"}`,
	} {
		if _, err := AbuseStaffAction(ctx, legal, []byte(body)); !errors.Is(err, ErrAbuseStaffRoleRefused) {
			t.Errorf("legal ran %s: %v", body, err)
		}
	}
	if 0 < len(acts.requests)+len(acts.reads)+len(acts.reviews) {
		t.Fatalf("a refused request acted: %v, or read: %v", acts.kinds, acts.reads)
	}
	acts.err = sidecarmodel.ErrComputeAbuseHoldArgs
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_resume","network_id":"`+networkId+`"}`)); !errors.Is(err, ErrAbuseStaffRequestInvalid) {
		t.Errorf("an act's refusal of its arguments: %v", err)
	}
	acts.err = errors.New("the store did not answer")
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_resume","network_id":"`+networkId+`"}`)); err == nil || errors.Is(err, ErrAbuseStaffRequestInvalid) {
		t.Errorf("a store's failure: %v", err)
	}

	unlinked := installTestAbuseComputeHoldActs(t, false)
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_suspend","network_id":"`+networkId+`","reason":"spam"}`)); !errors.Is(err, ErrAbuseComputeHoldUnlinked) {
		t.Errorf("a binary without MG-C1: %v", err)
	}
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_hold","network_id":"`+networkId+`"}`)); !errors.Is(err, ErrAbuseComputeHoldUnlinked) {
		t.Errorf("a read in a binary without MG-C1: %v", err)
	}
	if _, err := AbuseStaffAction(ctx, reviewer, []byte(`{"kind":"compute_resume","network_id":"`+networkId+`","chargeback":true,"review":"case-17"}`)); !errors.Is(err, ErrAbuseComputeHoldUnlinked) {
		t.Errorf("a review in a binary without MG-C1: %v", err)
	}
	if 0 < len(unlinked.requests)+len(unlinked.reads)+len(unlinked.reviews) {
		t.Fatal("a binary without MG-C1 acted")
	}
}

// compute_resume with chargeback ends the chargebacks' suspension alone, as the reviewer and under the review's reference,
// and answers how many it ended and the state after; a reference the ledger refuses is a refused request.
func TestAbuseComputeResumeReviewsAChargeback(t *testing.T) {
	ctx := context.Background()
	acts := installTestAbuseComputeHoldActs(t, true)
	reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
	networkId := server.NewId()
	body := []byte(`{"kind":"compute_resume","network_id":"` + networkId.String() + `","chargeback":true,"review":" case-17 "}`)
	acts.reviewed = &sidecarcontroller.ComputeChargebackReviewAnswer{ReviewedCount: 1, State: sidecarmodel.ComputeAccountStateActive}
	result, err := AbuseStaffAction(ctx, reviewer, body)
	if err != nil {
		t.Fatal(err)
	}
	want := AbuseStaffComputeChargebackView{NetworkId: networkId, Reviewed: 1, State: "active"}
	if view, ok := result.Result.(*AbuseStaffComputeChargebackView); !ok || *view != want {
		t.Fatalf("the review answered %+v", result.Result)
	}
	asked := sidecarcontroller.ComputeChargebackReviewRequest{NetworkId: operator.Id(networkId), StaffId: operator.Id(reviewer.ReviewerId), Reference: "case-17"}
	if len(acts.requests) != 0 || len(acts.reviews) != 1 || *acts.reviews[0] != asked {
		t.Fatalf("the review was asked %+v, and the hold %v", acts.reviews, acts.kinds)
	}
	// a network never credited has no state
	acts.reviewed = &sidecarcontroller.ComputeChargebackReviewAnswer{}
	if result, err = AbuseStaffAction(ctx, reviewer, body); err != nil || *result.Result.(*AbuseStaffComputeChargebackView) != (AbuseStaffComputeChargebackView{NetworkId: networkId}) {
		t.Fatalf("a network never credited answered %+v, %v", result, err)
	}
	acts.err = sidecarmodel.ErrComputeLotArgs
	if _, err := AbuseStaffAction(ctx, reviewer, body); !errors.Is(err, ErrAbuseStaffRequestInvalid) {
		t.Errorf("a reference the ledger refused: %v", err)
	}
	acts.err = errors.New("the store did not answer")
	if _, err := AbuseStaffAction(ctx, reviewer, body); err == nil || errors.Is(err, ErrAbuseStaffRequestInvalid) {
		t.Errorf("a store's failure: %v", err)
	}
}
