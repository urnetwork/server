// The support agent's model, as operations sets it: support_model.yml in the vault (feedback.SupportModelSettings). An
// open model on our own machines and a company's are the same setting with another address, and neither is a default.
package main

import (
	"errors"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
)

// The vault's name for the setting.
const supportModelResource = "support_model.yml"

// The model the setting names, nil without one: then the host drafts nothing and people answer alone. A setting that
// doesn't read is said without its contents, which hold an address and a key, and never stops support itself.
func openSupportModel() feedback.SupportModel {
	resource, err := server.Vault.SimpleResource(supportModelResource)
	if err != nil {
		if !errors.Is(err, server.ErrResourceNotFound) {
			glog.Infof("[feedback]%s can't be read: no drafts\n", supportModelResource)
		}
		return nil
	}
	settings := &feedback.SupportModelSettings{}
	if err := resource.UnmarshalYamlE(settings); err != nil {
		glog.Infof("[feedback]%s doesn't read: no drafts\n", supportModelResource)
		return nil
	}
	model, err := feedback.NewSupportModel(settings, nil)
	if err != nil {
		glog.Infof("[feedback]%s is not usable: no drafts\n", supportModelResource)
		return nil
	}
	return model
}
