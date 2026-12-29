package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const DefaultHttpTimeout = 60 * time.Second
const DefaultHttpConnectTimeout = 15 * time.Second
const DefaultHttpTlsTimeout = 15 * time.Second

func DefaultHttpClient() *http.Client {
	// see https://medium.com/@nate510/don-t-use-go-s-default-http-client-4804cb19f779
	dialer := NewDialer(DefaultHttpConnectTimeout)
	transport := &http.Transport{
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: DefaultHttpTlsTimeout,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   DefaultHttpTimeout,
	}
}

type HeaderCallback func(header http.Header)
type ResponseCallback[R any] func(response *http.Response, responseBodyBytes []byte) (R, error)

type Status struct {
	Code   int
	Status string
}

func NewStatusFromResponse(response *http.Response) *Status {
	return &Status{
		Code:   response.StatusCode,
		Status: response.Status,
	}
}

func HttpPostRequireStatusOk[R any](
	ctx context.Context,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (R, error) {
	return HttpPost[R](
		ctx,
		url,
		requestBody,
		headerCallback,
		HttpResponseRequireStatusOk[R](responseCallback),
	)
}

func HttpPostRawRequireStatusOk(
	ctx context.Context,
	url string,
	requestBody []byte,
	headerCallback HeaderCallback,
) ([]byte, error) {
	return HttpPost[[]byte](
		ctx,
		url,
		requestBody,
		headerCallback,
		HttpResponseRequireStatusOk[[]byte](func(response *http.Response, responseBodyBytes []byte) ([]byte, error) {
			return responseBodyBytes, nil
		}),
	)
}

func HttpPostBasic[R any](
	ctx context.Context,
	url string,
	requestBody any,
) (R, error) {
	return HttpPost(ctx, url, requestBody, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpPostBasicWithStatus[R any](
	ctx context.Context,
	url string,
	requestBody any,
) (*Status, R, error) {
	return HttpPostWithStatus(ctx, url, requestBody, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpPost[R any](
	ctx context.Context,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (r R, err error) {
	_, r, err = HttpPostWithStatus(ctx, url, requestBody, headerCallback, responseCallback)
	return
}

func HttpPostWithStatus[R any](
	ctx context.Context,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	return httpPostWithStatus(ctx, DefaultHttpClient(), url, requestBody, headerCallback, responseCallback)
}

// HttpPost sent through client. A caller that keeps one client keeps its
// connections and reuses them across calls, where HttpPost makes a new client,
// and so new connections, for every call.
func HttpPostWithClient[R any](
	ctx context.Context,
	client *http.Client,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (r R, err error) {
	_, r, err = httpPostWithStatus(ctx, client, url, requestBody, headerCallback, responseCallback)
	return
}

// HttpPutRequireStatusOk sends requestBody as JSON in a PUT, as HttpPostRequireStatusOk does in a POST.
func HttpPutRequireStatusOk[R any](
	ctx context.Context,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (R, error) {
	_, r, err := httpSendWithStatus(
		ctx, DefaultHttpClient(), http.MethodPut, url, requestBody, headerCallback,
		HttpResponseRequireStatusOk[R](responseCallback),
	)
	return r, err
}

func httpPostWithStatus[R any](
	ctx context.Context,
	client *http.Client,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	return httpSendWithStatus(ctx, client, http.MethodPost, url, requestBody, headerCallback, responseCallback)
}

func httpSendWithStatus[R any](
	ctx context.Context,
	client *http.Client,
	method string,
	url string,
	requestBody any,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	var empty R

	requestBodyBytes, err := json.Marshal(requestBody)
	if err != nil {
		return nil, empty, err
	}

	request, err := http.NewRequestWithContext(
		ctx,
		method,
		url,
		bytes.NewReader(requestBodyBytes),
	)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}

	header := request.Header
	header.Add("Content-Type", "application/json")
	headerCallback(header)

	response, err := client.Do(request)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}
	defer response.Body.Close()

	responseBodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, empty, err
	}

	r, err := responseCallback(response, responseBodyBytes)
	return NewStatusFromResponse(response), r, err
}

func HttpPostForm[R any](
	ctx context.Context,
	url string,
	form url.Values,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (R, error) {
	var empty R

	request, err := http.NewRequestWithContext(
		ctx,
		"POST",
		url,
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return empty, httpRequestError(err)
	}

	header := request.Header
	header.Add("Content-Type", "application/x-www-form-urlencoded")
	headerCallback(header)

	client := DefaultHttpClient()

	response, err := client.Do(request)
	if err != nil {
		return empty, httpRequestError(err)
	}
	defer response.Body.Close()

	responseBodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return empty, err
	}

	return responseCallback(response, responseBodyBytes)
}

func HttpGetRequireStatusOk[R any](
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (R, error) {
	return HttpGet[R](
		ctx,
		url,
		headerCallback,
		HttpResponseRequireStatusOk[R](responseCallback),
	)
}

func HttpGetRawRequireStatusOk(
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
) ([]byte, error) {
	return HttpGet[[]byte](
		ctx,
		url,
		headerCallback,
		HttpResponseRequireStatusOk[[]byte](func(response *http.Response, responseBodyBytes []byte) ([]byte, error) {
			return responseBodyBytes, nil
		}),
	)
}

func HttpGetBasic[R any](
	ctx context.Context,
	url string,
) (R, error) {
	return HttpGet(ctx, url, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpGetBasicWithStatus[R any](
	ctx context.Context,
	url string,
) (*Status, R, error) {
	return HttpGetWithStatus(ctx, url, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpGet[R any](
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (r R, err error) {
	_, r, err = HttpGetWithStatus(ctx, url, headerCallback, responseCallback)
	return
}

func HttpGetWithStatus[R any](
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	return httpGetWithStatus(ctx, DefaultHttpClient(), url, headerCallback, responseCallback)
}

// HttpGet sent through client. A caller that keeps one client keeps its
// connections and reuses them across calls, where HttpGet makes a new client,
// and so new connections, for every call.
func HttpGetWithClient[R any](
	ctx context.Context,
	client *http.Client,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (r R, err error) {
	_, r, err = httpGetWithStatus(ctx, client, url, headerCallback, responseCallback)
	return
}

func httpGetWithStatus[R any](
	ctx context.Context,
	client *http.Client,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	var empty R

	request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}

	header := request.Header
	headerCallback(header)

	response, err := client.Do(request)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}
	defer response.Body.Close()

	responseBodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, empty, err
	}

	r, err := responseCallback(response, responseBodyBytes)
	return NewStatusFromResponse(response), r, err
}

func HttpDeleteBasic[R any](
	ctx context.Context,
	url string,
) (R, error) {
	return HttpDelete(ctx, url, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpDeleteBasicWithStatus[R any](
	ctx context.Context,
	url string,
) (*Status, R, error) {
	return HttpDeleteWithStatus(ctx, url, NoCustomHeaders, ResponseJsonObject[R])
}

func HttpDelete[R any](
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (r R, err error) {
	_, r, err = HttpDeleteWithStatus(ctx, url, headerCallback, responseCallback)
	return
}

func HttpDeleteWithStatus[R any](
	ctx context.Context,
	url string,
	headerCallback HeaderCallback,
	responseCallback ResponseCallback[R],
) (*Status, R, error) {
	var empty R

	request, err := http.NewRequestWithContext(ctx, "DELETE", url, nil)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}

	header := request.Header
	headerCallback(header)

	client := DefaultHttpClient()

	response, err := client.Do(request)
	if err != nil {
		return nil, empty, httpRequestError(err)
	}
	defer response.Body.Close()

	responseBodyBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, empty, err
	}

	r, err := responseCallback(response, responseBodyBytes)
	return NewStatusFromResponse(response), r, err
}

// The error of building or sending a request, with the request's url cut to
// its scheme and host. A *url.Error's text holds the whole url, its path and
// query included, and callers log these errors and store them: a url can
// carry a credential there, such as an api key, an id token or a purchase
// token. The error stays a *url.Error with its operation and cause, so
// errors.Is and errors.As still find a timeout or a cancellation.
func httpRequestError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	redacted := &url.Error{
		Op:  urlErr.Op,
		Err: urlErr.Err,
	}
	// a url that does not parse is left out whole
	if parsedUrl, parseErr := url.Parse(urlErr.URL); parseErr == nil && parsedUrl.Host != "" {
		redacted.URL = parsedUrl.Scheme + "://" + parsedUrl.Host
	}
	return redacted
}

func NoCustomHeaders(header http.Header) {
	// no nothing
}

func ResponseJsonObject[R any](response *http.Response, responseBodyBytes []byte) (R, error) {
	var result R
	err := json.Unmarshal(responseBodyBytes, &result)
	if err != nil {
		return result, err
	}
	return result, nil
}

func HttpResponseRequireStatusOk[R any](responseCallback ResponseCallback[R]) ResponseCallback[R] {
	return func(response *http.Response, responseBodyBytes []byte) (R, error) {
		// 2xx
		if 200 <= response.StatusCode && response.StatusCode < 300 {
			return responseCallback(response, responseBodyBytes)
		}
		err := &HttpStatusError{
			StatusCode:   response.StatusCode,
			Status:       response.Status,
			ResponseBody: string(responseBodyBytes),
			RequestId:    PaymentRequestId(response.Header),
		}
		var empty R
		return empty, err
	}
}

// An answer that is no success. Most of them are a payment company's refusals.
type HttpStatusError struct {
	StatusCode int
	Status     string
	// The whole answer, for the code that reads it. It can hold the payer's
	// details, so Error leaves it out, and so must whatever logs or stores it.
	ResponseBody string
	// The id the answer's headers give the request, if any.
	RequestId string
}

// The status, with the codes and ids of the body (payment_refusal.go) and
// nothing else of it.
func (self *HttpStatusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("Bad status: %s %s", self.Status, PaymentRefusalBodyText([]byte(self.ResponseBody), self.RequestId)))
}

type HttpServerOptions struct {
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	// the ceiling for in-flight requests once the drain begins. Must exceed
	// the max request lifetime (~ReadTimeout+WriteTimeout) or conforming
	// requests can be hard-cut at the deadline (APIDRAIN1.md §2.2).
	// `Shutdown` returns the moment the last connection drains, so a high
	// ceiling costs nothing in the common case.
	ShutdownTimeout time.Duration
	// when positive, insert a drain grace between ctx cancel and `Shutdown`:
	// keep serving while stamping `Connection: close` on every http/1
	// response, so the lb retires its pooled keepalive connections cleanly
	// instead of racing the snap-close of an idle pool (APIDRAIN1.md §2.3).
	// 0 disables the grace (previous behavior).
	KeepaliveDrainTimeout time.Duration
	// Leaves TCP keepalive off on accepted connections, for servers whose
	// protocol runs its own heartbeat and read deadline.
	DisableTcpKeepAlive bool
}

func httpListenConfig(reusePort bool, httpServerOptions HttpServerOptions) net.ListenConfig {
	listenConfig := net.ListenConfig{}
	if reusePort {
		listenConfig.Control = SoReusePort
	}
	if httpServerOptions.DisableTcpKeepAlive {
		listenConfig.KeepAlive = -1
	}
	return listenConfig
}

func HttpListenAndServeWithReusePort(ctx context.Context, addr string, handler http.Handler, reusePort bool, httpServerOptions HttpServerOptions) error {
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	listenConfig := httpListenConfig(reusePort, httpServerOptions)

	listener, err := listenConfig.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	drainHandler := newDrainHandler(handler)
	tracker := newHttpConnTracker()

	server := &http.Server{
		Addr:         addr,
		Handler:      drainHandler,
		ReadTimeout:  httpServerOptions.ReadTimeout,
		WriteTimeout: httpServerOptions.WriteTimeout,
		IdleTimeout:  httpServerOptions.IdleTimeout,
		ConnState:    tracker.connState,
		// net/http's own messages quote the client's address
		// (http_error_log.go)
		ErrorLog: newHttpServerErrorLog(),
	}

	return httpServeWithDrain(
		cancelCtx,
		cancel,
		server,
		drainHandler,
		tracker,
		func() error {
			return server.Serve(listener)
		},
		httpServerOptions,
	)
}

// The network is explicit so that a caller serving each address family on its
// own listener binds "tcp4" and "tcp6": with "tcp", an empty or wildcard host
// is a dual-stack [::] socket that overlaps the other family's listener.
func HttpListenAndServeTlsWithReusePort(ctx context.Context, network string, addr string, handler http.Handler, reusePort bool, httpServerOptions HttpServerOptions, tlsConfig *tls.Config) error {
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	listenConfig := httpListenConfig(reusePort, httpServerOptions)

	listener, err := listenConfig.Listen(ctx, network, addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	drainHandler := newDrainHandler(handler)
	tracker := newHttpConnTracker()

	server := &http.Server{
		Addr:         addr,
		Handler:      drainHandler,
		TLSConfig:    tlsConfig,
		ReadTimeout:  httpServerOptions.ReadTimeout,
		WriteTimeout: httpServerOptions.WriteTimeout,
		IdleTimeout:  httpServerOptions.IdleTimeout,
		ConnState:    tracker.connState,
		// net/http's own messages quote the client's address
		// (http_error_log.go)
		ErrorLog: newHttpServerErrorLog(),
	}

	return httpServeWithDrain(
		cancelCtx,
		cancel,
		server,
		drainHandler,
		tracker,
		func() error {
			return server.ServeTLS(listener, "", "")
		},
		httpServerOptions,
	)
}
