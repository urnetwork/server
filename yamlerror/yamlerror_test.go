package yamlerror

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Content too large to look for the line in has an error that names the file,
// and holds nothing of it.
func TestDecodeWithoutALine(t *testing.T) {
	content := []byte(strings.Repeat("- a\n", 5000) + "- *Zqxjk-synthetic\n")
	var values []string
	decoderErr := yaml.Unmarshal(content, &values)
	if decoderErr == nil {
		t.Fatal("the content decodes")
	}
	if err := Decode("synthetic.yml", content, &values, decoderErr); err.Error() != "synthetic.yml: does not decode" {
		t.Fatalf("the error is %v", err)
	}
}

// A block of a file, read by itself, is reported with its line in the file.
func TestDecodeOfANodeNamesTheLineInTheFile(t *testing.T) {
	var file struct {
		Block yaml.Node `yaml:"block"`
	}
	if err := yaml.Unmarshal([]byte("a: 1\n\n# text\nblock:\n  key: s\n  count: Zqxjk\n"), &file); err != nil {
		t.Fatal(err)
	}
	var block struct {
		Key   string `yaml:"key"`
		Count uint64 `yaml:"count"`
	}
	decoderErr := file.Block.Decode(&block)
	if decoderErr == nil || !strings.Contains(decoderErr.Error(), "Zqxjk") {
		t.Fatalf("the decoder's own error is %v: the case shows nothing", decoderErr)
	}
	if err := Decode("synthetic.yml", nil, &block, decoderErr); err.Error() != "synthetic.yml: line 6 does not decode" {
		t.Fatalf("the error is %v", err)
	}
}
