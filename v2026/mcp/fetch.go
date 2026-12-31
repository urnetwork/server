package mcp

// The fetch tool: an http request issued from a chosen egress location, with
// the page's static resources optionally returned alongside it.
//
// Everything that must survive between calls travels through the caller,
// because the transport is stateless: the signed proxy id names the egress,
// the sealed cookie jar carries the session, and a sealed continuation carries
// resources that did not fit in the call budget. Each result restates exactly
// what to pass back, since a caller that has to infer the protocol from a
// schema gets it wrong.
//
// One call is bounded by fetchCallBudget, which sits inside the http write
// timeout, so a page with many resources finishes across several calls instead
// of being cut off mid-response.

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/jsonschema-go/jsonschema"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strings"
	"syscall"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/oauth"
)

// Tunables. The proxy and target knobs are variables rather than constants so
// the integration test can point at a loopback web server through a plain http
// proxy; production leaves them at their defaults.
var (
	fetchUsePlainHttpProxy = false
	fetchCallBudget        = 20 * time.Second
	// when set, the proxy ingress is reached at this host:port instead of the
	// one recorded on the proxy client row. The row names the configured proxy
	// host, which in an integration test is not the ephemeral local ingress.
	fetchProxyAddrOverride = ""
)

const (
	fetchMaxRedirects        = 5
	fetchMaxIdleConns        = 32
	fetchIdleConnTimeout     = 30 * time.Second
	fetchTlsHandshakeTimeout = 10 * time.Second
	fetchProxyDialTimeout    = 10 * time.Second
	fetchProxyKeepAlive      = 30 * time.Second

	fetchDefaultMaxResources     = 8
	fetchMaxResources            = 32
	fetchDefaultMaxResourceBytes = 512 * 1024
	fetchMaxResourceBytes        = 2 * 1024 * 1024
	fetchMaxEmbeddedBytes        = 8 * 1024 * 1024
	fetchMaxBodyBytes            = 4 * 1024 * 1024
	fetchMaxRequestBodyBytes     = 1024 * 1024
	fetchMaxHeaderBytes          = 32 * 1024
	fetchMaxHeaders              = 64

	// sealed state outlives a normal agent session without being indefinite
	fetchSealTtl = 6 * time.Hour

	includeResourcesNone  = "none"
	includeResourcesLinks = "links"
	includeResourcesEmbed = "embed"
)

const (
	MsgFetchUnauthenticated = "This tool requires an authorized access token carrying the mcp:fetch scope."
	MsgFetchUpgradeRequired = "The network is at its plan's concurrent client limit and cannot open another egress proxy."

	// at the plan's proxy cap with no plan sold by x402 (owner 2026-12-18)
	MsgFetchProxyLimitNextStep = "The network's plan is at its hosted proxy limit. Release a proxy (or pass back a signed_proxy_id to reuse one), or a person on the account adds a plan at https://ur.io; then call again."

	// a network whose plan has no hosted proxies, for fetch and proxy_create
	// (proRequiredAnswer)
	MsgPlanRequiredNextStep = "A person on the account adds a plan at https://ur.io, then call again."
	// the same where x402 sells the Team month: agents buy Teams, not Pro
	// (owner 2026-12-18)
	MsgTeamRequiredNextStep = "Buy a Team month by x402 at POST /x402/purchase, sku_id " + model.TeamX402SkuMonth + ", then call again. Or a person on the account adds a plan at https://ur.io."

	MsgFetchOutOfData         = "The network is out of data, so the page cannot be loaded."
	MsgFetchOutOfDataNextStep = "A person on the account adds data for the network at https://ur.io, then call again."
)

// Input of the fetch tool. Every threaded field is optional on the first call
// and is meant to be echoed back from the previous result afterwards.
type FetchArgs struct {
	Url    string `json:"url" jsonschema:"The absolute http or https URL to load, e.g. 'https://example.com/page'."`
	Method string `json:"method,omitempty" jsonschema:"HTTP method. Defaults to GET."`

	Location string `json:"location,omitempty" jsonschema:"Where the request should egress from, as a place name such as 'Japan', 'Germany', or 'New York'. Ignored when signed_proxy_id is given and still valid. Keep passing the same location alongside signed_proxy_id so the egress can be re-established if it expires."`

	SignedProxyId string `json:"signed_proxy_id,omitempty" jsonschema:"Pass back the signed_proxy_id from a previous fetch result to reuse the same egress location for follow-on loads. Omit on the first call."`
	Cookies       string `json:"cookies,omitempty" jsonschema:"Pass back the cookies value from a previous fetch result to keep the session (logins, consent) across loads. Opaque; do not modify or interpret it. URnetwork's server holds the key that seals it and reads it on every call."`
	Continuation  string `json:"continuation,omitempty" jsonschema:"Pass back the continuation value from a previous fetch result to collect the resources that did not fit in that call. When set, url is ignored."`

	Headers map[string]string `json:"headers,omitempty" jsonschema:"Extra request headers to send."`
	Body    string            `json:"body,omitempty" jsonschema:"Request body, for methods that take one."`

	IncludeResources string `json:"include_resources,omitempty" jsonschema:"How to return resources the page references (images, stylesheets, scripts, media): 'none', 'links' to list them without content, or 'embed' to also return their bytes. Defaults to 'links'."`
	MaxResources     int    `json:"max_resources,omitempty" jsonschema:"Maximum number of referenced resources to return. Defaults to 8."`
	MaxResourceBytes int    `json:"max_resource_bytes,omitempty" jsonschema:"Maximum bytes for any single embedded resource; larger ones are returned as links instead. Defaults to 524288."`

	Payment string `json:"payment,omitempty" jsonschema:"A signed x402 payment for terms a previous fetch result quoted (accepts, or payment_required): base64 of the PaymentPayload JSON, as the PAYMENT-SIGNATURE header carries it, x402 v2 or v1. Retry the same call with it to settle the upgrade and continue. An x402 MCP client sends the payment in _meta x402/payment instead; send it in one place only."`
}

// The x402 MCP transport's _meta keys (specs/transports-v2/mcp.md): the
// client sends its PaymentPayload in the tool call's _meta["x402/payment"],
// and the server answers a settled payment's SettlementResponse in the
// result's _meta["x402/payment-response"].
const (
	x402MetaPayment         = "x402/payment"
	x402MetaPaymentResponse = "x402/payment-response"
)

// One resource the page referenced.
type FetchResourceEntry struct {
	Url         string `json:"url"`
	Kind        string `json:"kind"`
	ContentType string `json:"content_type,omitempty"`
	SizeBytes   int    `json:"size_bytes,omitempty"`
	Embedded    bool   `json:"embedded"`
	Error       string `json:"error,omitempty"`
}

// Structured output of the fetch tool.
type FetchResult struct {
	SignedProxyId string `json:"signed_proxy_id,omitempty"`
	Cookies       string `json:"cookies,omitempty"`
	Continuation  string `json:"continuation,omitempty"`

	Location    string `json:"location,omitempty"`
	Status      int    `json:"status,omitempty"`
	FinalUrl    string `json:"final_url,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	DurationMs  int64  `json:"duration_ms"`
	Truncated   bool   `json:"truncated,omitempty"`

	Resources []*FetchResourceEntry `json:"resources"`

	// When a plan limit needs a payment, the result is the x402 MCP
	// transport's PaymentRequired (specs/transports-v2/mcp.md): it sits at
	// the top level of the structured output, where an x402 MCP client looks
	// for x402Version and accepts (in v2, with v1 only when no network can be
	// quoted in v2), and its JSON is the first text content.
	X402Version int                          `json:"x402Version,omitempty"`
	Error       string                       `json:"error,omitempty"`
	Resource    *controller.X402ResourceInfo `json:"resource,omitempty"`
	Accepts     any                          `json:"accepts,omitempty"`
	// the same terms in x402 v1, as earlier results carried them
	PaymentRequired *controller.X402PaymentRequired `json:"payment_required,omitempty"`
	// the v2 terms' extensions, the Bazaar's discovery of the tool among them,
	// where the x402 MCP transport looks for them
	Extensions map[string]any `json:"extensions,omitempty"`

	// which plan rule refused the call, as auth-client's error.reason names it
	// (model.ReasonProxyProRequired); empty for every other result
	Reason string `json:"reason,omitempty"`

	// what the caller should do next, restated in the structured output as
	// well as in the text content
	NextStep string `json:"next_step,omitempty"`
}

// Sealed state carrying resources that did not fit in the call budget.
type fetchContinuation struct {
	SignedProxyId    string        `json:"p"`
	PageUrl          string        `json:"u"`
	CredentialOrigin string        `json:"o"`
	Pending          []*pendingRef `json:"r"`
	Include          string        `json:"i"`
	MaxBytes         int           `json:"b"`
}

type pendingRef struct {
	Url  string `json:"u"`
	Kind string `json:"k"`
}

// Sealed cookie jar, stored per origin so it can be rehydrated into a
// net/http jar on the next call.
type cookieJarState struct {
	Origins map[string][]*storedCookie `json:"o"`
}

type storedCookie struct {
	Name  string `json:"n"`
	Value string `json:"v"`
}

// Handles the fetch tool call and records bounded aggregate I/O/result
// classes from values the implementation already constructed.
func fetchTool(
	ctx context.Context,
	req *mcpsdk.CallToolRequest,
	args FetchArgs,
) (callResult *mcpsdk.CallToolResult, out *FetchResult, err error) {
	mcpToolBytesTotal.WithLabelValues("fetch", "input").Add(float64(fetchInputBytes(args)))
	purchase := &fetchPurchase{}
	callResult, out, err = fetchToolImpl(ctx, req, args, purchase)
	// A payment that settled is reported on whatever the call answers, even
	// when the fetch after it failed: the money moved and Pro is granted
	// (specs/transports-v2/mcp.md, "Settlement Response Delivery").
	if err == nil && purchase.settlement != nil {
		if callResult == nil {
			callResult = &mcpsdk.CallToolResult{}
		}
		if callResult.Meta == nil {
			callResult.Meta = mcpsdk.Meta{}
		}
		callResult.Meta[x402MetaPaymentResponse] = purchase.settlement
	}
	resultClass := "succeeded"
	if err != nil {
		resultClass = "error"
	} else if callResult != nil && callResult.IsError {
		resultClass = "tool_error"
	}
	if callResult != nil {
		mcpToolBytesTotal.WithLabelValues("fetch", "output").Add(float64(mcpContentBytes(callResult.Content)))
	}
	status := 0
	truncated := false
	continuation := false
	payment := false
	if out != nil {
		status = out.Status
		truncated = out.Truncated
		continuation = out.Continuation != ""
		payment = out.X402Version != 0
		for _, resource := range out.Resources {
			itemClass := "link"
			if resource.Error != "" {
				itemClass = "error"
			} else if resource.Embedded {
				itemClass = "embedded"
			}
			mcpToolItemsTotal.WithLabelValues("fetch", itemClass, resultClass).Inc()
		}
	}
	mcpFetchResultsTotal.WithLabelValues(
		resultClass,
		mcpStatusClass(status),
		boolMetricLabel(truncated),
		boolMetricLabel(continuation),
		boolMetricLabel(payment),
	).Inc()
	return callResult, out, err
}

// fetchPurchase is what a fetch call's payment settled, for the result's
// _meta: the SettlementResponse, in the payment's protocol version.
type fetchPurchase struct {
	settlement any
}

// fetchPayment is the x402 payment a fetch call presents, as base64 of the
// PaymentPayload JSON (the form X402Purchase reads), or "" when it presents
// none. An x402 MCP client sends the PaymentPayload object in
// _meta["x402/payment"] (specs/transports-v2/mcp.md); a caller following the
// tool's own schema sends the header form in the payment argument, or the
// JSON object as text. A call that sends both is refused: which one would be
// settled is not the server's guess to make.
func fetchPayment(req *mcpsdk.CallToolRequest, args FetchArgs) (string, error) {
	var metaPayment any
	if req != nil && req.Params != nil && req.Params.Meta != nil {
		metaPayment = req.Params.Meta[x402MetaPayment]
	}
	argPayment := strings.TrimSpace(args.Payment)
	if metaPayment != nil && argPayment != "" {
		return "", errors.New(`Send the payment once: in _meta["x402/payment"] or in payment, not both.`)
	}
	if metaPayment != nil {
		encoded, err := json.Marshal(metaPayment)
		if err != nil {
			return "", errors.New(`The payment in _meta["x402/payment"] is not an x402 PaymentPayload.`)
		}
		return base64.StdEncoding.EncodeToString(encoded), nil
	}
	if strings.HasPrefix(argPayment, "{") {
		return base64.StdEncoding.EncodeToString([]byte(argPayment)), nil
	}
	return argPayment, nil
}

// fetchToolImpl executes one bounded fetch operation.
func fetchToolImpl(
	ctx context.Context,
	req *mcpsdk.CallToolRequest,
	args FetchArgs,
	purchase *fetchPurchase,
) (*mcpsdk.CallToolResult, *FetchResult, error) {
	startTime := time.Now()

	// this tool provisions a billed egress client, so it needs its own scope
	// beyond the read scope the transport already required
	if !tokenHasScope(ctx, oauth.ScopeMcpFetch) {
		return insufficientScopeResult(oauth.ScopeMcpFetch), nil, nil
	}

	clientSession, err := clientSessionFromToken(ctx, req)
	if err != nil {
		return fetchErrorResult(MsgFetchUnauthenticated), nil, nil
	}
	defer clientSession.Cancel()
	binding, err := tokenStateBinding(ctx)
	if err != nil {
		return fetchErrorResult(MsgFetchUnauthenticated), nil, nil
	}

	budgetCtx, cancelBudget := context.WithTimeout(clientSession.Ctx, fetchCallBudget)
	defer cancelBudget()
	releaseFetch, err := defaultFetchConcurrencyLimiter.acquire(budgetCtx, binding)
	if err != nil {
		return fetchErrorResult("Too many concurrent fetch calls for this identity. Retry shortly."), nil, nil
	}
	defer releaseFetch()

	if err := validateFetchRequestMetadata(args); err != nil {
		return fetchErrorResult(err.Error()), nil, nil
	}

	// a store's client pays nothing in the tool: its network's plan and
	// balance pay (listing_safe.go)
	listingSafe := listingSafeContext(ctx)

	// before a payment is settled and before a data pack is quoted: neither
	// loads a page for a network whose plan has no hosted proxies
	if upgrade := hostedProxyUpgradeRequired(clientSession); upgrade != nil {
		if listingSafe {
			return listingSafeFetchShortResult(upgrade)
		}
		return fetchUpgradeResult(upgrade)
	}

	payment, err := fetchPayment(req, args)
	if err != nil {
		return fetchErrorResult(err.Error()), nil, nil
	}
	if listingSafe && payment != "" {
		return fetchErrorResult(oauth.ListingSafeShortText), nil, nil
	}
	if payment != "" {
		result, err := settleFetchPayment(clientSession, payment)
		if err != nil {
			glog.Infof("[mcp]fetch payment settle error = %s\n", err)
			return fetchPaymentFailedResult(err)
		}
		purchase.settlement = result.SettlementResponse()
	}

	// a network with no data left loads nothing: say so first, with a data
	// pack's terms where they may be shown, before an egress is opened
	if model.GetActiveTransferBalanceByteCount(clientSession.Ctx, clientSession.ByJwt.NetworkId) <= 0 {
		return fetchOutOfDataResult(listingSafe)
	}

	var continuation *fetchContinuation
	if args.Continuation != "" {
		continuation = &fetchContinuation{}
		if err := unseal(sealLabelContinuation, binding, args.Continuation, continuation); err != nil {
			return fetchErrorResult(
				"The continuation is expired or invalid. Start the page again with url.",
			), nil, nil
		}
		// the continuation names the egress it was produced against
		args.SignedProxyId = continuation.SignedProxyId
	}

	// validate the target before provisioning anything: acquiring an egress
	// opens a billed client, which a request that is going to be refused
	// should never pay for
	var pageUrl *url.URL
	if continuation == nil {
		pageUrl, err = url.Parse(strings.TrimSpace(args.Url))
		if err != nil {
			return fetchErrorResult("The url could not be parsed."), nil, nil
		}
		if err := validateFetchUrl(pageUrl); err != nil {
			return fetchErrorResult(err.Error()), nil, nil
		}
	}

	proxy, upgrade, err := acquireProxy(clientSession, binding, args.SignedProxyId, args.Location)
	if err != nil {
		glog.Infof("[mcp]fetch acquire proxy error = %s\n", err)
		return fetchErrorResult(err.Error()), nil, nil
	}
	if upgrade != nil {
		if listingSafe {
			return listingSafeFetchShortResult(upgrade)
		}
		return fetchUpgradeResult(upgrade)
	}

	jar, err := newCookieJar(binding, args.Cookies)
	if err != nil {
		return fetchErrorResult("The cookies value is expired or invalid. Retry without it."), nil, nil
	}

	httpClient, err := newProxyHttpClient(proxy, fetchCallBudget)
	if err != nil {
		return fetchErrorResult(err.Error()), nil, nil
	}
	out := &FetchResult{
		SignedProxyId: proxy.signedProxyId,
		Location:      proxy.location,
		Resources:     []*FetchResourceEntry{},
	}
	contents := []mcpsdk.Content{}
	origins := map[string]*url.URL{}

	includeResources := args.IncludeResources
	maxResourceBytes := args.MaxResourceBytes
	var pending []*pendingRef
	var credentialOrigin *url.URL
	var pageOrigin *url.URL

	if continuation != nil {
		// resuming: the page is already delivered, only resources remain
		out.FinalUrl = continuation.PageUrl
		includeResources = continuation.Include
		maxResourceBytes = continuation.MaxBytes
		pending = continuation.Pending
		credentialOrigin, err = url.Parse(continuation.CredentialOrigin)
		if err != nil || credentialOrigin.Scheme == "" || credentialOrigin.Host == "" {
			return fetchErrorResult("The continuation is expired or invalid. Start the page again with url."), nil, nil
		}
		pageOrigin, err = url.Parse(continuation.PageUrl)
		if err != nil || pageOrigin.Scheme == "" || pageOrigin.Host == "" {
			return fetchErrorResult("The continuation is expired or invalid. Start the page again with url."), nil, nil
		}
		httpClient.Jar = &originScopedCookieJar{jar: jar, sendOrigin: pageOrigin}
		if fetchMaxResources < len(pending) {
			pending = pending[:fetchMaxResources]
		}
	} else {
		pageUrl, err := url.Parse(strings.TrimSpace(args.Url))
		if err != nil {
			return fetchErrorResult("The url could not be parsed."), nil, nil
		}
		if err := validateFetchUrl(pageUrl); err != nil {
			return fetchErrorResult(err.Error()), nil, nil
		}

		credentialOrigin = pageUrl
		httpClient.Jar = &originScopedCookieJar{jar: jar, sendOrigin: credentialOrigin}
		page, err := fetchOne(
			budgetCtx,
			httpClient,
			args.Method,
			pageUrl,
			pageUrl,
			args.Headers,
			args.Body,
			fetchMaxBodyBytes,
		)
		if err != nil {
			logFetchError(err)
			return fetchErrorResult(fmt.Sprintf("The request failed: %s", err)), nil, nil
		}

		origins[originKey(page.finalUrl)] = page.finalUrl
		pageOrigin = page.finalUrl
		httpClient.Jar = &originScopedCookieJar{jar: jar, sendOrigin: pageOrigin}
		out.Status = page.status
		out.FinalUrl = page.finalUrl.String()
		out.ContentType = page.contentType
		out.Truncated = page.truncated

		if isTextContentType(page.contentType) {
			contents = append(contents, &mcpsdk.TextContent{Text: string(page.body)})
		} else {
			contents = append(contents, resourceContent(page.finalUrl, page.contentType, page.body))
		}

		if includeResources != includeResourcesNone && isHtmlContentType(page.contentType) {
			maxResources := args.MaxResources
			if maxResources <= 0 {
				maxResources = fetchDefaultMaxResources
			}
			if fetchMaxResources < maxResources {
				maxResources = fetchMaxResources
			}
			for _, ref := range extractResourceRefs(page.finalUrl, page.body, maxResources) {
				pending = append(pending, &pendingRef{Url: ref.url.String(), Kind: ref.kind})
			}
		}
	}
	origins[originKey(pageOrigin)] = pageOrigin

	if includeResources == "" {
		includeResources = includeResourcesLinks
	}
	maxResourceBytes = fetchResourceByteLimit(maxResourceBytes)

	// resources are embedded until the budget runs out; whatever is left is
	// handed back as a continuation rather than dropped silently
	remaining := []*pendingRef{}
	embeddedBytes := 0
	for i, ref := range pending {
		refUrl, err := url.Parse(ref.Url)
		if err != nil {
			continue
		}

		if includeResources != includeResourcesEmbed || budgetSpent(budgetCtx) {
			remaining = append(remaining, pending[i:]...)
			break
		}

		resourceByteLimit := fetchEmbeddedResourceByteLimit(maxResourceBytes, embeddedBytes)
		if resourceByteLimit <= 0 {
			remaining = append(remaining, pending[i:]...)
			break
		}
		resource, err := fetchOne(
			budgetCtx,
			httpClient,
			http.MethodGet,
			refUrl,
			credentialOrigin,
			args.Headers,
			"",
			resourceByteLimit,
		)
		if err != nil {
			out.Resources = append(out.Resources, &FetchResourceEntry{
				Url:      ref.Url,
				Kind:     ref.Kind,
				Embedded: false,
				Error:    err.Error(),
			})
			continue
		}
		if sameFetchOrigin(pageOrigin, resource.finalUrl) {
			origins[originKey(resource.finalUrl)] = resource.finalUrl
		}

		if resource.truncated {
			// too large to embed; the caller can still load it directly
			out.Resources = append(out.Resources, &FetchResourceEntry{
				Url:         ref.Url,
				Kind:        ref.Kind,
				ContentType: resource.contentType,
				SizeBytes:   len(resource.body),
				Embedded:    false,
			})
			contents = append(contents, resourceLink(refUrl, ref.Kind, resource.contentType, len(resource.body)))
			if resourceByteLimit < maxResourceBytes {
				remaining = append(remaining, pending[i+1:]...)
				break
			}
			continue
		}

		out.Resources = append(out.Resources, &FetchResourceEntry{
			Url:         ref.Url,
			Kind:        ref.Kind,
			ContentType: resource.contentType,
			SizeBytes:   len(resource.body),
			Embedded:    true,
		})
		contents = append(contents, resourceContent(resource.finalUrl, resource.contentType, resource.body))
		embeddedBytes += len(resource.body)
	}

	// anything not embedded is still reported, as a link
	for _, ref := range remaining {
		refUrl, err := url.Parse(ref.Url)
		if err != nil {
			continue
		}
		out.Resources = append(out.Resources, &FetchResourceEntry{
			Url:      ref.Url,
			Kind:     ref.Kind,
			Embedded: false,
		})
		contents = append(contents, resourceLink(refUrl, ref.Kind, "", 0))
	}

	if includeResources == includeResourcesEmbed && 0 < len(remaining) {
		sealedContinuation, err := seal(sealLabelContinuation, binding, &fetchContinuation{
			SignedProxyId:    proxy.signedProxyId,
			PageUrl:          out.FinalUrl,
			CredentialOrigin: credentialOrigin.String(),
			Pending:          remaining,
			Include:          includeResources,
			MaxBytes:         maxResourceBytes,
		}, fetchSealTtl)
		if err == nil {
			out.Continuation = sealedContinuation
		}
	}

	if sealedCookies, err := sealCookieJar(binding, jar, origins); err == nil {
		out.Cookies = sealedCookies
	}

	out.DurationMs = time.Since(startTime).Milliseconds()
	out.NextStep = fetchNextStep(out)
	if endStep := hostedProxyEndStep(proxy.plan, listingSafe); endStep != "" {
		out.NextStep += " " + endStep
	}

	contents = append(contents, &mcpsdk.TextContent{Text: out.NextStep})

	return &mcpsdk.CallToolResult{Content: contents}, out, nil
}

// Applies the default and absolute per-resource ceiling to caller input.
func fetchResourceByteLimit(requested int) int {
	if requested <= 0 {
		return fetchDefaultMaxResourceBytes
	}
	return min(requested, fetchMaxResourceBytes)
}

// Caps the next resource by both its own and the remaining call byte budgets.
func fetchEmbeddedResourceByteLimit(requested int, embeddedBytes int) int {
	remainingBytes := fetchMaxEmbeddedBytes - embeddedBytes
	if remainingBytes <= 0 {
		return 0
	}
	return min(fetchResourceByteLimit(requested), remainingBytes)
}

// One loaded url.
type fetchedResponse struct {
	status      int
	finalUrl    *url.URL
	contentType string
	body        []byte
	truncated   bool
}

// The log line of a page fetch that failed: the kind of failure, and nothing
// of where. The url, its host and the error's text, which quotes the url and
// can name the host and the addresses it resolved to, are the caller's
// destination, which no log keeps (owner, 2026-12-08: "Make no logs true -
// logs should not include unhashed ids"; destinations are masked everywhere).
// The caller still gets the error's text in the tool's result.
func logFetchError(err error) {
	glog.Infof("[mcp]fetch error = %s\n", fetchErrorKind(err))
}

// The kind of a fetch's failure, for its log line.
func fetchErrorKind(err error) string {
	var netErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.As(err, &certErr), errors.As(err, &recordErr), errors.As(err, &alertErr):
		return "tls"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	default:
		return "other"
	}
}

func fetchOne(
	ctx context.Context,
	httpClient *http.Client,
	method string,
	fetchUrl *url.URL,
	credentialOrigin *url.URL,
	headers map[string]string,
	body string,
	maxBytes int,
) (*fetchedResponse, error) {
	if method == "" {
		method = http.MethodGet
	}

	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}

	request, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), fetchUrl.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	request.Header = scopedFetchHeaders(credentialOrigin, fetchUrl, headers)
	if request.Header.Get("User-Agent") == "" {
		request.Header.Set("User-Agent", fetchUserAgent)
	}

	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	// read one byte past the cap so truncation is detectable
	limited, err := io.ReadAll(io.LimitReader(response.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	truncated := false
	if maxBytes < len(limited) {
		limited = limited[:maxBytes]
		truncated = true
	}

	finalUrl := response.Request.URL
	if finalUrl == nil {
		finalUrl = fetchUrl
	}

	return &fetchedResponse{
		status:      response.StatusCode,
		finalUrl:    finalUrl,
		contentType: response.Header.Get("Content-Type"),
		body:        limited,
		truncated:   truncated,
	}, nil
}

const fetchUserAgent = "Mozilla/5.0 (compatible; URnetwork-MCP/1.0)"

func budgetSpent(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

// Renders a loaded resource as the content block that best matches its type,
// so hosts render images and audio natively instead of showing base64.
func resourceContent(resourceUrl *url.URL, contentType string, body []byte) mcpsdk.Content {
	switch mediaContentKind(contentType) {
	case resourceKindImage:
		return &mcpsdk.ImageContent{Data: body, MIMEType: mediaType(contentType)}
	case "audio":
		return &mcpsdk.AudioContent{Data: body, MIMEType: mediaType(contentType)}
	}

	if isTextContentType(contentType) {
		return &mcpsdk.EmbeddedResource{
			Resource: &mcpsdk.ResourceContents{
				URI:      resourceUrl.String(),
				MIMEType: mediaType(contentType),
				Text:     string(body),
			},
		}
	}

	return &mcpsdk.EmbeddedResource{
		Resource: &mcpsdk.ResourceContents{
			URI:      resourceUrl.String(),
			MIMEType: mediaType(contentType),
			Blob:     body,
		},
	}
}

func resourceLink(resourceUrl *url.URL, kind string, contentType string, sizeBytes int) mcpsdk.Content {
	link := &mcpsdk.ResourceLink{
		URI:         resourceUrl.String(),
		Name:        resourceUrl.Path,
		Description: fmt.Sprintf("%s referenced by the page", kind),
		MIMEType:    mediaType(contentType),
	}
	if 0 < sizeBytes {
		size := int64(sizeBytes)
		link.Size = &size
	}
	return link
}

func mediaType(contentType string) string {
	if i := strings.Index(contentType, ";"); 0 <= i {
		contentType = contentType[:i]
	}
	return strings.ToLower(strings.TrimSpace(contentType))
}

func originKey(u *url.URL) string {
	return canonicalFetchOrigin(u)
}

// Rehydrates the sealed jar into a net/http cookie jar.
func newCookieJar(binding string, sealedCookies string) (http.CookieJar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	if sealedCookies == "" {
		return jar, nil
	}

	state := &cookieJarState{}
	if err := unseal(sealLabelCookies, binding, sealedCookies, state); err != nil {
		return nil, err
	}

	for origin, cookies := range state.Origins {
		originUrl, err := url.Parse(origin)
		if err != nil {
			continue
		}
		httpCookies := []*http.Cookie{}
		for _, cookie := range cookies {
			httpCookies = append(httpCookies, &http.Cookie{
				Name:  cookie.Name,
				Value: cookie.Value,
				Path:  "/",
			})
		}
		jar.SetCookies(originUrl, httpCookies)
	}

	return jar, nil
}

// Captures the jar for every origin the call touched. The jar is keyed by
// origin rather than replayed verbatim, which loses cross-subdomain scoping
// but keeps the sealed blob small and predictable.
func sealCookieJar(binding string, jar http.CookieJar, origins map[string]*url.URL) (string, error) {
	state := &cookieJarState{Origins: map[string][]*storedCookie{}}

	for origin, originUrl := range origins {
		cookies := jar.Cookies(originUrl)
		if len(cookies) == 0 {
			continue
		}
		stored := []*storedCookie{}
		for _, cookie := range cookies {
			stored = append(stored, &storedCookie{Name: cookie.Name, Value: cookie.Value})
		}
		sort.Slice(stored, func(i int, j int) bool {
			return stored[i].Name < stored[j].Name
		})
		state.Origins[origin] = stored
	}

	if len(state.Origins) == 0 {
		return "", nil
	}
	return seal(sealLabelCookies, binding, state, fetchSealTtl)
}

// The threading protocol, restated against the values actually produced. This
// is the copy callers follow most reliably, because it sits in the result they
// just read rather than in a schema they saw earlier.
func fetchNextStep(out *FetchResult) string {
	steps := []string{}

	if out.SignedProxyId != "" {
		steps = append(steps, fmt.Sprintf(
			"To load another page from the same location (%s), call fetch again and pass signed_proxy_id=%q. Keep passing location as well so the egress can be re-established if it expires.",
			out.Location,
			out.SignedProxyId,
		))
	}
	if out.Cookies != "" {
		steps = append(steps, "Pass cookies back unchanged on the next call to keep the site session (logins, consent banners). It is opaque; do not edit it. URnetwork's server reads it on every call.")
	}
	if out.Continuation != "" {
		steps = append(steps, "Some referenced resources did not fit in this call. Call fetch again passing continuation to collect the rest; url is not needed.")
	}
	if len(steps) == 0 {
		return "No follow-on state to carry."
	}

	return "Next steps: " + strings.Join(steps, " ")
}

func fetchErrorResult(message string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: message}},
	}
}

// A plan limit is not a failure the caller can retry blindly: it either needs
// an upgrade or, with x402 enabled, a payment it can sign and resend on the
// same call.
func fetchUpgradeResult(upgrade *upgradeRequired) (*mcpsdk.CallToolResult, *FetchResult, error) {
	message := upgrade.message
	if message == "" {
		message = MsgFetchUpgradeRequired
	}
	if upgrade.terms == nil {
		nextStep := MsgFetchProxyLimitNextStep
		if upgrade.reason == model.ReasonProxyProRequired {
			message, nextStep = proRequiredAnswer(false)
		}
		out := &FetchResult{
			Resources: []*FetchResourceEntry{},
			Reason:    upgrade.reason,
			NextStep:  nextStep,
		}
		return withStructuredOutput(&mcpsdk.CallToolResult{
			IsError: true,
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: message},
				&mcpsdk.TextContent{Text: out.NextStep},
			},
		}, out), out, nil
	}
	terms := fetchTermsWithDiscovery(upgrade.terms)
	result, out := fetchPaymentRequiredResult(terms, message, fetchPayNextStep(terms, "Payment is required to open another egress proxy."))
	return result, out, nil
}

// A network out of data: a data pack's terms, or for a listing-safe client,
// or with x402 off, the refusal in plain words (owner 2026-12-18: "When the
// refusal is out of data: offer data packs by x402").
func fetchOutOfDataResult(listingSafe bool) (*mcpsdk.CallToolResult, *FetchResult, error) {
	var terms *controller.X402Terms
	if !listingSafe && controller.X402Enabled() {
		if skuId := controller.X402FetchDataSkuId(); skuId != "" {
			terms, _ = controller.X402TermsFor(fetchX402Resource, skuId, MsgFetchOutOfData)
		}
	}
	if terms == nil {
		nextStep := MsgFetchOutOfDataNextStep
		if listingSafe {
			nextStep = oauth.ListingSafeShortText
		}
		out := &FetchResult{Resources: []*FetchResourceEntry{}, NextStep: nextStep}
		return withStructuredOutput(&mcpsdk.CallToolResult{
			IsError: true,
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: MsgFetchOutOfData},
				&mcpsdk.TextContent{Text: nextStep},
			},
		}, out), out, nil
	}
	terms = fetchTermsWithDiscovery(terms)
	result, out := fetchPaymentRequiredResult(terms, MsgFetchOutOfData, fetchPayNextStep(terms, "Data is required to load the page."))
	return result, out, nil
}

// The fetch tool's terms declaring the Bazaar's discovery of the tool, its
// input schema and an example call (controller.X402WithMcpToolDiscovery).
func fetchTermsWithDiscovery(terms *controller.X402Terms) *controller.X402Terms {
	inputSchema, err := jsonschema.For[FetchArgs](&jsonschema.ForOptions{})
	if err != nil {
		return terms
	}
	return controller.X402WithMcpToolDiscovery(
		terms,
		"fetch",
		"Load a URL from a chosen country, region or city through URnetwork, as if browsing from there.",
		inputSchema,
		map[string]any{"url": "https://example.com/", "location": "Germany"},
	)
}

// fetchPayNextStep says how to pay the terms: the price, how to let a
// default x402 client pay it, and where the signed payment goes.
func fetchPayNextStep(terms *controller.X402Terms, why string) string {
	step := why
	if priceUsd := terms.PriceUsd(); 0 < priceUsd {
		step += fmt.Sprintf(" %s costs $%.2f in USDC.", terms.Description(), priceUsd)
		if 1 < priceUsd {
			step += fmt.Sprintf(
				" x402 clients refuse a payment over $1 by default, so raise your client's per-payment cap to $%.2f or more first.",
				priceUsd,
			)
		}
	}
	step += ` Sign one of the quoted terms (accepts) and call fetch again with the same arguments and the signed payment: an x402 MCP client sends it in _meta["x402/payment"] itself; otherwise set payment to it, base64 as for the PAYMENT-SIGNATURE header. The upgrade is settled inline and the fetch proceeds.`
	return step
}

// fetchPaymentRequiredResult is the x402 MCP transport's payment required
// result (specs/transports-v2/mcp.md, "Payment Required Signaling"): isError,
// the PaymentRequired at the top level of the structured content, and its
// JSON as the first text content. The terms are v2's, or v1's when no
// network can be quoted in v2; payment_required keeps the v1 terms earlier
// results carried.
func fetchPaymentRequiredResult(terms *controller.X402Terms, message string, nextStep string) (*mcpsdk.CallToolResult, *FetchResult) {
	out := &FetchResult{
		Resources:       []*FetchResourceEntry{},
		PaymentRequired: terms.V1,
		NextStep:        nextStep,
	}
	var paymentRequired any
	switch {
	case terms.V2 != nil:
		paymentRequired = terms.V2
		out.X402Version = terms.V2.X402Version
		out.Error = terms.V2.Error
		out.Resource = &terms.V2.Resource
		out.Accepts = terms.V2.Accepts
		out.Extensions = terms.V2.Extensions
	case terms.V1 != nil:
		paymentRequired = terms.V1
		out.X402Version = terms.V1.X402Version
		out.Error = terms.V1.Error
		out.Accepts = terms.V1.Accepts
	}
	contents := []mcpsdk.Content{}
	if paymentRequired != nil {
		if encoded, err := json.Marshal(paymentRequired); err == nil {
			contents = append(contents, &mcpsdk.TextContent{Text: string(encoded)})
		}
	}
	contents = append(contents,
		&mcpsdk.TextContent{Text: message},
		&mcpsdk.TextContent{Text: nextStep},
	)
	return withStructuredOutput(&mcpsdk.CallToolResult{IsError: true, Content: contents}, out), out
}

// withStructuredOutput sets an error result's structured content to the
// tool's output. The sdk sends none for an error result (go-sdk v1.9.0
// toolForErr: "Skip for an error result too"), so since the dependency update
// of 2026-12-01 the payment required result reached clients without the
// structured content the x402 MCP transport puts its terms in
// (specs/transports-v2/mcp.md, "Payment Required Signaling"): x402Version,
// accepts, the v1 payment_required and next_step were gone, and only
// content[0].text still carried the v2 terms. The sdk leaves a structured
// content the handler set as it is.
func withStructuredOutput(result *mcpsdk.CallToolResult, out *FetchResult) *mcpsdk.CallToolResult {
	result.StructuredContent = out
	return result
}

// fetchPaymentFailedResult answers a payment that bought nothing. A payment
// the terms or the facilitator refused is answered the way payment required
// is, with the reason as the terms' error and a failed settlement in
// _meta["x402/payment-response"] (specs/transports-v2/mcp.md, "Settlement
// Failure"); anything else is a plain tool error.
func fetchPaymentFailedResult(err error) (*mcpsdk.CallToolResult, *FetchResult, error) {
	paymentError := &controller.X402PaymentError{}
	if !errors.As(err, &paymentError) || paymentError.QuotedTerms() == nil {
		return fetchErrorResult(fmt.Sprintf("The payment could not be settled: %s", err)), nil, nil
	}
	terms := paymentError.QuotedTerms()
	nextStep := "The payment was not accepted, so nothing was charged for it. Sign a new payment for the terms quoted here and call fetch again."
	if paymentError.Reason == "settlement_pending" {
		nextStep = "The payment's transaction was broadcast and is not confirmed yet. Do not sign another payment for it. If it confirms, the upgrade is granted after review; write to support@ur.io with the transaction if it does not show up."
	}
	result, out := fetchPaymentRequiredResult(terms, paymentError.Message, nextStep)
	if settlement := paymentError.SettlementResponse(); settlement != nil {
		result.Meta = mcpsdk.Meta{x402MetaPaymentResponse: settlement}
	}
	return result, out, nil
}
