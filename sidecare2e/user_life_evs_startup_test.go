//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"fmt"
	"net/http"
	"sync"
)

// The two stock releases use these messages for the same native readiness stages.
var life6EvsStartupStages = [...]struct {
	component string
	message   string
	stage     string
}{
	{"[evs]", "sets instance format 1,", "format 1 configured"},
	{"[evs]instance format ", "", "default instance format"},
	{"[evs]serving status on port", "", "status server bound"},
	{"[evs]ready", "", "ready"},
	{"[evs]no ServiceHost.Quota", "", "quota bootstrap failed"},
	{"[evs]not ready: evs block config", "", "block config rejected"},
	{"[evs]not ready: file-clusters-evs.yml", "", "file-cluster config rejected"},
	{"[evs]not ready: the write budget", "", "write budget bootstrap failed"},
	{"[evs]not ready: the wake enqueuer", "", "wake enqueuer bootstrap failed"},
	{"[evs]not ready: the hint writer", "", "hint writer bootstrap failed"},
	{"[evs]not ready: the authorization cache", "", "authorization cache bootstrap failed"},
	{"[evs]not ready: the authorization cache:", "no key event subscription for", "Redis ACL subscription was not acknowledged"},
	{"[env]", "/config/redis.yml[max_connections]", "Redis pool bounds loaded"},
	{"[env]", "/vault/redis.yml[authority]", "Redis endpoint loaded"},
	{"[env]", "/vault/redis.yml[db]", "Redis database loaded"},
	{"Unexpected error:", "redis.yml", "Redis profile resolution panicked"},
	{"Unexpected error:", "(*redisKeyEvents).startSubscribe", "Redis subscription setup panicked"},
	{"redis:", "connection pool: failed to dial", "Redis dial failed"},
	{"[evs]not ready: ", "sidecar.yml's evs gate", "EVS block count missing"},
	{"[evs]not ready: ", "", "host bootstrap refused"},
	{"[evs]not ready without ", "", "host dependency missing"},
	{"[evs]not ready (", "", "stock readiness deadline reached"},
	{"[filecluster]", "admin info not read:", "file-cluster admin probe failed"},
	{"[filecluster]", "sentinel not read:", "file-cluster sentinel probe failed"},
	{"[filecluster]", "pools, so it takes no write", "file-cluster pool count refused"},
	{"[clock]sure, offset", "", "clock sure"},
	{"[clock]unsure", "", "clock unsure"},
	{"panic: ", "", "child panic reported"},
}

// Consumes the child's streams without retaining raw lines. Only stage labels may reach the test output.
type life6EvsStartupLog struct {
	stateLock   sync.Mutex
	linePrefix  [2048]byte
	prefixCount int
	seen        [len(life6EvsStartupStages)]bool
}

func (self *life6EvsStartupLog) Write(data []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	byteCount := len(data)
	for len(data) > 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		self.prefixCount += copy(self.linePrefix[self.prefixCount:], line)
		if complete {
			prefix := self.linePrefix[:self.prefixCount]
			for index, stage := range life6EvsStartupStages {
				if bytes.Contains(prefix, []byte(stage.component)) && bytes.Contains(prefix, []byte(stage.message)) {
					self.seen[index] = true
				}
			}
			clear(prefix)
			self.prefixCount = 0
		}
		data = rest
	}
	return byteCount, nil
}

func (self *life6EvsStartupLog) stages() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var stages []string
	for index, stage := range life6EvsStartupStages {
		if self.seen[index] {
			stages = append(stages, stage.stage)
		}
	}
	return stages
}

// Counts only the genuine quota bridge's over-limit route. Headers, payloads and transport errors stay private.
type life6EvsQuotaStartup struct {
	stateLock     sync.Mutex
	requestCount  int
	responseCount int
	okCount       int
	status        int
}

func (self *life6EvsQuotaStartup) requested() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.requestCount++
}

func (self *life6EvsQuotaStartup) record(status int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.responseCount++
	if status == http.StatusOK {
		self.okCount++
	}
	self.status = status
}

func (self *life6EvsQuotaStartup) summary() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return fmt.Sprintf("since setup (requests %d, completed %d, HTTP 200 %d, last status %d)",
		self.requestCount, self.responseCount, self.okCount, self.status)
}
