package controller

// A person's Report spam on a message URnetwork carried (§21.8's Burner's
// reports; DEC-4, MAIL-6; owner decisions 911 and 918, QD-1768, QD-1819), as api
// takes it from the person's device: the message's headers, never its body.
//
//  1. The headers join the network that sent the message, on that network's own
//     DKIM signature and its logged send (smtpedgeservice.SmtpAttribution's
//     JoinSigned), and are dropped there: no row, log line or error holds them.
//     Headers that join nothing leave nothing, and the caller's answer is the
//     same.
//  2. The case opens, or counts on the open one, against the sending domain,
//     keyed by the Message-ID's hash, with reporter class burner and §14.8's own
//     clock for a high join. Which network or account reported is in no
//     argument here, so none can be kept.
//  3. The complaint joins smtp_complaint with no reporter, its X-UR-Ref and
//     Feedback-ID left out, since a reference names the send and so the network
//     it reached. §14.8's ladder then judges it as it judges a feedback loop's,
//     and its halts reach §21.7's standing as they always do.
//
// A message counts once a network, however often it is reported: a second report
// of one already counted changes nothing. The case comes before the complaint,
// so a report that failed between the two is taken whole when it is sent again.

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// What a person's report joins and halts through: api's own over smtpedge.yml
// and model's store, or a test's.
type AbuseMailReportDeps struct {
	// The join on the sending network's signature. *smtpedgeservice.SmtpAttribution.
	Join interface {
		JoinSigned(ctx context.Context, headerBlock []byte) (*smtpedgeservice.SmtpJoinResult, error)
	}
	// The complaints the ladder counts. *model.SmtpEdgeStore.
	Complaints interface {
		InsertComplaint(ctx context.Context, complaint *smtpedgeservice.SmtpComplaint) error
		FindComplaints(ctx context.Context, key *smtpedgeservice.SmtpComplaintKey) ([]*smtpedgeservice.SmtpComplaint, error)
	}
	// §14.8's ladder. *smtpedgeservice.SmtpHaltLadder.
	Ladder interface {
		Apply(ctx context.Context, event *smtpedgeservice.SmtpHaltEvent) ([]*smtpedgeservice.SmtpHalt, error)
	}
}

// The default-level reports of complaints the ladder could not judge.
var abuseMailReportLadderFailures = newBoundedReport(abuseActionReportInterval)

// Takes one person's report, the path in the file header. Joined is false when
// the headers named no send of a network's. The error is a binary that links no
// case or send log (model.ErrAbuseUnlinked) or a store that did not answer, after
// which the same report may be sent again.
func AcceptAbuseMailReport(ctx context.Context, headerBlock []byte, deps *AbuseMailReportDeps) (result *AbuseIntakeResult, returnErr error) {
	defer func() {
		// the store raises a failed read or write
		if r := recover(); r != nil {
			if server.IsDoneError(r) {
				panic(r)
			}
			result = nil
			returnErr = errors.New("abuse mail report: the store did not answer")
		}
		switch {
		case returnErr != nil:
			abuseIntakeCounter.WithLabelValues("failed").Inc()
		case !result.Joined:
			abuseIntakeCounter.WithLabelValues("unjoined").Inc()
		default:
			abuseIntakeCounter.WithLabelValues("case").Inc()
		}
	}()
	if !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		return nil, model.ErrAbuseUnlinked
	}
	if deps == nil || deps.Join == nil || deps.Complaints == nil || deps.Ladder == nil {
		return nil, errors.New("abuse mail report: no join, store or ladder")
	}
	joined, err := deps.Join.JoinSigned(ctx, headerBlock)
	if err != nil {
		// the join's words name no value of the headers, and still go no further
		return nil, errors.New("abuse mail report: the join did not answer")
	}
	complaint := joined.Complaint()
	if complaint == nil {
		return &AbuseIntakeResult{}, nil
	}
	earlier, err := deps.Complaints.FindComplaints(ctx, &smtpedgeservice.SmtpComplaintKey{
		NetworkId:     complaint.NetworkId,
		MessageIdHash: complaint.MessageIdHash,
	})
	if err != nil {
		return nil, errors.New("abuse mail report: the complaints did not answer")
	}
	signal := model.AbuseSignalMailJoinHigh
	if slices.ContainsFunc(earlier, model.SmtpPersonReportComplaint) {
		return &AbuseIntakeResult{Joined: true, Signal: signal}, nil
	}

	now := abuseIntakeDeps.now()
	domain := model.AbuseName(complaint.Domain)
	if domain == "" {
		domain = model.AbuseName(complaint.DkimDomain)
	}
	reportCase, err := model.OpenAbuseReportCase(ctx, &model.AbuseReport{
		Category:      model.AbuseCategorySpam,
		ReporterClass: model.AbuseReporterClassBurner,
	}, &model.AbuseReportJoin{
		NetworkId: server.Id(complaint.NetworkId),
		JoinKind:  model.AbuseJoinKindHeaders,
		JoinKey:   hex.EncodeToString(complaint.MessageIdHash),
		Target:    model.AbuseTarget{Kind: model.AbuseTargetKindSendingDomain, Name: domain},
	}, signal, now, abuseIntakeDeps.settings())
	if err != nil {
		return nil, err
	}

	complaint.ComplaintId = sidecar.NewId()
	complaint.Type = smtpedgeservice.SmtpComplaintTypeAbuse
	complaint.ArrivalTime = now
	// a reference names its send, whose row names the domain it reached: the reporter's
	complaint.XUrRef = ""
	complaint.FeedbackId = ""
	if err := deps.Complaints.InsertComplaint(ctx, complaint); err != nil {
		return nil, errors.New("abuse mail report: the complaint was not kept")
	}
	_, err = deps.Ladder.Apply(ctx, &smtpedgeservice.SmtpHaltEvent{
		Kind:      smtpedgeservice.SmtpHaltEventComplaint,
		NetworkId: complaint.NetworkId,
		Time:      now,
		Complaint: complaint,
	})
	if err != nil {
		// the complaint is kept, so the device is not asked again, as the report intake asks no loop again: its halt
		// waits for the network's next complaint, which counts it in the rates
		if suppressedCount, ok := abuseMailReportLadderFailures.Allow(time.Now()); ok {
			glog.Infof("[abuse]a person's report could not be judged by the halt ladder, and its case waits for review; %d more since the last report\n", suppressedCount)
		}
	}
	return &AbuseIntakeResult{
		Joined: true,
		CaseId: reportCase.CaseId,
		Opened: reportCase.Opened,
		Signal: signal,
	}, nil
}
