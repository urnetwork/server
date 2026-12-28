package ingest

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A server of one age, in memory: it refuses a run that carries a part of the
// evidence it does not know, as the strict decoder does. It notes each post's
// parts, "f" for a full test and "d" for DNS phases.
type fullTestEvidenceServer struct {
	t       *testing.T
	unknown string
	posts   []string
}

func (self *fullTestEvidenceServer) RoundTrip(request *http.Request) (*http.Response, error) {
	body := struct {
		UrlProbeEvidence map[string]any `json:"url_probe_evidence"`
	}{}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		self.t.Errorf("a post that is no run: %v", err)
	}
	post := ""
	if _, ok := body.UrlProbeEvidence["full_test"]; ok {
		post += "f"
	}
	if _, ok := body.UrlProbeEvidence["dns"]; ok {
		post += "d"
	}
	self.posts = append(self.posts, post)
	status, message := http.StatusOK, "{}"
	if strings.ContainsAny(post, self.unknown) {
		status, message = http.StatusBadRequest, "Bad request\n"
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(message))}, nil
}

// A prober deployed ahead of its server loses no run. A server that knows the
// DNS phases and not the full test keeps the phases; one that knows neither
// gets the run without both; and after one refusal the client sends the server
// only what it takes. A run without a full test is sent as it always was.
func TestSubmitEgressHealthDropsTheFullTestForAServerThatPredatesIt(t *testing.T) {
	for _, c := range []struct {
		name     string
		unknown  string
		fullTest bool
		want     []string
	}{
		{name: "current", fullTest: true, want: []string{"fd", "fd"}},
		{name: "predates the full test", unknown: "f", fullTest: true, want: []string{"fd", "d", "d"}},
		{name: "predates both", unknown: "fd", fullTest: true, want: []string{"fd", "d", "", ""}},
		{name: "predates the full test, none measured", unknown: "f", want: []string{"d", "d"}},
	} {
		server := &fullTestEvidenceServer{t: t, unknown: c.unknown}
		client := &Client{ServerUrl: "https://operator.example", OperatorSecret: "synthetic", Http: &http.Client{Transport: server}}
		for range 2 {
			result := dnsEvidenceResult(true)
			if c.fullTest {
				result.UrlProbeEvidence.FullTest = &egresshealth.UrlProbeFullTestEvidence{}
			}
			if err := client.SubmitEgressHealth(t.Context(), "synthetic-provider", result); err != nil {
				t.Fatalf("%s: a run was lost: %v", c.name, err)
			}
			if result.UrlProbeEvidence.HasFullTest() != c.fullTest || !result.UrlProbeEvidence.HasDns() {
				t.Fatalf("%s: the run lost evidence to the server's refusal", c.name)
			}
		}
		if !slices.Equal(server.posts, c.want) {
			t.Errorf("%s: posts %q, want %q", c.name, server.posts, c.want)
		}
	}
}

// A run refused whatever it carries says nothing about its evidence: the next
// run is sent whole again.
func TestSubmitEgressHealthKeepsTheFullTestAfterAnUnrelatedRefusal(t *testing.T) {
	posts := []bool{}
	client := &Client{ServerUrl: "https://operator.example", OperatorSecret: "synthetic", Http: &http.Client{Transport: roundTrip(func(request *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		posts = append(posts, strings.Contains(string(raw), `"full_test"`))
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("Bad request\n"))}, nil
	})}}
	for range 2 {
		result := dnsEvidenceResult(true)
		result.UrlProbeEvidence.FullTest = &egresshealth.UrlProbeFullTestEvidence{}
		if err := client.SubmitEgressHealth(t.Context(), "synthetic-provider", result); !errors.Is(err, ErrRejected) {
			t.Fatalf("refused run: %v", err)
		}
	}
	if !slices.Equal(posts, []bool{true, false, false, true, false, false}) {
		t.Fatalf("posts carried a full test: %v", posts)
	}
}

type roundTrip func(request *http.Request) (*http.Response, error)

func (self roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return self(request) }
