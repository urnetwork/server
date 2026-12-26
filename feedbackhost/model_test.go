package main

import (
	"testing"

	"github.com/urnetwork/server"
)

// The setting alone decides whose model drafts: ours needs no company, a company's is named, and none of them, or one
// that isn't whole, leaves support to people.
func TestSupportModelComesFromItsSettingAlone(t *testing.T) {
	for name, c := range map[string]struct {
		setting string
		drafts  bool
		company string
	}{
		"our own":     {setting: "address: http://10.0.0.5:8000/v1\nmodel: test-open-model\n", drafts: true},
		"a company's": {setting: "address: https://model.example.com/v1\nmodel: test-model\ncompany: Test Company\nkey: synthetic\n", drafts: true, company: "Test Company"},
		"empty":       {setting: "{}\n"},
		"no model":    {setting: "address: http://10.0.0.5:8000/v1\n"},
		"without tls": {setting: "address: http://model.example.com/v1\nmodel: test-model\ncompany: Test Company\n"},
		"no yaml":     {setting: "address: [\n"},
	} {
		pop := server.Vault.PushSimpleResource(supportModelResource, []byte(c.setting))
		model := openSupportModel()
		pop()
		if (model != nil) != c.drafts || model != nil && model.Company() != c.company {
			t.Errorf("%s: a model %v", name, model != nil)
		}
	}
}
