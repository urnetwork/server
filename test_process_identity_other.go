//go:build !darwin

// Names a test process so that another can tell whether it still runs, from
// /proc. A system without /proc names no boot, and its processes are not judged.
package server

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The running boot and this process's PID namespace, empty where unknown.
func readTestProcessBoot() (bootId string, pidNamespace string) {
	if boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		bootId = strings.TrimSpace(string(boot))
	}
	if namespace, err := os.Readlink("/proc/self/ns/pid"); err == nil {
		pidNamespace = namespace
	}
	return bootId, pidNamespace
}

// The state and start time (clock ticks after boot) of a process, from
// /proc/<pid>/stat. The command name may hold spaces and parentheses, so the
// fields are read after its last closing parenthesis.
func readTestProcessStat(pid int) (byte, uint64, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, err
	}
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return 0, 0, errors.New("malformed process stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 || len(fields[0]) != 1 {
		return 0, 0, errors.New("malformed process stat")
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return fields[0][0], start, nil
}
