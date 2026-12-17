package controller_test

// A synthetic Circle for the wallet initialization of the money routes'
// idempotency tests: it makes a user once, a user token per request, and an
// initialize challenge per idempotency key, answering a key it has seen with
// the challenge it made for it, as Circle answers a repeated idempotencyKey.
// Nothing reaches Circle.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Safe for concurrent use.
type moneyTestCircle struct {
	stateLock sync.Mutex
	users     map[string]bool
	// the user tokens made
	tokenCount int
	// the challenge made for each idempotency key
	keyChallenges map[string]string
}

func newMoneyTestCircle() *moneyTestCircle {
	return &moneyTestCircle{
		users:         map[string]bool{},
		keyChallenges: map[string]string{},
	}
}

// How many user tokens and initialize challenges were made.
func (self *moneyTestCircle) made() (tokens int, challenges int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.tokenCount, len(self.keyChallenges)
}

func (self *moneyTestCircle) do(request *http.Request) (*http.Response, error) {
	respond := func(status int, value any) (*http.Response, error) {
		body, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: status,
			Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
			Request:    request,
		}, nil
	}
	body := map[string]any{}
	if request.Body != nil {
		encoded, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		if 0 < len(encoded) {
			if err := json.Unmarshal(encoded, &body); err != nil {
				return nil, err
			}
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch request.Method + " " + request.URL.Path {
	case "POST /v1/w3s/users":
		user := fmt.Sprint(body["userId"])
		if self.users[user] {
			return respond(http.StatusConflict, map[string]any{"code": 155101, "message": "Existing user already created with the provided userId."})
		}
		self.users[user] = true
		return respond(http.StatusCreated, map[string]any{"data": map[string]any{}})
	case "POST /v1/w3s/users/token":
		self.tokenCount += 1
		return respond(http.StatusOK, map[string]any{"data": map[string]any{
			"userToken":     fmt.Sprintf("synthetic-user-token-%d", self.tokenCount),
			"encryptionKey": fmt.Sprintf("synthetic-encryption-key-%d", self.tokenCount),
		}})
	case "POST /v1/w3s/user/initialize":
		key := fmt.Sprint(body["idempotencyKey"])
		challenge, ok := self.keyChallenges[key]
		if !ok {
			challenge = fmt.Sprintf("synthetic-challenge-%d", len(self.keyChallenges)+1)
			self.keyChallenges[key] = challenge
		}
		return respond(http.StatusCreated, map[string]any{"data": map[string]any{"challengeId": challenge}})
	}
	return respond(http.StatusNotFound, map[string]any{"code": 404, "message": "not in the synthetic Circle"})
}
