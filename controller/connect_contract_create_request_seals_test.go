// The request id record keeps the original contract seals across retries.
package controller

import (
	"bytes"
	"testing"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
)

// A created contract's record keeps its C13 seals (contractCreated.seals), so
// a repeat of its id signs what the creation signed: the subject, the network
// and the class from the record, the window delegation from the repeat's own
// request. Seals that seal nothing write no seals.
func TestContractCreateRecordSealsRoundTrip(t *testing.T) {
	settings := DefaultContractCreateRequestSettings()
	subjectClientId := server.NewId()
	networkId := server.NewId()
	request := &protocol.CreateContract{WindowDelegation: []byte("delegation")}
	for _, seals := range []contractSeals{
		{
			sourceSubjectClientId: &subjectClientId,
			sourceNetworkId:       &networkId,
			contractClass:         protocol.ContractClass_ContractClassControl,
			windowDelegation:      request.WindowDelegation,
		},
		{
			sourceNetworkId: &networkId,
			contractClass:   protocol.ContractClass_ContractClassData,
		},
	} {
		value := appendContractCreateRecordSeals(nil, seals)
		if len(value) != settings.recordFormat.sealsByteCount {
			t.Fatalf("seals take %d bytes, want %d", len(value), settings.recordFormat.sealsByteCount)
		}
		parsed := parseContractCreateRecordSeals(value, request)
		if (parsed.sourceSubjectClientId == nil) != (seals.sourceSubjectClientId == nil) ||
			(parsed.sourceSubjectClientId != nil && *parsed.sourceSubjectClientId != *seals.sourceSubjectClientId) {
			t.Fatalf("subject %v, want %v", parsed.sourceSubjectClientId, seals.sourceSubjectClientId)
		}
		if (parsed.sourceNetworkId == nil) != (seals.sourceNetworkId == nil) ||
			(parsed.sourceNetworkId != nil && *parsed.sourceNetworkId != *seals.sourceNetworkId) {
			t.Fatalf("network %v, want %v", parsed.sourceNetworkId, seals.sourceNetworkId)
		}
		if parsed.contractClass != seals.contractClass || !bytes.Equal(parsed.windowDelegation, seals.windowDelegation) {
			t.Fatalf("class %v delegation %q, want %v %q", parsed.contractClass, parsed.windowDelegation, seals.contractClass, seals.windowDelegation)
		}
	}
	if !(contractSeals{}).empty() {
		t.Fatal("no seals are not empty")
	}
}

// A retry reads both versions through Redis. The sealed record keeps its
// original subject and class, but a request with a different delegation
// cannot reuse the record even though the record stores no delegation bytes.
func TestContractCreateRecordReplaysOnlyTheSealedRequest(t *testing.T) {
	(&server.TestEnv{}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId := server.NewId()
		networkId := server.NewId()
		for _, seals := range []contractSeals{
			{},
			{
				sourceSubjectClientId: &clientId,
				sourceNetworkId:       &networkId,
				contractClass:         protocol.ContractClass_ContractClassData,
				windowDelegation:      []byte("first delegation"),
			},
		} {
			request := contractCreateRequestTestCreate(server.NewId(), server.NewId())
			request.WindowDelegation = seals.windowDelegation
			record, claim, _, err := beginContractCreateRecord(ctx, clientId, request)
			if err != nil || claim != contractCreateClaimed {
				t.Fatalf("first request got claim %d (%v)", claim, err)
			}
			created := contractCreated{contractId: server.NewId(), seals: seals}
			record.created(ctx, created)
			record.finish(ctx)

			_, claim, replay, err := beginContractCreateRecord(ctx, clientId, request)
			if err != nil || claim != contractCreateRepeat || replay.contractId != created.contractId {
				t.Fatalf("repeat got claim %d (%v) or a different contract", claim, err)
			}
			if seals.empty() {
				if !replay.seals.empty() {
					t.Fatal("an unsealed record acquired seals on replay")
				}
				continue
			}
			if replay.seals.sourceSubjectClientId == nil || *replay.seals.sourceSubjectClientId != clientId ||
				replay.seals.sourceNetworkId == nil || *replay.seals.sourceNetworkId != networkId ||
				replay.seals.contractClass != seals.contractClass || !bytes.Equal(replay.seals.windowDelegation, seals.windowDelegation) {
				t.Fatal("the repeated request lost its contract seals")
			}

			request.WindowDelegation = []byte("another delegation")
			if _, claim, _, err := beginContractCreateRecord(ctx, clientId, request); err != nil || claim != contractCreateConflict {
				t.Fatalf("changed delegation got claim %d (%v), want conflict", claim, err)
			}
		}
	})
}
