package controller

// The daily pass over the unsubscribes that Brevo keeps.
//
// The product updates setting follows the unsubscribes the mail service holds:
// an address blocked for the sender's single emails (GET /smtp/blockedContacts)
// or for the newsletters (a list contact's emailBlacklisted). A pass reads both
// and turns product updates off for the networks of those addresses. It never
// turns them on, and leaves alone a network that turned them on after the
// unsubscribe. Where nothing says which came first, the unsubscribe counts.
//
// Brevo's webhook (BrevoWebhook) does the same when somebody unsubscribes, so
// a pass normally finds no recent unsubscribe to apply. Those it does find are
// counted (brevoUnsubscribeSyncRecentTotal) and show whether the webhook works.
//
// A pass reads everything before it changes anything. A call Brevo refuses, a
// call that times out or a list that ends early ends the pass with an error
// and nothing changed, and the task runs it again. A pass that would turn off
// more networks than its limit changes nothing either.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The operations the reads' errors name.
const (
	brevoOperationListBlocked  brevoProductUpdatesOperation = "list-blocked"
	brevoOperationListContacts brevoProductUpdatesOperation = "list-contacts"
	brevoOperationGetContact   brevoProductUpdatesOperation = "get-contact"
)

type BrevoUnsubscribeSyncSettings struct {
	// a pass starts each day at this time of day (UTC), before the
	// re-engagement scan, and the first one this long after a worker's start
	StartHour  time.Duration
	StartDelay time.Duration
	// the longest a pass runs. A pass that reaches it starts over from its
	// first call, so it leaves room, at CallsPerSecond, for a call for each
	// contact the lists keep.
	MaxTime time.Duration
	// contacts read a call; Brevo allows 100 blocked contacts and 500 of a
	// list
	BlockedPageSize int
	ListPageSize    int
	// the most Brevo calls a second. The account's limit of 10 is shared with
	// every other call. Non-positive does not pace (tests).
	CallsPerSecond float64
	// how often a call that Brevo's rate limit refused is made again, after
	// the wait Brevo asks for
	RateLimitRetries int
	// a pass that would turn off more networks than this turns off none
	MaxTurnedOff int
	// an unsubscribe newer than this is recent (Recent)
	RecentAge time.Duration
}

func DefaultBrevoUnsubscribeSyncSettings() *BrevoUnsubscribeSyncSettings {
	return &BrevoUnsubscribeSyncSettings{
		StartHour:        90 * time.Minute,
		StartDelay:       30 * time.Minute,
		MaxTime:          6 * time.Hour,
		BlockedPageSize:  100,
		ListPageSize:     500,
		CallsPerSecond:   2,
		RateLimitRetries: 5,
		MaxTurnedOff:     300,
		RecentAge:        48 * time.Hour,
	}
}

// The first start after now.
func (self *BrevoUnsubscribeSyncSettings) nextStart(now time.Time) time.Time {
	at := now.UTC().Truncate(24 * time.Hour).Add(self.StartHour)
	if !at.After(now) {
		at = at.Add(24 * time.Hour)
	}
	return at
}

// BrevoUnsubscribeSyncResult counts what a pass read and found. It names no
// address and no network.
type BrevoUnsubscribeSyncResult struct {
	// the contacts Brevo keeps from single emails and from newsletters
	Blocked     int `json:"blocked"`
	Blacklisted int `json:"blacklisted"`
	// the networks of those addresses with product updates on, each once, by
	// what the unsubscribe means for it
	// (model.ProductUpdatesUnsubscribeVerdict)
	Applies       int `json:"applies"`
	TurnedOnAgain int `json:"turned_on_again"`
	NewerNetwork  int `json:"newer_network"`
	Unclear       int `json:"unclear"`
	// the contacts kept from newsletters whose address has a network with
	// product updates on, and for which Brevo names no unsubscribe: a bounce,
	// a complaint, or one older than its statistics
	Unexplained int `json:"unexplained"`
	// those of Applies and Unclear whose unsubscribe is recent: the webhook
	// normally turns them off first
	Recent int `json:"recent"`
	// the networks the pass turned off
	TurnedOff int `json:"turned_off"`
	// the pass would have turned off more than its limit, and turned off none
	Held bool `json:"held"`
}

var brevoUnsubscribeSyncCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "brevo",
	Name:      "unsubscribe_sync_count",
	Help:      "What the last whole pass over the unsubscribes Brevo keeps counted: the contacts kept from single emails (blocked) and from newsletters (blacklisted), and the networks of those addresses with product updates on, by how the setting compares with the unsubscribe (applies, turned_on_again, newer_network, unclear, or unexplained when Brevo names no unsubscribe); those of applies and unclear whose unsubscribe is at most two days old (recent); and the networks the pass turned off (turned_off).",
}, []string{"count"})

// The counts are read of the process with the newest time: each process keeps
// those of the last pass it ran.
var brevoUnsubscribeSyncTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "brevo",
	Name:      "unsubscribe_sync_timestamp_seconds",
	Help:      "When this process last ended a whole pass over the unsubscribes Brevo keeps, in seconds since the epoch.",
})

const (
	brevoUnsubscribeSyncWritten = "written"
	brevoUnsubscribeSyncHeld    = "held"
)

var brevoUnsubscribeSyncPassesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "brevo",
	Name:      "unsubscribe_sync_passes_total",
	Help:      "Whole passes over the unsubscribes Brevo keeps by result: written (every network an unsubscribe turns off was turned off) or held (they were more than a pass may turn off, and none was).",
}, []string{"result"})

var brevoUnsubscribeSyncRecentTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "brevo",
	Name:      "unsubscribe_sync_recent_total",
	Help:      "The networks whole passes found with product updates on that an unsubscribe at most two days old turns off. Brevo's webhook normally does that first, so an increase says that it does not work.",
})

func init() {
	prometheus.MustRegister(brevoUnsubscribeSyncCount, brevoUnsubscribeSyncTimestamp, brevoUnsubscribeSyncPassesTotal, brevoUnsubscribeSyncRecentTotal)
	// each result exists from the start, so its first pass is an increase
	for _, result := range []string{brevoUnsubscribeSyncWritten, brevoUnsubscribeSyncHeld} {
		brevoUnsubscribeSyncPassesTotal.WithLabelValues(result)
	}
}

func (self *BrevoUnsubscribeSyncResult) observe(now time.Time) {
	for count, n := range map[string]int{
		"blocked":         self.Blocked,
		"blacklisted":     self.Blacklisted,
		"applies":         self.Applies,
		"turned_on_again": self.TurnedOnAgain,
		"newer_network":   self.NewerNetwork,
		"unclear":         self.Unclear,
		"unexplained":     self.Unexplained,
		"recent":          self.Recent,
		"turned_off":      self.TurnedOff,
	} {
		brevoUnsubscribeSyncCount.WithLabelValues(count).Set(float64(n))
	}
	brevoUnsubscribeSyncTimestamp.Set(float64(now.Unix()))
	passResult := brevoUnsubscribeSyncWritten
	if self.Held {
		passResult = brevoUnsubscribeSyncHeld
	}
	brevoUnsubscribeSyncPassesTotal.WithLabelValues(passResult).Inc()
	brevoUnsubscribeSyncRecentTotal.Add(float64(self.Recent))
}

// ----- the task -----

type BrevoUnsubscribeSyncArgs struct {
}

// ScheduleBrevoUnsubscribeSync schedules the fleet's one pass at `at`, or
// earlier when it is queued for an earlier time.
func ScheduleBrevoUnsubscribeSync(clientSession *session.ClientSession, tx server.PgTx, at time.Time) {
	task.ScheduleTaskInTx(
		tx,
		BrevoUnsubscribeSync,
		&BrevoUnsubscribeSyncArgs{},
		clientSession,
		task.RunOnce("brevo_unsubscribe_sync"),
		task.RunAt(at),
		task.MaxTime(DefaultBrevoUnsubscribeSyncSettings().MaxTime),
	)
}

// ScheduleBrevoUnsubscribeSyncAtStart schedules the pass a worker's start asks
// for.
func ScheduleBrevoUnsubscribeSyncAtStart(clientSession *session.ClientSession, tx server.PgTx) {
	ScheduleBrevoUnsubscribeSync(clientSession, tx, server.NowUtc().Add(DefaultBrevoUnsubscribeSyncSettings().StartDelay))
}

func BrevoUnsubscribeSync(args *BrevoUnsubscribeSyncArgs, clientSession *session.ClientSession) (*BrevoUnsubscribeSyncResult, error) {
	return syncBrevoUnsubscribes(clientSession.Ctx, DefaultBrevoUnsubscribeSyncSettings())
}

func BrevoUnsubscribeSyncPost(
	args *BrevoUnsubscribeSyncArgs,
	result *BrevoUnsubscribeSyncResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleBrevoUnsubscribeSync(clientSession, tx, DefaultBrevoUnsubscribeSyncSettings().nextStart(server.NowUtc()))
	return nil
}

// syncBrevoUnsubscribes is one pass.
func syncBrevoUnsubscribes(ctx context.Context, settings *BrevoUnsubscribeSyncSettings) (*BrevoUnsubscribeSyncResult, error) {
	result := &BrevoUnsubscribeSyncResult{}
	reader := &brevoUnsubscribeReader{
		settings: settings,
		limiter:  newProductUpdatesCallLimiter(settings.CallsPerSecond),
		result:   result,
	}
	unsubscribes, err := reader.read(ctx)
	if err != nil {
		return nil, err
	}
	recentStart := server.NowUtc().Add(-settings.RecentAge)
	turnOff := []*unsubscribedNetwork{}
	for _, network := range unsubscribedNetworks(ctx, unsubscribes) {
		verdict := network.Unsubscribe(network.at)
		switch verdict {
		case model.ProductUpdatesUnsubscribeApplies:
			result.Applies += 1
		case model.ProductUpdatesUnsubscribeTurnedOnAgain:
			result.TurnedOnAgain += 1
		case model.ProductUpdatesUnsubscribeNewerNetwork:
			result.NewerNetwork += 1
		default:
			result.Unclear += 1
		}
		if verdict.TurnsOff() {
			turnOff = append(turnOff, network)
			if recentStart.Before(network.at) {
				result.Recent += 1
			}
		}
	}
	if settings.MaxTurnedOff < len(turnOff) {
		result.Held = true
		glog.Errorf("[product_updates]a pass over the unsubscribes Brevo keeps would turn off %d networks, more than the %d it may: none was\n", len(turnOff), settings.MaxTurnedOff)
	} else {
		for _, network := range turnOff {
			if turnOffUnsubscribedNetwork(ctx, network) {
				result.TurnedOff += 1
			}
		}
	}
	result.observe(server.NowUtc())
	glog.Infof("[product_updates]unsubscribes kept by Brevo: %+v\n", *result)
	return result, nil
}

// A network with product updates on, and the newest unsubscribe of an address
// of its.
type unsubscribedNetwork struct {
	*model.ProductUpdatesOnNetwork
	at time.Time
}

// unsubscribedNetworks is the networks with product updates on whose address
// unsubscribed, each once: its sign-in and its address on file can both have.
func unsubscribedNetworks(ctx context.Context, unsubscribes []*brevoUnsubscribe) (networks []*unsubscribedNetwork) {
	byId := map[server.Id]*unsubscribedNetwork{}
	for _, unsubscribe := range unsubscribes {
		for _, on := range model.ListProductUpdatesOnNetworksForEmail(ctx, unsubscribe.email) {
			if known := byId[on.NetworkId]; known == nil {
				network := &unsubscribedNetwork{ProductUpdatesOnNetwork: on, at: unsubscribe.at}
				byId[on.NetworkId] = network
				networks = append(networks, network)
			} else if known.at.Before(unsubscribe.at) {
				known.at = unsubscribe.at
			}
		}
	}
	return
}

// turnOffUnsubscribedNetwork turns the network's product updates off, with the
// record of what they were and the sync that takes its addresses off Brevo's
// lists, in one transaction. It returns false when they changed since the pass
// read them.
func turnOffUnsubscribedNetwork(ctx context.Context, network *unsubscribedNetwork) (changed bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		changed = model.UnsubscribeProductUpdatesOnNetworkInTx(tx, ctx, network.ProductUpdatesOnNetwork, network.at)
		if changed {
			scheduleSyncProductUpdatesForNetworkInTx(tx, ctx, network.NetworkId)
		}
	})
	return
}

// ----- reading Brevo -----

type brevoBlockedContact struct {
	Email     string `json:"email"`
	BlockedAt string `json:"blockedAt"`
	Reason    struct {
		Code string `json:"code"`
	} `json:"reason"`
}

// Whether the contact was blocked by its own unsubscribe, and not by a bounce,
// a complaint or an operator.
func (self *brevoBlockedContact) unsubscribed() bool {
	switch self.Reason.Code {
	case "unsubscribedViaEmail", "unsubscribedViaMA", "unsubscribedViaApi":
		return true
	default:
		return false
	}
}

type brevoListContact struct {
	Email            string `json:"email"`
	EmailBlacklisted bool   `json:"emailBlacklisted"`
}

// One page of a list, and how many contacts the whole list has.
type brevoContactPage[C any] struct {
	Contacts []C `json:"contacts"`
	Count    int `json:"count"`
}

type brevoUnsubscription struct {
	EventTime string `json:"eventTime"`
}

type brevoContactStatistics struct {
	Statistics struct {
		Unsubscriptions struct {
			User  []*brevoUnsubscription `json:"userUnsubscription"`
			Admin []*brevoUnsubscription `json:"adminUnsubscription"`
		} `json:"unsubscriptions"`
	} `json:"statistics"`
}

// One unsubscribe Brevo keeps.
type brevoUnsubscribe struct {
	email string
	at    time.Time
}

// brevoUnsubscribeReader reads the unsubscribes of one pass.
type brevoUnsubscribeReader struct {
	settings *BrevoUnsubscribeSyncSettings
	limiter  *productUpdatesCallLimiter
	result   *BrevoUnsubscribeSyncResult
}

// read is the newest unsubscribe of each address Brevo keeps, from single
// emails and from newsletters.
func (self *brevoUnsubscribeReader) read(ctx context.Context) (unsubscribes []*brevoUnsubscribe, returnErr error) {
	byAddress := map[string]*brevoUnsubscribe{}
	add := func(email string, at time.Time) {
		key := strings.ToLower(email)
		if known := byAddress[key]; known == nil {
			unsubscribe := &brevoUnsubscribe{email: email, at: at}
			byAddress[key] = unsubscribe
			unsubscribes = append(unsubscribes, unsubscribe)
		} else if known.at.Before(at) {
			known.at = at
		}
	}

	err := brevoReadPages(ctx, self, brevoOperationListBlocked, "smtp/blockedContacts", self.settings.BlockedPageSize, func(contact *brevoBlockedContact) error {
		self.result.Blocked += 1
		if !contact.unsubscribed() {
			return nil
		}
		at, err := parseBrevoTime(contact.BlockedAt)
		if err != nil {
			return err
		}
		add(contact.Email, at)
		return nil
	})
	if err != nil {
		return nil, err
	}

	read := map[string]bool{}
	for _, listId := range []int{newNetworksListId(), productUpdatesListId()} {
		err := brevoReadPages(ctx, self, brevoOperationListContacts, fmt.Sprintf("contacts/lists/%d/contacts", listId), self.settings.ListPageSize, func(contact *brevoListContact) error {
			key := strings.ToLower(contact.Email)
			if !contact.EmailBlacklisted || read[key] {
				return nil
			}
			read[key] = true
			self.result.Blacklisted += 1
			// Brevo is asked for the time only where it decides something
			if len(model.ListProductUpdatesOnNetworksForEmail(ctx, contact.Email)) == 0 {
				return nil
			}
			at, ok, err := self.readUnsubscription(ctx, contact.Email)
			if err != nil {
				return err
			}
			if ok {
				add(contact.Email, at)
			} else {
				self.result.Unexplained += 1
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return unsubscribes, nil
}

// readUnsubscription is the contact's newest unsubscribe from the newsletters,
// its own or one an operator entered for it. ok is false when Brevo names
// none.
func (self *brevoUnsubscribeReader) readUnsubscription(ctx context.Context, email string) (at time.Time, ok bool, returnErr error) {
	contact, err := brevoRead[brevoContactStatistics](ctx, self, brevoOperationGetContact, "contacts/"+brevoPathSegment(email), url.Values{"identifierType": {"email_id"}})
	if err != nil {
		return time.Time{}, false, err
	}
	unsubscriptions := contact.Statistics.Unsubscriptions
	for _, events := range [][]*brevoUnsubscription{unsubscriptions.User, unsubscriptions.Admin} {
		for _, event := range events {
			eventTime, err := parseBrevoTime(event.EventTime)
			if err != nil {
				return time.Time{}, false, err
			}
			if !ok || at.Before(eventTime) {
				at, ok = eventTime, true
			}
		}
	}
	return at, ok, nil
}

// parseBrevoTime parses a time Brevo sent. Its error quotes that value alone.
func parseBrevoTime(value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("a contact's time does not parse: %w", err)
	}
	return t.UTC(), nil
}

// brevoReadPages reads a list page by page, oldest contact first, so a contact
// added meanwhile moves no page. The list ends at the count Brevo gives with a
// page, and no page is asked for past it. A page that ends before that count is
// an error, never the list's end, and so is a later page with no count.
func brevoReadPages[C any](ctx context.Context, reader *brevoUnsubscribeReader, operation brevoProductUpdatesOperation, path string, pageSize int, each func(contact *C) error) error {
	pageSize = max(1, pageSize)
	for offset := 0; ; offset += pageSize {
		page, err := brevoRead[brevoContactPage[*C]](ctx, reader, operation, path, url.Values{
			"limit":  {strconv.Itoa(pageSize)},
			"offset": {strconv.Itoa(offset)},
			"sort":   {"asc"},
		})
		if err != nil {
			return err
		}
		for _, contact := range page.Contacts {
			if err := each(contact); err != nil {
				return err
			}
		}
		read := offset + len(page.Contacts)
		if 0 < page.Count && page.Count <= read {
			return nil
		}
		if len(page.Contacts) < pageSize {
			if 0 < offset || read < page.Count {
				return brevoProductUpdatesError(operation, nil, "", brevoFailureProtocol)
			}
			return nil
		}
	}
}

// brevoRead makes one GET of a pass, paced by its limiter, and makes it again
// after the wait Brevo's rate limit asks for.
func brevoRead[R any](ctx context.Context, reader *brevoUnsubscribeReader, operation brevoProductUpdatesOperation, path string, query url.Values) (r R, returnErr error) {
	clock := productUpdatesWallClock{}
	for retry := 0; ; retry += 1 {
		if ok, err := reader.limiter.acquire(ctx, clock, clock.Now().Add(reader.settings.MaxTime)); err != nil {
			return r, err
		} else if !ok {
			return r, context.DeadlineExceeded
		}
		r, err := brevoReadOnce[R](ctx, operation, path, query)
		var limited *brevoRateLimitError
		if !errors.As(err, &limited) || reader.settings.RateLimitRetries <= retry {
			return r, err
		}
		wait := brevoRateLimitWait(limited, clock.Now(), DefaultProductUpdatesInitialSyncSettings())
		if err := clock.Sleep(ctx, wait); err != nil {
			return r, err
		}
	}
}

func brevoReadOnce[R any](ctx context.Context, operation brevoProductUpdatesOperation, path string, query url.Values) (r R, returnErr error) {
	limited := brevoRateLimitHeaders{}
	status, r, err := server.HttpGetWithStatus[R](ctx, brevoApiUrl(path+"?"+query.Encode()), brevoHeader, brevoResponse[R](&limited))
	switch {
	case err != nil:
		return r, brevoProductUpdatesRequestError(operation, status, err)
	case status == nil:
		return r, brevoProductUpdatesError(operation, nil, "", brevoFailureProtocol)
	case status.Code == http.StatusTooManyRequests:
		return r, &brevoRateLimitError{operation: operation, headers: limited}
	case status.Code < 200 || 300 <= status.Code:
		return r, brevoProductUpdatesError(operation, status, "", brevoFailureProviderRejection)
	}
	return r, nil
}
