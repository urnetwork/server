package controller

import (
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A wrong value or key in the reserved upload block is reported with its line in
// st.yml, wherever in the file the block stands. The block is encoded again
// before it is decoded, so the decoder's own lines are not the file's: what the
// generic decoder refuses would be named by them, and what a value's own type
// refuses would have none.
func TestReservedUploadBlockThatDoesNotDecodeNamesTheLineOfTheFile(t *testing.T) {
	for name, testCase := range map[string]struct {
		block []string
		line  string
	}{
		"a value of another type": {[]string{
			"  budget:",
			"    retry_requests_per_hour: 1",
			"    objects_per_hour: 1",
			"    bytes_per_hour: 1",
			"",
			"  native_rpc_urls: Zqxjk-synthetic",
		}, "line 11"},
		"a key that is none": {[]string{
			"  native_rpc_urls:",
			"    - https://synthetic.invalid",
			"  Zqxjk: 1",
		}, "line 8"},
		"a value its own type refuses": {[]string{
			"  native_rpc_urls:",
			"    - https://synthetic.invalid",
			"",
			"  budget: Zqxjk-synthetic",
		}, "line 9"},
	} {
		t.Run(name, func(t *testing.T) {
			content := strings.Join(append([]string{
				"# text",
				"",
				"profile: mainnet",
				"enabled: false",
				"reserved_attempt_upload:",
			}, testCase.block...), "\n") + "\n"
			resolver := server.NewResolver(server.MOUNT_TYPE_VAULT)
			defer resolver.PushSimpleResource("st.yml", []byte(content))()
			err := resolver.RequireSimpleResource("st.yml").UnmarshalYamlE(&stVaultFile{})
			if err == nil {
				t.Fatal("the content decodes")
			}
			if strings.Contains(err.Error(), "Zqxjk") || !strings.HasSuffix(err.Error(), "st.yml: "+testCase.line+" does not decode") {
				t.Fatalf("the error is %v, want %s", err, testCase.line)
			}
		})
	}
}
