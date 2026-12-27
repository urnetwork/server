//go:build sidecar_localstack

// TestT3Rows: every FS row registered on T3 that this package runs (t3RowsElsewhere names the rest), under §22.8's rules
// with the nightly seeds (sidecar-t3.sh's rows). One case after another takes over a day, FS-1 alone losing each of its writes once over real stores, so the test hands the cases' runs
// (sidecartest/fault's RowRuns) one at a time to child processes of this binary, each holding one Net at a time in a test
// environment of its own, a database and a Redis database, on the one private stack; every Net's buckets are its own
// already. Every run still runs, once, under the seed, lost write or trace the rules give it, and nothing is rerun
// (R-TEST-9): only where and when it runs moves.
//
// Each run is written down as it ends, a JSON line in runs.jsonl of SIDECAR_T3_ROWS_DIR, for one set of commits, so a test
// that was stopped goes on where it was, and a stop loses only the run each process was making. Without the directory it
// starts from nothing. The order is every case's fixed run first, then the twins, the replays and the first ten seeds,
// then the lost writes, every tenth of each case first and then those between them, so that a fault many writes share
// shows early, then the seeds to 100.
//
//	SIDECAR_T3_ROWS_DIR        where the runs are written down, with progress.txt and, for each failure, failures.txt,
//	                           its trace under traces and what its process printed under failed
//	SIDECAR_T3_ROWS_SET        names the set of commits; empty: this binary's own checksum. A directory of another set is
//	                           refused
//	SIDECAR_T3_ROWS_SEEDS      "1-10" runs those seeds, with the fixed runs, the twins and the replays; a range that ends at
//	                           the last nightly seed runs the lost writes too. Empty: every run
//	SIDECAR_T3_ROWS_ONLY       cases to run, by their names, with ";" between them: "FS-1;FS-19's grant". Empty: every case
//	SIDECAR_T3_ROWS_PART       i/n: every nth case from the ith, written down in a directory of the part's own; empty:
//	                           every case (sidecar-t3.sh's ROWS_PARTS)
//	SIDECAR_T3_ROWS_PROCESSES  how many child processes
//	SIDECAR_T3_ROWS_RUN        one run of the one case SIDECAR_T3_ROWS_ONLY names, made in this process and written
//	                           nowhere: what a failure's text says to repeat it with
//	SIDECAR_T3_ROWS_REPEAT     the command a failure's text gives in place of those two variables, CASE and RUN in it
//	                           standing for the names

package sidecart3

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

const (
	rowsChildEnvironment = "SIDECAR_T3_ROWS_CHILD"
	// The seeds of the first pass over every case, §22.8's merge seeds.
	rowsFirstSeeds = 10
	// The passes over the lost writes: the first takes every tenth of each case.
	rowsLostWritePasses = 10
	// A run past this has hung, since each of its waits ends at §22.8's 60 s; its process is ended and the run fails.
	rowsRunTimeout = 30 * time.Minute
	// A child is replaced after this many runs, so what a long life leaves in one never decides a run.
	rowsRunsPerProcess = 200
	// How much of a child's output, from its end, a failure by its end carries.
	rowsOutputTailByteCount = 32 * 1024
)

// See the file header.
func TestT3Rows(t *testing.T) {
	if os.Getenv(rowsChildEnvironment) != "" {
		serveRows(t)
		return
	}
	if name := os.Getenv("SIDECAR_T3_ROWS_RUN"); name != "" {
		repeatRow(t, os.Getenv("SIDECAR_T3_ROWS_ONLY"), name)
		return
	}
	rows := newT3Rows(t)
	rows.work()
	rows.report()
}

func newRowRuns(t testing.TB, registration *fault.Registration) *fault.RowRuns {
	runs, err := fault.NewRowRuns(registration, RuleSettings(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// A TB whose cleanups run when clean is called, as a run ends, and not with the test, which makes other runs after it.
type cleanupTB struct {
	testing.TB

	stateLock sync.Mutex
	cleanups  []func()
}

func (self *cleanupTB) Cleanup(cleanup func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cleanups = append(self.cleanups, cleanup)
}

func (self *cleanupTB) clean() {
	for {
		self.stateLock.Lock()
		count := len(self.cleanups)
		if count == 0 {
			self.stateLock.Unlock()
			return
		}
		cleanup := self.cleanups[count-1]
		self.cleanups = self.cleanups[:count-1]
		self.stateLock.Unlock()
		cleanup()
	}
}

// Makes run on a T3 Net of its case's clock mode, with what fails beside its schedule, such as the Net's close, in its
// record's problems.
func makeRowRun(t testing.TB, runs *fault.RowRuns, run *fault.RowRun) *fault.RowRunRecord {
	var made *fault.RowRunRecord
	var err error
	cleanups := &cleanupTB{TB: t}
	recorder := record(cleanups, func(tb testing.TB) {
		defer cleanups.clean()
		settings := caseRuleSettings(tb, runs.Case(), nil)
		made, err = runs.Run(tb.Context(), run, settings.Net)
	})
	if made == nil {
		made = &fault.RowRunRecord{Row: runs.Case().Row.Id, Case: runs.Case().Name, Run: run.Name}
	}
	if err != nil {
		made.Problems = append(made.Problems, err.Error())
	}
	if text := recorder.text(); text != "" {
		made.Problems = append(made.Problems, text)
	}
	return made
}

// One run by its name, in this process.
func repeatRow(t *testing.T, caseName string, name string) {
	for _, registration := range t3RowRegistrations() {
		runs := newRowRuns(t, registration)
		if runs.Case().String() != caseName {
			continue
		}
		run, err := runs.Named(name)
		if err != nil {
			t.Fatal(err)
		}
		testEnvWithSchema().Run(t, func(tb testing.TB) {
			made := makeRowRun(tb, runs, run)
			if made.Failed() {
				tb.Errorf("%s, %s:\n%s", caseName, name, made.Failure())
			}
			tb.Logf("%s, %s took %s", caseName, name, made.Took.Round(time.Millisecond))
		})
		return
	}
	t.Fatalf("SIDECAR_T3_ROWS_RUN names %s, and SIDECAR_T3_ROWS_ONLY no T3 case: %q", name, caseName)
}

// What the parent sends a child: a run, and the record of the run a first seed is held to.
type rowsRequest struct {
	Case   string              `json:"case"`
	Run    string              `json:"run"`
	HeldTo *fault.RowRunRecord `json:"held_to,omitempty"`
}

// A child's side: the runs its stdin names, one at a time, each record written to fd 3, until stdin ends. Stdin ending
// under a run means the parent is gone, and the process ends at once, so that no child outlives it.
func serveRows(t *testing.T) {
	answers := json.NewEncoder(os.NewFile(3, "answers"))
	requests := make(chan *rowsRequest)
	running := make(chan struct{}, 1)
	go func() {
		defer close(requests)
		decoder := json.NewDecoder(os.Stdin)
		for {
			request := &rowsRequest{}
			if err := decoder.Decode(request); err != nil {
				select {
				case running <- struct{}{}:
				default:
					os.Exit(3)
				}
				return
			}
			running <- struct{}{}
			requests <- request
		}
	}()
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		cases := map[string]*fault.RowRuns{}
		for _, registration := range t3RowRegistrations() {
			runs := newRowRuns(tb, registration)
			cases[runs.Case().String()] = runs
		}
		for request := range requests {
			runs := cases[request.Case]
			if request.HeldTo != nil {
				runs.Record(request.HeldTo)
			}
			run, err := runs.Named(request.Run)
			if err != nil {
				tb.Fatal(err)
			}
			fmt.Printf("T3 row %s, %s begins\n", request.Case, request.Run)
			made := makeRowRun(tb, runs, run)
			<-running
			if err := answers.Encode(made); err != nil {
				tb.Fatal(err)
			}
		}
	})
}

// The parent: every case's runs, what is written down of them, and the children that make the rest.
type t3Rows struct {
	t         *testing.T
	directory string
	processes int
	// the seeds asked for
	first, last int64
	cases       []*fault.RowRuns
	file        *os.File
	started     time.Time

	stateLock sync.Mutex
	changed   *sync.Cond
	taken     map[string]bool
	madeCount int
	stopped   error
}

func newT3Rows(t *testing.T) *t3Rows {
	self := &t3Rows{
		t:         t,
		directory: os.Getenv("SIDECAR_T3_ROWS_DIR"),
		processes: max(1, runtime.NumCPU()/4),
		first:     1,
		last:      int64(len(fault.NightlySeeds())),
		started:   time.Now(),
		taken:     map[string]bool{},
	}
	self.changed = sync.NewCond(&self.stateLock)
	if self.directory == "" {
		self.directory = t.TempDir()
	} else if part := os.Getenv(t3RowsPartEnv); part != "" {
		// each part is a process of its own, and may run beside the others
		self.directory = filepath.Join(self.directory, "part-"+strings.ReplaceAll(part, "/", "-of-"))
	}
	if err := os.MkdirAll(filepath.Join(self.directory, "failed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if text := os.Getenv("SIDECAR_T3_ROWS_PROCESSES"); text != "" {
		count, err := strconv.Atoi(text)
		if err != nil || count < 1 {
			t.Fatalf("SIDECAR_T3_ROWS_PROCESSES is %q", text)
		}
		self.processes = count
	}
	if text := os.Getenv("SIDECAR_T3_ROWS_SEEDS"); text != "" {
		if _, err := fmt.Sscanf(text, "%d-%d", &self.first, &self.last); err != nil || self.first < 1 || self.last < self.first || int64(len(fault.NightlySeeds())) < self.last {
			t.Fatalf("SIDECAR_T3_ROWS_SEEDS is %q, not a range of the nightly seeds such as 1-10", text)
		}
	}
	only := []string{}
	if text := os.Getenv("SIDECAR_T3_ROWS_ONLY"); text != "" {
		only = strings.Split(text, ";")
	}
	registrations := t3RowRegistrations()
	if len(registrations) == 0 {
		t.Fatal("no FS row registered on T3")
	}
	part, err := t3RowsPart(registrations, os.Getenv(t3RowsPartEnv))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*fault.RowRuns{}
	for _, registration := range registrations {
		runs := newRowRuns(t, registration)
		byName[runs.Case().String()] = runs
		if slices.Contains(part, registration) && (len(only) == 0 || slices.Contains(only, runs.Case().String())) {
			self.cases = append(self.cases, runs)
		}
	}
	for _, name := range only {
		if byName[name] == nil {
			t.Fatalf("SIDECAR_T3_ROWS_ONLY names %q, which is no T3 case", name)
		}
	}
	self.open(byName)
	return self
}

// Takes the directory for this process and reads what is written down there.
func (self *t3Rows) open(byName map[string]*fault.RowRuns) {
	t := self.t
	set := os.Getenv("SIDECAR_T3_ROWS_SET")
	if set == "" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.Open(executable)
		if err != nil {
			t.Fatal(err)
		}
		defer content.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, content); err != nil {
			t.Fatal(err)
		}
		set = fmt.Sprintf("program %x", sum.Sum(nil))
	}
	file, err := os.OpenFile(filepath.Join(self.directory, "runs.jsonl"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("%s is another test's: %v", self.directory, err)
	}
	t.Cleanup(func() { file.Close() })
	self.file = file
	setPath := filepath.Join(self.directory, "set.txt")
	switch written, err := os.ReadFile(setPath); {
	case errors.Is(err, os.ErrNotExist):
		if err := os.WriteFile(setPath, []byte(set+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	case err != nil:
		t.Fatal(err)
	case strings.TrimSpace(string(written)) != strings.TrimSpace(set):
		t.Fatalf("%s holds the runs of %s, and this is %s", self.directory, strings.TrimSpace(string(written)), set)
	}
	reader := bufio.NewReader(file)
	whole := int64(0)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			// a line the machine stopped under has no end: its run was not written down
			break
		}
		record := &fault.RowRunRecord{}
		if err := json.Unmarshal(line, record); err != nil {
			t.Fatalf("%s at byte %d: %v", file.Name(), whole, err)
		}
		runs := byName[caseNameOf(record)]
		if runs == nil {
			t.Fatalf("%s names %s, which is no T3 case", file.Name(), caseNameOf(record))
		}
		runs.Record(record)
		whole += int64(len(line))
	}
	if err := file.Truncate(whole); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(whole, io.SeekStart); err != nil {
		t.Fatal(err)
	}
}

func caseNameOf(record *fault.RowRunRecord) string {
	return fault.DefaultCatalog().Case(record.Row, record.Case).String()
}

// When a run's turn is, or false when this test was not asked for it. What shows other runs always belongs to it.
func (self *t3Rows) turn(run *fault.RowRun) (int, bool) {
	last := int64(len(fault.NightlySeeds()))
	switch {
	case run.Name == fault.FixedRunName:
		return 0, true
	case run.Name == fault.TwinRunName, run.Seed == 1:
		return 1, true
	case run.Replay:
		return 2, true
	case run.Lost != nil:
		return 3 + run.LostIndex%rowsLostWritePasses, self.last == last
	case run.Seed <= rowsFirstSeeds:
		return 2, self.first <= run.Seed && run.Seed <= self.last
	}
	return 3 + rowsLostWritePasses, self.first <= run.Seed && run.Seed <= self.last
}

// The next run and its case; nil when none is left or a child cannot be had. Waits while the runs under way may show more.
func (self *t3Rows) next() (*fault.RowRuns, *fault.RowRun) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for {
		var bestRuns *fault.RowRuns
		var best *fault.RowRun
		bestTurn := 0
		waiting := false
		for _, runs := range self.cases {
			listed, more := runs.Runs()
			waiting = waiting || more
			for _, run := range listed {
				turn, wanted := self.turn(run)
				if !wanted || runs.Recorded(run.Name) != nil {
					continue
				}
				if self.taken[rowRunKey(runs, run)] || !runs.Ready(run) {
					waiting = true
					continue
				}
				if best == nil || turn < bestTurn {
					bestRuns, best, bestTurn = runs, run, turn
				}
			}
		}
		if self.stopped != nil {
			return nil, nil
		}
		if best != nil {
			self.taken[rowRunKey(bestRuns, best)] = true
			return bestRuns, best
		}
		if !waiting {
			return nil, nil
		}
		self.changed.Wait()
	}
}

func rowRunKey(runs *fault.RowRuns, run *fault.RowRun) string {
	return runs.Case().String() + ", " + run.Name
}

// Writes made down, tells of it when it failed, and lets who waits look again.
func (self *t3Rows) write(runs *fault.RowRuns, run *fault.RowRun, made *fault.RowRunRecord, output string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	defer self.changed.Broadcast()
	made.Trim()
	line, err := json.Marshal(made)
	if err == nil {
		_, err = self.file.Write(append(line, '\n'))
	}
	if err == nil {
		err = self.file.Sync()
	}
	if err != nil {
		self.stopped = fmt.Errorf("%s was not written down: %w", rowRunKey(runs, run), err)
		return
	}
	runs.Record(made)
	delete(self.taken, rowRunKey(runs, run))
	self.madeCount += 1
	if made.Failed() {
		text := fmt.Sprintf("FAILED %s, %s, again with %s\n%s\n", runs.Case(), run.Name, repeatCommand(runs.Case(), run.Name), made.Failure())
		fmt.Print(text)
		if failures, err := os.OpenFile(filepath.Join(self.directory, "failures.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			failures.WriteString(text)
			failures.Close()
		}
		if content, err := os.ReadFile(output); err == nil {
			name := strings.NewReplacer(" ", "-", "'", "").Replace(fmt.Sprintf("%s-%s.txt", runs.Case(), run.Name))
			os.WriteFile(filepath.Join(self.directory, "failed", name), content, 0o644)
		}
	}
	os.WriteFile(filepath.Join(self.directory, "progress.txt"), []byte(self.progress()), 0o644)
}

func repeatCommand(testCase *fault.Case, name string) string {
	command := os.Getenv("SIDECAR_T3_ROWS_REPEAT")
	if command == "" {
		command = `SIDECAR_T3_ROWS_ONLY="CASE" SIDECAR_T3_ROWS_RUN="RUN" and -run '^TestT3Rows$'`
	}
	return strings.NewReplacer("CASE", testCase.String(), "RUN", name).Replace(command)
}

// How far each case is: its runs made, the runs known to be left, what failed, and their time.
func (self *t3Rows) progress() string {
	text := &strings.Builder{}
	total, totalLeft, totalFailed := 0, 0, 0
	var totalTook time.Duration
	totalLeftTook := 0.0
	for _, runs := range self.cases {
		listed, more := runs.Runs()
		made, left, failed := 0, 0, 0
		var took time.Duration
		for _, run := range listed {
			record := runs.Recorded(run.Name)
			if record != nil {
				made += 1
				took += record.Took
				if record.Failed() {
					failed += 1
				}
			} else if _, wanted := self.turn(run); wanted {
				left += 1
			}
		}
		open := ""
		if more {
			open = ", and those its first runs will show"
		}
		fmt.Fprintf(text, "%s: %d made in %s, %d failed, %d left%s\n", runs.Case(), made, took.Round(time.Second), failed, left, open)
		total += made
		totalLeft += left
		totalFailed += failed
		totalTook += took
		if 0 < made {
			totalLeftTook += float64(left) * took.Seconds() / float64(made)
		}
	}
	return fmt.Sprintf("%s: %d runs made in %s of runs, %d failed, %d known to be left, about %.1f h with %d processes; %d made since %s\n%s",
		time.Now().Format("15:04:05"), total, totalTook.Round(time.Second), totalFailed, totalLeft, totalLeftTook/3600/float64(self.processes), self.processes,
		self.madeCount, self.started.Format("Jan 2 15:04:05"), text)
}

// Runs the children until no run is left.
func (self *t3Rows) work() {
	waitGroup := sync.WaitGroup{}
	for index := range self.processes {
		waitGroup.Go(func() {
			// the first databases are migrated one after another
			time.Sleep(time.Duration(index) * 2 * time.Second)
			self.child(filepath.Join(self.directory, fmt.Sprintf("process-%d.txt", index)))
		})
	}
	waitGroup.Wait()
	if self.stopped != nil {
		self.t.Error(self.stopped)
	}
}

// One place for a child process: a new one takes over when one ends or has made its runs.
func (self *t3Rows) child(output string) {
	var process *rowsProcess
	defer func() {
		if process != nil {
			process.end()
		}
	}()
	for {
		runs, run := self.next()
		if run == nil {
			return
		}
		if process == nil {
			var err error
			process, err = startRowsProcess(output)
			if err != nil {
				self.stateLock.Lock()
				self.stopped = fmt.Errorf("a child process did not start: %w", err)
				delete(self.taken, rowRunKey(runs, run))
				self.changed.Broadcast()
				self.stateLock.Unlock()
				return
			}
		}
		request := &rowsRequest{Case: runs.Case().String(), Run: run.Name}
		if run.Seed == 1 {
			name := fault.FixedRunName
			if run.Twin {
				name = fault.TwinRunName
			}
			self.stateLock.Lock()
			request.HeldTo = runs.Recorded(name)
			self.stateLock.Unlock()
		}
		made, err := process.run(request)
		if err != nil {
			endErr := process.end()
			tail, _ := os.ReadFile(output)
			tail = tail[max(0, len(tail)-rowsOutputTailByteCount):]
			made = &fault.RowRunRecord{
				Row:      runs.Case().Row.Id,
				Case:     runs.Case().Name,
				Run:      run.Name,
				Problems: []string{fmt.Sprintf("the process making it ended (%v; %v), and its output ended with:\n%s", err, endErr, bytes.TrimSpace(tail))},
			}
			process = nil
		}
		self.write(runs, run, made, output)
		if process != nil && rowsRunsPerProcess <= process.runCount {
			if err := process.end(); err != nil {
				self.stateLock.Lock()
				self.stopped = fmt.Errorf("a child process ended outside a run: %w, see %s", err, output)
				self.changed.Broadcast()
				self.stateLock.Unlock()
			}
			process = nil
		}
	}
}

type rowsProcess struct {
	command  *exec.Cmd
	input    io.WriteCloser
	answers  *os.File
	encoder  *json.Encoder
	decoder  *json.Decoder
	output   *os.File
	runCount int
}

func startRowsProcess(outputPath string) (*rowsProcess, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	output, err := os.OpenFile(outputPath, os.O_CREATE|os.O_TRUNC|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	answers, answersWriter, err := os.Pipe()
	if err != nil {
		output.Close()
		return nil, err
	}
	command := exec.Command(executable, "-test.run=^TestT3Rows$", "-test.count=1", "-test.timeout=0")
	command.Env = append(os.Environ(), rowsChildEnvironment+"=1")
	if os.Getenv("UR_FAULT_TRACE_DIR") == "" {
		command.Env = append(command.Env, "UR_FAULT_TRACE_DIR="+filepath.Join(filepath.Dir(outputPath), "traces"))
	}
	command.Stdout = output
	command.Stderr = output
	command.ExtraFiles = []*os.File{answersWriter}
	input, err := command.StdinPipe()
	if err == nil {
		err = command.Start()
	}
	// the child holds its own copy of the pipe's write end
	answersWriter.Close()
	if err != nil {
		answers.Close()
		output.Close()
		return nil, err
	}
	return &rowsProcess{command: command, input: input, answers: answers, encoder: json.NewEncoder(input), decoder: json.NewDecoder(answers), output: output}, nil
}

// One run. An error is the process's end, or its hang past rowsRunTimeout, which ends it.
func (self *rowsProcess) run(request *rowsRequest) (*fault.RowRunRecord, error) {
	if 0 < self.runCount {
		// what it printed of runs that passed is not kept
		self.output.Truncate(0)
	}
	self.runCount += 1
	timer := time.AfterFunc(rowsRunTimeout, func() {
		// its goroutines' stacks go to its output
		self.command.Process.Signal(syscall.SIGQUIT)
	})
	defer timer.Stop()
	if err := self.encoder.Encode(request); err != nil {
		return nil, err
	}
	made := &fault.RowRunRecord{}
	if err := self.decoder.Decode(made); err != nil {
		if !timer.Stop() {
			err = fmt.Errorf("it had not ended after %s: %w", rowsRunTimeout, err)
		}
		return nil, err
	}
	return made, nil
}

func (self *rowsProcess) end() error {
	self.input.Close()
	err := self.command.Wait()
	self.answers.Close()
	self.output.Close()
	return err
}

// Each case's report as a test of its own, over every run written down.
func (self *t3Rows) report() {
	fmt.Print(self.progress())
	for _, runs := range self.cases {
		self.t.Run(runs.Case().String(), func(t *testing.T) {
			report := runs.Report()
			t.Log(report.String())
			listed, _ := runs.Runs()
			for _, run := range listed {
				record := runs.Recorded(run.Name)
				if _, wanted := self.turn(run); record == nil && wanted {
					t.Errorf("%s, %s was not made", runs.Case(), run.Name)
				} else if record != nil && record.Failed() {
					t.Errorf("%s, %s failed, as its report says; again with %s", runs.Case(), run.Name, repeatCommand(runs.Case(), run.Name))
				}
			}
			if report.Failed() && !t.Failed() {
				t.Error("its report names what failed")
			}
		})
	}
}
