package model

// What api keeps in Redis of the sign-ins of a Team, against §2.8's list, which says what our servers can see (I-18): each
// family of keys stands in api-3's store, so none is kept that the list says nothing of.

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The store line of one row of §2.8's list. The test is skipped where no sidecar checkout is beside the server.
func metadataListTestStore(t testing.TB, rowId string) string {
	t.Helper()
	const listPath = "../../sidecar/metadata_list.yml"
	listBytes, err := os.ReadFile(listPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("no sidecar checkout beside the server (%s)", listPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, row, found := strings.Cut(string(listBytes), "\n"+rowId+":\n")
	if !found {
		t.Fatalf("the list has no row %s", rowId)
	}
	for _, line := range strings.Split(row, "\n") {
		if !strings.HasPrefix(line, "  ") {
			break
		}
		if store, ok := strings.CutPrefix(line, "  store: "); ok {
			return store
		}
	}
	t.Fatalf("the list's row %s names no store", rowId)
	return ""
}

func TestTeamSignInRedisFamiliesAreInTheMetadataList(t *testing.T) {
	store := metadataListTestStore(t, "api-3")
	for _, kept := range []struct {
		what   string
		key    string
		family string
	}{
		{what: "a sign-in under way", key: networkSsoFlowKey("state"), family: "{sso_"},
		{what: "a sign-in that its app has yet to take", key: networkSsoSignInKey("code"), family: "{ssocode_"},
		{what: "an Owner's repair", key: networkTeamRepairKey("token"), family: "{teamrepair_"},
		{what: "the value for a gone IdP's TXT record", key: networkIdpGoneProofKey(server.NewId(), "team.example"), family: "{sso_gone_"},
	} {
		if !strings.HasPrefix(kept.key, kept.family) {
			t.Errorf("%s waits under %s, want a key of %s", kept.what, kept.key, kept.family)
		}
		if !strings.Contains(store, kept.family+"<") {
			t.Errorf("the list does not name %s of %s", kept.family, kept.what)
		}
	}
}
