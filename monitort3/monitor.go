// What an operator watches, for a T3 test (INTEGRATION.md 10.8, item 15). OVR-8's is the real monitor: its own loop,
// gate and Slack notifier over chosen signals, reading the test's Postgres as a role that may only read
// (T3MonitorSource) and posting to a fake Slack (sidecartest.FakeSlack). OVR-7's is a dashboard's own expressions over
// what the test scraped (T3Dashboard).
package monitort3

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/monitor"
)

var (
	// A T3MonitorSource asked for something other than PostgreSQL.
	ErrT3MonitorSourceUnserved = errors.New("t3 monitor source: PostgreSQL alone is served")
	// An administrator's URL that does not name a loopback Postgres of the test's own.
	ErrT3MonitorSourceAdminUrl = errors.New("t3 monitor source: the administrator's URL must name a loopback address and a port no production tunnel has")
	// A grant asked of a source that reads as the test's own user.
	ErrT3MonitorSourceNoRole = errors.New("t3 monitor source: no role of its own")
	// What a fault with neither an error nor a change of its own fails a query with.
	ErrT3MonitorFault = errors.New("t3 monitor source: a planned fault")
)

// Names the administrator of the disposable Postgres the test itself runs on, as stmonitor's fixture reads it.
const T3MonitorAdminUrlVariable = "STMONITOR_TEST_ADMIN_URL"

type T3MonitorSourceSettings struct {
	// A user of the test's Postgres who may create roles, as a loopback postgres URL whose database is not read. The
	// source then makes a role that holds SELECT alone, as production's monitor signs in with. "" reads as the test's
	// own user, who may not create one, in the same read-only transactions.
	AdminUrl string
}

func DefaultT3MonitorSourceSettings() *T3MonitorSourceSettings {
	return &T3MonitorSourceSettings{AdminUrl: os.Getenv(T3MonitorAdminUrlVariable)}
}

// The administrator's connection to database: an address a test's own Postgres has, never one of the loopback ports a
// production tunnel forwards.
func t3MonitorAdminConfig(adminUrl string, database string) (*pgx.ConnConfig, error) {
	target, err := url.Parse(adminUrl)
	if err != nil {
		// the parse's own error would show the password
		return nil, ErrT3MonitorSourceAdminUrl
	}
	port, err := strconv.ParseUint(target.Port(), 10, 16)
	if ip := net.ParseIP(target.Hostname()); err != nil || ip == nil || !ip.IsLoopback() || server.Testing_LoopbackTunnelPort(uint16(port)) {
		return nil, ErrT3MonitorSourceAdminUrl
	}
	target.Path = "/" + database
	config, err := pgx.ParseConfig(target.String())
	if err != nil {
		return nil, ErrT3MonitorSourceAdminUrl
	}
	server.ConfigureLocalPgDial(config)
	return config, nil
}

type T3MonitorFaultArgs struct {
	// Acts on the queries that hold this text, such as a signal's own tag; "" for all.
	Part string
	// How many queries it acts on, 0 for every one until Clear.
	Count int
	// Fails the query with it, unread, as a database the monitor cannot reach does.
	Err error
	// Gives the monitor these rows in place of those the database answered: a schema from before a migration, or an
	// aggregate no database should give. Err goes before it.
	Change func(rows []monitor.Row) []monitor.Row
}

// A planned fault, and how many queries it has acted on.
type T3MonitorFault struct {
	source *T3MonitorSource
	args   T3MonitorFaultArgs

	// Under the source's lock.
	actedCount int
	isCleared  bool
}

func (self *T3MonitorFault) ActedCount() int {
	self.source.stateLock.Lock()
	defer self.source.stateLock.Unlock()
	return self.actedCount
}

// Ends the fault. Its count stays.
func (self *T3MonitorFault) Clear() {
	self.source.stateLock.Lock()
	defer self.source.stateLock.Unlock()
	self.isCleared = true
}

// The monitor's PostgreSQL over the test's database: each query in a read-only transaction, its rows as psql prints
// them. Production's monitor reaches psql over ssh, which no test has.
//
// Safe for concurrent use.
type T3MonitorSource struct {
	// "" without a role of its own.
	role string
	// The administrator's, nil without a role.
	adminConfig *pgx.ConnConfig

	stateLock sync.Mutex
	queries   []string
	faults    []*T3MonitorFault
}

var _ monitor.SignalSource = (*T3MonitorSource)(nil)

// A source whose own role, if it has one, may read every table the database has now. Close drops the role. nil settings
// takes the defaults.
func NewT3MonitorSource(ctx context.Context, settings *T3MonitorSourceSettings) (*T3MonitorSource, error) {
	if settings == nil {
		settings = DefaultT3MonitorSourceSettings()
	}
	if settings.AdminUrl == "" {
		return &T3MonitorSource{}, nil
	}
	var user, database string
	var err error
	server.Db(ctx, func(conn server.PgConn) {
		err = conn.QueryRow(ctx, "SELECT current_user::text, current_database()::text").Scan(&user, &database)
	}, server.OptNoRetry())
	if err != nil {
		return nil, err
	}
	// a server that is not the test's has no database of its name
	adminConfig, err := t3MonitorAdminConfig(settings.AdminUrl, database)
	if err != nil {
		return nil, err
	}
	id := server.NewId()
	self := &T3MonitorSource{role: "t3_monitor_" + hex.EncodeToString(id[:]), adminConfig: adminConfig}
	if err := self.administer(ctx,
		"CREATE ROLE "+self.role+" NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE",
		"GRANT "+self.role+" TO "+pgx.Identifier{user}.Sanitize(),
		"GRANT USAGE ON SCHEMA public TO "+self.role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO "+self.role,
	); err != nil {
		return nil, fmt.Errorf("the monitor's role: %w", err)
	}
	return self, nil
}

// Runs statements as the administrator, all of them or none.
func (self *T3MonitorSource) administer(ctx context.Context, statements ...string) error {
	conn, err := pgx.ConnectConfig(ctx, self.adminConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		for _, statement := range statements {
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
}

// Whether the source reads as a role of its own, and so whether SetReadable works.
func (self *T3MonitorSource) HasRole() bool {
	return self.role != ""
}

// Whether the source's own role may read table, a name of the test's own. Without it a signal that reads the table
// cannot observe.
func (self *T3MonitorSource) SetReadable(ctx context.Context, table string, isReadable bool) error {
	if self.role == "" {
		return ErrT3MonitorSourceNoRole
	}
	name := pgx.Identifier{"public", table}.Sanitize()
	if isReadable {
		return self.administer(ctx, "GRANT SELECT ON "+name+" TO "+self.role)
	}
	return self.administer(ctx, "REVOKE SELECT ON "+name+" FROM "+self.role)
}

// Plans a fault. The first planned of those that match a query acts on it.
func (self *T3MonitorSource) AddFault(args T3MonitorFaultArgs) *T3MonitorFault {
	if args.Err == nil && args.Change == nil {
		args.Err = ErrT3MonitorFault
	}
	fault := &T3MonitorFault{source: self, args: args}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.faults = append(self.faults, fault)
	return fault
}

// Files query, and answers the fault that acts on it, nil for none.
func (self *T3MonitorSource) take(query string) *T3MonitorFault {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.queries = append(self.queries, query)
	for _, fault := range self.faults {
		if !fault.isCleared && (fault.args.Count == 0 || fault.actedCount < fault.args.Count) && strings.Contains(query, fault.args.Part) {
			fault.actedCount += 1
			return fault
		}
	}
	return nil
}

// Every query asked so far.
func (self *T3MonitorSource) Queries() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.queries...)
}

func (self *T3MonitorSource) Close(ctx context.Context) error {
	if self.role == "" {
		return nil
	}
	return self.administer(ctx, "DROP OWNED BY "+self.role, "DROP ROLE "+self.role)
}

// monitor.SignalSource's.
func (self *T3MonitorSource) PostgreSQL(ctx context.Context, query string) (rows []monitor.Row, returnErr error) {
	fault := self.take(query)
	if fault != nil && fault.args.Err != nil {
		return nil, fault.args.Err
	}
	server.Db(ctx, func(conn server.PgConn) {
		rows, returnErr = self.read(ctx, conn, query)
	}, server.OptNoRetry())
	if fault != nil && returnErr == nil {
		rows = fault.args.Change(rows)
	}
	return rows, returnErr
}

func (self *T3MonitorSource) read(ctx context.Context, conn server.PgConn, query string) ([]monitor.Row, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	// the role ends with the transaction, so the pool's connection comes back as it was
	defer tx.Rollback(context.WithoutCancel(ctx))
	if self.role != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+self.role); err != nil {
			return nil, err
		}
	}
	// the simple protocol answers in text, as psql prints
	result, err := tx.Query(ctx, query, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	rows := []monitor.Row{}
	for result.Next() {
		row := monitor.Row{}
		for _, value := range result.RawValues() {
			row = append(row, string(value))
		}
		rows = append(rows, row)
	}
	return rows, result.Err()
}

func (self *T3MonitorSource) Redis(context.Context, monitor.HostSettings, int, ...string) (string, error) {
	return "", ErrT3MonitorSourceUnserved
}

func (self *T3MonitorSource) Host(context.Context, monitor.HostSettings, string) (string, error) {
	return "", ErrT3MonitorSourceUnserved
}

type T3MonitorArgs struct {
	Source  monitor.SignalSource
	Signals []monitor.Signal
	// Where the alerts go, a loopback http URL in a test. Its other fields keep their production values where zero.
	Slack monitor.SlackAlertNotifierSettings
}

// The monitor's own loop over chosen signals, each at its own cadence, its alerts through the monitor's own Slack
// notifier.
type T3Monitor struct {
	notifier *monitor.SlackAlertNotifier
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
}

func StartT3Monitor(ctx context.Context, args *T3MonitorArgs) *T3Monitor {
	loopCtx, cancel := context.WithCancel(ctx)
	self := &T3Monitor{notifier: monitor.NewSlackAlertNotifier(args.Slack), cancel: cancel, done: make(chan struct{})}
	loop := monitor.NewWithSignals(monitor.SignalSettings{Environment: args.Slack.Environment, Source: args.Source}, args.Signals...)
	go func() {
		defer close(self.done)
		self.err = loop.RunExecutionLoop(loopCtx, monitor.RunLoopOptions{}, func(_ context.Context, signal monitor.Signal, execution monitor.SignalExecution) error {
			self.notifier.Handle(signal, execution)
			return nil
		})
	}()
	return self
}

// Ends the loop, then posts what the notifier still holds until ctx ends. Answers why the loop ended before its Close.
func (self *T3Monitor) Close(ctx context.Context) error {
	self.cancel()
	<-self.done
	self.notifier.Close(ctx)
	return self.err
}
