package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"fmt"
	"io"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	//
)

// compiled once at package load; these run on the error path of every request,
// so per-call regexp.MustCompile would be pure waste.
var (
	// strips /vXXXX version path segments from an impl's canonical name
	implNameVersionRegex = regexp.MustCompile("/v\\d+")
	// peels a leading "<code> " off an error message into an http status code.
	// The auth wrappers tag impl errors with one or more "[implName]" prefixes
	// (see WrapRequireAuth), so the code may follow bracketed tags; without
	// peeling them every tagged "%d message" error would surface as a 500.
	// Only the first line can select a canonical error status. Joined causes
	// belong to the message tail, not to the tag/status parsing grammar.
	httpErrorCodeRegex = regexp.MustCompile(`^((?:\[[^\]\r\n]*\])*)[ \t]*([45][0-9]{2})[ \t]+(?s:(.*))$`)
)

// const BanMessage = "This client has been temporarily banned by bandit. support@ur.io"

// The fixed answer to a failure the caller cannot act on, as a panic gets.
const UnexpectedErrorMessage = "Error. Please email support@ur.io for help."

// The fixed answers to a request body that does not decode, and to one that
// cannot be read. The decoder's and the reader's own errors stay in the log.
const (
	InvalidRequestBodyMessage    = "Invalid request body."
	UnreadableRequestBodyMessage = "The request body could not be read."
)

// The fixed bodies of the retryable 503s: a lock wait that ended, and a
// Postgres connection that was cut. Their causes stay in the log.
const (
	lockTimeoutBody      = "{\"error\":\"Temporarily busy. Retry shortly.\"}\n"
	dbConnectionLostBody = "{\"error\":\"Temporarily unavailable. Retry shortly.\"}\n"
)

type ImplFunction[R any] func(*session.ClientSession) (R, error)
type ImplWithInputFunction[T any, R any] func(T, *session.ClientSession) (R, error)
type BodyFormatFunction func(*session.ClientSession, *http.Request) (io.Reader, error)
type FormatFunction[R any] func(*session.ClientSession, R) (complete bool)

// Writes an answer whose body is in hand: status, then body, with the body's
// exact byte length declared as Content-Length first, so a client knows the
// size before it reads (the iOS network extension reserves its memory budget
// for an api body by that length). net/http declares a length by itself only
// for a body that fits its first write buffer (about 2 KB) when nothing
// flushes, so a larger JSON answer went out chunked, without one. A status
// that carries no body (1xx, 204, 304) declares none. Under a HEAD the length
// is the body's, as the GET's would be, and the server sends no body. The lb
// compresses only text/html (nginx's `gzip on` default, and the Go front's
// nginx/response.go), and it drops the length of a body it compresses.
//
// Not for a streamed answer (events, downloads, proxied bodies, anything that
// flushes): that writes and flushes itself, without a length.
//
// An answer whose status or first bytes already went out (responseStarted),
// such as the router's answer to a handler that panicked mid-answer, declares
// no length: the length would cover only these bytes, and http3's writer
// sends its head with the first body bytes it flushes, from the header map as
// it is then.
func WriteResponse(w http.ResponseWriter, status int, body []byte) {
	writeResponse(w, nil, status, body)
}

// WriteResponse, given the header map w already gave the caller, or nil when
// it gave none, so that an answer asks w for the map once, as http.Error does.
func writeResponse(w http.ResponseWriter, header http.Header, status int, body []byte) {
	if responseCarriesBody(status) && !responseStarted(w) {
		if header == nil {
			header = w.Header()
		}
		header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	w.Write(body)
}

// The most Unwrap steps responseStarted takes looking for the Router's metrics
// writer. A routed answer reaches it in at most one (the idempotency gate's
// recorder); a writer may unwrap to itself, or nest past any use.
const responseStartedUnwrapBound = 8

// Whether the answer on w has begun, as the Router's metrics writer, which
// every routed answer passes through, knows it. False for a writer outside a
// Router, whose callers write one whole answer, and for one whose Unwrap chain
// does not reach the metrics writer within responseStartedUnwrapBound steps,
// such as a cycle.
func responseStarted(w http.ResponseWriter) bool {
	for range responseStartedUnwrapBound + 1 {
		switch writer := w.(type) {
		case interface{ responseStarted() bool }:
			return writer.responseStarted()
		case interface{ Unwrap() http.ResponseWriter }:
			w = writer.Unwrap()
		default:
			return false
		}
	}
	return false
}

// Whether an answer of status carries a body (RFC 9110 §6.4.1, §15.3.5,
// §15.4.5): not a 1xx, 204 or 304.
func responseCarriesBody(status int) bool {
	switch {
	case 100 <= status && status <= 199:
		return false
	case status == http.StatusNoContent, status == http.StatusNotModified:
		return false
	}
	return true
}

// http.Error, with the length declared (WriteResponse): message as plain
// text, then a newline. A Content-Length set before, for other content, is
// replaced, unless the answer has begun. Like http.Error it asks w for the
// header map once, then writes the status and the body.
func writeHttpError(w http.ResponseWriter, message string, status int) {
	header := w.Header()
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	writeResponse(w, header, status, []byte(message+"\n"))
}

// writeJsonResponse marshals result as JSON and writes it, with its length
// (WriteResponse). This is the default response path; calling it directly
// avoids building a closure per response (unlike going through
// JsonFormatter). The verbose log is guarded so the `%T` boxing and
// formatting do not run when V(2) is off.
func writeJsonResponse[R any](w http.ResponseWriter, result R) {
	responseJson, err := json.Marshal(result)
	if err != nil {
		glog.Infof("[h]response encoding error (%T): %s\n", result, err)
		writeHttpError(w, UnexpectedErrorMessage, http.StatusInternalServerError)
		return
	}

	if v := glog.V(2); v {
		v.Infof("[h]response (%T): %d bytes\n", result, len(responseJson))
	}
	w.Header().Set("Content-Type", "application/json")
	WriteResponse(w, http.StatusOK, responseJson)
}

// JsonFormatter returns a FormatFunction that writes result as JSON. The default
// path uses writeJsonResponse directly; this remains for explicit formatter lists.
func JsonFormatter[R any](w http.ResponseWriter) FormatFunction[R] {
	return func(_ *session.ClientSession, result R) bool {
		writeJsonResponse(w, result)
		return true
	}
}

func wrap[R any](
	impl ImplFunction[R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	clientSession, err := session.NewClientSessionFromRequest(req)
	if err != nil {
		glog.Infof("[h]client session error: %s\n", err)
		writeHttpError(w, UnexpectedErrorMessage, http.StatusInternalServerError)
		return
	}

	// if server.Banned(session.ClientIpPort()) {
	// 	http.Error(w, BanMessage, http.StatusForbidden)
	// 	return
	// }

	// server.Logger().Printf("Handling %s\n", impl)
	result, err := impl(clientSession)
	if err != nil {
		if !RaiseHttpError(err, w) {
			glog.Infof("[h]impl error: %s\n", err)
		}
		return
	}

	for _, formatter := range formatters {
		if complete := formatter(clientSession, result); complete {
			return
		}
	}

	writeJsonResponse(w, result)
}

// tagImplError prefixes an impl error with the impl name, the "[tag]" form
// RaiseHttpError's httpErrorCodeRegex peels back off before the message reaches
// the client.
//
// %w, not %s. RaiseHttpError reads the retry hint off a rate limit with
// errors.As, and %s flattens the error to text, which breaks that chain. The
// client-facing message is byte-identical either way, so the only visible
// effect of %s was a 429 that silently lost its Retry-After -- a defect with no
// symptom at the status code. This is one function rather than three copies so
// that a single test can pin all three wrappers.
func tagImplError[R any](impl ImplFunction[R], err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("[%s]%w", implName(impl), err)
}

func implName[R any](impl ImplFunction[R]) string {
	name := runtime.FuncForPC(reflect.ValueOf(impl).Pointer()).Name()
	// remove all /vXXXX paths in the canonical module
	name = implNameVersionRegex.ReplaceAllString(name, "")
	// A generic impl's name carries "[...]", whose "]" would end the tag early:
	// no status after it could be read, and the tagged text would be sent.
	name = strings.ReplaceAll(name, "[...]", "")
	return name
}

// Dependency failure is not a credential rejection. Keep the sentinel through
// the wrapper so RaiseHttpError can emit a fixed JSON response without causes.
func authenticationHttpError(err error) error {
	if refusal := session.AuthenticationRefusal(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, session.ErrAdoptedRolePermissionRefused) {
		// the role gate's refusal, asked at authentication: 403, never 401
		return fmt.Errorf("%d %s", http.StatusForbidden, RolePermissionRefusedMessage)
	}
	if errors.Is(err, session.ErrAuthUnavailable) {
		return err
	}
	// a valid agent key on a route that does not take one (session
	// agent_key_route.go): it authenticated, and is not allowed here
	if errors.Is(err, session.ErrAgentKeyRouteRefused) {
		return fmt.Errorf("%d %s", http.StatusForbidden, session.AgentKeyRouteRefusedMessage)
	}
	return fmt.Errorf("%d Not authorized.", http.StatusUnauthorized)
}

// allow guest mode, or authenticated requests
func WrapRequireAuth[R any](
	impl ImplFunction[R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrap(
		func(clientSession *session.ClientSession) (R, error) {
			if err := clientSession.Auth(req); err != nil {
				var empty R
				return empty, authenticationHttpError(err)
			}
			r, err := impl(clientSession)
			return r, tagImplError(impl, err)
		},
		w,
		req,
		formatters...,
	)
}

// guarantees NetworkId+UserId+ClientId
func WrapRequireClient[R any](
	impl ImplFunction[R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	WrapRequireClientOrRefuse(impl, nil, w, req, formatters...)
}

// WrapRequireClient for a route that may tell a client it refuses more than that it is refused. refuse is asked once
// authentication refused the credential, with that error, and answers the refusal to send, nil for the plain one. impl
// never runs for a refused credential, whatever refuse answers.
func WrapRequireClientOrRefuse[R any](
	impl ImplFunction[R],
	refuse func(clientSession *session.ClientSession, req *http.Request, authErr error) error,
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrap(
		func(clientSession *session.ClientSession) (R, error) {
			if err := clientSession.Auth(req); err != nil || clientSession.ByJwt.ClientId == nil {
				var empty R
				if err != nil && refuse != nil {
					if refusal := refuse(clientSession, req, err); refusal != nil {
						return empty, refusal
					}
				}
				return empty, authenticationHttpError(err)
			}
			r, err := impl(clientSession)
			return r, tagImplError(impl, err)
		},
		w,
		req,
		formatters...,
	)
}

func WrapNoAuth[R any](
	impl ImplFunction[R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrap(
		func(clientSession *session.ClientSession) (R, error) {
			r, err := impl(clientSession)
			return r, tagImplError(impl, err)
		},
		w,
		req,
		formatters...,
	)
}

// wraps an implementation function using json in/out
func wrapWithInput[T any, R any](
	bodyFormatter BodyFormatFunction,
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	clientSession, err := session.NewClientSessionFromRequest(req)
	if err != nil {
		glog.Infof("[h]client session error: %s\n", err)
		writeHttpError(w, UnexpectedErrorMessage, http.StatusInternalServerError)
		return
	}

	// if server.Banned(session.ClientIpPort()) {
	// 	http.Error(w, BanMessage, http.StatusForbidden)
	// 	return
	// }

	if req.Body != nil {
		// the public load balancer's cap, held again here so a request sent
		// straight to a backend cannot pass it
		jsonRequestMaxByteCount := currentRouterSettings().JsonRequestMaxByteCount
		if req.ContentLength > jsonRequestMaxByteCount {
			writeHttpError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, jsonRequestMaxByteCount)
	}

	requestBody := req.Body
	body, err := bodyFormatter(clientSession, req)
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeHttpError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		glog.Infof("[h]request body formatter error %s\n", err)
		writeHttpError(w, InvalidRequestBodyMessage, http.StatusBadRequest)
		return
	}

	var input T

	bodyBytes, err := io.ReadAll(body)
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeHttpError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		// a truncated or aborted body is client-driven, same as a malformed
		// one below
		if glog.V(1) {
			glog.Infof("[h]request read error %s\n", err)
		}
		writeHttpError(w, UnreadableRequestBodyMessage, http.StatusBadRequest)
		return
	}

	if v := glog.V(2); v {
		v.Infof("[h]request (%T): %d bytes\n", input, len(bodyBytes))
	}

	err = json.Unmarshal(bodyBytes, &input)
	if err != nil {
		// a malformed body is client-supplied input: logging it at the
		// default level lets any caller write to the logs at will
		if glog.V(1) {
			glog.Infof("[h]request decoding error %s\n", err)
		}
		writeHttpError(w, InvalidRequestBodyMessage, http.StatusBadRequest)
		return
	}

	// json.Unmarshal accepts the JSON literal null for pointer, map, slice, and
	// interface inputs. Passing that typed nil to an implementation makes an
	// otherwise client-controlled malformed request look like an application
	// nil-pointer panic. No input wrapper has a meaningful null-body contract:
	// require a concrete JSON value before dispatching any implementation.
	if bytes.Equal(bytes.TrimSpace(bodyBytes), []byte("null")) {
		writeHttpError(w, "request body must not be null", http.StatusBadRequest)
		return
	}

	// Command-bound authentication checks the original JSON after decoding.
	if requestBody != nil && body == requestBody && strings.HasPrefix(req.Header.Get("Authorization"), "DPoP ") &&
		session.AdminCommandRouteRegistered(req.Method, req.URL.Path) {
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		defer func() { req.Body = requestBody }()
	}

	// server.Logger().Printf("Handling %s\n", impl)
	result, err := impl(input, clientSession)
	if err != nil {
		custom := map[string]any{
			"headers": server.SafeHttpHeadersForLog(req.Header),
		}
		if !RaiseHttpError(err, w) {
			glog.Infof("[h]request impl error (%T): %s\n", input, server.ErrorJsonWithCustomNoStack(err, custom))
		}
		return
	}

	advanceControlHttpPhase(req, controlHttpResponse)
	for _, formatter := range formatters {
		if complete := formatter(clientSession, result); complete {
			return
		}
	}

	writeJsonResponse(w, result)
}

// guarantees NetworkId+UserId
func WrapWithInputRequireAuth[T any, R any](
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	WrapWithInputBodyFormatterRequireAuth(
		RequestBodyFormatter,
		impl,
		w,
		req,
		formatters...,
	)
}

func WrapWithInputBodyFormatterRequireAuth[T any, R any](
	bodyFormatter BodyFormatFunction,
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		bodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			if err := clientSession.Auth(req); err != nil {
				var empty R
				return empty, authenticationHttpError(err)
			}
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

func WrapWithInputRequireClient[T any, R any](
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	WrapWithInputBodyFormatterRequireClient(
		RequestBodyFormatter,
		impl,
		w,
		req,
		formatters...,
	)
}

// guarantees NetworkId+UserId+ClientId
// denies requests from guest mode
func WrapWithInputBodyFormatterRequireClient[T any, R any](
	bodyFormatter BodyFormatFunction,
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		bodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			advanceControlHttpPhase(req, controlHttpAuthenticate)
			if err := clientSession.Auth(req); err != nil || clientSession.ByJwt.ClientId == nil {
				var empty R
				return empty, authenticationHttpError(err)
			}
			advanceControlHttpPhase(req, controlHttpController)
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

// WrapWithInputRequireClient, except that a request may be answered before
// its credential is read, and a client credential's request after the checks
// that need no client state query and before that query
// (session.ClientSession.AuthUnlessAnswered). discard decides from the input
// and the request's headers, reading nothing else and verifying nothing,
// whether to answer before any credential is read; nil discards nothing. prepare decides from the credential's verified
// client id and the input whether to answer, reading nothing but that
// client's own rate limit and, for a route recorded as refused for its payer's
// balance, that payer's balance. reply then produces either answer. All three
// must grant nothing: a discarded input is answered the same for every caller,
// only a refusal already recorded for that client may be reported again (a
// balance refusal only when the payer's balance, read now, refuses it again),
// or the request refused as over the client's rate limit. Every other request
// authenticates and runs impl exactly as WrapWithInputRequireClient.
func WrapWithInputRequireClientUnlessAnswered[T any, A any, R any](
	discard func(*http.Request, T) (A, bool),
	prepare func(context.Context, server.Id, T) (A, bool),
	reply func(context.Context, A) (R, error),
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		RequestBodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			// from the input alone, before any credential, limit or state is
			// read; the route's gates in front of the handler have run
			if discard != nil {
				if discarded, ok := discard(req, arg); ok {
					markControlHttpDiscarded(req, w)
					return reply(clientSession.Ctx, discarded)
				}
			}
			advanceControlHttpPhase(req, controlHttpAuthenticate)
			var prepared A
			answered, err := clientSession.AuthUnlessAnswered(req, func(ctx context.Context, clientId server.Id) bool {
				var ok bool
				prepared, ok = prepare(ctx, clientId, arg)
				return ok
			})
			if err != nil || !answered && clientSession.ByJwt.ClientId == nil {
				var empty R
				return empty, authenticationHttpError(err)
			}
			advanceControlHttpPhase(req, controlHttpController)
			if answered {
				return reply(clientSession.Ctx, prepared)
			}
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

// WrapOptionalAuth is WrapWithInputOptionalAuth for a request without a JSON
// body: signed-out callers are served, and a request that carries an
// Authorization header is authenticated exactly as RequireAuth would (a bad
// token is a 401, not a silently signed-out request).
func WrapOptionalAuth[R any](
	impl ImplFunction[R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrap(
		func(clientSession *session.ClientSession) (R, error) {
			if req.Header.Get("Authorization") != "" {
				if err := clientSession.Auth(req); err != nil {
					var empty R
					return empty, authenticationHttpError(err)
				}
			}
			r, err := impl(clientSession)
			return r, tagImplError(impl, err)
		},
		w,
		req,
		formatters...,
	)
}

// WrapWithInputOptionalAuth serves signed-out callers and, when the request
// carries an Authorization header, authenticates it exactly as RequireAuth
// would (a bad token is a 401, not a silently signed-out request). The impl
// checks session.ByJwt for the optional caller identity.
func WrapWithInputOptionalAuth[T any, R any](
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		RequestBodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			if req.Header.Get("Authorization") != "" {
				if err := clientSession.Auth(req); err != nil {
					var empty R
					return empty, authenticationHttpError(err)
				}
			}
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

// WrapWithInputOptionalAuthWhen serves every request as WrapWithInputNoAuth
// does, and authenticates as WrapWithInputOptionalAuth does only a request
// whose input wantsCaller picks out: when it carries an Authorization header,
// it is authenticated exactly as RequireAuth would (a bad token is a 401, not a
// silently signed-out request), and the impl checks session.ByJwt. For a route
// whose answer depends on the caller for some inputs only: every other request
// reads no credential, so a stale or bad token never refuses it and it costs no
// credential check.
func WrapWithInputOptionalAuthWhen[T any, R any](
	wantsCaller func(T) bool,
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		RequestBodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			if wantsCaller(arg) && req.Header.Get("Authorization") != "" {
				if err := clientSession.Auth(req); err != nil {
					var empty R
					return empty, authenticationHttpError(err)
				}
			}
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

func WrapWithInputNoAuth[T any, R any](
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	WrapWithInputBodyFormatterNoAuth(
		RequestBodyFormatter,
		impl,
		w,
		req,
		formatters...,
	)
}

func WrapWithInputBodyFormatterNoAuth[T any, R any](
	bodyFormatter BodyFormatFunction,
	impl ImplWithInputFunction[T, R],
	w http.ResponseWriter,
	req *http.Request,
	formatters ...FormatFunction[R],
) {
	wrapWithInput(
		bodyFormatter,
		func(arg T, clientSession *session.ClientSession) (R, error) {
			return impl(arg, clientSession)
		},
		w,
		req,
		formatters...,
	)
}

// Reports whether r is, or wraps, a Postgres error of a connection-loss class:
// a connection exception (08000), a connection that does not exist (08003) or
// failed (08006), an administrator's shutdown (57P01), a crash shutdown
// (57P02), or a server that cannot take connections yet (57P03). These are
// what a Postgres or PgBouncer restart raises on the connections it cuts
// (QD-759). A transport failure that carries no SQLSTATE is not one.
func IsDbConnectionLost(r any) bool {
	err, ok := r.(error)
	if !ok || err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case pgerrcode.ConnectionException,
		pgerrcode.ConnectionDoesNotExist,
		pgerrcode.ConnectionFailure,
		pgerrcode.AdminShutdown,
		pgerrcode.CrashShutdown,
		pgerrcode.CannotConnectNow:
		return true
	default:
		return false
	}
}

// The answer to a request whose Postgres connection was cut: 503 with the
// settings' retry hint and a fixed body. The pool dials anew at its next use,
// so the same request sent again is served; one whose effect may have
// committed before the cut relies on its route's own idempotency.
func writeDbConnectionLost(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	setRetryAfter(w, currentRouterSettings().DbConnectionLostRetryAfter)
	WriteResponse(w, http.StatusServiceUnavailable, []byte(dbConnectionLostBody))
}

// Answers err with the status and message it declares by the "<code> message"
// convention. An error that declares none is an internal failure, such as
// storage, transport or a dependency's url: it is answered with a fixed 500
// and its text stays in the caller's log. A lock wait that ended and a cut
// Postgres connection are the two failures a retry gets past, and are
// answered 503 with a retry hint. Every answer declares its length
// (WriteResponse).
//
// An authentication or session store that did not answer is a 503 with a
// retry hint: it says nothing about the presented credential.
func RaiseHttpError(err error, w http.ResponseWriter) (statusError bool) {
	if sessionStoreUnavailable(err) {
		setRetryAfter(w, currentRouterSettings().AuthUnavailableRetryAfter)
		// Only a separately declared safe unavailable body can override the
		// fixed dependency response. Arbitrary error causes remain private.
		var unavailableBody interface{ HttpUnavailableResultBody() any }
		if errors.As(err, &unavailableBody) {
			if body, marshalErr := json.Marshal(unavailableBody.HttpUnavailableResultBody()); marshalErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				WriteResponse(w, http.StatusServiceUnavailable, append(body, '\n'))
				return true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		WriteResponse(w, http.StatusServiceUnavailable, []byte("{\"error\":\"Authentication temporarily unavailable.\"}\n"))
		return true
	}

	// A lock wait the transaction's bound ended (server.PgLockTimeout) is a
	// busy resource, not a failure of the request: the caller may retry, as
	// soon as the lock's holder finishes. The cause stays in the log.
	if server.IsLockTimeout(err) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		setRetryAfter(w, currentRouterSettings().LockTimeoutRetryAfter)
		WriteResponse(w, http.StatusServiceUnavailable, []byte(lockTimeoutBody))
		return true
	}

	// A Postgres connection a restart cut (IsDbConnectionLost) is no failure
	// of the request either: the pool dials anew, and the caller may retry at
	// once. The caller's log is skipped for an answered status, so the cause
	// is logged here.
	if IsDbConnectionLost(err) {
		glog.Infof("[h]postgres connection lost, answered retryable: %s\n", err)
		writeDbConnectionLost(w)
		return true
	}

	statusCode := http.StatusInternalServerError
	message := UnexpectedErrorMessage

	// Error messages that start with <400..599><horizontal space>, optionally
	// preceded by "[tag]" prefixes, have the number converted to the
	// status code. The tags are dropped from the client-facing message.
	if groups := httpErrorCodeRegex.FindStringSubmatch(err.Error()); groups != nil {
		statusCode, _ = strconv.Atoi(groups[2])
		message = groups[3]
		statusError = true
	}

	// A rate limit knows when the caller may try again; without the header the
	// client can only guess, and guessing early costs it more budget. Read
	// through a one-method interface so the direction of the import stays as it
	// is: model does not import the router.
	var retryAfter interface{ RetryAfterSeconds() int }
	if statusError && errors.As(err, &retryAfter) {
		if seconds := retryAfter.RetryAfterSeconds(); 0 < seconds {
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
		}
	}

	// A refusal that carries its result (network create's coded refusal for a
	// client that asked for `result_errors`) keeps its 4xx status, so route
	// metrics still count it as refused, and answers with the result as its
	// JSON body, where that client reads the code. Read through a one-method
	// interface like the retry hint above; a body without a 4xx status adds
	// nothing.
	var resultBody interface{ HttpErrorResultBody() any }
	if statusError && statusCode/100 == 4 && errors.As(err, &resultBody) {
		if body, marshalErr := json.Marshal(resultBody.HttpErrorResultBody()); marshalErr == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			WriteResponse(w, statusCode, append(body, '\n'))
			return
		}
	}

	writeHttpError(w, message, statusCode)
	return
}

// The answer to an impl error that declares no status: the router's answer to
// a done error that escapes a route.
var errUndeclaredImpl = fmt.Errorf("%d Service temporarily unavailable.", http.StatusServiceUnavailable)

// Reports whether RaiseHttpError answers err with a status err chose, by the
// "<code> message" convention or as an authentication outage.
func DeclaresHttpStatus(err error) bool {
	return sessionStoreUnavailable(err) || httpErrorCodeRegex.MatchString(err.Error())
}

// Either name of an outage of what authentication reads. Most returns join the
// two, some carry only the store's.
func sessionStoreUnavailable(err error) bool {
	return errors.Is(err, session.ErrAuthUnavailable) || errors.Is(err, session.ErrSessionStoreUnavailable)
}

// Reports whether err leaves PrivateErrors as it is: a declared status, or a
// cut Postgres connection, which RaiseHttpError answers 503 with its retry
// hint and logs itself.
func keepsHttpAnswer(err error) bool {
	return DeclaresHttpStatus(err) || IsDbConnectionLost(err)
}

// An impl error that declares no status is an unexpected internal failure,
// such as storage, signing or a canceled dependency, and RaiseHttpError would
// answer it with a 500. Here the text stays in the server log and the caller
// is answered 503 with a fixed message, as the provider work routes answer
// theirs. A declared status passes unchanged, with its message, retry
// hint and result body, and so does a cut Postgres connection
// (IsDbConnectionLost), whose 503 carries a retry hint the fixed one lacks.
//
// A raise inside impl is returned the same way (server.HandleError logs it), so
// a storage failure raised from a model call is a 503 and a refusal declared
// and raised there, such as a 409, keeps its own answer.
//
// A lock timeout (server.IsLockTimeout), raised or returned, is logged the
// same and passed on, so RaiseHttpError answers it as on every route: 503
// with Retry-After and a fixed body.
func PrivateErrors[R any](impl ImplFunction[R]) ImplFunction[R] {
	return func(clientSession *session.ClientSession) (result R, err error) {
		server.HandleError(func() {
			result, err = impl(clientSession)
		}, func(cause error) { err = cause })
		if err == nil || keepsHttpAnswer(err) {
			return result, err
		}
		glog.Infof("[h]impl error: [%s]%s\n", implName(impl), err)
		var empty R
		if server.IsLockTimeout(err) {
			return empty, err
		}
		return empty, errUndeclaredImpl
	}
}

// The same, for an impl that takes the decoded request body.
func PrivateErrorsWithInput[T any, R any](impl ImplWithInputFunction[T, R]) ImplWithInputFunction[T, R] {
	return func(input T, clientSession *session.ClientSession) (result R, err error) {
		server.HandleError(func() {
			result, err = impl(input, clientSession)
		}, func(cause error) { err = cause })
		if err == nil || keepsHttpAnswer(err) {
			return result, err
		}
		glog.Infof("[h]request impl error (%T): %s\n", input, err)
		var empty R
		if server.IsLockTimeout(err) {
			return empty, err
		}
		return empty, errUndeclaredImpl
	}
}

// A declared answer whose cause stays private. RaiseHttpError sends only the
// status and message; the cause, which can name a socket, a path, a store or
// chain endpoint, goes to the server log here. errors.Is and errors.As still
// reach the cause.
func PrivateCause(status int, message string, cause error) error {
	if cause != nil {
		glog.Infof("[h]%d %s: %s\n", status, message, cause)
	}
	return &privateCauseError{message: fmt.Sprintf("%d %s", status, message), cause: cause}
}

// The declared "<code> message" and the cause it does not print.
type privateCauseError struct {
	message string
	cause   error
}

func (self *privateCauseError) Error() string {
	return self.message
}

func (self *privateCauseError) Unwrap() error {
	return self.cause
}

func RequestBodyFormatter(_ *session.ClientSession, req *http.Request) (io.Reader, error) {
	return req.Body, nil
}
