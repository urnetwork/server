package model

// Ids that arrive as text in a request are read as ids, so two spellings of one
// are one.

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

func TestAuthKeyTagsAreOneInEitherSpelling(t *testing.T) {
	first, second := server.NewId(), server.NewId()
	plain := func(id server.Id) string { return hex.EncodeToString(id.Bytes()) }
	for _, tag := range []string{plain(first), first.String(), strings.ToUpper(plain(first))} {
		tagIds, err := parseAuthKeyTagIds([]string{tag, second.String()}, 4)
		if err != nil || len(tagIds) != 2 || plain(server.Id(tagIds[0])) != plain(first) || plain(server.Id(tagIds[1])) != plain(second) {
			t.Fatalf("%s: %x %v", tag, tagIds, err)
		}
		if _, err := parseAuthKeyTagIds([]string{first.String(), tag}, 4); err == nil {
			t.Fatalf("%s beside %s counted as two tags", tag, first)
		}
	}
	// an autogroup's form is refused in either
	autogroup := server.Id{15: 1}
	for _, tag := range []string{plain(autogroup), autogroup.String(), "a name", "", plain(first)[1:]} {
		if _, err := parseAuthKeyTagIds([]string{tag}, 4); err == nil {
			t.Fatalf("%q was taken as a tag", tag)
		}
	}
}

func TestInviteBodiesTakeAnEnclaveIdInEitherSpelling(t *testing.T) {
	enclaveId := server.NewId()
	for _, text := range []string{enclaveId.String(), hex.EncodeToString(enclaveId.Bytes()), strings.ToUpper(enclaveId.String())} {
		var cloud CloudInviteArgs
		if err := json.Unmarshal([]byte(`{"duration_seconds":300,"enclave_id":"`+text+`"}`), &cloud); err != nil || cloud.EnclaveId == nil || *cloud.EnclaveId != enclaveId {
			t.Fatalf("a cloud invite for %s: %+v %v", text, cloud, err)
		}
		var enclave EnclaveInviteArgs
		if err := json.Unmarshal([]byte(`{"duration_seconds":300,"enclave_id":"`+text+`","incarnation":1}`), &enclave); err != nil || enclave.EnclaveId != enclaveId {
			t.Fatalf("an enclave invite for %s: %+v %v", text, enclave, err)
		}
	}
	for _, text := range []string{"", server.Id{}.String(), strings.Repeat("0", 32), "{" + enclaveId.String() + "}"} {
		var cloud CloudInviteArgs
		var enclave EnclaveInviteArgs
		if json.Unmarshal([]byte(`{"duration_seconds":300,"enclave_id":"`+text+`"}`), &cloud) == nil ||
			json.Unmarshal([]byte(`{"duration_seconds":300,"enclave_id":"`+text+`","incarnation":1}`), &enclave) == nil {
			t.Fatalf("%q was taken as an enclave's id", text)
		}
	}
}
