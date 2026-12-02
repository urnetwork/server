//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Drives native Harness and gateway callers with an in-process model and no external inference requests.
type scriptedInferRouter struct {
	model   *computetest.ScriptedModel
	catalog *sidecar.InferCatalog
}

func newScriptedInferRouter(ctx context.Context, model *computetest.ScriptedModel) (*scriptedInferRouter, error) {
	capabilities, err := model.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	catalog, err := sidecar.NewInferLocalCatalog(model.Manifest(), capabilities, sidecar.DefaultInferSettings())
	if err != nil {
		return nil, err
	}
	return &scriptedInferRouter{model: model, catalog: catalog}, nil
}

func (self *scriptedInferRouter) Catalog(ctx context.Context) (*sidecar.InferCatalog, error) {
	return self.catalog, ctx.Err()
}

func (self *scriptedInferRouter) Check(ctx context.Context, request *sidecar.InferRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := self.catalog.Resolve(request.Model, "")
	return err
}

func (self *scriptedInferRouter) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if err := self.Check(ctx, request); err != nil {
		return nil, err
	}
	events := make(chan *sidecar.InferEvent)
	go func() {
		defer close(events)
		emit := func(event *sidecar.InferEvent) {
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}
		if err := self.model.Generate(ctx, &sidecar.InferCall{Request: request, Name: request.Model}, emit); err != nil {
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventError, Error: &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: err.Error()}})
			return
		}
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventEnd})
	}()
	return events, nil
}
