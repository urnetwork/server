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
		if len(value) != contractCreateRecordSealsLength {
			t.Fatalf("seals take %d bytes, want %d", len(value), contractCreateRecordSealsLength)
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
