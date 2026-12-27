package controller

// The staff's acts in the cases about network names (model/network_name_staff_model.go; sidecar DESIGN-NAMES.md section
// 5), as kinds of POST /abuse/action. The names agent (role names_agent) checks, asks, writes and notifies, and holds a
// name still or hides it for a day; every decision and every review takes a reviewer, who is a person, and an appeal
// another one. `sidecarctl abuse names_*` is their client.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type NetworkNameStaffClaimView struct {
	ClaimId           string `json:"claim_id"`
	NetworkName       string `json:"network_name"`
	ClaimantNetworkId string `json:"claimant_network_id"`
	HolderNetworkId   string `json:"holder_network_id,omitempty"`
	XHandle           string `json:"x_handle"`
	XAccountTimeMs    int64  `json:"x_account_time_ms"`
	State             string `json:"state"`
	Reason            string `json:"reason,omitempty"`
	Objected          bool   `json:"objected"`
	CaseId            string `json:"case_id,omitempty"`
	CreateTimeMs      int64  `json:"create_time_ms"`
	MoveTimeMs        int64  `json:"move_time_ms,omitempty"`
	CheckTimeMs       int64  `json:"check_time_ms"`
	EndTimeMs         int64  `json:"end_time_ms,omitempty"`
}

type NetworkNameStaffCaseView struct {
	CaseId            string `json:"case_id"`
	Kind              string `json:"kind"`
	NetworkName       string `json:"network_name"`
	State             string `json:"state"`
	Reason            string `json:"reason,omitempty"`
	Category          string `json:"category,omitempty"`
	HolderNetworkId   string `json:"holder_network_id,omitempty"`
	ClaimantNetworkId string `json:"claimant_network_id,omitempty"`
	CreateTimeMs      int64  `json:"create_time_ms"`
	NoticeTimeMs      int64  `json:"notice_time_ms,omitempty"`
	AnswerTimeMs      int64  `json:"answer_time_ms,omitempty"`
	DecideTimeMs      int64  `json:"decide_time_ms,omitempty"`
	Decision          string `json:"decision,omitempty"`
	DecisionReason    string `json:"decision_reason,omitempty"`
	DecisionTimeMs    int64  `json:"decision_time_ms,omitempty"`
	MoveTimeMs        int64  `json:"move_time_ms,omitempty"`
	MovedTimeMs       int64  `json:"moved_time_ms,omitempty"`
	AppealTimeMs      int64  `json:"appeal_time_ms,omitempty"`
	AppealBy          string `json:"appeal_by,omitempty"`
	AppealDecision    string `json:"appeal_decision,omitempty"`
	ReviewTimeMs      int64  `json:"review_time_ms,omitempty"`
	CloseTimeMs       int64  `json:"close_time_ms,omitempty"`
}

type NetworkNameStaffRestrictionView struct {
	CaseId       string `json:"case_id"`
	NetworkName  string `json:"network_name"`
	Kind         string `json:"kind"`
	SetBy        string `json:"set_by"`
	CreateTimeMs int64  `json:"create_time_ms"`
	ExpireTimeMs int64  `json:"expire_time_ms,omitempty"`
}

type NetworkNameStaffQueueResult struct {
	Cases []*NetworkNameStaffCaseView `json:"cases"`
	// the claims by an X account that wait
	Claims []*NetworkNameStaffClaimView `json:"claims"`
	// those that moved a name and nobody has looked at
	Moved []*NetworkNameStaffClaimView `json:"moved"`
	// what holds or hides a name for a day, until a reviewer says so
	Interim []*NetworkNameStaffRestrictionView `json:"interim"`
}

type NetworkNameStaffEntryView struct {
	CreateTimeMs int64    `json:"create_time_ms"`
	Author       string   `json:"author"`
	AuthorId     string   `json:"author_id,omitempty"`
	Kind         string   `json:"kind"`
	Audience     string   `json:"audience"`
	Text         string   `json:"text,omitempty"`
	Links        []string `json:"links,omitempty"`
}

type NetworkNameStaffReportView struct {
	CreateTimeMs int64    `json:"create_time_ms"`
	Category     string   `json:"category"`
	Place        string   `json:"place"`
	Text         string   `json:"text,omitempty"`
	Links        []string `json:"links,omitempty"`
	HasAddress   bool     `json:"has_address"`
}

type NetworkNameStaffHistoryView struct {
	CreateTimeMs  int64  `json:"create_time_ms"`
	Cause         string `json:"cause"`
	FromNetworkId string `json:"from_network_id,omitempty"`
	ToNetworkId   string `json:"to_network_id,omitempty"`
}

type NetworkNameStaffCaseResult struct {
	NetworkNameStaffCaseView
	Ground           string                             `json:"ground,omitempty"`
	Mark             string                             `json:"mark,omitempty"`
	MarkOffice       string                             `json:"mark_office,omitempty"`
	MarkNumber       string                             `json:"mark_number,omitempty"`
	Links            []string                           `json:"links,omitempty"`
	ClaimantName     string                             `json:"claimant_name,omitempty"`
	Represents       string                             `json:"represents,omitempty"`
	ContactEmail     string                             `json:"contact_email,omitempty"`
	ProfileToken     string                             `json:"profile_token,omitempty"`
	AppealText       string                             `json:"appeal_text,omitempty"`
	AppealReason     string                             `json:"appeal_reason,omitempty"`
	CurrentNetworkId string                             `json:"current_network_id,omitempty"`
	Claim            *NetworkNameStaffClaimView         `json:"claim,omitempty"`
	Entries          []*NetworkNameStaffEntryView       `json:"entries"`
	Reports          []*NetworkNameStaffReportView      `json:"reports"`
	Restrictions     []*NetworkNameStaffRestrictionView `json:"restrictions"`
	History          []*NetworkNameStaffHistoryView     `json:"history"`
}

type NetworkNameStaffResult struct {
	Done bool `json:"done"`
}

func networkNameStaffIdText(id *server.Id) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func networkNameStaffMs(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

func networkNameStaffClaimViews(claims []*model.NetworkNameClaim) []*NetworkNameStaffClaimView {
	views := []*NetworkNameStaffClaimView{}
	for _, claim := range claims {
		views = append(views, &NetworkNameStaffClaimView{
			ClaimId: claim.ClaimId.String(), NetworkName: claim.NetworkName, ClaimantNetworkId: claim.ClaimantNetworkId.String(),
			HolderNetworkId: networkNameStaffIdText(claim.HolderNetworkId), XHandle: claim.XHandle, XAccountTimeMs: claim.XAccountTime.UnixMilli(),
			State: claim.State, Reason: claim.Reason, Objected: claim.Objected, CaseId: networkNameStaffIdText(claim.CaseId),
			CreateTimeMs: claim.CreateTime.UnixMilli(), MoveTimeMs: networkNameStaffMs(claim.MoveTime), CheckTimeMs: claim.CheckTime.UnixMilli(),
			EndTimeMs: networkNameStaffMs(claim.EndTime),
		})
	}
	return views
}

func networkNameStaffCaseView(nameCase *model.NetworkNameCase) *NetworkNameStaffCaseView {
	return &NetworkNameStaffCaseView{
		CaseId: nameCase.CaseId.String(), Kind: nameCase.Kind, NetworkName: nameCase.NetworkName, State: nameCase.State, Reason: nameCase.Reason,
		Category: nameCase.Category, HolderNetworkId: networkNameStaffIdText(nameCase.HolderNetworkId),
		ClaimantNetworkId: networkNameStaffIdText(nameCase.ClaimantNetworkId), CreateTimeMs: nameCase.CreateTime.UnixMilli(),
		NoticeTimeMs: networkNameStaffMs(nameCase.NoticeTime), AnswerTimeMs: networkNameStaffMs(nameCase.AnswerTime),
		DecideTimeMs: networkNameStaffMs(nameCase.DecideTime), Decision: nameCase.Decision, DecisionReason: nameCase.DecisionReason,
		DecisionTimeMs: networkNameStaffMs(nameCase.DecisionTime), MoveTimeMs: networkNameStaffMs(nameCase.MoveTime),
		MovedTimeMs: networkNameStaffMs(nameCase.MovedTime), AppealTimeMs: networkNameStaffMs(nameCase.AppealTime), AppealBy: nameCase.AppealBy,
		AppealDecision: nameCase.AppealDecision, ReviewTimeMs: networkNameStaffMs(nameCase.ReviewTime), CloseTimeMs: networkNameStaffMs(nameCase.CloseTime),
	}
}

func networkNameStaffRestrictionView(caseId server.Id, name string, restriction *model.NetworkNameStaffRestriction) *NetworkNameStaffRestrictionView {
	return &NetworkNameStaffRestrictionView{
		CaseId: caseId.String(), NetworkName: name, Kind: restriction.Kind, SetBy: restriction.SetBy,
		CreateTimeMs: restriction.CreateTime.UnixMilli(), ExpireTimeMs: networkNameStaffMs(restriction.ExpireTime),
	}
}

func networkNameStaffQueue(ctx context.Context, now time.Time) (*NetworkNameStaffQueueResult, error) {
	queue, err := model.GetNetworkNameStaffQueue(ctx, now)
	if err != nil {
		return nil, err
	}
	result := &NetworkNameStaffQueueResult{
		Cases: []*NetworkNameStaffCaseView{}, Claims: networkNameStaffClaimViews(queue.Claims), Moved: networkNameStaffClaimViews(queue.Moved),
		Interim: []*NetworkNameStaffRestrictionView{},
	}
	for _, nameCase := range queue.Cases {
		result.Cases = append(result.Cases, networkNameStaffCaseView(nameCase))
	}
	for _, interim := range queue.Interim {
		result.Interim = append(result.Interim, networkNameStaffRestrictionView(interim.CaseId, interim.NetworkName, &interim.NetworkNameStaffRestriction))
	}
	return result, nil
}

func networkNameStaffCase(ctx context.Context, staff *model.NetworkNameStaff, caseId server.Id, now time.Time) (*NetworkNameStaffCaseResult, error) {
	staffCase, err := model.GetNetworkNameStaffCase(ctx, staff, caseId, now)
	if err != nil {
		return nil, err
	}
	nameCase := staffCase.NetworkNameCase
	result := &NetworkNameStaffCaseResult{
		NetworkNameStaffCaseView: *networkNameStaffCaseView(nameCase),
		Ground:                   nameCase.Ground, Mark: nameCase.Mark, MarkOffice: nameCase.MarkOffice, MarkNumber: nameCase.MarkNumber, Links: nameCase.Links,
		ClaimantName: nameCase.ClaimantName, Represents: nameCase.Represents, ContactEmail: nameCase.ContactEmail, ProfileToken: nameCase.ProfileToken,
		AppealText: nameCase.AppealText, AppealReason: nameCase.AppealReason, CurrentNetworkId: networkNameStaffIdText(staffCase.CurrentNetworkId),
		Entries: []*NetworkNameStaffEntryView{}, Reports: []*NetworkNameStaffReportView{}, Restrictions: []*NetworkNameStaffRestrictionView{},
		History: []*NetworkNameStaffHistoryView{},
	}
	if staffCase.Claim != nil {
		result.Claim = networkNameStaffClaimViews([]*model.NetworkNameClaim{staffCase.Claim})[0]
	}
	for _, entry := range staffCase.Entries {
		result.Entries = append(result.Entries, &NetworkNameStaffEntryView{
			CreateTimeMs: entry.CreateTime.UnixMilli(), Author: entry.Author, AuthorId: networkNameStaffIdText(entry.AuthorId), Kind: entry.Kind,
			Audience: entry.Audience, Text: entry.Text, Links: entry.Links,
		})
	}
	for _, report := range staffCase.Reports {
		result.Reports = append(result.Reports, &NetworkNameStaffReportView{
			CreateTimeMs: report.CreateTime.UnixMilli(), Category: report.Category, Place: report.Place, Text: report.Text, Links: report.Links,
			HasAddress: report.HasAddress,
		})
	}
	for _, restriction := range staffCase.Restrictions {
		result.Restrictions = append(result.Restrictions, networkNameStaffRestrictionView(nameCase.CaseId, nameCase.NetworkName, restriction))
	}
	for _, row := range staffCase.History {
		result.History = append(result.History, &NetworkNameStaffHistoryView{
			CreateTimeMs: row.CreateTime.UnixMilli(), Cause: row.Cause, FromNetworkId: networkNameStaffIdText(row.FromNetworkId),
			ToNetworkId: networkNameStaffIdText(row.ToNetworkId),
		})
	}
	return result, nil
}

// One kind about names: its arguments, and the act on them. An act that answers nothing answers that it is done.
func registerNetworkNameStaffKind[T any](name string, roles []AbuseStaffRole, run func(ctx context.Context, staff *model.NetworkNameStaff, args *T, now time.Time) (any, error)) {
	RegisterAbuseStaffKind(&AbuseStaffKind{
		Name:  name,
		Roles: roles,
		Run: func(ctx context.Context, staff *AbuseStaff, body []byte) (any, error) {
			args := new(T)
			if err := decodeAbuseStaffArgs(body, args); err != nil {
				return nil, err
			}
			result, err := run(ctx, &model.NetworkNameStaff{
				ReviewerId: staff.ReviewerId,
				Person:     staff.HoldsAny([]AbuseStaffRole{AbuseStaffRoleReviewer}),
			}, args, abuseStaffDeps.now())
			if err != nil {
				return nil, err
			}
			if result == nil {
				result = &NetworkNameStaffResult{Done: true}
			}
			return result, nil
		},
	})
}

type networkNameStaffArgs struct {
	Kind string `json:"kind"`
}

type networkNameStaffCaseArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
}

type networkNameStaffTextArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	Text   string    `json:"text"`
}

type networkNameStaffCheckArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	// right_ok, right_no, authority_ok or authority_no: what the source said. draft: words for a decision. note: anything else
	Check string `json:"check"`
	// the source, and what it said
	Text  string   `json:"text"`
	Links []string `json:"links"`
}

type networkNameStaffMessageArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	// holder or claimant
	To   string `json:"to"`
	Text string `json:"text"`
}

type networkNameStaffReviewArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	// what holds or hides the name stays; false ends it now
	Keep     bool   `json:"keep"`
	Category string `json:"category"`
}

type networkNameStaffReviewClaimArgs struct {
	Kind    string    `json:"kind"`
	ClaimId server.Id `json:"claim_id"`
	Pause   bool      `json:"pause"`
}

type networkNameStaffDecideArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	// upheld or refused for a claim, dismissed or rename for a report, kept or reversed for an appeal
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Reserve  bool   `json:"reserve"`
}

func init() {
	both := []AbuseStaffRole{AbuseStaffRoleReviewer, AbuseStaffRoleNamesAgent}
	person := []AbuseStaffRole{AbuseStaffRoleReviewer}

	registerNetworkNameStaffKind("names_queue", both, func(ctx context.Context, _ *model.NetworkNameStaff, _ *networkNameStaffArgs, now time.Time) (any, error) {
		return networkNameStaffQueue(ctx, now)
	})
	registerNetworkNameStaffKind("names_case", both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffCaseArgs, now time.Time) (any, error) {
		return networkNameStaffCase(ctx, staff, args.CaseId, now)
	})
	registerNetworkNameStaffKind("names_check", both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffCheckArgs, now time.Time) (any, error) {
		return nil, model.NoteNetworkNameCase(ctx, staff, args.CaseId, args.Check, args.Text, args.Links, now)
	})
	registerNetworkNameStaffKind("names_ask", both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffTextArgs, now time.Time) (any, error) {
		return nil, model.AskNetworkNameClaimant(ctx, staff, args.CaseId, args.Text, now)
	})
	registerNetworkNameStaffKind("names_message", both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffMessageArgs, now time.Time) (any, error) {
		return nil, model.WriteNetworkNameCase(ctx, staff, args.CaseId, args.To, args.Text, now)
	})
	registerNetworkNameStaffKind("names_notice", both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffCaseArgs, now time.Time) (any, error) {
		return nil, model.TellNetworkNameHolder(ctx, staff, args.CaseId, now)
	})
	for name, kind := range map[string]string{"names_freeze": model.NetworkNameRestrictionFreeze, "names_hide": model.NetworkNameRestrictionHide} {
		registerNetworkNameStaffKind(name, both, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffCaseArgs, now time.Time) (any, error) {
			return nil, model.RestrictNetworkName(ctx, staff, args.CaseId, kind, now)
		})
	}
	registerNetworkNameStaffKind("names_review", person, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffReviewArgs, now time.Time) (any, error) {
		return nil, model.ReviewNetworkNameCase(ctx, staff, args.CaseId, args.Keep, args.Category, now)
	})
	registerNetworkNameStaffKind("names_review_claim", person, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffReviewClaimArgs, now time.Time) (any, error) {
		return nil, model.ReviewNetworkNameClaim(ctx, staff, args.ClaimId, args.Pause, now)
	})
	registerNetworkNameStaffKind("names_decide", person, func(ctx context.Context, staff *model.NetworkNameStaff, args *networkNameStaffDecideArgs, now time.Time) (any, error) {
		if err := validateAbuseStaffReason(args.Reason, abuseStaffDeps.settings()); err != nil {
			return nil, fmt.Errorf("names_decide: %w", err)
		}
		return nil, model.DecideNetworkNameCase(ctx, staff, &model.NetworkNameDecision{
			CaseId: args.CaseId, Outcome: args.Decision, Reason: args.Reason, Reserve: args.Reserve,
		}, now)
	})
}
