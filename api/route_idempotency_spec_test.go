package api

// Ties the published spec (connect/api/bringyour.yml) to the table of
// idempotent routes (routeidempotency), both ways: a route that takes keys and
// whose spec entry does not document them fails, and so does a spec entry that
// documents a key on a route that takes none. Like the other TestSpec tests,
// it reads the spec beside the server checkout and needs no database.

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/router"
)

// The spec documents the API idempotency key on exactly the API routes that take one,
// with the answers each route's policy gives. The IdempotencyKey parameter's
// text says what they mean, and each route's entry lists:
//   - both key headers, IdempotencyKey and UrIdempotencyKey;
//   - the Idempotent-Replayed header on each success;
//   - the record's 400 and 409;
//   - its 422, except on a route that binds the key to its body
//     (FingerprintInRecordKey), whose description says so ("bound to the
//     body");
//   - its 503 exactly when the route records in Postgres, which refuses a
//     request it cannot record;
//   - in its description: that its answer commits with its effect, when it
//     records in its own transaction (RecordsInTransaction); how long it keeps
//     its answers and how large a body it takes, when they differ from the
//     shared text's, which names the router's defaults; and the headers that
//     change what it does (FingerprintHeaders), unless it lists them;
//   - a security that names the key's scope: none for the route scope, the
//     bearer for the caller scope, and both for the caller-or-route scope.
//
// A route that takes no key lists none of the key's parameters, headers or
// answers.
func TestSpecDocumentsTheIdempotencyKeyOnExactlyTheKeyedRoutes(t *testing.T) {
	spec := loadSpec(t)
	const (
		keyRef         = "#/components/parameters/IdempotencyKey"
		urKeyRef       = "#/components/parameters/UrIdempotencyKey"
		replayedRef    = "#/components/headers/IdempotentReplayed"
		invalidRef     = "#/components/responses/IdempotencyKeyInvalid"
		conflictRef    = "#/components/responses/IdempotencyConflict"
		reusedRef      = "#/components/responses/IdempotencyKeyReused"
		unavailableRef = "#/components/responses/IdempotencyUnavailable"
		refusalRef     = "#/components/schemas/IdempotencyRefusal"
	)
	ref := func(v any) string {
		s, _ := asMap(v)["$ref"].(string)
		return s
	}
	// a description as it reads, without the YAML block's line breaks
	text := func(v any) string {
		s, _ := v.(string)
		return strings.Join(strings.Fields(s), " ")
	}
	// the record's JSON refusal as the response's body, alone or as one member
	// of a oneOf
	refusalBody := func(response map[string]any) bool {
		schema := asMap(asMap(asMap(response["content"])["application/json"])["schema"])
		if ref(schema) == refusalRef {
			return true
		}
		for _, member := range asSlice(schema["oneOf"]) {
			if ref(member) == refusalRef {
				return true
			}
		}
		return false
	}
	// the record's answer: its shared response, or the route's own response
	// for the status, merged with the record's JSON refusal, whose description
	// names the refusal's code
	documents := func(response map[string]any, sharedRef string, code string) bool {
		if ref(response) == sharedRef {
			return true
		}
		return refusalBody(response) && strings.Contains(text(response["description"]), code)
	}
	// the key's parameters, headers and answers an operation lists
	marks := func(operation map[string]any) []string {
		marks := []string{}
		for _, parameter := range asSlice(operation["parameters"]) {
			name, _ := asMap(parameter)["name"].(string)
			switch {
			case ref(parameter) == keyRef || ref(parameter) == urKeyRef:
				marks = append(marks, "the parameter "+ref(parameter))
			case strings.EqualFold(name, "Idempotency-Key") || strings.EqualFold(name, "X-UR-Idempotency-Key"):
				marks = append(marks, "the parameter "+name)
			}
		}
		for status, responseAny := range asMap(operation["responses"]) {
			response := asMap(responseAny)
			switch ref(response) {
			case invalidRef, conflictRef, reusedRef, unavailableRef:
				marks = append(marks, fmt.Sprintf("the %s %s", status, ref(response)))
			}
			if refusalBody(response) {
				marks = append(marks, fmt.Sprintf("the %s IdempotencyRefusal body", status))
			}
			for header := range asMap(response["headers"]) {
				if strings.EqualFold(header, "Idempotent-Replayed") {
					marks = append(marks, fmt.Sprintf("the %s Idempotent-Replayed header", status))
				}
			}
		}
		return marks
	}
	// a duration as the spec writes it: "5 minutes", "24 hours"
	kept := func(d time.Duration) string {
		count, unit := int64(0), ""
		switch {
		case d%time.Hour == 0:
			count, unit = int64(d/time.Hour), "hour"
		case d%time.Minute == 0:
			count, unit = int64(d/time.Minute), "minute"
		default:
			return d.String()
		}
		if count == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", count, unit)
	}
	// a byte count as the spec writes it: "1 MiB", "16 MiB"
	size := func(byteCount int64) string {
		switch {
		case byteCount%(1024*1024) == 0:
			return fmt.Sprintf("%d MiB", byteCount/(1024*1024))
		case byteCount%1024 == 0:
			return fmt.Sprintf("%d KiB", byteCount/1024)
		default:
			return fmt.Sprintf("%d bytes", byteCount)
		}
	}
	// an operation's security requirements, sorted, each its schemes in
	// braces: "" for none, "{}" for no credential, "{BearerAuth}"
	security := func(operation map[string]any) string {
		requirements, ok := operation["security"]
		if !ok {
			requirements = spec.root["security"]
		}
		listed := []string{}
		for _, requirement := range asSlice(requirements) {
			schemes := []string{}
			for scheme := range asMap(requirement) {
				schemes = append(schemes, scheme)
			}
			slices.Sort(schemes)
			listed = append(listed, "{"+strings.Join(schemes, ",")+"}")
		}
		slices.Sort(listed)
		return strings.Join(listed, ",")
	}
	scopeSecurity := map[router.IdempotencyScope]string{
		router.IdempotencyScopeRoute:         "",
		router.IdempotencyScopeCaller:        "{BearerAuth}",
		router.IdempotencyScopeCallerOrRoute: "{BearerAuth},{}",
	}

	// the times and body bound the shared text names are the router's
	// defaults: a success kept 24 hours on a route whose record is in
	// Postgres, every other answer 10 minutes, and a body up to 1 MiB
	redisDefault := router.DefaultIdempotencySettings()
	pgDefault := router.DefaultDurableIdempotencySettings()
	shared := text(asMap(asMap(asMap(spec.root["components"])["parameters"])["IdempotencyKey"])["description"])
	for _, want := range []string{
		"for " + kept(redisDefault.RecordTimeout) + " after it was kept",
		"a success is kept for " + kept(pgDefault.RecordTimeout),
		"over " + size(redisDefault.MaxRequestBodyByteCount),
	} {
		if !strings.Contains(shared, want) {
			t.Errorf("the IdempotencyKey parameter's text does not say %q, the router's default", want)
		}
	}
	pgStore := reflect.TypeOf(router.PgIdempotencyStore())

	keyed := map[string]*router.Route{}
	for _, route := range Routes() {
		if route.IdempotencyPolicy() != nil {
			keyed[route.Method()+" "+normalizePath(route.Pattern())] = route
		}
	}
	// A service on its own host can use an identically named header for
	// a different protocol, as the DNS service does for a decision's effect key.
	otherHostPaths := specOtherHostPaths(spec.root)
	checked := 0
	for path, methodsAny := range spec.paths {
		if otherHostPaths[normalizePath(path)] {
			continue
		}
		for method, operationAny := range asMap(methodsAny) {
			switch method {
			case "get", "head", "post", "put", "delete", "patch":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + normalizePath(path)
			operation := asMap(operationAny)
			route := keyed[key]
			if route == nil {
				for _, mark := range marks(operation) {
					t.Errorf("%s %s: takes no idempotency key, and the spec lists %s", strings.ToUpper(method), path, mark)
				}
				continue
			}
			delete(keyed, key)
			checked += 1
			errorf := func(format string, a ...any) {
				t.Errorf("%s %s: %s", strings.ToUpper(method), path, fmt.Sprintf(format, a...))
			}
			policy := route.IdempotencyPolicy()
			settings := policy.Settings
			if settings == nil {
				settings = router.DefaultIdempotencySettings()
			}
			pg := reflect.TypeOf(policy.Store) == pgStore
			description := text(operation["description"])
			responses := asMap(operation["responses"])

			parameterRefs := map[string]bool{}
			headerParameters := map[string]bool{}
			for _, parameter := range asSlice(operation["parameters"]) {
				parameterRefs[ref(parameter)] = true
				if name, _ := asMap(parameter)["name"].(string); asMap(parameter)["in"] == "header" {
					headerParameters[strings.ToLower(name)] = true
				}
			}
			if !parameterRefs[keyRef] || !parameterRefs[urKeyRef] {
				errorf("lists the key headers %t (Idempotency-Key) and %t (X-UR-Idempotency-Key), want both", parameterRefs[keyRef], parameterRefs[urKeyRef])
			}
			successes := 0
			for status, response := range responses {
				if strings.HasPrefix(status, "2") {
					successes += 1
					if got := ref(asMap(asMap(response)["headers"])["Idempotent-Replayed"]); got != replayedRef {
						errorf("its %s does not carry the Idempotent-Replayed header (%q)", status, got)
					}
				}
			}
			if successes == 0 {
				errorf("lists no success to carry the Idempotent-Replayed header")
			}
			if !documents(asMap(responses["400"]), invalidRef, "idempotency_key_invalid") {
				errorf("its 400 does not document a malformed key (idempotency_key_invalid)")
			}
			if !documents(asMap(responses["409"]), conflictRef, "idempotency_in_progress") {
				errorf("its 409 does not document a key in use (IdempotencyConflict)")
			}
			reused := documents(asMap(responses["422"]), reusedRef, "idempotency_key_reused")
			switch {
			case policy.FingerprintInRecordKey && reused:
				errorf("binds the key to its body, and lists the record's 422")
			case policy.FingerprintInRecordKey && !strings.Contains(description, "bound to the body"):
				errorf("binds the key to its body, and its description does not say so (\"bound to the body\")")
			case !policy.FingerprintInRecordKey && !reused:
				errorf("its 422 does not document a key sent with another request (idempotency_key_reused)")
			}
			unavailable := documents(asMap(responses["503"]), unavailableRef, "idempotency_unavailable")
			if pg != unavailable {
				errorf("records in Postgres %t, and lists the record's 503 %t", pg, unavailable)
			}
			if policy.RecordsInTransaction && !strings.Contains(description, "commits with") {
				errorf("records its answer in its own transaction, and its description does not say that it commits with its effect (\"commits with\")")
			}
			successTime := redisDefault.RecordTimeout
			if pg {
				successTime = pgDefault.RecordTimeout
			}
			refusalTime := settings.RefusalRecordTimeout
			if refusalTime <= 0 {
				refusalTime = settings.RecordTimeout
			}
			if settings.RecordTimeout != successTime && !strings.Contains(description, kept(settings.RecordTimeout)) {
				errorf("keeps a success %s, not the shared text's %s, and its description does not say %q", settings.RecordTimeout, successTime, kept(settings.RecordTimeout))
			}
			if refusalTime != redisDefault.RecordTimeout && !strings.Contains(description, kept(refusalTime)) {
				errorf("keeps a refusal %s, not the shared text's %s, and its description does not say %q", refusalTime, redisDefault.RecordTimeout, kept(refusalTime))
			}
			if settings.MaxRequestBodyByteCount != redisDefault.MaxRequestBodyByteCount && !strings.Contains(description, size(settings.MaxRequestBodyByteCount)) {
				errorf("takes a keyed body up to %s, and its description does not say so", size(settings.MaxRequestBodyByteCount))
			}
			for _, header := range policy.FingerprintHeaders {
				if !headerParameters[strings.ToLower(header)] && !strings.Contains(description, header) {
					errorf("the header %s changes what it does, and neither its parameters nor its description name it", header)
				}
			}
			if got, want := security(operation), scopeSecurity[policy.Scope]; got != want {
				errorf("its security is %q, and its keys' scope (%d) wants %q", got, policy.Scope, want)
			}
		}
	}
	for key := range keyed {
		t.Errorf("%s: takes idempotency keys, and the spec does not document the route", key)
	}
	t.Logf("%d keyed routes checked against the spec", checked)
}

// The DNS service documents its own effect key. The network's API write
// stays under the API's idempotency check, even though both write records.
func TestDnsEffectKeyBelongsToTheDnsService(t *testing.T) {
	spec := loadSpec(t)
	otherHostPaths := specOtherHostPaths(spec.root)
	if !otherHostPaths["/dns/records"] || otherHostPaths["/network/dns/records"] {
		t.Fatal("the DNS service must serve /dns/records and the API must serve /network/dns/records")
	}
	write := asMap(asMap(spec.paths["/dns/records"])["post"])
	for _, parameter := range asSlice(write["parameters"]) {
		header := asMap(parameter)
		if header["in"] == "header" && header["name"] == "Idempotency-Key" {
			return
		}
	}
	t.Fatal("the DNS write must document the decision's effect key in Idempotency-Key")
}
