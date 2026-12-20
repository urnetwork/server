// The notice of a client's removal (CLIENTCLOSE.md section 3). A process that
// removes clients writes each client's removed flag (client_close_model.go),
// and then publishes one notice for each client, its id, on a sharded channel.
// Every connect and proxy process subscribes every bucket channel, and closes
// what it holds of the client.
//
// Each connect process also subscribes a channel of its own
// (ClientRemovedProcessChannel), and a removal's notice goes there for every
// connect process its client is connected to, as the removal's transaction
// read them (ClientRemovedRoutes). A hosted proxy's retirement of its own
// window client goes there alone: no proxy holds a window client. Connect
// reads its own channel alone; the proxies read the bucket channels. This is
// the last of three builds (CPUOPT20 connect 6): the first had connect read
// its channel, the second had the senders publish there. Each build rolls out
// in its own nightly, so every listener reads a channel before any sender
// relies on it alone.
//
// A removal is then one message to each of those processes. The flag's
// keyspace events, which carried the removal before, were three (set and
// expire, and expired two hours later), of which only set was used (CPUOPT10,
// data tier item 1).
//
// The last of two builds. The build before it sends and reads both the notices
// and the flag's events, and may run beside this one in any order of rolls and
// rollbacks. A sender before the notices may not: it writes the flag alone, and
// this build's listeners do not read its event. They would close such a client
// only at their channel's next subscription, by the flag, and otherwise at what
// closes it without a notice (the transports' authorization recheck, the
// devices' idle timeout).
//
// What a process holds of a client closes once, however many reports of the
// removal reach it and in whatever order (ClientRemovedOutcome).
//
// A notice is best effort, as the event is: it is lost with its socket. So a
// process reads the flags of the clients it holds each time the subscription
// to their channel starts. Of the four steps the sender writes the flag (1)
// and then publishes (2), and the listener's subscription applies (3) and then
// the listener reads the flag (4). Where 3 comes before 2 the notice is
// delivered. Where it does not, 1 comes before 4 and the read finds the flag.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The clients' channels, by bucket. The count and the tags are part of the wire
// format.
const clientRemovedNoticeBucketCount = 16

// The hash tag of each bucket's channel. Its slot is the middle of the bucket's
// own sixteenth of the cluster's slots, so where nodes hold even, contiguous
// slots no node of a cluster of 16 or more serves two of the channels.
var clientRemovedNoticeTags = [clientRemovedNoticeBucketCount]string{
	"1768", "92cd", "1f0e", "9ce9", "17c2", "cde9", "29098", "acd",
	"265", "19c59", "29d8", "1d6c", "40ba2", "5f", "ceb", "7c18",
}

var clientRemovedNoticeChannels = func() (channels [clientRemovedNoticeBucketCount]string) {
	for bucket, tag := range clientRemovedNoticeTags {
		channels[bucket] = fmt.Sprintf("client-removed:v1:{%s}", tag)
	}
	return
}()

// An id ends in random bytes, so the clients spread evenly.
func clientRemovedNoticeBucket(clientId server.Id) int {
	return int(clientId[len(clientId)-1]) % clientRemovedNoticeBucketCount
}

func clientRemovedNoticeChannel(clientId server.Id) string {
	return clientRemovedNoticeChannels[clientRemovedNoticeBucket(clientId)]
}

// The bucket channel of the client's notices, which every proxy reads.
func ClientRemovedNoticeChannel(clientId server.Id) string {
	return clientRemovedNoticeChannel(clientId)
}

// The channel of one connect process: the host, service and block that its
// transports' connection rows name (network_client_connection), which are the
// process's own (server.Host, server.Service, server.Block). A sender
// publishes on it the removals of the clients connected to the process. The
// format is part of the wire format between senders and connect.
func ClientRemovedProcessChannel(host string, service string, block string) string {
	return fmt.Sprintf("client-removed:v2:{%s.%s.%s}", host, service, block)
}

// The host, service and block of this process as its transports' connection
// rows record them (ConnectNetworkClientWithOptions), whatever its exchange was
// built with: the identity a sender reads back from those rows.
func connectionProcessIdentity() (host string, service string, block string) {
	host, _ = server.Host()
	service, _ = server.Service()
	block, _ = server.Block()
	return
}

// The channel of this process's removal notices: the one a sender publishes on
// for the clients whose connection rows this process wrote.
func ClientRemovedProcessChannelOfThisProcess() string {
	host, service, block := connectionProcessIdentity()
	return ClientRemovedProcessChannel(host, service, block)
}

// The bucket of a reader that covers every client: its subscription's start
// has the flags of every client the process holds read.
const clientRemovedNoticeEveryBucket = -1

// One channel a process reads, and the clients whose flags a check after its
// subscription starts reads: those of a bucket, or all
// (clientRemovedNoticeEveryBucket).
type clientRemovedNoticeReader struct {
	channel string
	bucket  int
}

// One process's side of the removals, by event class. Sending: sent, send_failed
// and resent (a moved channel refused the notice, which reached no one, and it
// was sent again). Notices read: subscribed and resubscribed (a channel's
// subscription started), received, and one of used, duplicate and ignored for
// each received, as its ClientRemovedOutcome; invalid is not a notice. Checks
// after a subscription start: check_read and check_failed (flags) and
// check_used (a removal the check found and acted on).
var clientRemovedNoticeCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_removed_notices_total",
	Help: "Client removal notices by a fixed event class. Sent: sent, send_failed, resent (after a moved channel refused it). Read: subscribed, resubscribed, received, then used (it closed something here), duplicate (an earlier report closed it) or ignored (nothing of the client is here), and invalid. Checks after a subscription start: check_read and check_failed flags, check_used removals",
}, []string{"event"})

// The sum of the SPUBLISH replies: with received, how many of the sent notices
// a listener should have read.
var clientRemovedNoticeDeliveriesCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_client_removed_notice_deliveries_total",
	Help: "Listening sockets that Redis delivered this process's client removal notices to",
})

var (
	clientRemovedSentCounter         = clientRemovedNoticeCounter.WithLabelValues("sent")
	clientRemovedSendFailedCounter   = clientRemovedNoticeCounter.WithLabelValues("send_failed")
	clientRemovedResentCounter       = clientRemovedNoticeCounter.WithLabelValues("resent")
	clientRemovedSubscribedCounter   = clientRemovedNoticeCounter.WithLabelValues("subscribed")
	clientRemovedResubscribedCounter = clientRemovedNoticeCounter.WithLabelValues("resubscribed")
	clientRemovedReceivedCounter     = clientRemovedNoticeCounter.WithLabelValues("received")
	clientRemovedInvalidCounter      = clientRemovedNoticeCounter.WithLabelValues("invalid")
	clientRemovedCheckReadCounter    = clientRemovedNoticeCounter.WithLabelValues("check_read")
	clientRemovedCheckFailedCounter  = clientRemovedNoticeCounter.WithLabelValues("check_failed")
	clientRemovedCheckUsedCounter    = clientRemovedNoticeCounter.WithLabelValues("check_used")

	clientRemovedNoticeOutcomeCounters = [clientRemovedOutcomeCount]prometheus.Counter{
		ClientRemovedNotHeld:       clientRemovedNoticeCounter.WithLabelValues("ignored"),
		ClientRemovedClosed:        clientRemovedNoticeCounter.WithLabelValues("used"),
		ClientRemovedAlreadyClosed: clientRemovedNoticeCounter.WithLabelValues("duplicate"),
	}
)

func init() {
	prometheus.MustRegister(clientRemovedNoticeCounter, clientRemovedNoticeDeliveriesCounter)
}

// What a process found of a removed client when it was told of the removal.
type ClientRemovedOutcome int

const (
	// nothing of the client is here
	ClientRemovedNotHeld ClientRemovedOutcome = iota
	// this report closed something of the client
	ClientRemovedClosed
	// earlier reports of the removal closed all of the client that is here
	ClientRemovedAlreadyClosed

	clientRemovedOutcomeCount
)

// What told a process of a removal.
type ClientRemovedTrigger string

const (
	ClientRemovedTriggerNotice ClientRemovedTrigger = "notice"
	// the flag, read after a subscription started
	ClientRemovedTriggerCheck ClientRemovedTrigger = "check"
)

// How a removal's flags are written and its notices sent.
type ClientRemovedSendSettings struct {
	// How long a removed flag lasts: long enough for a process that
	// resubscribes to find the flag of a client it still holds.
	FlagTtl time.Duration
	// The longest one batch of notices may take, its resends included. Past it
	// the rest are dropped. The removal's request waits for it.
	NoticeTimeout time.Duration
	// The pause before a notice that a moved channel refused is sent again. The
	// refusal has the Redis client reload its slot map meanwhile.
	NoticeMovedTimeout time.Duration
}

func DefaultClientRemovedSendSettings() *ClientRemovedSendSettings {
	return &ClientRemovedSendSettings{
		FlagTtl:            2 * time.Hour,
		NoticeTimeout:      time.Second,
		NoticeMovedTimeout: 100 * time.Millisecond,
	}
}

// One notice: a removed client's id on one channel.
type clientRemovedNotice struct {
	channel  string
	clientId server.Id
}

// The clients' notices on their bucket channels.
func clientRemovedBucketNotices(clientIds []server.Id) []clientRemovedNotice {
	notices := make([]clientRemovedNotice, len(clientIds))
	for i, clientId := range clientIds {
		notices[i] = clientRemovedNotice{channel: clientRemovedNoticeChannel(clientId), clientId: clientId}
	}
	return notices
}

// Where the notices of one removal go: the channels of the connect processes
// each client was connected to when its removal's transaction read them
// (clientRemovedProcessChannelsInTx), and the bucket channels, which every
// proxy reads, unless the removal is a hosted proxy's retirement of its own
// window client (WithClientRemovedOwnRetirement).
type ClientRemovedRoutes struct {
	ProcessChannels map[server.Id][]string
	Buckets         bool
}

// The notices of the clients by the routes: each client's on its bucket
// channel first, then on each of its processes' channels.
func (self *ClientRemovedRoutes) notices(clientIds []server.Id) []clientRemovedNotice {
	notices := []clientRemovedNotice{}
	for _, clientId := range clientIds {
		if self.Buckets {
			notices = append(notices, clientRemovedNotice{channel: clientRemovedNoticeChannel(clientId), clientId: clientId})
		}
		for _, channel := range self.ProcessChannels[clientId] {
			notices = append(notices, clientRemovedNotice{channel: channel, clientId: clientId})
		}
	}
	return notices
}

// One notice's publication: how many sockets it reached, or why it was not
// sent.
type clientRemovedPublication struct {
	receiverCount int64
	err           error
}

var errClientRemovedNoticeNotSent = errors.New("the client removal notice was not sent")

// Sends one notice for each client on its bucket channel, whose flags were
// written before (sendClientRemovedNoticesOn).
func sendClientRemovedNotices(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings) {
	sendClientRemovedNoticesOn(ctx, clientRemovedBucketNotices(clientIds), settings)
}

// Sends the notices, whose clients' flags were written before. Best effort: it
// raises nothing, and takes at most NoticeTimeout (and what
// OptRedisKeepLateReplies adds) of time that is its own, so that a flag write
// that used up the caller's costs no notices.
func sendClientRemovedNoticesOn(ctx context.Context, notices []clientRemovedNotice, settings *ClientRemovedSendSettings) {
	if len(notices) == 0 {
		return
	}
	server.HandleError(func() {
		noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(ctx), settings.NoticeTimeout)
		defer noticeCancel()
		publishClientRemovedNotices(noticeCtx, notices, settings, spublishClientRemovedNotices)
	})
}

// Publishes each notice once, and again only where the channel's slot had
// moved: that refusal reached no one. Without the resend a slot move would
// lose the notices of every sender whose slot map is behind, after its
// listeners had already followed the slot and read the flags.
func publishClientRemovedNotices(
	ctx context.Context,
	notices []clientRemovedNotice,
	settings *ClientRemovedSendSettings,
	spublish func(ctx context.Context, notices []clientRemovedNotice) []clientRemovedPublication,
) {
	pendingNotices := notices
	for 0 < len(pendingNotices) {
		movedNotices := []clientRemovedNotice{}
		for i, publication := range spublish(ctx, pendingNotices) {
			if publication.err == nil {
				clientRemovedSentCounter.Inc()
				clientRemovedNoticeDeliveriesCounter.Add(float64(publication.receiverCount))
			} else if _, moved := redis.IsMovedError(publication.err); moved {
				movedNotices = append(movedNotices, pendingNotices[i])
			} else {
				clientRemovedSendFailedCounter.Inc()
			}
		}
		if len(movedNotices) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			clientRemovedSendFailedCounter.Add(float64(len(movedNotices)))
			return
		case <-time.After(settings.NoticeMovedTimeout):
		}
		clientRemovedResentCounter.Add(float64(len(movedNotices)))
		pendingNotices = movedNotices
	}
}

// One SPUBLISH for each notice, in one pipeline over the channels' nodes. The
// pool bounds a slow node to its one-second socket timeouts, and replays no
// command: a notice is delivered at most once.
func spublishClientRemovedNotices(ctx context.Context, notices []clientRemovedNotice) []clientRemovedPublication {
	commands := make([]*redis.IntCmd, len(notices))
	executed := false
	err := server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, notice := range notices {
				commands[i] = pipe.SPublish(ctx, notice.channel, notice.clientId.String())
			}
			return nil
		})
		executed = true
		return err
	}, server.OptRedisKeepLateReplies())
	if err == nil {
		err = errClientRemovedNoticeNotSent
	}
	publications := make([]clientRemovedPublication, len(notices))
	for i := range publications {
		if executed {
			// each command has its own result: a call that failed, or ended past
			// its deadline, may have sent some
			publications[i].receiverCount, publications[i].err = commands[i].Result()
		} else {
			publications[i].err = err
		}
	}
	return publications
}

// How a process reads the removal notices.
type ClientRemovedNoticeSettings struct {
	// each channel's detection and reconnect bounds
	Subscription server.RedisShardSubscriptionSettings
	// Whether the process reads every client's bucket channel. Proxies do, and
	// connect does until every sender publishes the removals of its clients on
	// its process channel.
	ReadBucketChannels bool
	// The process's own channel (ClientRemovedProcessChannel), or empty for
	// none: connect's.
	ProcessChannel string
	// The most removed flags one round trip of a check reads. A check reads its
	// batches one after another.
	CheckBatchSize int
	// Bounds each of a check's round trips.
	CheckTimeout time.Duration

	// Where the channels' sockets come from, and how a check reads the flags:
	// the clients whose flag is set, and how many of the flags could not be
	// read. Nil uses Redis; tests replace them.
	SubscriptionSource   *server.RedisShardSubscriptionSource
	ReadRemovedClientIds func(ctx context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int)
}

func DefaultClientRemovedNoticeSettings() *ClientRemovedNoticeSettings {
	return &ClientRemovedNoticeSettings{
		Subscription:       *server.DefaultRedisShardSubscriptionSettings(),
		ReadBucketChannels: true,
		CheckBatchSize:     256,
		CheckTimeout:       5 * time.Second,
	}
}

// A process's side of the removals. Its functions are called from several
// goroutines at once and must not block.
type ClientRemovedNoticeHandler struct {
	// closes what the process holds of a removed client, and reports what it
	// found
	Removed func(clientId server.Id, trigger ClientRemovedTrigger) ClientRemovedOutcome
	// the clients the process holds, whose flags a check reads
	HeldClientIds func() []server.Id
}

// A process's subscriptions to the removal notices: every client's bucket
// channels, its own process channel, or both. Each channel has one reader
// goroutine, which hands its notices to the handler, and one goroutine runs the
// checks. All of them end with the context. Safe for concurrent use.
type ClientRemovedNotices struct {
	ctx      context.Context
	settings *ClientRemovedNoticeSettings
	handler  *ClientRemovedNoticeHandler

	stateLock sync.Mutex
	// the buckets whose subscription started since a check last took them,
	// clientRemovedNoticeEveryBucket for the process channel's
	checkBuckets map[int]bool
	checkWake    chan struct{}

	// closed when the readers and the checks have ended
	done chan struct{}
}

// Starts the subscriptions. The settings and the handler must be complete.
func NewClientRemovedNotices(
	ctx context.Context,
	settings *ClientRemovedNoticeSettings,
	handler *ClientRemovedNoticeHandler,
) *ClientRemovedNotices {
	if settings.CheckBatchSize <= 0 || settings.CheckTimeout <= 0 || handler.Removed == nil || handler.HeldClientIds == nil ||
		(!settings.ReadBucketChannels && settings.ProcessChannel == "") {
		panic(errors.New("invalid client removed notice settings"))
	}
	notices := &ClientRemovedNotices{
		ctx:          ctx,
		settings:     settings,
		handler:      handler,
		checkBuckets: map[int]bool{},
		checkWake:    make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
	go server.HandleError(func() {
		defer close(notices.done)
		notices.run()
	})
	return notices
}

// Closed when the subscriptions have ended, after the context.
func (self *ClientRemovedNotices) Done() <-chan struct{} {
	return self.done
}

// The channels the settings read.
func (self *ClientRemovedNotices) readers() []clientRemovedNoticeReader {
	readers := []clientRemovedNoticeReader{}
	if self.settings.ReadBucketChannels {
		for bucket, channel := range clientRemovedNoticeChannels {
			readers = append(readers, clientRemovedNoticeReader{channel: channel, bucket: bucket})
		}
	}
	if self.settings.ProcessChannel != "" {
		readers = append(readers, clientRemovedNoticeReader{channel: self.settings.ProcessChannel, bucket: clientRemovedNoticeEveryBucket})
	}
	return readers
}

func (self *ClientRemovedNotices) run() {
	var readers sync.WaitGroup
	defer readers.Wait()
	for _, reader := range self.readers() {
		readers.Add(1)
		go server.HandleError(func() {
			defer readers.Done()
			self.runReader(reader)
		})
	}
	self.runChecks()
}

// Keeps the subscription of the reader's channel until the context ends. A
// raise would otherwise end it for the life of the process.
func (self *ClientRemovedNotices) runReader(reader clientRemovedNoticeReader) {
	for {
		server.HandleError(func() {
			server.RunRedisShardSubscription(
				self.ctx,
				reader.channel,
				&self.settings.Subscription,
				self.settings.SubscriptionSource,
				self.readerHandler(reader),
			)
		})
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.Subscription.MinReconnectTimeout):
		}
	}
}

func (self *ClientRemovedNotices) readerHandler(reader clientRemovedNoticeReader) *server.RedisShardSubscriptionHandler {
	return &server.RedisShardSubscriptionHandler{
		Subscribed: func(resubscribed bool) {
			if resubscribed {
				clientRemovedResubscribedCounter.Inc()
			} else {
				clientRemovedSubscribedCounter.Inc()
			}
			self.requestCheck(reader.bucket)
		},
		Message: func(message server.RedisMessage) bool {
			clientId, err := server.ParseId(message.Payload)
			if message.Channel != reader.channel || err != nil {
				clientRemovedInvalidCounter.Inc()
				return false
			}
			clientRemovedReceivedCounter.Inc()
			if outcome, ok := self.removed(clientId, ClientRemovedTriggerNotice); ok {
				clientRemovedNoticeOutcomeCounters[outcome].Inc()
			}
			return true
		},
	}
}

// Hands one removal to the handler. Its raise must not end the caller, which
// reads every other client's removals too.
func (self *ClientRemovedNotices) removed(clientId server.Id, trigger ClientRemovedTrigger) (outcome ClientRemovedOutcome, ok bool) {
	server.HandleError(func() {
		outcome = self.handler.Removed(clientId, trigger)
		ok = true
	})
	return
}

// Notices published while the bucket's channel, or the process channel
// (clientRemovedNoticeEveryBucket), had no subscription are gone.
func (self *ClientRemovedNotices) requestCheck(bucket int) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.checkBuckets[bucket] = true
	}()
	select {
	case self.checkWake <- struct{}{}:
	default:
	}
}

// A subscription that starts during a check asks for another.
func (self *ClientRemovedNotices) runChecks() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.checkWake:
		}
		server.HandleError(self.check)
	}
}

// Reads the removed flags of the clients the process holds in the buckets
// whose subscription started, or of all of them after the process channel's
// started, and hands the removed ones to the handler. A flag that cannot be
// read counts as not set: the next subscription reads it again, and what
// closes the client without a notice remains.
func (self *ClientRemovedNotices) check() {
	checkBuckets := func() map[int]bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		checkBuckets := self.checkBuckets
		self.checkBuckets = map[int]bool{}
		return checkBuckets
	}()
	checkClientIds := []server.Id{}
	for _, clientId := range self.handler.HeldClientIds() {
		if checkBuckets[clientRemovedNoticeEveryBucket] || checkBuckets[clientRemovedNoticeBucket(clientId)] {
			checkClientIds = append(checkClientIds, clientId)
		}
	}
	readRemovedClientIds := self.settings.ReadRemovedClientIds
	if readRemovedClientIds == nil {
		readRemovedClientIds = getRemovedClientIds
	}
	for clientIds := range slices.Chunk(checkClientIds, self.settings.CheckBatchSize) {
		if self.ctx.Err() != nil {
			return
		}
		readCtx, readCancel := context.WithTimeout(self.ctx, self.settings.CheckTimeout)
		removedClientIds, failedCount := readRemovedClientIds(readCtx, clientIds)
		readCancel()
		clientRemovedCheckReadCounter.Add(float64(len(clientIds) - failedCount))
		clientRemovedCheckFailedCounter.Add(float64(failedCount))
		for _, clientId := range removedClientIds {
			if outcome, ok := self.removed(clientId, ClientRemovedTriggerCheck); ok && outcome == ClientRemovedClosed {
				clientRemovedCheckUsedCounter.Inc()
			}
		}
	}
}

// The clients whose removed flag is set, in one pipeline, and how many of the
// flags could not be read. One node's failure hides no other node's flags.
func getRemovedClientIds(ctx context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
	commands := make([]*redis.IntCmd, len(clientIds))
	executed := false
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			_, _ = r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range clientIds {
					commands[i] = pipe.Exists(ctx, clientRemovedKey(clientId))
				}
				return nil
			})
			executed = true
		}, server.OptNoRetry())
	})
	if !executed {
		return nil, len(clientIds)
	}
	for i, clientId := range clientIds {
		count, err := commands[i].Result()
		if err != nil {
			failedCount += 1
		} else if 0 < count {
			removedClientIds = append(removedClientIds, clientId)
		}
	}
	return
}
