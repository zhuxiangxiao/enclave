package unboxexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestSpoolTransport_AutoFallbackWhenSocketUnavailable(t *testing.T) {
	tmpDir := shortSocketTempDir(t)
	sockPath := filepath.Join(tmpDir, "fallback.sock")

	srv := NewServer(sockPath, allowAll())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer func() {
		_ = srv.Stop()
		srv.Wait()
	}()

	// Simulate an inaccessible/unroutable Unix socket (e.g. blocked by sandbox or cross-VM bind mount)
	// while keeping the companion .spool directory active.
	if err := os.Remove(sockPath); err != nil {
		t.Fatalf("failed to remove socket for fallback simulation: %v", err)
	}

	resp, err := SendRequest(sockPath, &ExecRequest{
		Command: "sh",
		Args:    []string{"-c", "echo fallback_stdout; echo fallback_stderr >&2; exit 7"},
	})
	if err != nil {
		t.Fatalf("expected seamless spool fallback, got error: %v", err)
	}
	if resp.Stdout != "fallback_stdout\n" {
		t.Errorf("expected stdout %q, got %q", "fallback_stdout\n", resp.Stdout)
	}
	if resp.Stderr != "fallback_stderr\n" {
		t.Errorf("expected stderr %q, got %q", "fallback_stderr\n", resp.Stderr)
	}
	if resp.ExitCode != 7 {
		t.Errorf("expected exit code 7, got %d", resp.ExitCode)
	}
}

func TestSpoolTransport_ForcedEnvAndAllowlist(t *testing.T) {
	tmpDir := shortSocketTempDir(t)
	sockPath := filepath.Join(tmpDir, "forced.sock")

	allowed := []*regexp.Regexp{regexp.MustCompile("^echo ")}
	srv := NewServer(sockPath, allowed)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer func() {
		_ = srv.Stop()
		srv.Wait()
	}()

	t.Setenv("ENCLAVE_UNBOXEXEC_TRANSPORT", "spool")

	// Allowed command succeeds over spool
	respOK, err := SendRequest(sockPath, &ExecRequest{
		Command: "echo",
		Args:    []string{"spool-ok"},
	})
	if err != nil {
		t.Fatalf("SendRequest over spool failed: %v", err)
	}
	if respOK.Error != "" || respOK.Stdout != "spool-ok\n" {
		t.Fatalf("unexpected response: %+v", respOK)
	}

	// Disallowed command is rejected by the exact same allowlist
	respDenied, err := SendRequest(sockPath, &ExecRequest{
		Command: "uname",
		Args:    []string{"-a"},
	})
	if err != nil {
		t.Fatalf("SendRequest over spool failed: %v", err)
	}
	if !strings.Contains(respDenied.Error, "command not allowed") {
		t.Fatalf("expected command not allowed error, got: %+v", respDenied)
	}
}

func TestSpoolTransport_RealTimeIncrementalStreaming(t *testing.T) {
	tmpDir := shortSocketTempDir(t)
	sockPath := filepath.Join(tmpDir, "stream.sock")

	srv := NewServer(sockPath, allowAll())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer func() {
		_ = srv.Stop()
		srv.Wait()
	}()

	t.Setenv("ENCLAVE_UNBOXEXEC_TRANSPORT", "spool")

	var liveOut, liveErr syncBuffer
	done := make(chan error, 1)

	go func() {
		_, err := SendRequestStream(ctx, sockPath, &ExecRequest{
			Command: "sh",
			Args:    []string{"-c", "echo chunk1; sleep 0.6; echo chunk2"},
			Timeout: 10,
		}, &liveOut, &liveErr)
		done <- err
	}()

	// Verify chunk1 arrives BEFORE the 0.6s sleep completes!
	deadline := time.Now().Add(450 * time.Millisecond)
	sawEarlyChunk := false
	for time.Now().Before(deadline) {
		if strings.Contains(liveOut.String(), "chunk1\n") && !strings.Contains(liveOut.String(), "chunk2") {
			sawEarlyChunk = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !sawEarlyChunk {
		t.Fatalf("expected chunk1 to stream incrementally before completion; got so far: %q", liveOut.String())
	}

	if err := <-done; err != nil {
		t.Fatalf("SendRequestStream failed: %v", err)
	}
	if got := liveOut.String(); got != "chunk1\nchunk2\n" {
		t.Errorf("expected exact streamed output %q, got %q", "chunk1\nchunk2\n", got)
	}
}

func TestSpoolTransport_ClientCancelTerminatesSubprocess(t *testing.T) {
	tmpDir := shortSocketTempDir(t)
	sockPath := filepath.Join(tmpDir, "cancel.sock")
	markerFile := filepath.Join(tmpDir, "should_not_exist")

	srv := NewServer(sockPath, allowAll())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer func() {
		_ = srv.Stop()
		srv.Wait()
	}()

	t.Setenv("ENCLAVE_UNBOXEXEC_TRANSPORT", "spool")

	reqCtx, reqCancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer reqCancel()

	_, err := SendRequestStream(reqCtx, sockPath, &ExecRequest{
		Command: "sh",
		Args:    []string{"-c", fmt.Sprintf("sleep 2 && touch %q", markerFile)},
		Timeout: 30,
	}, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Wait briefly and confirm the cancelled subprocess did NOT continue to touch markerFile
	time.Sleep(400 * time.Millisecond)
	if _, statErr := os.Stat(markerFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected cancelled server subprocess to terminate before touching marker file")
	}
}

func TestSpoolTransport_ConcurrentRequestsAndCleanup(t *testing.T) {
	tmpDir := shortSocketTempDir(t)
	sockPath := filepath.Join(tmpDir, "concurrent.sock")

	srv := NewServer(sockPath, allowAll())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}

	t.Setenv("ENCLAVE_UNBOXEXEC_TRANSPORT", "spool")

	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := fmt.Sprintf("spool-worker-%d", id)
			var out syncBuffer
			resp, err := SendRequestStream(ctx, sockPath, &ExecRequest{
				Command: "echo",
				Args:    []string{msg},
			}, &out, nil)
			if err != nil {
				t.Errorf("worker %d failed: %v", id, err)
				return
			}
			if resp.Stdout != msg+"\n" || out.String() != msg+"\n" {
				t.Errorf("worker %d mismatched output: resp=%q stream=%q", id, resp.Stdout, out.String())
			}
		}(i)
	}
	wg.Wait()

	// All per-request job directories must be cleaned up after completion
	jobsEntries, err := os.ReadDir(filepath.Join(srv.SpoolPath, "jobs"))
	if err != nil {
		t.Fatalf("failed to read jobs dir: %v", err)
	}
	if len(jobsEntries) != 0 {
		t.Errorf("expected 0 leftover job dirs, found %d", len(jobsEntries))
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("failed to stop server: %v", err)
	}
	srv.Wait()

	if _, err := os.Stat(srv.SpoolPath); !os.IsNotExist(err) {
		t.Errorf("expected spool directory %s to be removed on server stop", srv.SpoolPath)
	}
}

func TestSpoolTransport_MacOSDenyNetworkSandboxE2E(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec network-deny E2E test runs only on macOS")
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec not found")
	}

	// Verify we are not already inside an outer sandbox that forbids nested sandbox-exec
	probe := exec.Command("sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	if err := probe.Run(); err != nil {
		t.Skipf("skipping nested sandbox-exec test inside outer sandbox: %v", err)
	}

	// Use /tmp directly so Seatbelt path rules on /private/tmp match cleanly
	baseDir, err := os.MkdirTemp("/tmp", "enclave-deny-net-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(baseDir)

	sockPath := filepath.Join(baseDir, "proxy.sock")
	srv := NewServer(sockPath, allowAll())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer func() {
		_ = srv.Stop()
		srv.Wait()
	}()

	// Re-exec the test binary's helper subprocess inside a strict `(deny network*)` Seatbelt sandbox
	// identical to Gemini Desktop's approval-free `RequiresNetworkAccess: false` profile!
	profile := `(version 1)
(allow default)
(deny network*)
`
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	sub := exec.CommandContext(
		ctx,
		"sandbox-exec",
		"-p", profile,
		testBin,
		"-test.run=^TestSpoolTransport_SandboxedClientHelper$",
	)
	sub.Env = append(os.Environ(),
		"ENCLAVE_TEST_SANDBOX_HELPER=1",
		"ENCLAVE_TEST_SOCK="+sockPath,
	)
	out, err := sub.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed client helper failed under (deny network*): %v\noutput: %s", err, string(out))
	}
	if !strings.Contains(string(out), "SANDBOX_FALLBACK_OK:hello-from-host") {
		t.Fatalf("unexpected helper output: %s", string(out))
	}
}

func TestSpoolTransport_SandboxedClientHelper(t *testing.T) {
	if os.Getenv("ENCLAVE_TEST_SANDBOX_HELPER") != "1" {
		return
	}
	sockPath := os.Getenv("ENCLAVE_TEST_SOCK")
	var streamed bytes.Buffer
	resp, err := SendRequestStream(context.Background(), sockPath, &ExecRequest{
		Command: "echo",
		Args:    []string{"hello-from-host"},
	}, &streamed, nil)
	if err != nil {
		t.Fatalf("SendRequestStream inside (deny network*) failed: %v", err)
	}
	if resp.ExitCode != 0 || strings.TrimSpace(streamed.String()) != "hello-from-host" {
		t.Fatalf("unexpected response: %+v streamed=%q", resp, streamed.String())
	}
	fmt.Printf("SANDBOX_FALLBACK_OK:%s\n", strings.TrimSpace(streamed.String()))
}
