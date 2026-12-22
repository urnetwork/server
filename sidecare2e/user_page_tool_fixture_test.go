//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A page tool over a private HTTP client and the shipped extractor, for a case
// whose device has no way out to the web and reads one listed page all the
// same (BOT-7). TOOL-2 reads with the product's own web_fetch.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"
)

const (
	tool2Name = "web_fetch"
	tool2Host = "site.example"
)

// Reads only the fixture pages its sizes list. The product extractor owns every field of the resulting card.
type userTool2PageTool struct {
	client *http.Client
	sizes  map[string]int
}

// The fixture uses the name planned for the native tool.
func (self *userTool2PageTool) Name() string { return tool2Name }

// Describes the ordinary page read offered to the local scripted model.
func (self *userTool2PageTool) Description() string { return "Read a listed observatory page." }

// A single listed URL names the read.
func (self *userTool2PageTool) Schema() []byte {
	return []byte(`{"type":"object","required":["url"],"additionalProperties":false,"properties":{"url":{"type":"string"}}}`)
}

// Each tool round follows the previous page result.
func (self *userTool2PageTool) Mode() string { return sidecar.HarnessToolSequential }

// The fixture only reads its three already authorized pages.
func (self *userTool2PageTool) Tier() string { return sidecar.HarnessToolTierRead }

// Carries the finite local response into the shipped static extractor.
func (self *userTool2PageTool) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	var input struct {
		Url string `json:"url"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, err
	}
	size, listed := self.sizes[input.Url]
	if !listed {
		return nil, errors.New("the fixture URL must be one of Dana's listed pages")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, input.Url, nil)
	if err != nil {
		return nil, err
	}
	response, err := self.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Request == nil || response.Request.Method != http.MethodGet || response.Request.URL.String() != input.Url {
		return nil, fmt.Errorf("unexpected HTTP response for the listed fixture page: %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(size)+1))
	if err != nil || len(body) != size {
		return nil, fmt.Errorf("the listed fixture page did not return its advertised body: %v", err)
	}
	page, err := sidecar.FetchExtract(body, response.Header.Get("Content-Type"), response.Request.URL.String(), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &sidecar.HarnessToolResult{Text: string(encoded), Details: encoded, Trust: sidecar.HarnessToolUntrusted}, nil
}

// Reads the stored run at the handoff before the local model can use a page.
type userTool2Router struct {
	sidecar.InferRouter
	runs *sidecar.RunStore
}

// Confirms write-ahead taint and lets the actual inference router dispatch.
func (self *userTool2Router) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == sidecar.InferRoleTool {
		if request.RunId == nil {
			return nil, errors.New("the model's page result had no run")
		}
		run, err := self.runs.Get(*request.RunId)
		if err != nil || run == nil || !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
			return nil, fmt.Errorf("the page would reach the model before its run's durable taint: %v", err)
		}
	}
	return self.InferRouter.Infer(ctx, request)
}
