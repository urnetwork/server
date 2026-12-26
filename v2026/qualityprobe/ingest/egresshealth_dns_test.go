package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// One post of a run, as a server reads it.
type dnsEvidencePost struct {
	runId string
	// the legs whose evidence carries a DNS phase
	dnsLegs int
}

// A server that answers each post, in memory.
type dnsEvidenceServer struct {
	t      *testing.T
	answer func(post dnsEvidencePost) (int, string)
	posts  []dnsEvidencePost
}

func (self *dnsEvidenceServer) RoundTrip(request *http.Request) (*http.Response, error) {
	body := struct {
		RunId            string         `json:"run_id"`
		UrlProbeEvidence map[string]any `json:"url_probe_evidence"`
	}{}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		self.t.Errorf("a post that is no run: %v", err)
	}
	post := dnsEvidencePost{runId: body.RunId}
	var count func(leg map[string]any)
	count = func(leg map[string]any) {
		if _, ok := leg["dns"]; ok {
			post.dnsLegs++
		}
		for _, name := range []string{"h3", "ipv6"} {
			if nested, ok := leg[name].(map[string]any); ok {
				count(nested)
			}
		}
	}
	count(body.UrlProbeEvidence)
	self.posts = append(self.posts, post)
	status, message := self.answer(post)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(message))}, nil
}

func (self *dnsEvidenceServer) client() *Client {
	return &Client{ServerUrl: "https://operator.example", OperatorSecret: "synthetic", Http: &http.Client{Transport: self}}
}

// The posts' legs that carry a DNS phase, in order.
func (self *dnsEvidenceServer) dnsLegs() []int {
	legs := []int{}
	for _, post := range self.posts {
		legs = append(legs, post.dnsLegs)
	}
	return legs
}

// A run whose four legs carry a DNS phase each, or none do.
func dnsEvidenceResult(recorded bool) *egresshealth.Result {
	var dns *egresshealth.UrlProbeDnsEvidence
	if recorded {
		dns = &egresshealth.UrlProbeDnsEvidence{Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: "192.0.2.53", Waves: 1, Tried: 5}
	}
	return &egresshealth.Result{
		Total: 1, OkCount: 1,
		UrlProbeEvidence: &egresshealth.UrlProbeEvidence{
			Dns:  dns,
			H3:   &egresshealth.UrlProbeH3Evidence{Dns: dns},
			Ipv6: &egresshealth.UrlProbeIpv6Evidence{Dns: dns, H3: &egresshealth.UrlProbeH3Evidence{Dns: dns}},
		},
	}
}

// What a server that predates the evidence's DNS phases answers, the strict
// decoder's refusal of a field it does not know.
func dnsEvidenceOldServer(post dnsEvidencePost) (int, string) {
	if 0 < post.dnsLegs {
		return http.StatusBadRequest, "Bad request\n"
	}
	return http.StatusOK, "{}"
}

// A prober deployed ahead of its server loses no run: the server refuses the
// DNS phases it does not know, the same run is sent again without them, and
// the client sends no more of them. The run itself keeps them.
func TestSubmitEgressHealthDropsDnsPhasesForAServerThatPredatesThem(t *testing.T) {
	server := &dnsEvidenceServer{t: t, answer: dnsEvidenceOldServer}
	client := server.client()
	for range 3 {
		result := dnsEvidenceResult(true)
		if err := client.SubmitEgressHealth(t.Context(), "synthetic-provider", result); err != nil {
			t.Fatalf("a run was lost: %v", err)
		}
		if !result.UrlProbeEvidence.HasDns() || result.UrlProbeEvidence.Ipv6.H3.Dns == nil {
			t.Fatal("the run lost its DNS phases to the server's refusal")
		}
	}
	if legs := server.dnsLegs(); !slices.Equal(legs, []int{4, 0, 0, 0}) {
		t.Fatalf("posts carried %v DNS phases, want one refused post and none after", legs)
	}
	if server.posts[0].runId == "" || server.posts[0].runId != server.posts[1].runId || server.posts[1].runId == server.posts[2].runId {
		t.Fatalf("a run was not sent again as itself: %+v", server.posts)
	}
	// another client asks for itself
	if err := server.client().SubmitEgressHealth(t.Context(), "synthetic-provider", dnsEvidenceResult(true)); err != nil {
		t.Fatal(err)
	}
	if legs := server.dnsLegs(); !slices.Equal(legs[4:], []int{4, 0}) {
		t.Fatalf("a client took another's answer for its own: %v", legs)
	}
}

// A server that knows the DNS phases is sent them, once.
func TestSubmitEgressHealthSendsDnsPhases(t *testing.T) {
	server := &dnsEvidenceServer{t: t, answer: func(dnsEvidencePost) (int, string) { return http.StatusOK, "{}" }}
	client := server.client()
	for range 2 {
		if err := client.SubmitEgressHealth(t.Context(), "synthetic-provider", dnsEvidenceResult(true)); err != nil {
			t.Fatal(err)
		}
	}
	if legs := server.dnsLegs(); !slices.Equal(legs, []int{4, 4}) {
		t.Fatalf("posts carried %v DNS phases", legs)
	}
}

// Nothing else is sent twice: not a refusal of the run itself, not a failure
// to store it, which is also answered 400, and not a body without DNS phases.
func TestSubmitEgressHealthSendsOnlyAnUndecodedBodyAgain(t *testing.T) {
	for _, c := range []struct {
		status   int
		message  string
		recorded bool
		want     error
	}{
		{status: http.StatusBadRequest, message: "Provider ingest failed.", recorded: true, want: ErrRejected},
		{status: http.StatusBadRequest, message: "Missing client id.", recorded: true, want: ErrRejected},
		{status: http.StatusBadRequest, message: "Bad request: malformed", recorded: true, want: ErrRejected},
		{status: http.StatusBadRequest, message: "Bad request", want: ErrRejected},
		{status: http.StatusRequestEntityTooLarge, message: "Request too large", recorded: true, want: ErrRejected},
		{status: http.StatusInternalServerError, message: "Bad request", recorded: true, want: ErrRejected},
		{status: http.StatusTooManyRequests, message: "Bad request", recorded: true, want: ErrRejected},
		{status: http.StatusUnauthorized, message: "Unauthorized", recorded: true, want: ErrUnauthorized},
		{status: http.StatusNotFound, message: "Bad request", recorded: true, want: egresshealth.ErrUnsupported},
	} {
		server := &dnsEvidenceServer{t: t, answer: func(dnsEvidencePost) (int, string) { return c.status, c.message }}
		client := server.client()
		if err := client.SubmitEgressHealth(t.Context(), "synthetic-provider", dnsEvidenceResult(c.recorded)); !errors.Is(err, c.want) {
			t.Errorf("%d %q: %v, want %v", c.status, c.message, err, c.want)
		}
		if len(server.posts) != 1 || client.dnsEvidenceRefused.Load() {
			t.Errorf("%d %q: %d posts, DNS phases dropped=%t", c.status, c.message, len(server.posts), client.dnsEvidenceRefused.Load())
		}
	}
}

// A run the server refuses with and without its DNS phases is refused, and
// says nothing about them: the next run is sent with its own.
func TestSubmitEgressHealthKeepsDnsPhasesAfterAnUnrelatedRefusal(t *testing.T) {
	server := &dnsEvidenceServer{t: t, answer: func(dnsEvidencePost) (int, string) { return http.StatusBadRequest, "Bad request\n" }}
	client := server.client()
	for range 2 {
		if err := client.SubmitEgressHealth(context.Background(), "synthetic-provider", dnsEvidenceResult(true)); !errors.Is(err, ErrRejected) {
			t.Fatalf("refused run: %v", err)
		}
	}
	if legs := server.dnsLegs(); !slices.Equal(legs, []int{4, 0, 4, 0}) {
		t.Fatalf("posts carried %v DNS phases", legs)
	}
}
