// Package computesign is the route compute_direct_settle has its usage lookups signed by (DESIGN-COMPUTE §10.5, §14.5,
// §6.6; QD-1245). A lookup is a request under URnetwork's account at the provider, so K_P signs it, and K_P's key is on
// the computeservice hosts alone, while the job runs on taskworker. So taskworker sends the message and the block's own
// signer signs it: POST /v1/gamma/sign, which Handler serves in front of the broker's routes and Client asks.
//
//	who     the taskworker class of the internal gate (server.InternalGateCallerTaskworker), by its bearer's hash in the
//	        block's own compute-internal-gate-verify.yml. No sidecar's token is one, and a block with no such file, or
//	        no signer, serves no such route
//	what    an account read, and nothing that costs (computeservice.GammaHotkeySigner.SignAccountRead): not a direct
//	        call, so a taken bearer reads what URnetwork's calls cost and starts none. The signer holds it to the policy,
//	        the nonce's window and its own rate, as it does the broker's
//	answer  K_P's public side, and the signature where a message was sent
//
// QD-1245 made the route for a scheduled spend's signature. QD-1636 took the scheduled spends out, and it signs none.
// Nothing here logs or returns a key, a bearer, a message or a signature in an error.
package computesign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// The route on the compute block.
const Path = "/v1/gamma/sign"

// The block's verify file among its secret_files, in the internal gate's form: taskworker's digest and no other's.
const VerifyFileName = "compute-internal-gate-verify.yml"

// What the route signs with: the block's GammaHotkeySigner.
type AccountReadSigner interface {
	Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error)
	SignAccountRead(ctx context.Context, provider computeservice.ComputeProviderId, message []byte) ([]byte, error)
}

var _ AccountReadSigner = (*computeservice.GammaHotkeySigner)(nil)

// Both ends' bounds.
type Settings struct {
	// The most bytes a request, and an answer, may hold: 4 KiB, a message at the signer's own bound in base64 and more.
	RequestMaxByteCount int64
	AnswerMaxByteCount  int64
	// How long one request may take: 5 s, half of what a whole lookup may (DirectLookupTimeout).
	RequestTimeout time.Duration
	// How long the client keeps a provider's K_P: 1 min, a run of the job.
	HotkeyTimeout time.Duration
}

func DefaultSettings() *Settings {
	return &Settings{
		RequestMaxByteCount: 4 * 1024,
		AnswerMaxByteCount:  4 * 1024,
		RequestTimeout:      5 * time.Second,
		HotkeyTimeout:       1 * time.Minute,
	}
}

func (self *Settings) validate() error {
	if self.RequestMaxByteCount <= 0 || self.AnswerMaxByteCount <= 0 || self.RequestTimeout <= 0 || self.HotkeyTimeout <= 0 {
		return fmt.Errorf("%w: settings", ErrRefused)
	}
	return nil
}

// The request: a provider, and the btauth/1 message to sign, empty to ask only for its K_P.
type signRequest struct {
	Provider string `json:"provider"`
	Message  []byte `json:"message,omitempty"`
}

type signAnswer struct {
	Hotkey    string `json:"hotkey"`
	PublicKey []byte `json:"public_key"`
	Scheme    string `json:"scheme"`
	Signature []byte `json:"signature,omitempty"`
}

// The block did not sign, or the route cannot be used. The text names the part, never what was sent.
var ErrRefused = errors.New("compute signing route")

// The block's end. Safe for concurrent use.
type Handler struct {
	signer   AccountReadSigner
	verifier *server.InternalGateVerifier
	settings *Settings
}

var _ http.Handler = (*Handler)(nil)

// settings may be nil: the defaults.
func NewHandler(signer AccountReadSigner, verifier *server.InternalGateVerifier, settings *Settings) (*Handler, error) {
	if settings == nil {
		settings = DefaultSettings()
	}
	if err := settings.validate(); err != nil {
		return nil, err
	}
	if signer == nil || verifier == nil {
		return nil, fmt.Errorf("%w: no signer or no verify file", ErrRefused)
	}
	return &Handler{signer: signer, verifier: verifier, settings: settings}, nil
}

// See the file header. A refusal is its status alone: 403 for any other caller, 404 for a provider with no K_P here,
// 429 past the signer's rate, 422 for a message it does not sign.
func (self *Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	refuse := func(status int) { http.Error(writer, http.StatusText(status), status) }
	if caller, ok := self.verifier.Authenticate(request); !ok || caller != server.InternalGateCallerTaskworker {
		refuse(http.StatusForbidden)
		return
	}
	if request.Method != http.MethodPost {
		refuse(http.StatusMethodNotAllowed)
		return
	}
	asked := &signRequest{}
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, self.settings.RequestMaxByteCount))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(asked); err != nil {
		refuse(http.StatusBadRequest)
		return
	}
	provider := computeservice.ComputeProviderId(asked.Provider)
	hotkey, err := self.signer.Hotkey(provider)
	if err != nil || hotkey == nil {
		refuse(http.StatusNotFound)
		return
	}
	answer := &signAnswer{Hotkey: hotkey.Ss58, PublicKey: hotkey.PublicKey, Scheme: hotkey.Scheme}
	if 0 < len(asked.Message) {
		answer.Signature, err = self.signer.SignAccountRead(request.Context(), provider, asked.Message)
		switch {
		case errors.Is(err, computeservice.GammaSignerRateLimited):
			refuse(http.StatusTooManyRequests)
			return
		case err != nil:
			refuse(http.StatusUnprocessableEntity)
			return
		}
	}
	data, err := json.Marshal(answer)
	if err != nil {
		refuse(http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	_, _ = writer.Write(data)
}

type ClientArgs struct {
	// The compute service's base URL, http or https, with no final slash.
	ComputeUrl string
	// taskworker's internal gate bearer (server.LoadInternalGateCredential). A secret: never logged.
	Bearer string
	// nil: DefaultSettings.
	Settings *Settings
	// nil: a client of its own. Either follows no redirect.
	HttpClient *http.Client
	// nil: real time.
	Clock sidecar.Clock
}

type clientHotkey struct {
	hotkey  computeservice.ComputeHotkey
	expires time.Time
}

// taskworker's end: the broker's own signing interface, for account reads alone. Safe for concurrent use.
type Client struct {
	routeUrl   string
	bearer     string
	settings   *Settings
	httpClient *http.Client
	clock      sidecar.Clock

	stateLock sync.Mutex
	hotkeys   map[computeservice.ComputeProviderId]*clientHotkey
}

var _ computeservice.ComputeHotkeySigner = (*Client)(nil)

func NewClient(args *ClientArgs) (*Client, error) {
	if args == nil {
		return nil, fmt.Errorf("%w: no args", ErrRefused)
	}
	settings := args.Settings
	if settings == nil {
		settings = DefaultSettings()
	}
	if err := settings.validate(); err != nil {
		return nil, err
	}
	if args.Bearer == "" {
		return nil, fmt.Errorf("%w: no bearer", ErrRefused)
	}
	computeUrl, err := url.Parse(args.ComputeUrl)
	if err != nil || (computeUrl.Scheme != "http" && computeUrl.Scheme != "https") || computeUrl.Host == "" || strings.HasSuffix(args.ComputeUrl, "/") {
		return nil, fmt.Errorf("%w: compute url", ErrRefused)
	}
	httpClient := &http.Client{Transport: &http.Transport{}}
	if args.HttpClient != nil {
		copied := *args.HttpClient
		httpClient = &copied
	}
	// a redirect is answered as the refusal it is, so the bearer goes to the compute service alone
	httpClient.CheckRedirect = func(request *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	clock := args.Clock
	if clock == nil {
		clock = sidecar.RealClock{}
	}
	return &Client{
		routeUrl: args.ComputeUrl + Path, bearer: args.Bearer, settings: settings, httpClient: httpClient, clock: clock,
		hotkeys: map[computeservice.ComputeProviderId]*clientHotkey{},
	}, nil
}

// See computeservice.ComputeHotkeySigner. Kept for HotkeyTimeout.
func (self *Client) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	self.stateLock.Lock()
	kept := self.hotkeys[provider]
	self.stateLock.Unlock()
	if kept == nil || !self.clock.Now().Before(kept.expires) {
		answer, err := self.ask(context.Background(), provider, nil)
		if err != nil {
			return nil, err
		}
		kept = &clientHotkey{
			hotkey:  computeservice.ComputeHotkey{Ss58: answer.Hotkey, PublicKey: answer.PublicKey, Scheme: answer.Scheme},
			expires: self.clock.Now().Add(self.settings.HotkeyTimeout),
		}
		self.stateLock.Lock()
		self.hotkeys[provider] = kept
		self.stateLock.Unlock()
	}
	hotkey := kept.hotkey
	hotkey.PublicKey = bytes.Clone(hotkey.PublicKey)
	return &hotkey, nil
}

// See computeservice.ComputeHotkeySigner. The route signs no call that costs, whatever its limits.
func (self *Client) Permit(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	return fmt.Errorf("%w: a call that costs", ErrRefused)
}

// See computeservice.ComputeHotkeySigner. A call with its cost is refused here, and a message that is no account read
// by the block.
func (self *Client) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, spend *computeservice.ComputeHotkeySpend) ([]byte, error) {
	if spend != nil {
		return nil, fmt.Errorf("%w: a call that costs", ErrRefused)
	}
	if len(message) == 0 {
		return nil, fmt.Errorf("%w: no message", ErrRefused)
	}
	answer, err := self.ask(ctx, provider, message)
	if err != nil {
		return nil, err
	}
	if len(answer.Signature) == 0 {
		return nil, fmt.Errorf("%w: the answer holds no signature", ErrRefused)
	}
	return answer.Signature, nil
}

func (self *Client) ask(ctx context.Context, provider computeservice.ComputeProviderId, message []byte) (*signAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	data, err := json.Marshal(&signRequest{Provider: string(provider), Message: message})
	if err != nil {
		return nil, fmt.Errorf("%w: a request that does not form", ErrRefused)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.routeUrl, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: a request that does not form", ErrRefused)
	}
	request.Header.Set("Authorization", "Bearer "+self.bearer)
	request.Header.Set("Content-Type", "application/json")
	response, err := self.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: the compute service did not answer", ErrRefused)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: the compute service answered %d", ErrRefused, response.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, self.settings.AnswerMaxByteCount+1))
	if err != nil || self.settings.AnswerMaxByteCount < int64(len(data)) {
		return nil, fmt.Errorf("%w: an answer that did not read", ErrRefused)
	}
	answer := &signAnswer{}
	if err := json.Unmarshal(data, answer); err != nil {
		return nil, fmt.Errorf("%w: an answer that is not the route's", ErrRefused)
	}
	var account computeservice.GammaAccountId
	if copy(account[:], answer.PublicKey) != len(account) || len(answer.PublicKey) != len(account) || account.Ss58() != answer.Hotkey {
		return nil, fmt.Errorf("%w: an answer whose hotkey is not its public key's", ErrRefused)
	}
	return answer, nil
}
