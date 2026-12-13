package unboxexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

// SendRequest connects to the daemon (via Unix socket, automatically falling back to the
// filesystem spool when socket connect is blocked by a sandbox) and sends an ExecRequest.
func SendRequest(sockPath string, req *ExecRequest) (*ExecResponse, error) {
	return SendRequestStream(context.Background(), sockPath, req, nil, nil)
}

// SendRequestStream sends an ExecRequest to the daemon and optionally streams stdout/stderr
// to the supplied writers (with real-time incremental streaming over the filesystem spool).
func SendRequestStream(
	ctx context.Context,
	sockPath string,
	req *ExecRequest,
	stdoutWriter, stderrWriter io.Writer,
) (*ExecResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	transport := strings.ToLower(strings.TrimSpace(os.Getenv("ENCLAVE_UNBOXEXEC_TRANSPORT")))
	explicitSpool := strings.TrimSpace(os.Getenv("ENCLAVE_UNBOXEXEC_SPOOL"))

	spoolDir := explicitSpool
	if spoolDir == "" {
		spoolDir = SpoolPath(sockPath)
	}

	switch transport {
	case "spool", "fs":
		return sendRequestViaSpool(ctx, spoolDir, req, stdoutWriter, stderrWriter)
	case "socket", "unix":
		return sendRequestViaSocket(ctx, sockPath, req, stdoutWriter, stderrWriter)
	}

	if explicitSpool != "" {
		return sendRequestViaSpool(ctx, spoolDir, req, stdoutWriter, stderrWriter)
	}

	resp, dialErr, err := trySendRequestViaSocket(ctx, sockPath, req, stdoutWriter, stderrWriter)
	if err == nil {
		return resp, nil
	}

	// Only fall back when the initial dial failed (never replay a request that was already sent!)
	if dialErr != nil && IsSpoolAlive(spoolDir) {
		return sendRequestViaSpool(ctx, spoolDir, req, stdoutWriter, stderrWriter)
	}

	return nil, err
}

func sendRequestViaSocket(
	ctx context.Context,
	sockPath string,
	req *ExecRequest,
	stdoutWriter, stderrWriter io.Writer,
) (*ExecResponse, error) {
	resp, _, err := trySendRequestViaSocket(ctx, sockPath, req, stdoutWriter, stderrWriter)
	return resp, err
}

func trySendRequestViaSocket(
	ctx context.Context,
	sockPath string,
	req *ExecRequest,
	stdoutWriter, stderrWriter io.Writer,
) (*ExecResponse, error, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, err, fmt.Errorf("failed to connect to daemon: %w", err)
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("failed to send request: %w", err)
	}

	var resp ExecResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("failed to read response: %w", err)
	}

	if stdoutWriter != nil && resp.Stdout != "" {
		_, _ = io.WriteString(stdoutWriter, resp.Stdout)
	}
	if stderrWriter != nil && resp.Stderr != "" {
		_, _ = io.WriteString(stderrWriter, resp.Stderr)
	}

	return &resp, nil, nil
}
