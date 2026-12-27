package controller

// The routes about a network's name (sidecar DESIGN-NAMES.md; the sdk's api_network_names.go has the same types):
//
//	GET  /network/name               how the network has its name, and what is going on about it
//	POST /network/name/x-start       a claim begins with a sign-in at X (network_name_x_controller.go)
//	POST /network/name/x-finish      what a claim would do; nothing is claimed
//	POST /network/name/claim         claims, if it still does what the person was shown
//	POST /network/name/claim-cancel  the claimant takes the claim back
//	POST /network/name/hand-over     the holder takes another name now
//	POST /network/name/object        the holder objects, and a person decides
//	POST /network/name/show-handle   whether others see the X handle beside the name
//	POST /names/claim                a claim by a right to the name, with or without an account
//	POST /names/report               a report about a name, with or without an account
//	POST /names/case                 a case, for a side of it
//	POST /names/case-act             what a side does in it
//
// A refusal is an answer with a code the app has words for. A name moves away from a person only by the model's rules
// (model/network_name_claim_model.go, model/network_name_staff_model.go); a route decides nothing.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type NetworkNameError struct {
	Code string `json:"code"`
	// in English, for a program that doesn't know the code
	Message   string `json:"message"`
	RetryAtMs int64  `json:"retry_at_ms,omitempty"`
}

var networkNameErrorMessages = map[string]string{
	model.NetworkNameErrorChanged:     "Something changed since you looked. Look again before you go on.",
	model.NetworkNameErrorNotAllowed:  "You can't do that with this name.",
	model.NetworkNameErrorXOff:        "Claiming a name with X isn't available on this server.",
	model.NetworkNameErrorXCancelled:  "The sign-in at X was cancelled.",
	model.NetworkNameErrorXFailed:     "X didn't answer. Try again.",
	model.NetworkNameErrorNotStarted:  "This claim wasn't started here.",
	model.NetworkNameErrorExpired:     "This took too long. Start again.",
	model.NetworkNameErrorNameInvalid: "This isn't a name a network can have.",
	model.NetworkNameErrorNameTaken:   "This name is taken.",
	model.NetworkNameErrorNameSame:    "This is the name you have.",
	model.NetworkNameErrorSettled:     "This was already settled.",
	model.NetworkNameErrorLimit:       "That was too often. Try again later.",
	model.NetworkNameErrorNoCase:      "There is no such case, or it isn't yours.",
	model.NetworkNameErrorLink:        "One of the links isn't a web address.",
	model.NetworkNameErrorEmail:       "This isn't an email address.",
	model.NetworkNameErrorMissing:     "Something is missing.",
	model.NetworkNameErrorLong:        "The text is too long.",
	model.NetworkNameErrorTooSoon:     "That's too soon after the last change.",
	model.NetworkNameErrorUnavailable: "Names aren't available on this server.",
	model.NetworkNameErrorClaimOpen:   "Your claim on this name is still open. Add to it in its case.",
}

// The refusal an error is, or the error itself where it is none: that one is a failure of the server.
func networkNameErrorOf(err error) (*NetworkNameError, error) {
	refusal := model.NetworkNameErrorOf(err)
	if refusal == nil {
		return nil, err
	}
	message := networkNameErrorMessages[refusal.Code]
	if message == "" {
		message = "This didn't work. Try again."
	}
	nameError := &NetworkNameError{Code: refusal.Code, Message: message}
	if refusal.RetryAt != nil {
		nameError.RetryAtMs = refusal.RetryAt.UnixMilli()
	}
	return nameError, nil
}

func networkNameMs(t *time.Time) int64 {
	if t == nil || t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// ----- the network's name -----

type NetworkNameBindingResult struct {
	Kind       string `json:"kind"`
	XHandle    string `json:"x_handle,omitempty"`
	ShowHandle bool   `json:"show_handle"`
	SinceMs    int64  `json:"since_ms"`
}

type NetworkNameClaimView struct {
	ClaimId string `json:"claim_id"`
	Name    string `json:"name"`
	// for the claimant alone
	XHandle  string `json:"x_handle,omitempty"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	CreateMs int64  `json:"create_ms"`
	// when the name moves unless its holder objects, 0 where a person decides
	MoveMs int64  `json:"move_ms,omitempty"`
	EndMs  int64  `json:"end_ms,omitempty"`
	CaseId string `json:"case_id,omitempty"`
	// for the holder alone: the name it gets when it picks none
	NextName string `json:"next_name,omitempty"`
	Objected bool   `json:"objected,omitempty"`
}

func networkNameClaimView(claim *model.NetworkNameClaim, holder bool) *NetworkNameClaimView {
	if claim == nil {
		return nil
	}
	view := &NetworkNameClaimView{
		ClaimId: claim.ClaimId.String(), Name: claim.NetworkName, State: claim.State, Reason: claim.Reason,
		CreateMs: claim.CreateTime.UnixMilli(), EndMs: networkNameMs(claim.EndTime), Objected: claim.Objected,
	}
	if claim.State == model.NetworkNameClaimWaiting {
		view.MoveMs = networkNameMs(claim.MoveTime)
	}
	if claim.CaseId != nil {
		view.CaseId = claim.CaseId.String()
	}
	if holder {
		view.NextName = claim.NextName
	} else {
		view.XHandle = claim.XHandle
	}
	return view
}

type NetworkNameMovedResult struct {
	Name       string `json:"name"`
	MoveMs     int64  `json:"move_ms"`
	FreeRename bool   `json:"free_rename"`
}

type NetworkNameAddressResult struct {
	Host    string `json:"host"`
	State   string `json:"state"`
	UntilMs int64  `json:"until_ms,omitempty"`
	NoMail  bool   `json:"no_mail,omitempty"`
}

func networkNameAddressResult(address *model.NetworkNameAddress) *NetworkNameAddressResult {
	if address == nil {
		return nil
	}
	return &NetworkNameAddressResult{Host: address.Host, State: address.State, UntilMs: networkNameMs(&address.Until), NoMail: address.NoMail}
}

type NetworkNameCaseRow struct {
	CaseId     string `json:"case_id"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Role       string `json:"role"`
	AnswerByMs int64  `json:"answer_by_ms,omitempty"`
	CreateMs   int64  `json:"create_ms"`
}

type NetworkNameResult struct {
	Error       *NetworkNameError `json:"error,omitempty"`
	NetworkName string            `json:"network_name"`
	// an Owner or Admin, who may change the name
	CanAct bool `json:"can_act"`
	// the server can send people to X
	XReady bool `json:"x_ready"`
	// the address that never changes
	LabelHost string                      `json:"label_host,omitempty"`
	Binding   *NetworkNameBindingResult   `json:"binding,omitempty"`
	Claim     *NetworkNameClaimView       `json:"claim,omitempty"`
	Notice    *NetworkNameClaimView       `json:"notice,omitempty"`
	Moved     *NetworkNameMovedResult     `json:"moved,omitempty"`
	Address   *NetworkNameAddressResult   `json:"address,omitempty"`
	Retiring  []*NetworkNameAddressResult `json:"retiring,omitempty"`
	Cases     []*NetworkNameCaseRow       `json:"cases,omitempty"`
}

func GetNetworkName(clientSession *session.ClientSession) (*NetworkNameResult, error) {
	status, err := model.GetNetworkNameStatus(clientSession, server.NowUtc())
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameResult{Error: nameError}, err
	}
	_, xReady := networkNameXReady()
	result := &NetworkNameResult{
		NetworkName: status.NetworkName, CanAct: status.CanAct, XReady: xReady, LabelHost: status.LabelHost,
		Claim: networkNameClaimView(status.Claim, false), Notice: networkNameClaimView(status.Notice, true),
		Address: networkNameAddressResult(status.Address),
	}
	if binding := status.Binding; binding != nil {
		result.Binding = &NetworkNameBindingResult{
			Kind: binding.Kind, XHandle: binding.XHandle, ShowHandle: binding.ShowHandle, SinceMs: binding.CreateTime.UnixMilli(),
		}
	}
	if status.Moved != nil {
		result.Moved = &NetworkNameMovedResult{Name: status.Moved.Name, MoveMs: status.Moved.MoveTime.UnixMilli(), FreeRename: status.Moved.FreeRename}
	}
	for _, address := range status.Retiring {
		result.Retiring = append(result.Retiring, networkNameAddressResult(address))
	}
	for _, nameCase := range status.Cases {
		row := &NetworkNameCaseRow{
			CaseId: nameCase.CaseId.String(), Kind: nameCase.Kind, Name: nameCase.NetworkName, State: nameCase.State, Role: nameCase.Role,
			CreateMs: nameCase.CreateTime.UnixMilli(),
		}
		if nameCase.CanAnswer {
			row.AnswerByMs = networkNameMs(nameCase.AnswerTime)
		}
		result.Cases = append(result.Cases, row)
	}
	return result, nil
}

// ----- a claim with X -----

type NetworkNameXStartArgs struct {
	Platform string `json:"platform"`
	// `ur` alone: the port on the person's computer that the browser comes back to
	ReturnPort int64 `json:"return_port,omitempty"`
	// SHA-256 in hex of the secret that stays with the app
	SecretSha256 string `json:"secret_sha256"`
	// the person read what X learns and what is kept
	Consent           bool  `json:"consent"`
	DisclosureVersion int64 `json:"disclosure_version"`
}

type NetworkNameXStartResult struct {
	Error    *NetworkNameError `json:"error,omitempty"`
	FlowId   string            `json:"flow_id"`
	Url      string            `json:"url"`
	State    string            `json:"state"`
	ExpireMs int64             `json:"expire_ms"`
}

func StartNetworkNameX(args *NetworkNameXStartArgs, clientSession *session.ClientSession, r *http.Request) (*NetworkNameXStartResult, error) {
	start, err := func() (*networkNameXStart, error) {
		if !model.NetworkNameActs(clientSession) {
			return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNotAllowed}
		}
		if !args.Consent || args.DisclosureVersion != networkNameXDisclosureVersion {
			return nil, &model.NetworkNameError{Code: model.NetworkNameErrorFailed}
		}
		return startNetworkNameX(clientSession, r, args.Platform, args.ReturnPort, args.SecretSha256, server.NowUtc())
	}()
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameXStartResult{Error: nameError}, err
	}
	return &NetworkNameXStartResult{FlowId: start.flow.FlowId, Url: start.url, State: start.state, ExpireMs: start.expireTime.UnixMilli()}, nil
}

type NetworkNameXFinishArgs struct {
	FlowId string `json:"flow_id"`
	Secret string `json:"secret"`
	Code   string `json:"code"`
}

type NetworkNameOfferResult struct {
	Error              *NetworkNameError `json:"error,omitempty"`
	ProofId            string            `json:"proof_id"`
	XHandle            string            `json:"x_handle"`
	Name               string            `json:"name"`
	Outcome            string            `json:"outcome"`
	Reason             string            `json:"reason,omitempty"`
	MoveMs             int64             `json:"move_ms,omitempty"`
	RetryAtMs          int64             `json:"retry_at_ms,omitempty"`
	ExpireMs           int64             `json:"expire_ms"`
	CurrentName        string            `json:"current_name"`
	CurrentHostUntilMs int64             `json:"current_host_until_ms,omitempty"`
}

func networkNameOfferResult(
	clientSession *session.ClientSession,
	proofId string,
	proof *model.NetworkNameXProof,
	offer *model.NetworkNameOffer,
	now time.Time,
) *NetworkNameOfferResult {
	currentName, mailUntil := model.GetNetworkNameAddressEnd(clientSession, now)
	return &NetworkNameOfferResult{
		ProofId: proofId, XHandle: proof.XHandle, Name: offer.Name, Outcome: offer.Outcome, Reason: offer.Reason,
		MoveMs: networkNameMs(offer.MoveAt), RetryAtMs: networkNameMs(offer.RetryAt),
		ExpireMs: proof.ProofTime.Add(networkNameXProofTtl).UnixMilli(), CurrentName: currentName, CurrentHostUntilMs: networkNameMs(&mailUntil),
	}
}

// Ends the sign-in at X and says what a claim would do now.
func FinishNetworkNameX(args *NetworkNameXFinishArgs, clientSession *session.ClientSession) (*NetworkNameOfferResult, error) {
	now := server.NowUtc()
	result, err := func() (*NetworkNameOfferResult, error) {
		if !model.NetworkNameActs(clientSession) {
			return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNotAllowed}
		}
		proofId, proof, err := finishNetworkNameX(clientSession, args.FlowId, args.Secret, args.Code)
		if err != nil {
			return nil, err
		}
		if err := recheckOtherNetworkNameClaim(clientSession.Ctx, proof, now); err != nil {
			return nil, err
		}
		return networkNameOfferResult(clientSession, proofId, proof, model.OfferNetworkNameClaim(clientSession.Ctx, proof, now), now), nil
	}()
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameOfferResult{Error: nameError}, err
	}
	return result, nil
}

type NetworkNameClaimArgs struct {
	ProofId string `json:"proof_id"`
	// what the person was shown and pressed on
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

type NetworkNameClaimResult struct {
	Error *NetworkNameError     `json:"error,omitempty"`
	Claim *NetworkNameClaimView `json:"claim,omitempty"`
	// with changed: what a claim would do now
	Offer *NetworkNameOfferResult `json:"offer,omitempty"`
}

func ClaimNetworkNameWithX(args *NetworkNameClaimArgs, clientSession *session.ClientSession) (*NetworkNameClaimResult, error) {
	now := server.NowUtc()
	var proof *model.NetworkNameXProof
	var offer *model.NetworkNameOffer
	claim, err := func() (*model.NetworkNameClaim, error) {
		if !model.NetworkNameActs(clientSession) {
			return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNotAllowed}
		}
		var err error
		if proof, err = getNetworkNameXProof(clientSession, args.ProofId); err != nil {
			return nil, err
		}
		if err := recheckOtherNetworkNameClaim(clientSession.Ctx, proof, now); err != nil {
			return nil, err
		}
		var claim *model.NetworkNameClaim
		claim, offer, err = model.ClaimNetworkName(clientSession, proof, &model.NetworkNameOffer{Name: args.Name, Outcome: args.Outcome, Reason: args.Reason}, now)
		if err == nil {
			// one sign-in at X is one claim
			networkNameXTake(clientSession.Ctx, "proof", args.ProofId)
		}
		return claim, err
	}()
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		result := &NetworkNameClaimResult{Error: nameError}
		if nameError != nil && nameError.Code == model.NetworkNameErrorChanged && offer != nil {
			result.Offer = networkNameOfferResult(clientSession, args.ProofId, proof, offer, now)
		}
		return result, err
	}
	return &NetworkNameClaimResult{Claim: networkNameClaimView(claim, false)}, nil
}

type NetworkNameClaimIdArgs struct {
	ClaimId string `json:"claim_id"`
}

type NetworkNameDoneResult struct {
	Error  *NetworkNameError `json:"error,omitempty"`
	CaseId string            `json:"case_id,omitempty"`
}

func networkNameDone(caseId string, err error) (*NetworkNameDoneResult, error) {
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameDoneResult{Error: nameError}, err
	}
	return &NetworkNameDoneResult{CaseId: caseId}, nil
}

// The id of an act of whoever decides about the network's name.
func networkNameActId(clientSession *session.ClientSession, text string) (server.Id, error) {
	if !model.NetworkNameActs(clientSession) {
		return server.Id{}, &model.NetworkNameError{Code: model.NetworkNameErrorNotAllowed}
	}
	id, err := server.ParseId(text)
	if err != nil {
		return server.Id{}, &model.NetworkNameError{Code: model.NetworkNameErrorSettled}
	}
	return id, nil
}

func CancelNetworkNameClaim(args *NetworkNameClaimIdArgs, clientSession *session.ClientSession) (*NetworkNameDoneResult, error) {
	claimId, err := networkNameActId(clientSession, args.ClaimId)
	if err == nil {
		err = model.CancelNetworkNameClaim(clientSession, claimId, server.NowUtc())
	}
	return networkNameDone("", err)
}

type NetworkNameHandOverArgs struct {
	ClaimId string `json:"claim_id"`
	// the name that goes, as the person saw it
	Name      string `json:"name"`
	NewName   string `json:"new_name"`
	CheckOnly bool   `json:"check_only,omitempty"`
}

type NetworkNameHandOverResult struct {
	Error       *NetworkNameError `json:"error,omitempty"`
	NetworkName string            `json:"network_name"`
	MailUntilMs int64             `json:"mail_until_ms,omitempty"`
}

func HandOverNetworkName(args *NetworkNameHandOverArgs, clientSession *session.ClientSession) (*NetworkNameHandOverResult, error) {
	now := server.NowUtc()
	claimId, err := networkNameActId(clientSession, args.ClaimId)
	var handOver *model.NetworkNameHandOver
	if err == nil && !args.CheckOnly {
		// the name goes at once, so the account has to have the handle at once
		err = recheckNetworkNameClaim(clientSession, claimId, now)
	}
	if err == nil {
		handOver, err = model.HandOverNetworkName(clientSession, claimId, args.Name, args.NewName, args.CheckOnly, now)
	}
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameHandOverResult{Error: nameError}, err
	}
	return &NetworkNameHandOverResult{NetworkName: handOver.NewName, MailUntilMs: networkNameMs(&handOver.MailUntil)}, nil
}

type NetworkNameObjectArgs struct {
	ClaimId           string   `json:"claim_id"`
	Text              string   `json:"text"`
	Links             []string `json:"links,omitempty"`
	DisclosureVersion int64    `json:"disclosure_version"`
}

func ObjectNetworkNameClaim(args *NetworkNameObjectArgs, clientSession *session.ClientSession) (*NetworkNameDoneResult, error) {
	claimId, err := networkNameActId(clientSession, args.ClaimId)
	var caseId server.Id
	if err == nil {
		caseId, err = model.ObjectNetworkNameClaim(clientSession, claimId, args.Text, args.Links, server.NowUtc())
	}
	return networkNameDone(caseId.String(), err)
}

type NetworkNameShowHandleArgs struct {
	Show bool `json:"show"`
}

func ShowNetworkNameHandle(args *NetworkNameShowHandleArgs, clientSession *session.ClientSession) (*NetworkNameDoneResult, error) {
	if !model.NetworkNameActs(clientSession) || !model.SetNetworkNameShowsHandle(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Show) {
		return networkNameDone("", &model.NetworkNameError{Code: model.NetworkNameErrorNotAllowed})
	}
	return networkNameDone("", nil)
}

// ----- the forms -----

// How often one address on the internet may do what needs no account.
var (
	networkNameRightsLimit = &networkNameFormLimit{target: "rights", limit: 10, lookback: 24 * time.Hour}
	networkNameReportLimit = &networkNameFormLimit{target: "report", limit: 30, lookback: 24 * time.Hour}
	networkNameCaseLimit   = &networkNameFormLimit{target: "case", limit: 120, lookback: 10 * time.Minute}
)

type networkNameFormLimit struct {
	target   string
	limit    int
	lookback time.Duration
}

const networkNameFormKeyPurpose = "network-name-form"

// Who a call counts for alone: the network that is signed in, or the case whose key it has. "" is anybody else, whom the
// address counts for, together with everybody else like that.
func networkNameFormCaller(clientSession *session.ClientSession, caseIdText string, caseKey string) string {
	if clientSession.ByJwt != nil && clientSession.ByJwt.ClientId == nil {
		return "network:" + clientSession.ByJwt.NetworkId.String()
	}
	if caseId, err := server.ParseId(caseIdText); err == nil && caseKey != "" && model.NetworkNameCaseKeyOpens(caseId, caseKey) {
		return "case:" + caseId.String()
	}
	return ""
}

// Counts one call, and refuses past the limit. A caller of its own is counted alone, so that nobody else's calls keep a
// side out of its case. An address, and a caller, is kept as its keyed hash alone (I-13). An address that can't be read is
// one caller for everybody without one, so it lifts no limit.
func (self *networkNameFormLimit) take(clientSession *session.ClientSession, caller string) error {
	settings := server.IpRateLimitAttemptSettings{
		KeyPrefix:       "network_name_form.",
		AddressLookback: self.lookback,
		// the history holds this attempt and refuses at its limit
		AddressLimit:   self.limit + 1,
		GlobalLookback: self.lookback,
		GlobalLimit:    100 * self.limit,
	}
	target := self.target
	var rateLimitClient *server.RateLimitClient
	if caller != "" {
		mac := hmac.New(sha256.New, session.DerivedKeys(networkNameFormKeyPurpose)[0])
		mac.Write([]byte(caller))
		callerHash := [32]byte(mac.Sum(nil))
		settings.KeyPrefix = "network_name_form.own."
		// its shared history is its own too
		target += "." + hex.EncodeToString(callerHash[:])
		rateLimitClient = server.NewStoredRateLimitClient(callerHash)
	} else if addressClient, err := server.NewRateLimitClient(clientSession.ClientAddress); err == nil {
		rateLimitClient = addressClient
	} else {
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			clientAddressHash = [32]byte{}
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	now := server.NowUtc()
	_, allowed, err := server.CheckIpRateLimitAttempt(clientSession.Ctx, rateLimitClient, target, now, settings)
	if err != nil {
		return err
	}
	if !allowed {
		retryAt := now.Add(self.lookback)
		return &model.NetworkNameError{Code: model.NetworkNameErrorLimit, RetryAt: &retryAt}
	}
	return nil
}

type NetworkNameRightsArgs struct {
	ActId             string   `json:"act_id"`
	Name              string   `json:"name"`
	Ground            string   `json:"ground"`
	Mark              string   `json:"mark,omitempty"`
	MarkOffice        string   `json:"mark_office,omitempty"`
	MarkNumber        string   `json:"mark_number,omitempty"`
	Text              string   `json:"text,omitempty"`
	Links             []string `json:"links,omitempty"`
	ClaimantName      string   `json:"claimant_name"`
	Represents        string   `json:"represents,omitempty"`
	ContactEmail      string   `json:"contact_email"`
	Locale            string   `json:"locale,omitempty"`
	DisclosureVersion int64    `json:"disclosure_version"`
}

func FileNetworkNameRights(args *NetworkNameRightsArgs, clientSession *session.ClientSession) (*NetworkNameDoneResult, error) {
	if err := networkNameRightsLimit.take(clientSession, networkNameFormCaller(clientSession, "", "")); err != nil {
		return networkNameDone("", err)
	}
	reader := model.NewNetworkNameCaseReader(clientSession, "")
	caseId, err := model.FileNetworkNameRights(clientSession.Ctx, &model.NetworkNameRightsArgs{
		ActId: args.ActId, Name: args.Name, Ground: args.Ground, Mark: args.Mark, MarkOffice: args.MarkOffice, MarkNumber: args.MarkNumber,
		Text: args.Text, Links: args.Links, ClaimantName: args.ClaimantName, Represents: args.Represents, ContactEmail: args.ContactEmail,
		Locale: args.Locale,
	}, reader, server.NowUtc())
	if err != nil {
		return networkNameDone("", err)
	}
	if !reader.Acts {
		// the case is the address's: its link goes there, and this answer gives it to nobody who only knows the address
		return networkNameDone("", nil)
	}
	return networkNameDone(caseId.String(), nil)
}

type NetworkNameReportArgs struct {
	ActId             string   `json:"act_id"`
	Name              string   `json:"name"`
	Category          string   `json:"category"`
	Text              string   `json:"text,omitempty"`
	Links             []string `json:"links,omitempty"`
	Place             string   `json:"place"`
	ContactEmail      string   `json:"contact_email,omitempty"`
	Locale            string   `json:"locale,omitempty"`
	DisclosureVersion int64    `json:"disclosure_version"`
}

func ReportNetworkName(args *NetworkNameReportArgs, clientSession *session.ClientSession) (*NetworkNameDoneResult, error) {
	err := networkNameReportLimit.take(clientSession, networkNameFormCaller(clientSession, "", ""))
	if err == nil {
		err = model.ReportNetworkName(clientSession.Ctx, &model.NetworkNameReportArgs{
			ActId: args.ActId, Name: args.Name, Category: args.Category, Text: args.Text, Links: args.Links, Place: args.Place,
			ContactEmail: args.ContactEmail, Locale: args.Locale,
		}, server.NowUtc())
	}
	return networkNameDone("", err)
}

// ----- a case -----

type NetworkNameCaseArgs struct {
	CaseId string `json:"case_id"`
	// for somebody with no account here, from the link in their mail
	CaseKey string `json:"case_key,omitempty"`
	// from the mail that says the name waits: with it the network that is signed in can have the name
	TakeKey string `json:"take_key,omitempty"`
}

type NetworkNameCaseEntry struct {
	EntryId string   `json:"entry_id"`
	TimeMs  int64    `json:"time_ms"`
	By      string   `json:"by"`
	Kind    string   `json:"kind"`
	Text    string   `json:"text,omitempty"`
	Links   []string `json:"links,omitempty"`
}

type NetworkNameDecisionResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	TimeMs  int64  `json:"time_ms"`
	// when the name moves, 0 where it stays or has moved
	MoveMs int64 `json:"move_ms,omitempty"`
}

type NetworkNameAppealResult struct {
	By       string                     `json:"by"`
	Text     string                     `json:"text,omitempty"`
	TimeMs   int64                      `json:"time_ms"`
	Decision *NetworkNameDecisionResult `json:"decision,omitempty"`
}

type NetworkNameCaseView struct {
	CaseId       string                     `json:"case_id"`
	Kind         string                     `json:"kind"`
	Name         string                     `json:"name"`
	Role         string                     `json:"role"`
	State        string                     `json:"state"`
	Ground       string                     `json:"ground,omitempty"`
	Mark         string                     `json:"mark,omitempty"`
	MarkOffice   string                     `json:"mark_office,omitempty"`
	MarkNumber   string                     `json:"mark_number,omitempty"`
	Links        []string                   `json:"links,omitempty"`
	ProfileToken string                     `json:"profile_token,omitempty"`
	CreateMs     int64                      `json:"create_ms"`
	AnswerByMs   int64                      `json:"answer_by_ms,omitempty"`
	DecideByMs   int64                      `json:"decide_by_ms,omitempty"`
	AppealByMs   int64                      `json:"appeal_by_ms,omitempty"`
	CanAnswer    bool                       `json:"can_answer"`
	CanExtend    bool                       `json:"can_extend"`
	Extended     bool                       `json:"extended"`
	CanAppeal    bool                       `json:"can_appeal"`
	CanWithdraw  bool                       `json:"can_withdraw"`
	TakeByMs     int64                      `json:"take_by_ms,omitempty"`
	CanTake      bool                       `json:"can_take,omitempty"`
	Entries      []*NetworkNameCaseEntry    `json:"entries,omitempty"`
	Decision     *NetworkNameDecisionResult `json:"decision,omitempty"`
	Appeal       *NetworkNameAppealResult   `json:"appeal,omitempty"`
}

type NetworkNameCaseResult struct {
	Error *NetworkNameError    `json:"error,omitempty"`
	Case  *NetworkNameCaseView `json:"case,omitempty"`
}

// The case as its reader sees it. Whose address, name and account the other side has is not in it, nor who at URnetwork
// decided.
func networkNameCaseView(nameCase *model.NetworkNameCaseView) *NetworkNameCaseView {
	view := &NetworkNameCaseView{
		CaseId: nameCase.CaseId.String(), Kind: nameCase.Kind, Name: nameCase.NetworkName, Role: nameCase.Role, State: nameCase.State,
		Ground: nameCase.Ground, Mark: nameCase.Mark, MarkOffice: nameCase.MarkOffice, MarkNumber: nameCase.MarkNumber, Links: nameCase.Links,
		CreateMs: nameCase.CreateTime.UnixMilli(), CanAnswer: nameCase.CanAnswer, CanExtend: nameCase.CanExtend, Extended: nameCase.Extended,
		CanAppeal: nameCase.CanAppeal, CanWithdraw: nameCase.CanWithdraw, AppealByMs: networkNameMs(nameCase.AppealUntil),
		TakeByMs: networkNameMs(nameCase.TakeUntil), CanTake: nameCase.CanTake,
	}
	if nameCase.Role == model.NetworkNameCaseRoleClaimant {
		view.ProfileToken = nameCase.ProfileToken
	} else if nameCase.NoticeTime != nil {
		// a holder's case begins with its notice
		view.CreateMs = nameCase.NoticeTime.UnixMilli()
	}
	switch nameCase.State {
	case model.NetworkNameCaseAnswering, model.NetworkNameCaseIncomplete:
		view.AnswerByMs = networkNameMs(nameCase.AnswerTime)
	case model.NetworkNameCaseChecking, model.NetworkNameCaseDeciding, model.NetworkNameCaseAppealed:
		view.DecideByMs = networkNameMs(nameCase.DecideTime)
	}
	for _, entry := range nameCase.Entries {
		view.Entries = append(view.Entries, &NetworkNameCaseEntry{
			EntryId: entry.EntryId.String(), TimeMs: entry.CreateTime.UnixMilli(), By: entry.By, Kind: entry.Kind, Text: entry.Text, Links: entry.Links,
		})
	}
	moveMs := int64(0)
	if nameCase.MovedTime == nil && nameCase.State == model.NetworkNameCaseDecided {
		moveMs = networkNameMs(nameCase.MoveTime)
	}
	if nameCase.Decision != "" {
		view.Decision = &NetworkNameDecisionResult{Outcome: nameCase.Decision, Reason: nameCase.DecisionReason, TimeMs: networkNameMs(nameCase.DecisionTime)}
		if nameCase.AppealDecision == "" {
			view.Decision.MoveMs = moveMs
		}
	}
	if nameCase.AppealTime != nil {
		view.Appeal = &NetworkNameAppealResult{By: "other_side", TimeMs: nameCase.AppealTime.UnixMilli()}
		if nameCase.AppealBy == nameCase.Role {
			view.Appeal.By, view.Appeal.Text = "you", nameCase.AppealText
		}
		if nameCase.AppealDecision != "" {
			view.Appeal.Decision = &NetworkNameDecisionResult{
				Outcome: nameCase.AppealDecision, Reason: nameCase.AppealReason, TimeMs: networkNameMs(nameCase.AppealDecisionTime), MoveMs: moveMs,
			}
		}
	}
	return view
}

func GetNetworkNameCase(args *NetworkNameCaseArgs, clientSession *session.ClientSession) (*NetworkNameCaseResult, error) {
	view, err := func() (*model.NetworkNameCaseView, error) {
		if err := networkNameCaseLimit.take(clientSession, networkNameFormCaller(clientSession, args.CaseId, args.CaseKey)); err != nil {
			return nil, err
		}
		if caseId, err := server.ParseId(args.CaseId); err == nil {
			reader := model.NewNetworkNameCaseReader(clientSession, args.CaseKey)
			reader.TakeKey = args.TakeKey
			if view := model.GetNetworkNameCase(clientSession.Ctx, caseId, reader, server.NowUtc()); view != nil {
				return view, nil
			}
		}
		return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNoCase}
	}()
	return networkNameCaseResult(view, err)
}

func networkNameCaseResult(view *model.NetworkNameCaseView, err error) (*NetworkNameCaseResult, error) {
	if err != nil {
		nameError, err := networkNameErrorOf(err)
		return &NetworkNameCaseResult{Error: nameError}, err
	}
	return &NetworkNameCaseResult{Case: networkNameCaseView(view)}, nil
}

type NetworkNameCaseActArgs struct {
	CaseId  string `json:"case_id"`
	CaseKey string `json:"case_key,omitempty"`
	TakeKey string `json:"take_key,omitempty"`
	// answer, extend, appeal, withdraw or take
	Act string `json:"act"`
	// the press's own: sent again it does nothing twice
	ActId             string   `json:"act_id"`
	Text              string   `json:"text,omitempty"`
	Links             []string `json:"links,omitempty"`
	DisclosureVersion int64    `json:"disclosure_version,omitempty"`
}

func ActInNetworkNameCase(args *NetworkNameCaseActArgs, clientSession *session.ClientSession) (*NetworkNameCaseResult, error) {
	view, err := func() (*model.NetworkNameCaseView, error) {
		if err := networkNameCaseLimit.take(clientSession, networkNameFormCaller(clientSession, args.CaseId, args.CaseKey)); err != nil {
			return nil, err
		}
		caseId, err := server.ParseId(args.CaseId)
		if err != nil {
			return nil, &model.NetworkNameError{Code: model.NetworkNameErrorNoCase}
		}
		reader := model.NewNetworkNameCaseReader(clientSession, args.CaseKey)
		reader.TakeKey = args.TakeKey
		return model.ActInNetworkNameCase(clientSession, &model.NetworkNameCaseAct{
			CaseId: caseId, Act: args.Act, ActId: args.ActId, Text: args.Text, Links: args.Links,
		}, reader, server.NowUtc())
	}()
	return networkNameCaseResult(view, err)
}

type NetworkNameMovedAddress struct {
	Host    string `json:"host"`
	SinceMs int64  `json:"since_ms"`
}

type NetworkNameMovedAddressesResult struct {
	Addresses []*NetworkNameMovedAddress `json:"addresses"`
	// the next page's after, left out on the last
	Next string `json:"next,omitempty"`
}

const networkNameMovedAddressesPage = 1000

// The whole list as it was read last: calls without a sign-in read the tables once in this time, whoever asks and for
// whatever page.
type networkNameMovedList struct {
	stateLock sync.Mutex
	addresses []*model.MovedNetworkNameAddress
	readTime  time.Time
}

const NetworkNameMovedAddressesAge = 5 * time.Minute

var networkNameMoved networkNameMovedList

func (self *networkNameMovedList) read(ctx context.Context, now time.Time) []*model.MovedNetworkNameAddress {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.readTime.IsZero() || !now.Before(self.readTime.Add(NetworkNameMovedAddressesAge)) {
		addresses := []*model.MovedNetworkNameAddress{}
		for after := ""; ; {
			page := model.GetMovedNetworkNameAddresses(ctx, after, networkNameMovedAddressesPage)
			addresses = append(addresses, page...)
			if len(page) < networkNameMovedAddressesPage {
				break
			}
			after = page[len(page)-1].Name
		}
		// by their bytes, as the pages below go, whatever order the database has
		slices.SortFunc(addresses, func(a *model.MovedNetworkNameAddress, b *model.MovedNetworkNameAddress) int {
			return strings.Compare(a.Name, b.Name)
		})
		self.addresses, self.readTime = addresses, now
	}
	return self.addresses
}

// The addresses that came to another network by a claim, for a program that fills logins: one saved before since_ms was
// for the site that was there before. The list is whole and the same for everybody, so that asking says nothing.
func GetMovedNetworkNameAddresses(after string, clientSession *session.ClientSession) (*NetworkNameMovedAddressesResult, error) {
	result := &NetworkNameMovedAddressesResult{Addresses: []*NetworkNameMovedAddress{}}
	root := strings.TrimSuffix(model.DnsUserRoot(), ".")
	if root == "" {
		return nil, fmt.Errorf("%d The list is not available.", http.StatusServiceUnavailable)
	}
	addresses := networkNameMoved.read(clientSession.Ctx, server.NowUtc())
	first := sort.Search(len(addresses), func(i int) bool { return after < addresses[i].Name })
	addresses = addresses[first:]
	if networkNameMovedAddressesPage < len(addresses) {
		addresses = addresses[:networkNameMovedAddressesPage]
		result.Next = addresses[len(addresses)-1].Name
	}
	for _, address := range addresses {
		result.Addresses = append(result.Addresses, &NetworkNameMovedAddress{Host: address.Name + "." + root, SinceMs: address.Since.UnixMilli()})
	}
	return result, nil
}

// ----- the job -----

const networkNamePassMaxTurns = 20

// One pass over everything a day brings: claims whose X account is read again or whose day came, cases, addresses whose
// certificates name a moved name, and what is past its time.
func RunNetworkNamePass(clientSession *session.ClientSession) error {
	ctx := clientSession.Ctx
	settings := model.DefaultNetworkNamesSettings()
	for range networkNamePassMaxTurns {
		claims := model.GetNetworkNameClaimsDue(ctx, server.NowUtc(), settings.PassBatchCount)
		failed := false
		for _, claim := range claims {
			// one claim that can't be read stops no other
			var err error
			if r := server.HandleError(func() {
				err = model.CheckNetworkNameClaim(ctx, claim.ClaimId, networkNameXRead(ctx, claim.XUserId), server.NowUtc())
			}); r != nil {
				failed = true
			}
			if err != nil {
				glog.Errorf("[nname]claim %s: %s\n", claim.ClaimId, err)
				failed = true
			}
		}
		if len(claims) < settings.PassBatchCount || failed {
			break
		}
	}
	for range networkNamePassMaxTurns {
		more, err := model.RunNetworkNameCases(ctx, server.NowUtc())
		if err != nil {
			glog.Errorf("[nname]cases: %s\n", err)
		}
		if !more {
			break
		}
	}
	model.SweepNetworkNames(ctx, server.NowUtc())
	return model.RevokeMovedNetworkNameCertificates(ctx, server.NowUtc())
}
