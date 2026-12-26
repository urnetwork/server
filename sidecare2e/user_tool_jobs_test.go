//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// The scripted answer to a tool call that became a job. A call that still runs at the Harness's foreground limit
// answers with the job it became, and its result comes later (DESIGN-COMPUTE §34.6). How long a call takes is the
// machine's to say, so a script cannot know beforehand which of its calls do that: the model finds out from the
// results it reads, waits for each such job with job_wait as a model does, and only then goes on with its script. The
// case reads the job's whole result as the call's.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a job's call, and job_wait of it, show of the job.
type userToolJob struct {
	Job    string `json:"job"`
	Call   string `json:"call"`
	Status string `json:"status"`
	Result string `json:"result"`
	Error  bool   `json:"error"`
}

// Reads into view the JSON object that a result of a job tool holds, which stands between the Harness's markers where
// the job printed something untrusted; false where text holds none.
func readUserToolJobText(text string, view any) bool {
	first, last := strings.Index(text, "{"), strings.LastIndex(text, "}")
	return 0 <= first && first < last && json.Unmarshal([]byte(text[first:last+1]), view) == nil
}

// The job that the call of id became, from the result it gave; nil where text is the call's own result.
func readUserToolJob(text string, id string) *userToolJob {
	job := &userToolJob{}
	if !readUserToolJobText(text, job) || job.Job == "" || job.Call != id || job.Status != "running" {
		return nil
	}
	return job
}

// The id of the job_wait that waits for the job of the call of id.
func userToolWaitId(id string) string {
	return id + "-wait"
}

// Has turn answer the results of the calls that end with the call of id, once none of them is a job that still runs.
func (self *userToolModel) follow(id string, turn *computetest.ScriptedTurn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.following == nil {
		self.following = map[string]*computetest.ScriptedTurn{}
	}
	self.following[id] = turn
}

// The turns no call has taken yet, those among them that still wait for their calls' results.
func (self *userToolModel) Remaining() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.ScriptedModel.Remaining() + len(self.following)
}

// Scripts what answers the results that call reads: a wait for each job among them, or the turn that follows them.
func (self *userToolModel) scriptFollowing(call *sidecar.InferCall) error {
	if call == nil || call.Request == nil {
		return nil
	}
	last, waits := "", []*computetest.ScriptedToolCall{}
	for _, message := range call.Request.Messages {
		if message == nil {
			continue
		}
		switch message.Role {
		case sidecar.InferRoleAssistant:
			last, waits = "", nil
		case sidecar.InferRoleTool:
			last = message.ToolCallId
			if job := readUserToolJob(message.Text(), last); job != nil {
				// each on its own, so that each result has the room that its call's had
				waits = append(waits, &computetest.ScriptedToolCall{
					Id: userToolWaitId(last), Name: sidecar.HarnessToolJobWait, Arguments: fmt.Sprintf(`{"ids":[%q],"mode":"all"}`, job.Job),
				})
			}
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	turn := self.following[last]
	if turn == nil {
		return nil
	}
	delete(self.following, last)
	if len(waits) != 0 {
		self.following[waits[len(waits)-1].Id] = turn
		turn = &computetest.ScriptedTurn{ToolCalls: waits}
	}
	turn.Match = &computetest.ScriptedMatch{AfterToolCallId: last}
	return self.ScriptedModel.Script(turn)
}

// What the call of id gave in the end: its own result, or its job's. nil where the turn shows neither, as one that was
// cut short may.
func (self *userToolTurn) outcome(id string) *userToolCall {
	call := self.calls[id]
	if call == nil {
		return nil
	}
	job := readUserToolJob(call.text, id)
	if job == nil {
		return call
	}
	waited := self.calls[userToolWaitId(id)]
	var answer struct{ Settled []userToolJob }
	if waited == nil || waited.failed || !readUserToolJobText(waited.text, &answer) || len(answer.Settled) != 1 {
		return nil
	}
	if view := answer.Settled[0]; view.Job == job.Job && view.Call == id && view.Status == "done" {
		return &userToolCall{name: call.name, text: view.Result, failed: view.Error}
	}
	return nil
}
