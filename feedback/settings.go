package feedback

import (
	"time"
)

// The service's tunables (QD-702): every limit, size, count and time FEEDBACK-SYSTEM.md (FB) sections 9 to 11 and
// DESIGN-COMPUTE §28.14 give, as starting values tuned in pilots as FB's are.
type FeedbackSettings struct {
	// A message's text, SupportBody.text: 16 KiB (FB section 11, §28.14).
	TextMaxByteCount int
	// A message's whole body as posted, its JSON: the text and the fields around it.
	BodyMaxByteCount int64
	// An enumerated report's whole body, FB section 10.3's closed schema.
	ReportMaxByteCount int64
	// A support-log bundle: 4 MiB, one a message (FB section 9, §28.14).
	BundleMaxByteCount int64
	// A file a person or an agent attaches: 10 MiB (FB section 9).
	FileMaxByteCount int64
	// Files a message carries: 3 (FB section 9).
	FileMaxCount int
	// At most one bundle a network in this long: 5 minutes, the server's rule for log uploads today (FB section 9).
	BundleNetworkInterval time.Duration

	// The windows "an hour" and "a day" count over, each a sliding window ending now.
	HourWindow time.Duration
	DayWindow  time.Duration
	// A person's new items and follow-ups: 10 an hour and 50 a day (FB section 11).
	PersonHourMaxCount int
	PersonDayMaxCount  int
	// An agent's new items and follow-ups: 5 an hour and 20 a day per agent (§28.14).
	AgentHourMaxCount int
	AgentDayMaxCount  int
	// Every agent of a network together: 50 a day (§28.14).
	NetworkAgentDayMaxCount int
	// The auto tier's new fingerprints: 5 a day per agent and 20 per network; repeats coalesce and do not count (FB
	// section 11).
	AutoAgentDayMaxFingerprintCount   int
	AutoNetworkDayMaxFingerprintCount int
	// New items and follow-ups from one salted bucket of source addresses in a day: the one place the address is
	// read (FB section 10.4, support-3). A reading: FB gives a bucket limit for its anonymous web form alone, which v1
	// does not carry, so this bounds a signed-in sender's address only loosely.
	SourceBucketDayMaxCount int
	// What a refusal over the bucket's count asks the sender to wait.
	SourceRefusalRetryAfter time.Duration
	// How long the address's counter, and the salt it is keyed under, live: 24 hours (support-3).
	SourceBucketTtl time.Duration
	// The bucket an address counts in: its /24 or its /48.
	SourceIpv4PrefixBitCount int
	SourceIpv6PrefixBitCount int

	// Reads a token makes in a minute: 60 (FB section 11, §28.14), counted in fixed windows of ReadWindow.
	TokenReadMinuteMaxCount int
	ReadWindow              time.Duration
	// The one event stream a sidecar holds (FB section 11): how long its lease lasts once taken, which a stream that
	// ends releases sooner.
	StreamLeaseTtl time.Duration
	// The events one read of /v1/events sends before it ends, the client taking the rest from the cursor it reached.
	EventsPageMaxCount int
	// The items a client_ref lookup or a list answers.
	LookupMaxCount int

	// A client_ref finds its entry for this long, FB section 8's retry window: 7 days (support-1's ttl).
	ClientRefRetention time.Duration
	// Bodies, a person's and an agent's, and files: 180 days after the item is final (FB section 10.4, support-1).
	BodyRetentionAfterFinal time.Duration
	// Support-log bundles: 7 days (FB section 9, support-1).
	BundleRetention time.Duration
	// The rows one sweep pass changes before it commits and goes on.
	SweepBatchMaxCount int
	// How often the host runs a retention pass.
	SweepInterval time.Duration

	// Operator names are bounded by the triage columns in bytes. Zero refuses writes.
	TriageAuthorMaxLength int
	// Bound each page of event bodies. Zero returns no events.
	TriagePageMaxCount int
	// A status's fixed_in: a release, next, or server:<date> (FB section 6).
	FixedInMaxLength int
	// An agent's registered name and where it runs, as a message's sender names them (§28.10).
	AgentNameMaxLength  int
	AgentWhereMaxLength int

	// How long a push hint may take once an event is committed; it never holds the caller's answer.
	HintTimeout time.Duration
	// How long a request's store work may take.
	RequestTimeout time.Duration
	// How long a draft may take, the model's answer included.
	DraftTimeout time.Duration
	// QD-076. The retry delay for new requests during a restore.
	RestoreRetryAfter time.Duration
}

// The defaults.
func DefaultFeedbackSettings() *FeedbackSettings {
	return &FeedbackSettings{
		TextMaxByteCount:      16 * 1024,
		BodyMaxByteCount:      64 * 1024,
		ReportMaxByteCount:    4 * 1024,
		BundleMaxByteCount:    4 * 1024 * 1024,
		FileMaxByteCount:      10 * 1024 * 1024,
		FileMaxCount:          3,
		BundleNetworkInterval: 5 * time.Minute,

		HourWindow:                        time.Hour,
		DayWindow:                         24 * time.Hour,
		PersonHourMaxCount:                10,
		PersonDayMaxCount:                 50,
		AgentHourMaxCount:                 5,
		AgentDayMaxCount:                  20,
		NetworkAgentDayMaxCount:           50,
		AutoAgentDayMaxFingerprintCount:   5,
		AutoNetworkDayMaxFingerprintCount: 20,
		SourceBucketDayMaxCount:           500,
		SourceRefusalRetryAfter:           time.Hour,
		SourceBucketTtl:                   24 * time.Hour,
		SourceIpv4PrefixBitCount:          24,
		SourceIpv6PrefixBitCount:          48,

		TokenReadMinuteMaxCount: 60,
		ReadWindow:              time.Minute,
		StreamLeaseTtl:          2 * time.Minute,
		EventsPageMaxCount:      500,
		LookupMaxCount:          50,

		ClientRefRetention:      7 * 24 * time.Hour,
		BodyRetentionAfterFinal: 180 * 24 * time.Hour,
		BundleRetention:         7 * 24 * time.Hour,
		SweepBatchMaxCount:      500,
		SweepInterval:           time.Hour,

		TriageAuthorMaxLength: 128,
		TriagePageMaxCount:    50,
		FixedInMaxLength:      64,
		AgentNameMaxLength:    128,
		AgentWhereMaxLength:   128,

		HintTimeout:       5 * time.Second,
		RequestTimeout:    30 * time.Second,
		DraftTimeout:      DefaultSupportModelTimeout + 10*time.Second,
		RestoreRetryAfter: time.Minute,
	}
}
