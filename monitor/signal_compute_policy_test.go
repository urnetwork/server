package monitor

// SIGNALS.md §33.3 (CSRV-M12-06): the policy's and the tickets' pages at their lines and not before, read from due.json
// and from the published tickets, each verified as a device verifies it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// The policy 13 days from its not_after pages and 15 days does not; the owner's last ticket 9 days from its horizon
// pages and 11 days does not, nor 9 days while the build machine signs; a published ticket 35 hours from its end pages
// and 37 hours does not; and a held policy pages.
func TestComputePolicyAndTicketPagesAtTheirHorizons(t *testing.T) {
	hour, day := 60*60.0, 24*60*60.0
	for name, c := range map[string]struct {
		policy, ticket, published, held, nightly float64
		pages                                    []string
	}{
		"nothing is near":               {policy: 15 * day, ticket: 11 * day, published: 37 * hour},
		"the policy":                    {policy: 13 * day, ticket: 11 * day, published: 37 * hour, pages: []string{"compute-policy-expiring"}},
		"the owner's tickets":           {policy: 15 * day, ticket: 9 * day, published: 37 * hour, pages: []string{"compute-ticket-horizon"}},
		"the build machine's go on":     {policy: 15 * day, ticket: 9 * day, published: 37 * hour, nightly: 1},
		"a day not published":           {policy: 15 * day, ticket: 11 * day, published: 35 * hour, pages: []string{"compute-ticket-unpublished"}},
		"the build machine's are late":  {policy: 15 * day, ticket: 0, published: 35 * hour, nightly: 1, pages: []string{"compute-ticket-unpublished"}},
		"a newer policy is not shown":   {policy: 15 * day, ticket: 11 * day, published: 37 * hour, held: 1, pages: []string{"compute-policy-held"}},
		"no ticket is left of any kind": {policy: 15 * day, pages: []string{"compute-ticket-horizon", "compute-ticket-unpublished"}},
	} {
		samples := []*sidecarStorageSample{
			computeTestLive(),
			computeTestSample("compute-policy-expiring", "left", c.policy, nil),
			computeTestSample("compute-ticket-horizon", "left", c.ticket, nil),
			computeTestSample("compute-ticket-unpublished", "left", c.published, nil),
			computeTestSample("compute-policy-held", "held", c.held, nil),
		}
		if c.nightly != 0 {
			samples = append(samples, computeTestSample("compute-ticket-horizon", "nightly", c.nightly, nil))
		}
		findings := computeFamilyJudge(computePolicyFamily(), computeTestSettings("policy"), samples)
		for _, class := range []string{"compute-policy-expiring", "compute-ticket-horizon", "compute-ticket-unpublished", "compute-policy-held"} {
			finding, wanted := computeTestFindings(findings, class)["compute"], false
			for _, page := range c.pages {
				wanted = wanted || page == class
			}
			if finding.healthy == wanted || finding.unobservable {
				t.Errorf("%s: %s, page wanted %t: %+v", name, class, wanted, finding)
			}
		}
	}
}

// The serving path a test fills, with test keys of both signers.
type computePolicyTestServing struct {
	server  *httptest.Server
	files   map[string][]byte
	status  map[string]int
	owner   *sidecar.ComputePolicySigningKeys
	builder *sidecar.ComputePolicySigningKeys
	verify  func(file []byte, now time.Time) (*sidecar.ComputePolicyTicket, error)
}

// A clock that stands at now.
type computePolicyTestClock struct {
	sidecar.RealClock
	now time.Time
}

func (self computePolicyTestClock) Now() time.Time { return self.now }

func newComputePolicyTestServing(t *testing.T, now time.Time) *computePolicyTestServing {
	t.Helper()
	keys := func(label string) *sidecar.ComputePolicySigningKeys {
		made, err := sidecar.NewComputePolicySigningKeys(sha256.Sum256([]byte("urnetwork-server monitor compute policy test key " + label)))
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	serving := &computePolicyTestServing{files: map[string][]byte{}, status: map[string]int{}, owner: keys("owner"), builder: keys("builder")}
	serving.builder.MlDsa87Context = sidecar.ComputePolicyBuilderContext
	owner, builder := serving.owner.Public(), serving.builder.Public()
	check := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{ReleaseKeys: &owner, BuilderKeys: &builder, Clock: computePolicyTestClock{now: now}})
	serving.verify = func(file []byte, _ time.Time) (*sidecar.ComputePolicyTicket, error) { return check.VerifyTicket(file) }
	serving.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if status := serving.status[name]; status != 0 {
			w.WriteHeader(status)
			return
		}
		if file, ok := serving.files[name]; ok {
			w.Write(file)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(serving.server.Close)
	return serving
}

// Publishes the ticket keys sign at signedAt for 72 hours, the build machine's form, on its day.
func (self *computePolicyTestServing) publish(t *testing.T, keys *sidecar.ComputePolicySigningKeys, signedAt time.Time) {
	t.Helper()
	random := bytes.NewReader(bytes.Repeat([]byte{7}, 64))
	batch, err := sidecar.NewComputeTicketBatchBuilder(&sidecar.ComputeTicketBatchBuilderArgs{Clock: computePolicyTestClock{now: signedAt}, Random: random}).Build(
		&sidecar.ComputeTicketBatchArgs{PolicyVersion: 4, Nightly: true})
	if err != nil {
		t.Fatal(err)
	}
	documents, err := batch.Documents()
	if err != nil {
		t.Fatal(err)
	}
	signatures, err := keys.Sign(random, sidecar.ComputePolicyNamespace, signedAt, documents...)
	if err != nil {
		t.Fatal(err)
	}
	files, err := batch.Files(signatures)
	if err != nil {
		t.Fatal(err)
	}
	self.files[sidecar.ComputePolicyTicketFileName(signedAt)] = files[0]
}

// The family's findings of one read at now, or its error.
func (self *computePolicyTestServing) read(now time.Time) ([]finding, error) {
	samples, err := readComputePolicy(context.Background(), self.server.Client(), self.server.URL, self.verify, now)
	if err != nil {
		return nil, err
	}
	return computeFamilyJudge(computePolicyFamily(), computeTestSettings("policy"), samples), nil
}

// The pages rest on the published tickets themselves: one the build machine signed is good until 36 hours before its
// end, whatever due.json says of tickets; no ticket, one by unknown keys and one that has ended all page; and with the
// owner's alone the horizon counts.
func TestComputePolicyPagesFromThePublishedTickets(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	good := []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z"}`)
	pages := func(t *testing.T, serving *computePolicyTestServing) string {
		t.Helper()
		findings, err := serving.read(now)
		if err != nil {
			t.Fatal(err)
		}
		classes := []string{}
		for _, class := range []string{"compute-policy-expiring", "compute-ticket-unpublished", "compute-ticket-horizon", "compute-policy-held"} {
			finding := computeTestFindings(findings, class)["compute"]
			switch {
			case finding.unobservable:
				classes = append(classes, class+"?")
			case !finding.healthy:
				classes = append(classes, class)
			}
		}
		return strings.Join(classes, " ")
	}
	for name, c := range map[string]struct {
		fill func(t *testing.T, serving *computePolicyTestServing)
		want string
	}{
		"the build machine's of last night": {want: "", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-10*time.Hour))
		}},
		"the build machine's of the night before last, 37 hours left": {want: "", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-35*time.Hour))
		}},
		"35 hours left": {want: "compute-ticket-unpublished", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-37*time.Hour))
		}},
		"no ticket at all": {want: "compute-ticket-unpublished compute-ticket-horizon", fill: func(t *testing.T, serving *computePolicyTestServing) {}},
		"one that has ended": {want: "compute-ticket-unpublished compute-ticket-horizon", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-72*time.Hour))
		}},
		"one by keys no build pins, and a due.json that says all is well": {want: "compute-ticket-unpublished", fill: func(t *testing.T, serving *computePolicyTestServing) {
			other, err := sidecar.NewComputePolicySigningKeys(sha256.Sum256([]byte("another")))
			if err != nil {
				t.Fatal(err)
			}
			serving.publish(t, other, now.Add(-time.Hour))
			serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2027-01-24T10:00:00Z"}`)
		}},
		"the owner's, 9 days before the last": {want: "compute-ticket-horizon", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.owner, now.Add(-10*time.Hour))
			serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2027-01-02T10:00:00Z"}`)
		}},
		"the owner's today and the build machine's yesterday": {want: "", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-30*time.Hour))
			serving.publish(t, serving.owner, now.Add(-4*time.Hour))
			serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2027-01-02T10:00:00Z"}`)
		}},
		"a build machine that holds back": {want: "compute-policy-held", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.publish(t, serving.builder, now.Add(-10*time.Hour))
			serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "held": "the storage shows version 4, and the repository has 5"}`)
		}},
		"a due.json that does not read never quiets a missing ticket": {want: "compute-policy-expiring? compute-ticket-unpublished compute-ticket-horizon? compute-policy-held?", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.files["due.json"] = []byte("<html>")
		}},
		"tickets that cannot be asked for": {want: "compute-ticket-unpublished?", fill: func(t *testing.T, serving *computePolicyTestServing) {
			serving.status[sidecar.ComputePolicyTicketFileName(now)] = http.StatusBadGateway
			serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2027-01-24T10:00:00Z"}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			serving := newComputePolicyTestServing(t, now)
			serving.files["due.json"] = good
			c.fill(t, serving)
			if got := pages(t, serving); got != c.want {
				t.Errorf("pages %q, want %q", got, c.want)
			}
		})
	}
}

// due.json's ends become the rules' values, and what is missing, broken or without a date is an error, never a
// healthy policy; with the tickets unreadable too the family is blind.
func TestComputePolicyReadsItsDueFile(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	serving := newComputePolicyTestServing(t, now)
	serving.files["due.json"] = []byte(`{"version": 4, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2026-12-30T10:00:00Z"}`)
	findings, err := serving.read(now)
	if err != nil {
		t.Fatal(err)
	}
	if policy := computeTestFindings(findings, "compute-policy-expiring")["compute"]; !policy.healthy {
		t.Errorf("a policy with 90 days left: %+v", policy)
	}
	if ticket := computeTestFindings(findings, "compute-ticket-horizon")["compute"]; ticket.healthy || ticket.observed != "seconds_left=518400" {
		t.Errorf("tickets with 6 days left: %+v", ticket)
	}
	readDue := func() (*computePolicyDue, error) {
		return readComputePolicyDue(context.Background(), serving.server.Client(), serving.server.URL)
	}
	for _, broken := range []string{"", "{}", `{"version": 4, "tickets_end": "2027-03-24T10:00:00Z"}`, `{"version": 0, "policy_ends": "2027-03-24T10:00:00Z", "tickets_end": "2027-01-07T10:00:00Z"}`, "<html>", strings.Repeat(" ", computePolicyDueMaxByteCount+1)} {
		serving.files["due.json"] = []byte(broken)
		if due, err := readDue(); err == nil {
			t.Errorf("%.80q read as %+v", broken, due)
		}
	}
	delete(serving.files, "due.json")
	if _, err := readDue(); err == nil {
		t.Error("an absent file read")
	}
	serving.status[sidecar.ComputePolicyTicketFileName(now)] = http.StatusBadGateway
	if findings, err := serving.read(now); err == nil {
		t.Errorf("neither source read, and the family judged %+v", findings)
	}
}
