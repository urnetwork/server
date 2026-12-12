package localclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026/router"
)

// A hosted device mints its clients through this authority, by its api's POST
// through the local api (the sdk's LocalApi, Post) and by its windows'
// credentials (connect NetworkClientCredentials), and both paths end in
// AuthNetworkClient. Each mint is one operation of its client (connect
// IdempotentOperation), whose idempotency key its requests carry in their
// context (connect.WithIdempotencyKey). A keyed mint runs through the route's
// own record of keys (router.IdempotentHandler), with the route's id and
// policy and the parent's token as its credential, so its record, scope and
// answers are the route's: a repeat of its key, here or over HTTP, is answered
// with the first mint's answer and mints nothing. A mint without a key runs as
// before keys. The record answers in place of the HTTP transport the key
// otherwise rides, which a local mint does not have; the registration bound
// admits a mint before the record is read (AuthNetworkClient).

// The api route's policy, routeIdempotencyByRoute's "POST /network/auth-client"
// (api/route_idempotency.go), so a local mint's record is the one the route's
// HTTP request has. A copy: importing the api would link every api handler
// into the proxy and register the api process's own gauges there.
// TestAuthorityMintRecordIsTheApiRoutes reads the route's policy from
// api.Routes and fails when the two differ.
func localAuthNetworkClientIdempotencyPolicy() *router.IdempotencyPolicy {
	return &router.IdempotencyPolicy{
		Store:              router.RedisIdempotencyStore(),
		Scope:              router.IdempotencyScopeCaller,
		FingerprintHeaders: router.X402FingerprintHeaders(),
		Settings:           router.DefaultIdempotencySettings(),
	}
}

// The route, as the api serves it, for its id: the record's key derives from
// it, so a local mint and an HTTP request of one key name one record.
var localAuthNetworkClientRoute = router.NewRoute(http.MethodPost, "/network/auth-client", runLocalIdempotentDispatch)

// The route's dispatch behind its record of keys.
var localAuthNetworkClientGate = router.IdempotentHandler(localAuthNetworkClientRoute, localAuthNetworkClientIdempotencyPolicy())

// Runs a keyed mint, already admitted, behind the route's gate. The request the
// gate reads is the route's, with args as its body; a mint the gate does not
// run is answered with the kept answer of the key.
func (self *Authority) idempotentAuthNetworkClient(
	ctx context.Context,
	key string,
	args *connect.AuthNetworkClientArgs,
) (*connect.AuthNetworkClientResult, error) {
	body, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	var minted *connect.AuthNetworkClientResult
	answer, err := self.idempotentPost(ctx, localAuthNetworkClientGate, self.apiUrl+"/network/auth-client", body, key, func() ([]byte, error) {
		result, err := self.authNetworkClientAdmitted(ctx, args)
		if err != nil {
			return nil, err
		}
		minted = result
		return json.Marshal(result)
	})
	if err != nil {
		return nil, err
	}
	if minted != nil {
		return minted, nil
	}
	var replayed connect.AuthNetworkClientResult
	if err := json.Unmarshal(answer, &replayed); err != nil {
		return nil, err
	}
	return &replayed, nil
}

type localIdempotentDispatchKey struct{}

// One keyed local request's run, which the gate runs at most once. Owned by
// the request's goroutine.
type localIdempotentDispatch struct {
	run       func() ([]byte, error)
	ran       bool
	bodyBytes []byte
	err       error
}

// The route's handler: runs the request's dispatch and answers as the api
// answers the route, 200 with the result's JSON or the status of a refusal
// that carries one. Any other failure answers 500, which the record does not
// keep, so a retry runs again, as without a key.
func runLocalIdempotentDispatch(w http.ResponseWriter, r *http.Request) {
	dispatch := r.Context().Value(localIdempotentDispatchKey{}).(*localIdempotentDispatch)
	dispatch.ran = true
	dispatch.bodyBytes, dispatch.err = dispatch.run()
	if dispatch.err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(dispatch.bodyBytes)
		return
	}
	var statusError *connect.HttpStatusError
	if errors.As(dispatch.err, &statusError) && statusError.StatusCode != 0 {
		w.WriteHeader(statusError.StatusCode)
		w.Write(statusError.Body)
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
}

// What the gate answered a local request it did not run: a replay of its key's
// answer, or a refusal of the gate's own.
type localIdempotentAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (self *localIdempotentAnswer) Header() http.Header {
	return self.header
}

func (self *localIdempotentAnswer) WriteHeader(status int) {
	if self.status == 0 {
		self.status = status
	}
}

func (self *localIdempotentAnswer) Write(b []byte) (int, error) {
	if self.status == 0 {
		self.status = http.StatusOK
	}
	return self.body.Write(b)
}

// Runs the keyed local request through gate. The request carries the parent's
// token, which names the record's caller and which a replay checks again, and
// the dispatch's body, which the record's fingerprint covers. A request the
// dispatch ran gets the dispatch's own result; any other gets the gate's
// answer, as the HTTP transport would give it: the replayed JSON, or the
// refusal's status and body.
func (self *Authority) idempotentPost(
	ctx context.Context,
	gate http.HandlerFunc,
	requestUrl string,
	body []byte,
	key string,
	run func() ([]byte, error),
) ([]byte, error) {
	dispatch := &localIdempotentDispatch{run: run}
	request, err := http.NewRequestWithContext(
		context.WithValue(ctx, localIdempotentDispatchKey{}, dispatch),
		http.MethodPost,
		requestUrl,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, err
	}
	// a local client session's address (session.NewLocalClientSession)
	request.RemoteAddr = "0.0.0.0:0"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+self.token())
	request.Header.Set(connect.UrIdempotencyKeyHeader, key)
	answer := &localIdempotentAnswer{header: http.Header{}}
	gate(answer, request)
	if dispatch.ran {
		return dispatch.bodyBytes, dispatch.err
	}
	if answer.status == http.StatusOK {
		return answer.body.Bytes(), nil
	}
	return nil, &connect.HttpStatusError{
		StatusCode: answer.status,
		Status:     fmt.Sprintf("%d %s", answer.status, http.StatusText(answer.status)),
		Body:       answer.body.Bytes(),
	}
}
