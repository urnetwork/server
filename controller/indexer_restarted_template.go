package controller

import (
	"github.com/urnetwork/server/model"
)

// The mail of a start of the network's indexer enclave that no person asked for, which model/compute_indexer_notice_model.go
// writes with the start. It names the device and the enclave by their ids alone, and links to nothing that acts.
type IndexerRestartedTemplate struct {
	model.IndexerRestarted
	BaseTemplate
}

func (self *IndexerRestartedTemplate) Name() string {
	return model.IndexerRestartedTemplateName
}

func (self *IndexerRestartedTemplate) When() string {
	return securityNoticeTime(self.StartTime)
}
