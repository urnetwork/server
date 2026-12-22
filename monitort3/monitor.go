// The real monitor for a T3 test (INTEGRATION.md 10.8, item 15; OVR-8): its own loop, gate and Slack notifier over
// chosen signals, reading the test's Postgres as a role that may only read (T3MonitorSource) and posting to a fake Slack
// (sidecartest.FakeSlack).
package monitort3

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/monitor"
)

var (
	// A T3MonitorSource asked for something other than PostgreSQL.
	ErrT3MonitorSourceUnserved = errors.New("t3 monitor source: PostgreSQL alone is served")
	// A grant asked of a source that reads as the test's own user.
	ErrT3MonitorSourceNoRole = errors.New("t3 monitor source: no role of its own")
)

type T3MonitorSourceSettings struct {
	// Whether the source makes a role that holds SELECT alone, as production's monitor signs in with. That takes a user
	// who may create roles, which a container's private Postgres gives its test and the build machine's shared stack
	// does not; without it the source reads as the test's own user, in the same read-only transactions.
	HasOwnRole bool
}

func DefaultT3MonitorSourceSettings() *T3MonitorSourceSettings {
	return &T3MonitorSourceSettings{HasOwnRole: true}
}

// The monitor's PostgreSQL over the test's database: each query in a read-only transaction, its rows as psql prints
// them. Production's monitor reaches psql over ssh, which no test has.
//
// Safe for concurrent use.
type T3MonitorSource struct {
	// "" without a role of its own.
	role string

	stateLock sync.Mutex
	queries   []string
	outageErr error
}

var _ monitor.SignalSource = (*T3MonitorSource)(nil)

// A source whose own role, if it has one, may read every table the database has now. Close drops the role. nil settings
// takes the defaults.
func NewT3MonitorSource(ctx context.Context, settings *T3MonitorSourceSettings) (*T3MonitorSource, error) {
	if settings == nil {
		settings = DefaultT3MonitorSourceSettings()
	}
	if !settings.HasOwnRole {
		return &T3MonitorSource{}, nil
	}
	id := server.NewId()
	self := &T3MonitorSource{role: "t3_monitor_" + hex.EncodeToString(id[:])}
	if err := self.exec(ctx,
		"CREATE ROLE "+self.role+" NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE",
		"GRANT "+self.role+" TO CURRENT_USER",
		"GRANT USAGE ON SCHEMA public TO "+self.role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO "+self.role,
	); err != nil {
		return nil, fmt.Errorf("the monitor's role: %w", err)
	}
	return self, nil
}

func (self *T3MonitorSource) exec(ctx context.Context, statements ...string) (returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		for _, statement := range statements {
			if _, err := conn.Exec(ctx, statement); err != nil {
				returnErr = err
				return
			}
		}
	}, server.OptNoRetry())
	return returnErr
}

// Whether the source's own role may read table, a name of the test's own. Without it a signal that reads the table
// cannot observe.
func (self *T3MonitorSource) SetReadable(ctx context.Context, table string, isReadable bool) error {
	if self.role == "" {
		return ErrT3MonitorSourceNoRole
	}
	name := pgx.Identifier{"public", table}.Sanitize()
	if isReadable {
		return self.exec(ctx, "GRANT SELECT ON "+name+" TO "+self.role)
	}
	return self.exec(ctx, "REVOKE SELECT ON "+name+" FROM "+self.role)
}

// Fails every query with err, as a database the monitor cannot reach does, until it is called with nil.
func (self *T3MonitorSource) SetOutage(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.outageErr = err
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
	return self.exec(ctx, "DROP OWNED BY "+self.role, "DROP ROLE "+self.role)
}

// monitor.SignalSource's.
func (self *T3MonitorSource) PostgreSQL(ctx context.Context, query string) (rows []monitor.Row, returnErr error) {
	outageErr := func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.queries = append(self.queries, query)
		return self.outageErr
	}()
	if outageErr != nil {
		return nil, outageErr
	}
	server.Db(ctx, func(conn server.PgConn) {
		rows, returnErr = self.read(ctx, conn, query)
	}, server.OptNoRetry())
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
