// Registration v2 (owner decisions 52 and 53, 2026-12-12;
// docs/operations/client-key-registration-v2.md): client-key registrations
// with no account field, the switch that starts them, the re-issue that steps
// every live v1 history to v2, the v1 purge, and what the history route
// answers. startifact/client_key_registration_v2.go has the format.
//
// st.yml, decoded from the selected profile only (testnet- keys on testnet):
//
//	client_key_registration_v2_from_epoch: 0  # a registration whose effective
//	                                          # boundary's epoch is at least
//	                                          # this is v2; the re-issue then
//	                                          # steps every live v1 head. 0 or
//	                                          # absent: off
//	client_key_registration_v1_purge: false   # delete the v1 generations of
//	                                          # histories stepped 22+ days ago;
//	                                          # needs the epoch above
//
// A client on v2 stays on v2 whatever the keys say: turning the epoch off
// stops new steps, never undoes one.
package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// heads one re-issue page reads, in client order
	stClientKeyReissueScan = 500
	// heads one purge batch reads, in primary key order
	stClientKeyV1PurgeScan = 200
)

// The history route's query parameter, and its value, with which a client
// says it reads registration v2 (connect ClientKeyHistoryRegistrationV2Query,
// "registration=v2").
const (
	ClientKeyHistoryRegistrationParameter = "registration"
	ClientKeyHistoryRegistrationV2        = "v2"
)

// What the history route answered, by answer: v1 (a client not on v2 yet), v2,
// v2_unrequested (a v2 client asked for without registration=v2, answered
// 410) and none (no signed history served).
var stClientKeyHistoryAnswerCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_st_client_key_history_answers_total",
	Help: "GET /key/<client_id>/history answers, by answer: v1, v2, v2_unrequested (410) or none",
}, []string{"answer"})

// The re-issue's clients, by outcome: reissued, skipped (nothing to step, or
// no longer active) or failed (retried on a later pass).
var stClientKeyReissueCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_st_client_key_registration_v2_reissue_total",
	Help: "Clients the registration v2 re-issue examined, by outcome: reissued, skipped or failed",
}, []string{"outcome"})

// The creation time of the last client the re-issue's pass reached (client ids
// lead with their creation millisecond), and 1 once a pass completed in this
// process.
var stClientKeyReissuePassGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_st_client_key_registration_v2_reissue_pass",
	Help: "The registration v2 re-issue's pass: cursor_time_seconds, the creation time of the last client it reached, and completed, 1 once a pass ended in this process",
}, []string{"value"})

func init() {
	for _, answer := range []string{"v1", "v2", "v2_unrequested", "none"} {
		stClientKeyHistoryAnswerCounter.WithLabelValues(answer)
	}
	for _, outcome := range []string{"reissued", "skipped", "failed"} {
		stClientKeyReissueCounter.WithLabelValues(outcome)
	}
	prometheus.MustRegister(stClientKeyHistoryAnswerCounter, stClientKeyReissueCounter, stClientKeyReissuePassGauge)
}

// Decodes registration v2's raw keys. A refused value turns registration v2
// off and records why; it never refuses the st subsystem.
func stClientKeyRegistrationV2Select(cfg *StConfig, profile string, fromEpochNode *yaml.Node, purgeNode *yaml.Node) {
	var fromEpoch uint64
	var purge bool
	err := stV1SweepDecode(fromEpochNode, &fromEpoch)
	if err == nil {
		err = stV1SweepDecode(purgeNode, &purge)
	}
	if err == nil && purge && fromEpoch == 0 {
		err = errors.New("client_key_registration_v1_purge needs client_key_registration_v2_from_epoch")
	}
	if err != nil {
		cfg.ClientKeyRegistrationV2FromEpoch, cfg.ClientKeyRegistrationV1Purge = 0, false
		cfg.ClientKeyRegistrationV2ConfigError = fmt.Sprintf("st.yml %s registration v2 keys refused, registration v2 is off: %s", profile, err)
		glog.Errorf("[st]%s\n", cfg.ClientKeyRegistrationV2ConfigError)
		return
	}
	cfg.ClientKeyRegistrationV2FromEpoch, cfg.ClientKeyRegistrationV1Purge = fromEpoch, purge
}

// Whether a registration at this boundary is v2. The boundary is the
// operator's finalized chain read the registration carries, so the switch
// happens at one chain epoch for every writer.
func stClientKeyRegistrationV2At(fromEpoch uint64, boundary protocol.ClientKeyEffectiveBoundary) bool {
	return fromEpoch != 0 && fromEpoch <= boundary.Epoch
}

// What one re-issue page did.
type StClientKeyReissueReport struct {
	// registration v2 is on at the current boundary
	Active   bool
	Reissued int
	Skipped  int
	Failed   int
	// the page ended the pass
	Done bool
}

// One page of the re-issue: once registration v2 is on at the current
// boundary, each current v1 head of the operator's domain after the cursor
// steps to v2 as its next generation (model.ReissueStClientKeyHistoryV2). The
// boundary is read once for the page. A client that fails is left for the
// next pass; the cursor moves past it.
func StReissueClientKeyHistoryV2(ctx context.Context, after server.Id) (report StClientKeyReissueReport, next server.Id, resultErr error) {
	next = after
	cfg := stConfig()
	if ctx == nil || cfg == nil || cfg.ClientKeyRegistrationV2FromEpoch == 0 {
		return report, next, nil
	}
	owner, err := newStClientKeyAuthorityOwner()
	if err != nil {
		return report, next, err
	}
	readCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
	boundary, operator, err := owner.readBoundary(readCtx, nil)
	cancel()
	if err != nil {
		return report, next, errors.Join(errors.New("client-key re-issue could not read the actual operator version"), err)
	}
	if operator.RootSigner != crypto.PubkeyToAddress(owner.rootKey.PublicKey) {
		return report, next, errors.New("client-key re-issue signer differs from the actual operator version")
	}
	if !stClientKeyRegistrationV2At(owner.registrationV2FromEpoch, boundary) {
		return report, next, nil
	}
	report.Active = true
	domainHash, err := owner.domain.Digest()
	if err != nil {
		return report, next, err
	}
	clientIDs, last, done, err := model.ListStClientKeyV1Heads(ctx, domainHash, after, stClientKeyReissueScan)
	if err != nil {
		return report, next, err
	}
	for _, clientID := range clientIDs {
		if err := ctx.Err(); err != nil {
			// the page is redone from its start; steps already written skip
			return report, after, err
		}
		_, reissued, err := model.ReissueStClientKeyHistoryV2(ctx, model.StClientKeyRegistrationInput{
			Domain:       owner.domain,
			DeploymentID: owner.deploymentID,
			ClientID:     clientID,
			Boundary:     boundary,
			RootKey:      owner.rootKey,
			ArtifactKey:  owner.artifactKey,
			CreatedAt:    server.NowUtc(),
		})
		switch {
		case err == nil && reissued:
			report.Reissued++
		case err == nil, errors.Is(err, model.ErrStClientKeyClientInactive):
			report.Skipped++
		default:
			report.Failed++
			if report.Failed <= 3 {
				glog.Infof("[ckh]registration v2 re-issue of %s failed, left for the next pass: %s\n", clientID, err)
			}
		}
	}
	report.Done = done
	stClientKeyReissueCounter.WithLabelValues("reissued").Add(float64(report.Reissued))
	stClientKeyReissueCounter.WithLabelValues("skipped").Add(float64(report.Skipped))
	stClientKeyReissueCounter.WithLabelValues("failed").Add(float64(report.Failed))
	if last != (server.Id{}) {
		// a client id leads with its creation millisecond, 48 bits big endian
		milliseconds := int64(last[0])<<40 | int64(last[1])<<32 | int64(last[2])<<24 | int64(last[3])<<16 | int64(last[4])<<8 | int64(last[5])
		stClientKeyReissuePassGauge.WithLabelValues("cursor_time_seconds").Set(float64(milliseconds) / 1000)
	}
	if done {
		stClientKeyReissuePassGauge.WithLabelValues("completed").Set(1)
	}
	return report, last, nil
}

// One batch of the v1 purge (model.PurgeStClientKeyHistoryV1), only while
// st.yml turns both registration v2 and the purge on. active is false, and
// nothing is read, otherwise.
func StPurgeClientKeyHistoryV1(ctx context.Context, after model.StClientKeyV1PurgeCursor) (report model.StClientKeyV1PurgeReport, next model.StClientKeyV1PurgeCursor, active bool, resultErr error) {
	cfg := stConfig()
	if ctx == nil || cfg == nil || cfg.ClientKeyRegistrationV2FromEpoch == 0 || !cfg.ClientKeyRegistrationV1Purge {
		return report, after, false, nil
	}
	report, next, resultErr = model.PurgeStClientKeyHistoryV1(ctx, server.NowUtc(), after, stClientKeyV1PurgeScan)
	return report, next, true, resultErr
}
