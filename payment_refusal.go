package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// What may be said of a payment company's refusal. A refusal can hold the payer's name, email, address and card, or
// quote what the payer sent, and an error's text goes into the log, a task's stored error, the reconciler's events and
// an operator's answer. So the text of one holds only its kind, in the company's own codes, and the ids by which the
// company's support finds the case (owner 2026-12-26). The company's message is in neither.

// A code or an id: one word of the characters the companies make them of. A name, an email, a postal address and a
// sentence all have others, so none of them passes for a code.
var paymentRefusalWordPattern = regexp.MustCompile(`^-?[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// The names under which the companies answer a refusal's kind: Stripe, the App Store, Google Play, Circle, Coinbase, an
// x402 facilitator and a chain's rpc provider.
var paymentRefusalKindNames = []string{
	"type", "errorType", "code", "errorCode", "decline_code", "status", "reason", "errorReason", "invalidReason",
}

// The names of the ids by which a refusal is found again. Each is an id, or an object that has one.
var paymentRefusalIdNames = []string{
	"request_id", "requestId", "correlationId", "charge", "payment_intent", "setup_intent", "invoice", "transaction",
}

// The headers in which the companies give a request's id.
var paymentRefusalRequestIdHeaders = []string{"Request-Id", "X-Request-Id"}

// The codes and ids of a refusal as a log may hold them, in the order given. Whatever is no single word is left out.
func PaymentRefusalText(words ...string) string {
	kept := []string{}
	for _, word := range words {
		if paymentRefusalWordPattern.MatchString(word) && !slices.Contains(kept, word) {
			kept = append(kept, word)
		}
	}
	return strings.Join(kept, " ")
}

// The kind and the ids of the refusal in body, any company's, and requestId. Empty when body names none, as a proxy's
// page does.
func PaymentRefusalBodyText(body []byte, requestId string) string {
	var answer map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	// a code of digits is printed as the company wrote it
	decoder.UseNumber()
	if decoder.Decode(&answer) != nil {
		return PaymentRefusalText(requestId)
	}
	kinds, ids := []string{}, []string{requestId}
	add := func(object map[string]any) {
		for _, name := range paymentRefusalKindNames {
			kinds = append(kinds, paymentRefusalWord(object[name]))
		}
		for _, name := range paymentRefusalIdNames {
			ids = append(ids, paymentRefusalWord(object[name]))
		}
	}
	addAll := func(errors any) {
		entries, _ := errors.([]any)
		for _, entry := range entries {
			if object, ok := entry.(map[string]any); ok {
				add(object)
				// Coinbase's code of the error, and Apple's id of this one
				kinds = append(kinds, paymentRefusalWord(object["id"]))
			}
		}
	}
	add(answer)
	addAll(answer["errors"])
	switch refusal := answer["error"].(type) {
	case map[string]any:
		add(refusal)
		addAll(refusal["errors"])
	default:
		// the code itself, as OAuth and Coinbase answer it
		kinds = append(kinds, paymentRefusalWord(refusal))
	}
	return PaymentRefusalText(append(kinds, ids...)...)
}

// value as one word: a string, a number, or the id of an object. Empty for anything else.
func paymentRefusalWord(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case map[string]any:
		id, _ := v["id"].(string)
		return id
	}
	return ""
}

// The id that the company gave the request in its answer's headers. Empty when it gave none.
func PaymentRequestId(header http.Header) string {
	for _, name := range paymentRefusalRequestIdHeaders {
		if requestId := header.Get(name); requestId != "" {
			return requestId
		}
	}
	return ""
}
