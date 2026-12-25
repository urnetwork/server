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
// One whose complaint was kept and never judged, its api gone or its ladder
// without an answer, is judged when it is sent again, as of its first arrival
// (abuseMailReportOwed).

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

// What a report answers whose complaint is kept and not judged: sent again, it is.
var errAbuseMailReportLadder = errors.New("abuse mail report: the halt ladder did not answer")

// Whether a person's complaint kept earlier may still be owed its judgment at now. It is not where it has had one, and
// where that cannot be told, since a halt that ended or that a review lifted must not begin again because the same
// message was reported once more:
//
//   - its halt would have ended by now
//   - a halt of the network held at its arrival or began since: its own, or one that left it nothing to set
//   - §21 recorded such a halt, which stays on record when a lift takes the halt's row
//
// A complaint that was judged and halted nothing is judged once more, on the network's rates at the time.
func abuseMailReportOwed(ctx context.Context, complaint *smtpedgeservice.SmtpComplaint, now time.Time) (bool, error) {
	if !now.Before(complaint.ArrivalTime.Add(smtpedgeservice.SmtpHaltDuration)) {
		return false, nil
	}
	since := complaint.ArrivalTime.Add(-smtpedgeservice.SmtpHaltDuration)
	halts, err := model.FindSmtpHalts(ctx, server.Id(complaint.NetworkId), since)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(halts, func(halt *smtpedgeservice.SmtpHalt) bool {
		return halt.ActiveAt(complaint.ArrivalTime)
	}) {
		return false, nil
	}
	recorded := slices.ContainsFunc(model.GetNetworkAbuseHistory(ctx, server.Id(complaint.NetworkId)), func(action model.AbuseHistoryAction) bool {
		switch action.Kind {
		case model.AbuseActionKindMailHalt, model.AbuseActionKindMailLabelHalt:
			return !action.CreateTime.Before(since)
		}
		return false
	})
	return !recorded, nil
}

// Has §14.8's ladder judge a kept complaint as of its arrival. The error is errAbuseMailReportLadder: the complaint
// stays, so the same report judges it when it is sent again and counts nothing twice.
func judgeAbuseMailReport(ctx context.Context, complaint *smtpedgeservice.SmtpComplaint, deps *AbuseMailReportDeps) error {
	_, err := deps.Ladder.Apply(ctx, &smtpedgeservice.SmtpHaltEvent{
		Kind:      smtpedgeservice.SmtpHaltEventComplaint,
		NetworkId: complaint.NetworkId,
		Time:      complaint.ArrivalTime,
		Complaint: complaint,
	})
	if err == nil {
		return nil
	}
	if suppressedCount, ok := abuseMailReportLadderFailures.Allow(time.Now()); ok {
		glog.Infof("[abuse]a person's report could not be judged by the halt ladder: it is judged when it is sent again, and its case waits for review; %d more since the last report\n", suppressedCount)
	}
	return errAbuseMailReportLadder
}

// Takes one person's report, the path in the file header. Joined is false when
// the headers named no send of a network's. The error is a binary that links no
// case or send log (model.ErrAbuseUnlinked), or a store or ladder that did not
// answer, after which the same report may be sent again.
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
	now := abuseIntakeDeps.now()
	if index := slices.IndexFunc(earlier, model.SmtpPersonReportComplaint); 0 <= index {
		owed, err := abuseMailReportOwed(ctx, earlier[index], now)
		if err != nil {
			return nil, errors.New("abuse mail report: the halts did not answer")
		}
		if owed {
			if err := judgeAbuseMailReport(ctx, earlier[index], deps); err != nil {
				return nil, err
			}
		}
		return &AbuseIntakeResult{Joined: true, Signal: signal}, nil
	}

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
	if err := judgeAbuseMailReport(ctx, complaint, deps); err != nil {
		return nil, err
	}
	return &AbuseIntakeResult{
		Joined: true,
		CaseId: reportCase.CaseId,
		Opened: reportCase.Opened,
		Signal: signal,
	}, nil
}
