//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The program templates of a sponsor's devices: the capability a deployment's provision source may have beside its
// launches (sidecar.ProgramTemplateProvider), which a test gives the sponsor and which is unavailable without one.
package sidecare2e

import (
	"context"

	"github.com/urnetwork/sidecar"
)

type enclaveTemplates interface {
	sidecar.ProgramTemplateProvider
	sidecar.ProgramTemplateCheckReader
	sidecar.ProgramTemplateReportReader
}

func (self *enclaveSponsor) TemplateOffer(ctx context.Context, owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.TemplateOffer(ctx, owner, repository, task)
}

func (self *enclaveSponsor) TemplateInstalled(ctx context.Context, owner sidecar.ProgramTemplateOwner, revision sidecar.Id, repository string, program, schedule sidecar.Id, release string) (*sidecar.ProgramTemplateResult, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.TemplateInstalled(ctx, owner, revision, repository, program, schedule, release)
}

func (self *enclaveSponsor) OpenTemplateInstall(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateInstaller, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.OpenTemplateInstall(ctx, checkout)
}

func (self *enclaveSponsor) OpenTemplateRun(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateChecker, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.OpenTemplateRun(ctx, checkout)
}

func (self *enclaveSponsor) ReadTemplateChecks(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateCheckEvidence, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.ReadTemplateChecks(ctx, scope)
}

func (self *enclaveSponsor) ReadTemplateReport(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
	if self.templates == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.templates.ReadTemplateReport(ctx, scope)
}
