// The members of a validator's batch without a key history to serve.
//
// A binding names a client id on-chain and stays active for its epoch, while
// the client's owner can remove it or rotate its key at any time. Such a client
// is its own result in the batch, signed by the same root over the validator's
// own nonce and decision:
//   - an absence (sn protocol/client_key_absence.go) for a client that has no
//     current key, or whose key of the decision was superseded after it. It is
//     signed for no other client that has a current key: the record would be
//     false, and would contradict GET /key/<client_id>.
//   - an unserved statement (sn protocol/client_key_unserved.go) for a client
//     that has a key but no history the operator can serve.
//   - crowded, unsigned, for a client whose history does not fit beside the
//     batch's others (st_client_key_batch_bounds.go). The validator asks for it
//     alone.
//
// The validator counts no evidence of a client for a binding under either
// signed statement. A failed read is none of them: it still fails the batch,
// which the validator retries.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/startifact"
)

const stClientKeyCrowdedOutcome = "crowded"

var stClientKeyMemberOutcomeCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_key_keyless_members_total",
	Help: "Members of POST /sn/client-key/observations answered without a key history, by outcome: no-current-key (the client was removed or deleted, or withdrew its key) and superseded (its key was registered after the decision), signed absences; history-too-large (its history does not fit a batch of its own) and no-served-history (it has a key, and no signed history the operator serves), signed statements that count no evidence for a client with a key; crowded (asked for again alone). history-too-large is expected to be zero",
}, []string{"outcome"})

func init() {
	prometheus.MustRegister(stClientKeyMemberOutcomeCounter)
}

// Why a batch member has no history. Its zero value is a member that has one;
// otherwise exactly one field is set.
type stClientKeyKeyless struct {
	absenceReason  string
	unservedReason string
	crowded        bool
}

func (self stClientKeyKeyless) is() bool {
	return self != stClientKeyKeyless{}
}

func (self stClientKeyKeyless) outcome() string {
	if self.crowded {
		return stClientKeyCrowdedOutcome
	}
	return self.absenceReason + self.unservedReason
}

// The result of a client without a history in hand. Only the operator's public
// current key read makes it an absence, so the statement never contradicts
// what GET /key/<client_id> answers; a client with a key is unserved.
func currentClientKeyKeyless(ctx context.Context, clientId server.Id, unservedReason string) (stClientKeyKeyless, error) {
	publicKey, err := model.GetClientPublicKey(ctx, clientId)
	if err != nil {
		return stClientKeyKeyless{}, err
	}
	if len(publicKey) == 0 {
		return stClientKeyKeyless{absenceReason: protocol.ClientKeyAbsenceNoCurrentKey}, nil
	}
	return stClientKeyKeyless{unservedReason: unservedReason}, nil
}

// Sets the result of each client that is another client's child, whose key
// history is not published (refuseChildClientKeyObservations). A client may
// observe itself. The result is the one of any client without a served
// history, so it does not name the client a child.
func keylessChildClientKeyObservations(ctx context.Context, callerClientId server.Id, clientIds []server.Id, keyless []stClientKeyKeyless) error {
	children, err := model.ChildNetworkClients(ctx, clientIds)
	if err != nil {
		return err
	}
	isChild := make(map[server.Id]bool, len(children))
	for _, child := range children {
		isChild[child] = child != callerClientId
	}
	for index, clientId := range clientIds {
		if !isChild[clientId] {
			continue
		}
		clientKeyHistoryChildRefusalCounter.Inc()
		if keyless[index], err = currentClientKeyKeyless(ctx, clientId, protocol.ClientKeyUnservedNoServedHistory); err != nil {
			return err
		}
	}
	return nil
}

// Whether the client's signed head is its withdrawal: GET /key/<client_id>
// then answers with no key.
func stClientKeyHistoryWithdrawn(history []model.StClientKeyHistoryRecord) bool {
	return !history[len(history)-1].Registration.Present
}

// Whether the history's head was registered after the decision, by the rule
// the batch refuses a registration that follows its decision with.
func stClientKeyHistoryFollows(history []model.StClientKeyHistoryRecord, decision protocol.ClientKeyEffectiveBoundary) bool {
	boundary := history[len(history)-1].Registration.EffectiveBoundary
	return boundary.Block > decision.Block || boundary.Epoch > decision.Epoch || boundary.Block == decision.Block && boundary != decision
}

// The canonical body of a member without a history: the root-signed statement
// in its evidence wrapper, or crowded.
func signStClientKeyKeyless(owner *stClientKeyAuthorityOwner, request protocol.ClientKeyObservationRequest, keyless stClientKeyKeyless) ([]byte, error) {
	now := time.Now().UTC()
	var response any
	switch {
	case keyless.crowded:
		stClientKeyMemberOutcomeCounter.WithLabelValues(keyless.outcome()).Inc()
		return []byte(protocol.ClientKeyObservationCrowdedMember), nil
	case keyless.absenceReason != "":
		absence := protocol.ClientKeyAbsenceObservation{Domain: owner.domain, ClientID: request.ClientID, Reason: keyless.absenceReason, ObservedAt: uint64(now.Unix()), Request: request}
		if err := protocol.SignClientKeyAbsenceObservation(&absence, owner.rootKey); err != nil {
			return nil, err
		}
		encoded, _, err := startifact.SealClientKeyAbsenceEvidence(owner.deploymentID, absence, owner.artifactKey, now)
		if err != nil {
			return nil, err
		}
		response = protocol.ClientKeyAbsenceResponse{Absence: encoded}
	case keyless.unservedReason != "":
		unserved := protocol.ClientKeyUnservedObservation{Domain: owner.domain, ClientID: request.ClientID, Reason: keyless.unservedReason, ObservedAt: uint64(now.Unix()), Request: request}
		if err := protocol.SignClientKeyUnservedObservation(&unserved, owner.rootKey); err != nil {
			return nil, err
		}
		encoded, _, err := startifact.SealClientKeyUnservedEvidence(owner.deploymentID, unserved, owner.artifactKey, now)
		if err != nil {
			return nil, err
		}
		response = protocol.ClientKeyUnservedResponse{Unserved: encoded}
	default:
		return nil, errors.New("client-key batch member has a history to answer with")
	}
	body, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	stClientKeyMemberOutcomeCounter.WithLabelValues(keyless.outcome()).Inc()
	return body, nil
}
