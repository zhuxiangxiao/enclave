package unboxexec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	spoolHeartbeatInterval  = 2 * time.Second
	spoolHeartbeatMaxAge    = 12 * time.Second
	spoolLivenessGraceAge   = 15 * time.Second
	spoolClaimTimeout       = 3 * time.Second
	spoolAbandonedJobMaxAge = 60 * time.Second
)

type dirWatcher struct {
	ch   <-chan struct{}
	stop func()
}

func newTickerDirWatcher(ctx context.Context, interval time.Duration) *dirWatcher {
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	notifyCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			close(stopCh)
		})
	}

	notifyCh <- struct{}{}

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				stopFn()
				return
			case <-stopCh:
				return
			case <-ticker.C:
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	return &dirWatcher{
		ch:   notifyCh,
		stop: stopFn,
	}
}

// SpoolPath derives the filesystem spool directory path corresponding to sockPath.
func SpoolPath(sockPath string) string {
	if sockPath == "" {
		return ""
	}
	return sockPath + ".spool"
}

type spoolServerMeta struct {
	PID             int   `json:"pid"`
	StartedAtUnixMS int64 `json:"started_at_unix_ms"`
}

func verifySafeDir(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink directory: %s", path)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", path)
	}
	if err := checkSameOwner(info); err != nil {
		return nil, err
	}
	return info, nil
}

func verifySafeFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink file: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	if err := checkSameOwner(info); err != nil {
		return nil, err
	}
	return info, nil
}

func isValidReqID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func makeReqID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d-%s", time.Now().UnixNano(), os.Getpid(), hex.EncodeToString(b[:])), nil
}

func writeAtomicJSON(destPath string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.%d.tmp", destPath, os.Getpid())
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func initSpoolDir(spoolDir string) error {
	if spoolDir == "" {
		return fmt.Errorf("spool path is empty")
	}
	if parent := filepath.Dir(spoolDir); parent != "" {
		if err := os.MkdirAll(parent, 0755); err != nil {
			return fmt.Errorf("failed to create spool parent directory %s: %w", parent, err)
		}
	}

	_ = os.RemoveAll(spoolDir)

	// Atomic leaf creation prevents TOCTOU pre-creation / symlink races in shared /tmp.
	if err := os.Mkdir(spoolDir, 0700); err != nil {
		return fmt.Errorf("failed to create spool directory %s: %w", spoolDir, err)
	}
	if err := os.Chmod(spoolDir, 0700); err != nil {
		_ = os.RemoveAll(spoolDir)
		return fmt.Errorf("failed to chmod spool directory %s: %w", spoolDir, err)
	}

	for _, sub := range []string{"req", "jobs"} {
		subDir := filepath.Join(spoolDir, sub)
		if err := os.Mkdir(subDir, 0700); err != nil {
			_ = os.RemoveAll(spoolDir)
			return fmt.Errorf("failed to create spool subdirectory %s: %w", subDir, err)
		}
		_ = os.Chmod(subDir, 0700)
	}

	meta := spoolServerMeta{
		PID:             os.Getpid(),
		StartedAtUnixMS: time.Now().UnixMilli(),
	}
	if err := writeAtomicJSON(filepath.Join(spoolDir, "server.json"), &meta); err != nil {
		_ = os.RemoveAll(spoolDir)
		return fmt.Errorf("failed to write spool metadata: %w", err)
	}

	if err := touchSpoolHeartbeat(spoolDir); err != nil {
		_ = os.RemoveAll(spoolDir)
		return fmt.Errorf("failed to write spool heartbeat: %w", err)
	}

	return nil
}

func touchSpoolHeartbeat(spoolDir string) error {
	if _, err := verifySafeDir(spoolDir); err != nil {
		return err
	}
	hbPath := filepath.Join(spoolDir, "heartbeat")
	now := time.Now()
	if _, err := verifySafeFile(hbPath); err == nil {
		if err := os.Chtimes(hbPath, now, now); err == nil {
			return nil
		}
	}
	tmpPath := fmt.Sprintf("%s.%d.tmp", hbPath, os.Getpid())
	if err := os.WriteFile(tmpPath, []byte(fmt.Sprintf("%d\n", now.UnixMilli())), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, hbPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// IsSpoolAlive checks whether a healthy proxy spool directory owned by the current UID is active.
func IsSpoolAlive(spoolDir string) bool {
	return isSpoolAliveWithMaxAge(spoolDir, spoolHeartbeatMaxAge)
}

func isSpoolAliveWithMaxAge(spoolDir string, maxAge time.Duration) bool {
	if spoolDir == "" {
		return false
	}
	if _, err := verifySafeDir(spoolDir); err != nil {
		return false
	}
	hbInfo, err := verifySafeFile(filepath.Join(spoolDir, "heartbeat"))
	if err != nil {
		return false
	}
	return time.Since(hbInfo.ModTime()) <= maxAge
}

func (s *Server) spoolHeartbeatLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(spoolHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			_ = touchSpoolHeartbeat(s.SpoolPath)
			s.sweepAbandonedSpoolJobs()
		}
	}
}

func (s *Server) sweepAbandonedSpoolJobs() {
	jobsDir := filepath.Join(s.SpoolPath, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isValidReqID(entry.Name()) {
			continue
		}
		jobDir := filepath.Join(jobsDir, entry.Name())
		respInfo, err := verifySafeFile(filepath.Join(jobDir, "resp.json"))
		if err == nil && time.Since(respInfo.ModTime()) > spoolAbandonedJobMaxAge {
			_ = os.RemoveAll(jobDir)
		}
	}
}

func (s *Server) spoolLoop() {
	defer s.wg.Done()

	reqDir := filepath.Join(s.SpoolPath, "req")
	jobsDir := filepath.Join(s.SpoolPath, "jobs")

	watcher := newDirWatcher(s.ctx, reqDir, 1*time.Second)
	defer watcher.stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-watcher.ch:
			s.drainSpoolRequests(reqDir, jobsDir)
		}
	}
}

func (s *Server) drainSpoolRequests(reqDir, jobsDir string) {
	if s.ctx.Err() != nil {
		return
	}

	entries, err := os.ReadDir(reqDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if s.ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		reqID := strings.TrimSuffix(name, ".json")
		if !isValidReqID(reqID) {
			continue
		}

		reqPath := filepath.Join(reqDir, name)
		if _, err := verifySafeFile(reqPath); err != nil {
			continue
		}

		jobDir := filepath.Join(jobsDir, reqID)
		if _, err := verifySafeDir(jobDir); err != nil {
			_ = os.Remove(reqPath)
			continue
		}

		claimedPath := filepath.Join(jobDir, "claimed.json")
		if err := os.Rename(reqPath, claimedPath); err != nil {
			// Another scan or client cancellation already moved/removed it.
			continue
		}

		// Safe to call s.wg.Add(1) here because spoolLoop itself holds 1 active count on s.wg.
		s.wg.Add(1)
		go s.handleSpoolJob(jobDir, claimedPath)
	}
}

func (s *Server) handleSpoolJob(jobDir, claimedPath string) {
	defer s.wg.Done()

	writeResp := func(resp *ExecResponse) {
		if _, err := verifySafeDir(jobDir); err != nil {
			return
		}
		_ = writeAtomicJSON(filepath.Join(jobDir, "resp.json"), resp)
	}

	if _, err := verifySafeFile(claimedPath); err != nil {
		return
	}
	rawReq, err := os.ReadFile(claimedPath)
	if err != nil {
		return
	}

	var req ExecRequest
	if err := json.Unmarshal(rawReq, &req); err != nil {
		writeResp(&ExecResponse{Error: fmt.Sprintf("failed to decode request: %v", err)})
		return
	}

	jobCtx, jobCancel := context.WithCancel(s.ctx)
	defer jobCancel()

	cancelWatcherDone := make(chan struct{})
	go func() {
		defer close(cancelWatcherDone)
		cancelPath := filepath.Join(jobDir, "cancel")
		w := newDirWatcher(jobCtx, jobDir, 100*time.Millisecond)
		defer w.stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-w.ch:
				if _, err := verifySafeFile(cancelPath); err == nil {
					jobCancel()
					return
				}
			}
		}
	}()

	var stdoutFile, stderrFile *os.File
	if _, err := verifySafeDir(jobDir); err == nil {
		stdoutFile, _ = os.OpenFile(filepath.Join(jobDir, "stdout.stream"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		stderrFile, _ = os.OpenFile(filepath.Join(jobDir, "stderr.stream"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	}

	var extraStdout, extraStderr io.Writer
	if stdoutFile != nil {
		extraStdout = stdoutFile
	}
	if stderrFile != nil {
		extraStderr = stderrFile
	}

	resp := executeCommandStreaming(jobCtx, &req, s.AllowedCommands, extraStdout, extraStderr)

	if stdoutFile != nil {
		_ = stdoutFile.Close()
	}
	if stderrFile != nil {
		_ = stderrFile.Close()
	}

	jobCancel()
	<-cancelWatcherDone

	writeResp(&resp)
}

func drainStreamFile(path string, offset *int64, dst io.Writer) {
	if dst == nil {
		return
	}
	if _, err := verifySafeFile(path); err != nil {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	if *offset > 0 {
		if _, err := f.Seek(*offset, io.SeekStart); err != nil {
			return
		}
	}
	n, _ := io.Copy(dst, f)
	if n > 0 {
		*offset += n
	}
}

func sendRequestViaSpool(
	ctx context.Context,
	spoolDir string,
	req *ExecRequest,
	stdoutWriter, stderrWriter io.Writer,
) (*ExecResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !IsSpoolAlive(spoolDir) {
		return nil, fmt.Errorf("failed to connect to daemon: proxy spool %s is not active", spoolDir)
	}

	reqID, err := makeReqID()
	if err != nil {
		return nil, fmt.Errorf("failed to generate request ID: %w", err)
	}

	jobDir := filepath.Join(spoolDir, "jobs", reqID)
	if err := os.Mkdir(jobDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create spool job directory: %w", err)
	}
	_ = os.Chmod(jobDir, 0700)
	defer func() {
		_ = os.RemoveAll(jobDir)
	}()

	watchInterval := 100 * time.Millisecond
	if stdoutWriter != nil || stderrWriter != nil {
		watchInterval = 50 * time.Millisecond
	}

	watcher := newDirWatcher(ctx, jobDir, watchInterval)
	defer watcher.stop()

	reqPath := filepath.Join(spoolDir, "req", reqID+".json")
	if err := writeAtomicJSON(reqPath, req); err != nil {
		return nil, fmt.Errorf("failed to submit spool request: %w", err)
	}

	stdoutStreamPath := filepath.Join(jobDir, "stdout.stream")
	stderrStreamPath := filepath.Join(jobDir, "stderr.stream")
	claimedPath := filepath.Join(jobDir, "claimed.json")
	respPath := filepath.Join(jobDir, "resp.json")

	var stdoutOffset, stderrOffset int64
	claimed := false
	claimTimer := time.NewTimer(spoolClaimTimeout)
	defer claimTimer.Stop()

	aliveTicker := time.NewTicker(2 * time.Second)
	defer aliveTicker.Stop()

	tryReadResponse := func() (*ExecResponse, bool, error) {
		drainStreamFile(stdoutStreamPath, &stdoutOffset, stdoutWriter)
		drainStreamFile(stderrStreamPath, &stderrOffset, stderrWriter)

		if _, err := verifySafeFile(respPath); err != nil {
			return nil, false, nil
		}
		rawResp, err := os.ReadFile(respPath)
		if err != nil {
			return nil, false, fmt.Errorf("failed to read spool response: %w", err)
		}
		var resp ExecResponse
		if err := json.Unmarshal(rawResp, &resp); err != nil {
			return nil, false, fmt.Errorf("failed to decode spool response: %w", err)
		}

		// Drain any final bytes written right before resp.json landed.
		drainStreamFile(stdoutStreamPath, &stdoutOffset, stdoutWriter)
		drainStreamFile(stderrStreamPath, &stderrOffset, stderrWriter)

		if stdoutWriter != nil && int64(len(resp.Stdout)) > stdoutOffset {
			_, _ = io.WriteString(stdoutWriter, resp.Stdout[stdoutOffset:])
			stdoutOffset = int64(len(resp.Stdout))
		}
		if stderrWriter != nil && int64(len(resp.Stderr)) > stderrOffset {
			_, _ = io.WriteString(stderrWriter, resp.Stderr[stderrOffset:])
			stderrOffset = int64(len(resp.Stderr))
		}

		return &resp, true, nil
	}

	for {
		select {
		case <-ctx.Done():
			_ = os.Remove(reqPath)
			_ = os.WriteFile(filepath.Join(jobDir, "cancel"), []byte("1"), 0600)
			// Give the daemon a brief window to terminate the subprocess cleanly before defer removes jobDir.
			deadline := time.Now().Add(200 * time.Millisecond)
			for time.Now().Before(deadline) {
				if _, err := os.Lstat(respPath); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			return nil, ctx.Err()

		case <-claimTimer.C:
			if !claimed {
				if resp, done, err := tryReadResponse(); err != nil || done {
					return resp, err
				}
				if _, err := verifySafeFile(claimedPath); err == nil {
					claimed = true
					continue
				}
				_ = os.Remove(reqPath)
				return nil, fmt.Errorf("failed to connect to daemon: proxy spool %s did not acknowledge request", spoolDir)
			}

		case <-aliveTicker.C:
			if resp, done, err := tryReadResponse(); err != nil || done {
				return resp, err
			}
			if !isSpoolAliveWithMaxAge(spoolDir, spoolLivenessGraceAge) {
				_ = os.Remove(reqPath)
				return nil, fmt.Errorf("daemon connection lost: proxy spool %s heartbeat expired", spoolDir)
			}

		case <-watcher.ch:
			if resp, done, err := tryReadResponse(); err != nil || done {
				return resp, err
			}
			if !claimed {
				if _, err := verifySafeFile(claimedPath); err == nil {
					claimed = true
				}
			}
		}
	}
}
