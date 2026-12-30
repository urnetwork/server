package router

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

func compressedTestGunzip(t *testing.T, body []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// A request that takes gzip gets the same JSON compressed, with the length of
// what is sent; every other request gets it plain. Both name the header the
// answer depends on.
func TestCompressedJsonAnswerFollowsAcceptEncoding(t *testing.T) {
	result := newContentLengthTestResult()
	want, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(t.Context(), []*Route{
		NewRoute(http.MethodGet, "/compressed-test", func(w http.ResponseWriter, r *http.Request) {
			WrapNoAuth(func(_ *session.ClientSession) (*contentLengthTestResult, error) {
				return result, nil
			}, w, r, CompressedJsonFormatter[*contentLengthTestResult](w, r))
		}),
	})
	server := httptest.NewServer(router)
	defer server.Close()

	for _, test := range []struct {
		acceptEncoding string
		compressed     bool
	}{
		{"gzip", true},
		{"GZIP", true},
		{"deflate, gzip;q=0.5, br", true},
		{"zstd, br, gzip", true},
		{"identity", false},
		{"br", false},
		{"*", false},
		{"gzip;q=0", false},
		{"gzip; q=0.000, identity", false},
		{"gzip;q=", false},
		{"notgzip", false},
	} {
		// a set Accept-Encoding keeps net/http's client from decompressing
		res, body := contentLengthTestSend(t, server.Client(), http.MethodGet, server.URL+"/compressed-test", "",
			"Accept-Encoding", test.acceptEncoding)
		name := "Accept-Encoding: " + test.acceptEncoding
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: status %d, type %q", name, res.StatusCode, res.Header.Get("Content-Type"))
		}
		if vary := res.Header.Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
			t.Errorf("%s: Vary %q", name, vary)
		}
		if length := res.Header.Get("Content-Length"); length != strconv.Itoa(len(body)) {
			t.Errorf("%s: Content-Length %q for %d bytes", name, length, len(body))
		}
		if !test.compressed {
			if encoding := res.Header.Get("Content-Encoding"); encoding != "" || !bytes.Equal(body, want) {
				t.Errorf("%s: Content-Encoding %q, %d bytes, want the plain %d", name, encoding, len(body), len(want))
			}
			continue
		}
		if encoding := res.Header.Get("Content-Encoding"); encoding != "gzip" {
			t.Errorf("%s: Content-Encoding %q, want gzip", name, encoding)
			continue
		}
		if len(want) <= len(body) || !bytes.Equal(compressedTestGunzip(t, body), want) {
			t.Errorf("%s: %d bytes do not carry the answer of %d", name, len(body), len(want))
		}
	}
}

// An answer gzip would only make longer goes out plain.
func TestCompressedJsonAnswerStaysPlainWhenNotSmaller(t *testing.T) {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/compressed-test", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	if !CompressedJsonFormatter[*contentLengthTestResult](recorder, request)(nil, &contentLengthTestResult{}) {
		t.Fatal("the formatter did not answer")
	}
	if encoding := recorder.Header().Get("Content-Encoding"); encoding != "" {
		t.Errorf("Content-Encoding %q, want none", encoding)
	}
	if body := recorder.Body.String(); body != `{"items":null}` {
		t.Errorf("answered %q", body)
	}
}
