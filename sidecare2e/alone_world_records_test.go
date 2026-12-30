//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_records_test.go -- the taskworker's check of every network's mail records (taskworker/work/mail_records_work.go), over
// the names that this world serves: its dns edge's, and a person's own domain as they set it at their DNS host. An app shows what
// the check found, and sets a domain's mail up once it was looked at.

import (
	"context"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// How soon what is due is looked at. The taskworker comes by each 30 s.
const aloneRecordsInterval = 2 * time.Second

// See model.MailDnsReader. Two name servers and two resolvers saw the one answer there is.
type aloneRecords struct {
	dnssec *worldDnssec
}

func (self *aloneRecords) ReadMailRecord(ctx context.Context, question model.MailDnsQuestion) model.MailDnsEvidence {
	ctx, cancel := context.WithTimeout(ctx, model.DefaultMailDnsSettings().CheckTimeout)
	defer cancel()
	name, qType := dns.CanonicalName(question.Owner), dns.StringToType[question.Type]
	var reply *dns.Msg
	var err error
	if self.dnssec.atEdge(qType, name) {
		reply, err = self.dnssec.exchange(ctx, name, qType, false)
	} else {
		reply, err = self.dnssec.answer(name, qType, false)
	}
	if err != nil {
		reply = nil
	}
	seen := model.Testing_JudgeMailRecord(question, reply)
	return model.MailDnsEvidence{
		Authorities: []model.MailDnsObservation{seen, seen},
		Validators:  [2]model.MailDnsObservation{seen, seen},
	}
}

// Passes over the networks whose records are due, one after another, until ctx ends.
func followAloneRecords(ctx context.Context, world *World) {
	job := model.NewMailDnsJob(&aloneRecords{dnssec: world.dnssec})
	job.Interfaces = func(int) []server.ServicesMailInterface {
		return []server.ServicesMailInterface{{
			Interface: world.settings.LbName, Ipv4: world.settings.LbAddress, Ipv6: world.settings.LbIpv6Address, Router: true,
		}}
	}
	var pass *model.MailDnsPass
	for {
		failed := true
		server.HandleError(func() {
			next, err := job.Run(ctx, world.dnssec.root, pass, server.NowUtc())
			if err != nil && ctx.Err() == nil {
				glog.Warningf("[world]a pass over the mail records: %v\n", err)
			}
			pass, failed = next, err != nil
		})
		if pass != nil && !failed {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(aloneRecordsInterval):
		}
	}
}
