package sidecarhost

// ServiceHost.Tasks on server/task (host_tasks.go; §19.4): an engine's jobs by name, queued in
// pending_task and run by taskworker.
//
// server/task names a job by its Go function, so every sidecar job is one function, RunSidecarTask,
// whose args carry the job's name and its opaque args, and a Tasks dispatches by that name to what
// Register bound. Schedule calls server/task's once-keyed form, so requests of one name and OnceKey
// coalesce while pending, at the sooner RunAt, and a request during a run owns one successor once the
// run ends, its args left as they were (task.RunOnce). A run's error reruns it after server/task's
// backoff.
//
// Scheduling writes Postgres, so a host builds Tasks only for a process that holds a Postgres pool, and
// leaves it nil in evs and gkm, whose jobs run in taskworker and reschedule themselves
// (plan-OPS-small-readings #8). Only a process whose task worker adds Target claims these jobs.
//
// Safe for concurrent use.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

var _ sidecar.Tasks = (*Tasks)(nil)

// What a sidecar job's pending_task row holds: the job's name and its args, which host_tasks.go keeps to
// ids and positions, never a secret or content.
type SidecarTaskArgs struct {
	Name string `json:"name"`
	Args []byte `json:"args,omitempty"`
}

// A continuation can advance its own cursor when the queue finishes the current owner.
// Ordinary jobs still return the empty object.
type SidecarTaskResult struct {
	Continuation *sidecar.TaskRequest `json:"continuation,omitempty"`
}

// The tunables.
type TasksSettings struct {
	// The longest Schedule may take when its caller's ctx sets no deadline: 10 s, a write to the
	// queue's table and nothing else.
	ScheduleTimeout time.Duration
}

// The defaults.
func DefaultTasksSettings() *TasksSettings {
	return &TasksSettings{
		ScheduleTimeout: 10 * time.Second,
	}
}

// Jobs by name. NewTasks makes one, and the process's task worker adds its Target.
type Tasks struct {
	settings *TasksSettings
	target   *sidecarTaskTarget

	stateLock sync.Mutex
	functions map[string]sidecar.TaskFunction
}

// A registry with settings, nil being the defaults.
func NewTasks(settings *TasksSettings) *Tasks {
	if settings == nil {
		settings = DefaultTasksSettings()
	}
	tasks := &Tasks{
		settings:  settings,
		functions: map[string]sidecar.TaskFunction{},
	}
	tasks.target = &sidecarTaskTarget{
		tasks: tasks,
		inner: task.NewTaskTargetWithPost(RunSidecarTask, finishSidecarTask),
	}
	return tasks
}

// See sidecar.Tasks: a second function for one name, an empty name or a nil function panics.
func (self *Tasks) Register(name string, function sidecar.TaskFunction) {
	if name == "" {
		panic("a sidecar job with no name")
	}
	if function == nil {
		panic(fmt.Sprintf("sidecar job %q with no function", name))
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.functions[name]; ok {
		panic(fmt.Sprintf("a second function for sidecar job %q", name))
	}
	self.functions[name] = function
}

// The function bound to name, nil when none is.
func (self *Tasks) function(name string) sidecar.TaskFunction {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.functions[name]
}

// See sidecar.Tasks: queued durably under the once key (sidecar, name, OnceKey), so one OnceKey in two
// jobs names two requests. A MaxTime under server/task's two minutes runs for two minutes.
func (self *Tasks) Schedule(ctx context.Context, request *sidecar.TaskRequest) (returnErr error) {
	if err := validateSidecarTask(request); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok && 0 < self.settings.ScheduleTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, self.settings.ScheduleTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			returnErr = recoveredError(recovered)
		}
	}()
	task.ScheduleTask(RunSidecarTask, &SidecarTaskArgs{Name: request.Name, Args: request.Args}, clientSession, sidecarTaskOptions(request)...)
	return nil
}

// Queues request in tx, as Schedule does outside one, so it is queued exactly when tx commits. For a job a change of the
// rows owes, such as the deletion of an account's hosted storage. It runs where a task worker adds the Target of a
// registry that has a function for its name. A failed write raises, as every write in tx does.
func ScheduleInTx(ctx context.Context, tx server.PgTx, request *sidecar.TaskRequest) error {
	if err := validateSidecarTask(request); err != nil {
		return err
	}
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	task.ScheduleTaskInTx(tx, RunSidecarTask, &SidecarTaskArgs{Name: request.Name, Args: request.Args}, clientSession, sidecarTaskOptions(request)...)
	return nil
}

// The requests of the job name still in the queue, waiting or running: what an operator's command reads before it queues
// more. It reads by the function's own index, not the whole queue.
func (self *Tasks) PendingRequests(ctx context.Context, name string) ([]*sidecar.TaskRequest, error) {
	pending, err := self.Pending(ctx, name)
	if err != nil {
		return nil, err
	}
	requests := []*sidecar.TaskRequest{}
	for _, one := range pending {
		requests = append(requests, one.Request)
	}
	return requests, nil
}

// A request still in the queue.
type PendingRequest struct {
	TaskId  server.Id
	Request *sidecar.TaskRequest
	// When it was queued first, by its task's id; its RunAt moves with each failed run.
	QueueTime time.Time
	// How many runs of it failed.
	ErrorCount int
}

// PendingRequests' requests, each with how long it has been in the queue and how often it failed.
func (self *Tasks) Pending(ctx context.Context, name string) (requests []*PendingRequest, returnErr error) {
	// a once key is stored as ["sidecar","<name>","<once key>"]
	keyPrefix, err := json.Marshal([]string{"sidecar", name})
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			returnErr = recoveredError(recovered)
		}
	}()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT task_id, args_json, run_once_key, run_at, reschedule_error_count
				FROM pending_task
				WHERE
					regexp_replace(function_name, '/v[0-9]+', '', 'g') = regexp_replace($1::text, '/v[0-9]+', '', 'g') AND
					strpos(run_once_key, $2) = 1
			`,
			self.target.TargetFunctionName(),
			strings.TrimSuffix(string(keyPrefix), "]")+",",
		)
		server.WithPgResult(result, err, func() {
			requests = []*PendingRequest{}
			for result.Next() {
				var argsJson, runOnceKey string
				request := &sidecar.TaskRequest{Name: name}
				var taskId server.Id
				errorCount := 0
				server.Raise(result.Scan(&taskId, &argsJson, &runOnceKey, &request.RunAt, &errorCount))
				args := &SidecarTaskArgs{}
				server.Raise(json.Unmarshal([]byte(argsJson), args))
				key := []string{}
				server.Raise(json.Unmarshal([]byte(runOnceKey), &key))
				if args.Name != name || len(key) != 3 {
					continue
				}
				request.Args = args.Args
				request.OnceKey = key[2]
				// an id begins with the milliseconds of when it was made
				queueTime := time.UnixMilli(int64(binary.BigEndian.Uint64(taskId[:8]) >> 16)).UTC()
				requests = append(requests, &PendingRequest{TaskId: taskId, Request: request, QueueTime: queueTime, ErrorCount: errorCount})
			}
		})
	})
	return requests, nil
}

// The same checks apply to an independent request and a continuation.
func validateSidecarTask(request *sidecar.TaskRequest) error {
	if request == nil {
		return errors.New("sidecarhost tasks: no request")
	}
	if request.Name == "" {
		return errors.New("sidecarhost tasks: a request with no job name")
	}
	if request.OnceKey == "" {
		return fmt.Errorf("sidecarhost tasks: job %q requested with no once key", request.Name)
	}
	if request.MaxTime < 0 {
		return fmt.Errorf("sidecarhost tasks: job %q with a max time of %v", request.Name, request.MaxTime)
	}
	return nil
}

// Preserve the same once key and timing when a cursor advances in the finishing transaction.
func sidecarTaskOptions(request *sidecar.TaskRequest) []any {
	options := []any{task.RunOnce("sidecar", request.Name, request.OnceKey)}
	if !request.RunAt.IsZero() {
		options = append(options, task.RunAt(request.RunAt))
	}
	if 0 < request.MaxTime {
		options = append(options, task.MaxTime(request.MaxTime))
	}
	return options
}

// What a task worker adds to claim and run this registry's jobs.
func (self *Tasks) Target() task.Target {
	return self.target
}

// The registry a run dispatches to, carried in its context.
type sidecarTasksKey struct{}

// One callback owns one cursor. The callback returns the checkpoint to its target synchronously.
type sidecarTaskRun struct {
	tasks        *Tasks
	onceKey      string
	stateLock    sync.Mutex
	continuation *sidecar.TaskRequest
}

// Call as the callback's last step. A first continuation uses its own key and is queued directly.
// On that key, an ordinary Schedule would preserve the current args and replay the old cursor.
// Hand the next cursor to the finishing transaction instead. An interrupted run retains the old one.
func ScheduleContinuation(ctx context.Context, tasks sidecar.Tasks, request *sidecar.TaskRequest) error {
	if err := validateSidecarTask(request); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	run, _ := ctx.Value(sidecarTasksKey{}).(*sidecarTaskRun)
	if run == nil || run.tasks != tasks || run.onceKey != task.RunOnce("sidecar", request.Name, request.OnceKey).String() {
		return tasks.Schedule(ctx, request)
	}
	run.stateLock.Lock()
	defer run.stateLock.Unlock()
	if run.continuation != nil {
		return errors.New("sidecarhost tasks: two successors for one cursor")
	}
	next := *request
	next.Args = slices.Clone(request.Args)
	run.continuation = &next
	return nil
}

// The queue has deleted the claimed row in tx. A concurrent wake can move this successor
// earlier, but cannot replace the cursor. This handback never runs the next unit of work.
func finishSidecarTask(args *SidecarTaskArgs, result *SidecarTaskResult, clientSession *session.ClientSession, tx server.PgTx) error {
	if result == nil || result.Continuation == nil {
		return nil
	}
	request := result.Continuation
	if err := validateSidecarTask(request); err != nil {
		return err
	}
	if request.Name != args.Name {
		return errors.New("sidecarhost tasks: a continuation changed jobs")
	}
	task.ScheduleTaskInTx(tx, RunSidecarTask, &SidecarTaskArgs{Name: request.Name, Args: request.Args}, clientSession, sidecarTaskOptions(request)...)
	return nil
}

// Every sidecar job's one function: it runs the function the job's name is bound to in the registry
// whose Target claimed it, under the job's MaxTime. A name nothing bound fails the run, so a process
// that claims a job it has no function for retries it on server/task's backoff rather than drop it.
func RunSidecarTask(args *SidecarTaskArgs, clientSession *session.ClientSession) (*SidecarTaskResult, error) {
	run, _ := clientSession.Ctx.Value(sidecarTasksKey{}).(*sidecarTaskRun)
	if run == nil {
		return nil, errors.New("sidecarhost tasks: run outside a sidecar task target")
	}
	if args == nil || args.Name == "" {
		return nil, errors.New("sidecarhost tasks: a job with no name")
	}
	function := run.tasks.function(args.Name)
	if function == nil {
		return nil, fmt.Errorf("sidecarhost tasks: no function for job %q in this process", args.Name)
	}
	if err := function(clientSession.Ctx, args.Args); err != nil {
		return nil, err
	}
	run.stateLock.Lock()
	defer run.stateLock.Unlock()
	return &SidecarTaskResult{Continuation: run.continuation}, nil
}

// server/task's target for RunSidecarTask, which puts its registry in each run's context.
type sidecarTaskTarget struct {
	tasks *Tasks
	inner *task.TaskTarget[*SidecarTaskArgs, *SidecarTaskResult]
}

// See task.Target.
func (self *sidecarTaskTarget) TargetFunctionName() string {
	return self.inner.TargetFunctionName()
}

// See task.Target.
func (self *sidecarTaskTarget) AlternateFunctionNames() []string {
	return self.inner.AlternateFunctionNames()
}

// See task.Target.
func (self *sidecarTaskTarget) Run(ctx context.Context, claimed *task.Task) (any, func(server.PgTx) ([]server.PostFunction, error), error) {
	run := &sidecarTaskRun{tasks: self.tasks, onceKey: claimed.RunOnceKey}
	return self.inner.Run(context.WithValue(ctx, sidecarTasksKey{}, run), claimed)
}

// See task.Target.
func (self *sidecarTaskTarget) RunPost(ctx context.Context, finished *task.FinishedTask, tx server.PgTx) ([]server.PostFunction, error) {
	return self.inner.RunPost(ctx, finished, tx)
}
