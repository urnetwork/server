// The support agent's model, which drafts replies for a person at support (sidecar/DESIGN-COMPUTE.md §28.10, owner
// decision 1420). Support belongs to no model company: who runs the model is a setting, and who may read is the signed
// policy's support line, which people are shown before their first message. The setting alone lets nothing out:
//
//	company empty   the model is URnetwork's own. A message goes only to an address inside our own network, judged on
//	                the connection itself, after the name is resolved
//	company named   that company runs it. A message goes only over TLS to a host the signed line lists for that company
//
// No redirect is followed and no proxy is taken, so neither leads a message past the check.
package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/sidecar"
)

// Which model works on support's messages: support_model.yml in the vault. No default names one.
type SupportModelSettings struct {
	// Where the chat-completions routes start, such as http://<host>:<port>/v1.
	Address string `yaml:"address"`
	// The model's name there.
	Model string `yaml:"model"`
	// The company that runs it, by its name on the signed support line. Empty: URnetwork itself.
	Company string `yaml:"company"`
	// Sent as a bearer where the address wants one.
	Key string `yaml:"key"`

	// How long one draft may take. Zero: DefaultSupportModelTimeout.
	Timeout time.Duration `yaml:"timeout"`
	// The most an answer may hold. Zero: DefaultSupportModelAnswerMaxByteCount.
	AnswerMaxByteCount int64 `yaml:"answer_max_byte_count"`
}

// The defaults of the two limits.
const (
	DefaultSupportModelTimeout            = 2 * time.Minute
	DefaultSupportModelAnswerMaxByteCount = 256 * 1024
)

var (
	// The setting names an address that the signed list doesn't cover, so nothing was sent there.
	ErrSupportModelNotCovered = errors.New("support model: the signed support line does not cover this address")
	// The model did not answer with a draft. The cause may hold customer text, so it stays out.
	ErrSupportModelUnavailable = errors.New("support model: no answer")
	errSupportModelSettings    = errors.New("support model: an address, a model, and https for a company's")
)

// One turn of what the model reads: system, user or assistant.
type SupportModelMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// All that support asks of a model. Safe for concurrent use.
type SupportModel interface {
	// Whether the model may read what was sent under line's list, judged by the setting. An own model always may.
	Covered(line *sidecar.SupportPolicyLine) error
	// The company that runs it, empty for URnetwork itself.
	Company() string
	// The model's next turn after messages.
	Answer(ctx context.Context, line *sidecar.SupportPolicyLine, messages []*SupportModelMessage) (string, error)
}

// A model behind the chat-completions form that open model servers share.
type chatSupportModel struct {
	settings  *SupportModelSettings
	endpoint  *url.URL
	transport http.RoundTripper
}

// The model the settings name. transport is a test's; nil takes one that reaches only what the header allows.
func NewSupportModel(settings *SupportModelSettings, transport http.RoundTripper) (SupportModel, error) {
	if settings == nil {
		return nil, errSupportModelSettings
	}
	copied := *settings
	if copied.Timeout <= 0 {
		copied.Timeout = DefaultSupportModelTimeout
	}
	if copied.AnswerMaxByteCount <= 0 {
		copied.AnswerMaxByteCount = DefaultSupportModelAnswerMaxByteCount
	}
	endpoint, err := url.Parse(strings.TrimSuffix(copied.Address, "/"))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		copied.Model == "" || copied.Company != strings.TrimSpace(copied.Company) {
		return nil, errSupportModelSettings
	}
	if endpoint.Scheme != "https" && (endpoint.Scheme != "http" || copied.Company != "") {
		return nil, errSupportModelSettings
	}
	if transport == nil {
		transport = newSupportModelTransport(copied.Company == "")
	}
	return &chatSupportModel{settings: &copied, endpoint: endpoint.JoinPath("chat", "completions"), transport: transport}, nil
}

// A transport without a proxy. An own model's connects only inside our own network.
func newSupportModelTransport(own bool) http.RoundTripper {
	dialer := &net.Dialer{}
	if own {
		dialer.Control = func(network string, address string, conn syscall.RawConn) error {
			// the resolved address, the one the connection is about to be made to
			if at, err := netip.ParseAddrPort(address); err != nil || !supportModelOwnAddr(at.Addr()) {
				return ErrSupportModelNotCovered
			}
			return nil
		}
	}
	return &http.Transport{Proxy: nil, DialContext: dialer.DialContext, ForceAttemptHTTP2: true, MaxIdleConns: 4, IdleConnTimeout: time.Minute}
}

// Whether addr is inside our own network: a private or loopback address, which no company outside answers at.
func supportModelOwnAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsPrivate() || addr.IsLoopback()
}

// SupportModel's.
func (self *chatSupportModel) Company() string {
	return self.settings.Company
}

// SupportModel's.
func (self *chatSupportModel) Covered(line *sidecar.SupportPolicyLine) error {
	if line == nil {
		return ErrSupportModelNotCovered
	}
	if self.settings.Company == "" {
		return nil
	}
	company := line.Subprocessor(self.settings.Company)
	if company == nil || self.endpoint.Scheme != "https" || !slices.Contains(company.Hosts, strings.ToLower(self.endpoint.Hostname())) ||
		(self.endpoint.Port() != "" && self.endpoint.Port() != "443") {
		return ErrSupportModelNotCovered
	}
	return nil
}

// The chat-completions request and the part of its answer that is read.
type chatSupportRequest struct {
	Model    string                 `json:"model"`
	Messages []*SupportModelMessage `json:"messages"`
}

type chatSupportAnswer struct {
	Choices []struct {
		Message SupportModelMessage `json:"message"`
	} `json:"choices"`
}

// SupportModel's.
func (self *chatSupportModel) Answer(ctx context.Context, line *sidecar.SupportPolicyLine, messages []*SupportModelMessage) (string, error) {
	if err := self.Covered(line); err != nil {
		return "", err
	}
	body, err := json.Marshal(&chatSupportRequest{Model: self.settings.Model, Messages: messages})
	if err != nil {
		return "", ErrSupportModelUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, self.settings.Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return "", ErrSupportModelUnavailable
	}
	request.Header.Set("Content-Type", "application/json")
	if self.settings.Key != "" {
		request.Header.Set("Authorization", "Bearer "+self.settings.Key)
	}
	// one round trip, so a redirect is an answer that is refused
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		if errors.Is(err, ErrSupportModelNotCovered) {
			return "", ErrSupportModelNotCovered
		}
		return "", ErrSupportModelUnavailable
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, self.settings.AnswerMaxByteCount+1))
	answer := &chatSupportAnswer{}
	if err != nil || response.StatusCode != http.StatusOK || self.settings.AnswerMaxByteCount < int64(len(data)) ||
		json.Unmarshal(data, answer) != nil || len(answer.Choices) == 0 || strings.TrimSpace(answer.Choices[0].Message.Content) == "" {
		return "", ErrSupportModelUnavailable
	}
	return answer.Choices[0].Message.Content, nil
}
