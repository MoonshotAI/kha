//go:build !windows

package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func processExited(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	// In containers where PID 1 does not reap orphaned children, a terminated
	// descendant stays in zombie ('Z') state even though it is no longer running.
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	idx := strings.LastIndexByte(string(stat), ')')
	if idx < 0 || idx+2 >= len(stat) {
		return false
	}
	state := stat[idx+2]
	return state == 'Z' || state == 'X'
}

func TestBashTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := fmt.Sprintf("sleep 30 & pid=$!; printf '%%d\\n' \"$pid\" > %q; wait", pidFile)
	call := bashTestCall(t, fmt.Sprintf(`{"command":%q}`, cmd))

	res, err := NewExecutor(400*time.Millisecond).Execute(t.Context(), call)
	if err != nil {
		t.Fatalf("timeout should return IsError, got Go error: %v", err)
	}
	if !res.IsError || !strings.Contains(onlyText(t, res.Content), "timed out") {
		t.Fatalf("expected timeout error, got %+v", res)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read background child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(raw), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	deadline := time.Now().Add(2 * time.Second)
	for {
		if processExited(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child process %d survived bash timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
