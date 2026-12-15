//go:build unix

package tests

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/tests/testutil"
)

// TestDaemonLifecycle_UpForksThenDownStops drives the full fork → poll →
// stop loop end-to-end against a freshly built dir2mcp binary. Gated under
// RUN_INTEGRATION_TESTS=1 because it shells out, binds a TCP port, and
// shells back through the OS process group machinery — none of which fits
// the unit-test budget. Set the env to run.
//
// The test does NOT need Mistral credentials: dir2mcp.up only requires a
// valid Mistral key for OCR/embedding paths, and on a fresh empty corpus
// the embed worker never gets called before we shut down.
func TestDaemonLifecycle_UpForksThenDownStops(t *testing.T) {
	if os.Getenv("RUN_INTEGRATION_TESTS") != "1" {
		t.Skip("set RUN_INTEGRATION_TESTS=1 to exercise the daemon lifecycle")
	}
	bin := buildDir2mcpBinary(t)
	root := testutil.TempDir(t)
	stateDir := filepath.Join(root, ".dir2mcp")
	logPath := filepath.Join(stateDir, "server.log")
	pidPath := filepath.Join(stateDir, "server.pid")
	connPath := filepath.Join(stateDir, "connection.json")

	env := append(os.Environ(),
		"MISTRAL_API_KEY=test-key",
		"DIR2MCP_AUTH_TOKEN=",
	)

	pid := runDaemonUp(t, bin, root, env, pidPath)
	verifyDaemonArtifacts(t, pid, connPath, logPath)
	runDaemonDown(t, bin, root, env, pid, pidPath)
	verifyDownIsNoop(t, bin, root, env)
}

func runDaemonUp(t *testing.T, bin, root string, env []string, pidPath string) int {
	t.Helper()
	// A fatal assertion before the explicit down must not leave the child
	// running after the test removes its state directory.
	t.Cleanup(func() {
		if _, err := os.Stat(pidPath); os.IsNotExist(err) {
			return
		}
		down := exec.Command(bin, "down")
		down.Dir, down.Env = root, env
		if out, err := runWithDeadline(down, 15*time.Second); err != nil {
			t.Errorf("clean up test daemon: %v\n%s", err, out)
		}
	})
	upCmd := exec.Command(bin, "up", "--daemon", "--listen", "127.0.0.1:0")
	upCmd.Dir = root
	upCmd.Env = env
	upOut, err := runWithDeadline(upCmd, 30*time.Second)
	if err != nil {
		t.Fatalf("dir2mcp up failed: %v\n%s", err, upOut)
	}
	if !strings.Contains(upOut, "daemon") {
		t.Errorf("up stdout should mention daemon mode, got: %s", upOut)
	}
	pidRaw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	// A second line may carry a start token for PID reuse detection (#665).
	first, _, _ := strings.Cut(string(pidRaw), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil {
		t.Fatalf("parse pid file %q: %v", string(pidRaw), err)
	}
	if pid <= 0 {
		t.Fatalf("non-positive daemon pid %d", pid)
	}
	return pid
}

func verifyDaemonArtifacts(t *testing.T, pid int, connPath, logPath string) {
	t.Helper()
	if !pidAlive(pid) {
		t.Fatalf("daemon pid %d not alive after up", pid)
	}
	if _, err := os.Stat(connPath); err != nil {
		t.Errorf("connection.json missing: %v", err)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("server.log missing: %v", err)
	}
}

func runDaemonDown(t *testing.T, bin, root string, env []string, pid int, pidPath string) {
	t.Helper()
	downCmd := exec.Command(bin, "down")
	downCmd.Dir = root
	downCmd.Env = env
	downOut, err := runWithDeadline(downCmd, 15*time.Second)
	if err != nil {
		t.Fatalf("dir2mcp down failed: %v\n%s", err, downOut)
	}
	if !strings.Contains(downOut, "stopped") {
		t.Errorf("down stdout should report stopped, got: %s", downOut)
	}
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if pidAlive(pid) {
		t.Errorf("daemon pid %d still alive after down", pid)
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Errorf("pid file should be removed after down; stat err=%v", err)
	}
}

func verifyDownIsNoop(t *testing.T, bin, root string, env []string) {
	t.Helper()
	downAgain := exec.Command(bin, "down")
	downAgain.Dir = root
	downAgain.Env = env
	out2, err := runWithDeadline(downAgain, 5*time.Second)
	if err != nil {
		t.Fatalf("second dir2mcp down failed: %v\n%s", err, out2)
	}
	if !strings.Contains(out2, "no dir2mcp daemon registered") {
		t.Errorf("second down should report no-daemon, got: %s", out2)
	}
}

// buildDir2mcpBinary builds ./cmd/dir2mcp from the repo root with `go build`
// into a fresh per-test temp dir and returns the absolute path of the binary.
// The test fails at once when the build does not succeed.
func buildDir2mcpBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(testutil.TempDir(t), "dir2mcp")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/dir2mcp")
	cmd.Dir = repoRootForTest(t)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build dir2mcp: %v\n%s", err, out)
	}
	return bin
}

func repoRootForTest(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get cwd: %v", err)
	}
	// tests/cli is two levels below the repo root.
	root, err := filepath.Abs(filepath.Join(wd, "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func runWithDeadline(cmd *exec.Cmd, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd2 := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	cmd2.Dir = cmd.Dir
	cmd2.Env = cmd.Env
	out, err := cmd2.CombinedOutput()
	return string(out), err
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// TestDaemonLifecycle_BindBusyReportsClearError covers the most common
// real-world startup failure for the daemon path: another process is
// holding the port we asked for. The child fails fast inside its
// net.Listen, never writes connection.json or claims the pid file, and
// the parent must surface a "did not become ready" error pointing at
// the log rather than hanging until the readiness timeout.
func TestDaemonLifecycle_BindBusyReportsClearError(t *testing.T) {
	if os.Getenv("RUN_INTEGRATION_TESTS") != "1" {
		t.Skip("set RUN_INTEGRATION_TESTS=1 to exercise the daemon lifecycle")
	}
	// File is gated by //go:build unix; no Windows skip needed.
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold port: %v", err)
	}
	defer func() { _ = holder.Close() }()
	addr := holder.Addr().String()

	bin := buildDir2mcpBinary(t)
	root := testutil.TempDir(t)
	env := append(os.Environ(),
		"MISTRAL_API_KEY=test-key",
		"DIR2MCP_AUTH_TOKEN=",
	)

	cmd := exec.Command(bin, "up", "--daemon", "--listen", addr)
	cmd.Dir = root
	cmd.Env = env
	out, err := runWithDeadline(cmd, 30*time.Second)
	if err == nil {
		t.Fatalf("expected non-zero exit when port is busy; output=%s", out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("want bind failure (exit 4), got %v, output=%s", err, out)
	}
	if !strings.Contains(out, "exited before becoming ready") || !strings.Contains(out, "server.log") {
		t.Errorf("expected an early exit and the log path, got: %s", out)
	}
	if _, err := os.Stat(filepath.Join(root, ".dir2mcp", "server.pid")); !os.IsNotExist(err) {
		t.Errorf("pid file should not exist after failed bind; stat err=%v", err)
	}
}
