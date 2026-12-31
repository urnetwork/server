package model

import (
	"encoding/base64"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The cursor of the status pages and the rules a count decides without
// evidence, without a database.

// A cursor reads back as the client id it was cut after, for its own network
// only: the same cursor is refused for another network, and so is every other
// text. No cursor is the start of the walk.
func TestProviderStatusCursorIsBoundToItsNetwork(t *testing.T) {
	networkId := server.NewId()
	clientId := server.NewId()
	cursor := EncodeProviderStatusCursor(networkId, clientId)

	if afterClientId, ok := DecodeProviderStatusCursor(networkId, cursor); !ok || afterClientId != clientId {
		t.Fatalf("%q reads as %s %t, want %s", cursor, afterClientId, ok, clientId)
	}
	if afterClientId, ok := DecodeProviderStatusCursor(networkId, ""); !ok || afterClientId != (server.Id{}) {
		t.Fatalf("no cursor reads as %s %t, want the start", afterClientId, ok)
	}

	cursorBytes, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	changed := func(i int) string {
		changedBytes := append([]byte{}, cursorBytes...)
		changedBytes[i] ^= 1
		return base64.RawURLEncoding.EncodeToString(changedBytes)
	}
	for name, invalid := range map[string]string{
		"another network's cursor":  EncodeProviderStatusCursor(server.NewId(), clientId),
		"another client id":         changed(0),
		"another check":             changed(len(cursorBytes) - 1),
		"a client id alone":         base64.RawURLEncoding.EncodeToString(clientId.Bytes()),
		"a client id as text":       clientId.String(),
		"a cursor and a byte":       base64.RawURLEncoding.EncodeToString(append(append([]byte{}, cursorBytes...), 0)),
		"a cursor with padding":     cursor + "=",
		"a cursor with a line feed": cursor + "\n",
		"not base64":                "!",
	} {
		if afterClientId, ok := DecodeProviderStatusCursor(networkId, invalid); ok || afterClientId != (server.Id{}) {
			t.Errorf("%s (%q) reads as %s %t", name, invalid, afterClientId, ok)
		}
	}
}

// The rules the facts decide are exactly the ones no evidence can change: for
// every state of the facts they read, a provider they decide has that cause
// with a clean history and with an anti-abuse signal, and a provider they do
// not decide is withheld with the signal. So a count that reads no evidence
// for the decided ones counts what their statuses say.
func TestProviderStatusFactsDecideOnlyWhatNoEvidenceChanges(t *testing.T) {
	decidedCauses := map[string]bool{}
	undecided := 0
	for state := range 1 << 6 {
		facts := testingProviderStatusFacts()
		facts.providePublic = state&1 != 0
		facts.provideNetwork = state&2 != 0
		facts.hasRollup = state&4 != 0
		facts.connected = state&8 != 0
		facts.valid = state&16 != 0
		facts.clientLimited = state&32 != 0

		clean := testingProviderStatusFilter(facts)
		testingProviderStatusModern(facts, &clean)
		signal := testingProviderStatusFilter(facts)
		signal.arinRisk[facts.clientId] = true
		cleanEvaluation, _ := testingProviderStatus(facts, clean)
		signalEvaluation, _ := testingProviderStatus(facts, signal)

		cause, ok := facts.decidedCause()
		if ok {
			decidedCauses[cause] = true
			if cleanEvaluation.cause != cause || signalEvaluation.cause != cause {
				t.Errorf("state %06b: the facts decide %s, the status says %s and with a signal %s", state, cause, cleanEvaluation.cause, signalEvaluation.cause)
			}
			if code := providerStatusOutcomeOf(cause).code; cleanEvaluation.code != code || signalEvaluation.code != code {
				t.Errorf("state %06b: code %s, the status says %s and with a signal %s", state, code, cleanEvaluation.code, signalEvaluation.code)
			}
			continue
		}
		undecided += 1
		if cause != "" || cleanEvaluation.code != ProviderStatusCodeNone || signalEvaluation.code != ProviderStatusCodeWithheld {
			t.Errorf("state %06b: undecided with cause %q, the status says %s and with a signal %s", state, cause, cleanEvaluation.code, signalEvaluation.code)
		}
	}
	if len(decidedCauses) != 5 || undecided == 0 {
		t.Fatalf("decided causes %v, %d undecided states", decidedCauses, undecided)
	}
}
