// An access refusal's description carries one of its declared reasons, never
// detail an error picked up on the way.
package oauth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Decodes the rfc 6749 error a grant failure was written as.
func grantErrorTestResponse(t *testing.T, err error) (int, oauthError) {
	t.Helper()
	w := httptest.NewRecorder()
	writeGrantError(w, err)
	var refusal oauthError
	if json.Unmarshal(w.Body.Bytes(), &refusal) != nil {
		t.Fatalf("grant error is not json: %q", w.Body.String())
	}
	return w.Code, refusal
}

// An unauthorized user's error wrapped with other detail sent that detail as
// the description.
func TestWriteGrantErrorHidesUnauthorizedDetail(t *testing.T) {
	code, refusal := grantErrorTestResponse(t, fmt.Errorf("%w: synthetic private detail", ErrUnauthorizedUser))
	if code != http.StatusForbidden || refusal.Error != "access_denied" || strings.Contains(refusal.ErrorDescription, "synthetic") || refusal.ErrorDescription != ErrUnauthorizedUser.Error() {
		t.Fatalf("access refusal carried undeclared detail: %d %+v", code, refusal)
	}
}

// The declared reasons keep their words: they tell the user what to do.
func TestWriteGrantErrorKeepsTheDeclaredReasons(t *testing.T) {
	for _, reason := range unauthorizedReasons {
		code, refusal := grantErrorTestResponse(t, reason)
		if code != http.StatusForbidden || refusal.Error != "access_denied" || refusal.ErrorDescription != reason.Error() {
			t.Errorf("declared reason changed: %d %+v, want %q", code, refusal, reason.Error())
		}
	}
}

// An edge login's two refusals carry codes of their own, which the consent page names (owner decision 811), and fixed
// words, never the detail an error picked up; a visitor its audience refuses otherwise gets no reason.
func TestWriteGrantErrorNamesTheEdgeRefusals(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{err: ErrEdgeVisitorNotInvited, code: edgeNotInvitedError},
		{err: fmt.Errorf("%w: synthetic private detail", ErrEdgeVisitorNotInvited), code: edgeNotInvitedError},
		{err: ErrEdgeAcceptChargeRequired, code: edgeAcceptChargeRequiredError},
		{err: fmt.Errorf("%w: synthetic private detail", ErrEdgeAcceptChargeRequired), code: edgeAcceptChargeRequiredError},
	} {
		status, refusal := grantErrorTestResponse(t, c.err)
		if status != http.StatusForbidden || refusal.Error != c.code || refusal.ErrorDescription == "" || strings.Contains(refusal.ErrorDescription, "synthetic") {
			t.Errorf("%v answered %d %+v", c.err, status, refusal)
		}
	}
	status, refusal := grantErrorTestResponse(t, fmt.Errorf("%w: synthetic private detail", ErrEdgeVisitorRefused))
	if status != http.StatusForbidden || refusal.Error != "access_denied" || refusal.ErrorDescription != ErrUnauthorizedUser.Error() {
		t.Errorf("a refused visitor answered %d %+v", status, refusal)
	}
}
