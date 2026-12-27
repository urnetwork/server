package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A join's body is at most 1 KiB, whatever the route may take elsewhere, and a longer one is refused before anything of
// it is read as a join.
func TestAMemberInviteJoinIsAtMostOneKib(t *testing.T) {
	for _, c := range []struct {
		byteCount int
		tooLarge  bool
	}{{byteCount: 1024}, {byteCount: 1025, tooLarge: true}} {
		body := `{"mac":"` + strings.Repeat("A", c.byteCount-len(`{"mac":""}`)) + `"}`
		if len(body) != c.byteCount {
			t.Fatalf("a body of %d bytes", len(body))
		}
		for name, chunked := range map[string]bool{"with its length": false, "chunked": true} {
			r := httptest.NewRequest(http.MethodPost, "/network/member-invite-join", strings.NewReader(body))
			if chunked {
				r.ContentLength = -1
			}
			w := httptest.NewRecorder()
			NetworkMemberInviteJoin(w, r)
			if tooLarge := w.Code == http.StatusRequestEntityTooLarge; tooLarge != c.tooLarge {
				t.Errorf("%d bytes %s: %d", c.byteCount, name, w.Code)
			}
			if w.Code == http.StatusOK {
				t.Errorf("%d bytes %s: accepted with no credential", c.byteCount, name)
			}
		}
	}
}
