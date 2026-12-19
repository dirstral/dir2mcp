//go:build windows

package tests

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/tests/testutil"
)

// TestLibreOfficeExtract_WindowsTimeoutKillsTree checks the Windows timeout
// path. On Windows soffice.exe starts soffice.bin as a separate process, so a
// timeout must stop the whole process tree. The fake launcher waits for a
// second copy of this test binary to avoid a PowerShell cold start racing
// the extraction deadline on busy Windows runners.
func TestLibreOfficeExtract_WindowsTimeoutKillsTree(t *testing.T) {
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "soffice-child" {
		pidFile := os.Getenv("DIR2MCP_TEST_SOFFICE_CHILD_PID")
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := testutil.TempDir(t)
	pidFile := filepath.Join(dir, "child.pid")
	launcher := filepath.Join(dir, "soffice.cmd")
	script := "@echo off\r\n" +
		"\"%DIR2MCP_TEST_SOFFICE_EXE%\" -test.run=\"^TestLibreOfficeExtract_WindowsTimeoutKillsTree$\" -- soffice-child\r\n"
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIR2MCP_TEST_SOFFICE_EXE", exe)
	t.Setenv("DIR2MCP_TEST_SOFFICE_CHILD_PID", pidFile)

	_, err = ingest.NewLibreOfficeExtractor("", launcher, "", 8*time.Second).Extract(context.Background(), "slow.doc", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "libreoffice extraction timed out") {
		t.Fatalf("Extract error = %v, want the libreoffice timeout", err)
	}
	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("the fake launcher did not record its child PID before the timeout: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatalf("bad child PID %q: %v", raw, convErr)
	}
	deadline := time.Now().Add(10 * time.Second)
	for windowsProcessRunning(t, pid) {
		if time.Now().After(deadline) {
			_ = exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid)).Run()
			t.Fatalf("child process %d survived the timeout; the process tree was not stopped", pid)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// windowsProcessRunning reports whether pid is listed by tasklist.
func windowsProcessRunning(t *testing.T, pid int) bool {
	t.Helper()
	out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH", "/FO", "CSV").Output()
	if err != nil {
		t.Fatalf("tasklist: %v", err)
	}
	return strings.Contains(string(out), "\""+strconv.Itoa(pid)+"\"")
}
