package controller

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A wrong value in the reserved upload block is reported with its line in
// st.yml, wherever in the file the block stands.
func TestReservedUploadBlockThatDoesNotDecodeNamesTheLineOfTheFile(t *testing.T) {
	content := strings.Join([]string{
		"# text",
		"",
		"profile: mainnet",
		"enabled: false",
		"reserved_attempt_upload:",
		"  native_rpc_urls:",
		"    - https://synthetic.invalid",
		"",
		"  budget: Zqxjk-synthetic",
		"",
	}, "\n")
	resolver := server.NewResolver(server.MOUNT_TYPE_VAULT)
	defer resolver.PushSimpleResource("st.yml", []byte(content))()
	err := resolver.RequireSimpleResource("st.yml").UnmarshalYamlE(&stVaultFile{})
	if err == nil {
		t.Fatal("the content decodes")
	}
	if !strings.HasSuffix(err.Error(), "st.yml: line 9 does not decode") {
		t.Fatalf("the error is %v, want line 9", err)
	}
}
