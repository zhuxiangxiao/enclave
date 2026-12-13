package command

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"
	"github.com/zhuxiangxiao/enclave/v3/internal/sandbox"
	"github.com/zhuxiangxiao/enclave/v3/internal/unboxexec"
)

func UnboxexecCommand() *cli.Command {
	return &cli.Command{
		Name:  "unboxexec",
		Usage: "Execute a command outside the sandbox via the unboxexec daemon",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "socket",
				Aliases: []string{"s"},
				Usage:   "Path to proxy Unix Domain Socket (auto-falls back to <socket>.spool when socket dial is blocked)",
			},
			&cli.StringFlag{
				Name:    "dir",
				Aliases: []string{"C"},
				Usage:   "Working directory for the command",
			},
			&cli.IntFlag{
				Name:    "timeout",
				Aliases: []string{"t"},
				Usage:   "Timeout in seconds (default: 60)",
			},
			&cli.StringSliceFlag{
				Name:    "env",
				Aliases: []string{"e"},
				Usage:   "Environment variable in KEY=VALUE format (can be specified multiple times)",
			},
		},
		Action: unboxexecAction,
	}
}

func unboxexecAction(ctx context.Context, cmd *cli.Command) error {
	sockPath := sandbox.ResolveUnboxexecSocketPath(cmd.String("socket"))
	if sockPath == "" {
		return fmt.Errorf("ENCLAVE_UNBOXEXEC_SOCK is not set and default socket path could not be determined")
	}

	args := cmd.Args().Slice()
	if len(args) == 0 {
		return fmt.Errorf("no command specified")
	}

	// Build environment variables map from --env flags
	var envMap map[string]string
	envSlice := cmd.StringSlice("env")
	if len(envSlice) > 0 {
		envMap = make(map[string]string, len(envSlice))
		for _, e := range envSlice {
			k, v, ok := strings.Cut(e, "=")
			if !ok {
				return fmt.Errorf("invalid env format (expected KEY=VALUE): %s", e)
			}
			envMap[k] = v
		}
	}

	// Default working directory to current directory
	dir := cmd.String("dir")
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get current directory: %w", err)
		}
	}

	req := &unboxexec.ExecRequest{
		Command: args[0],
		Args:    args[1:],
		Env:     envMap,
		Dir:     dir,
		Timeout: int(cmd.Int("timeout")),
	}

	outW := cmd.Writer
	if outW == nil {
		outW = os.Stdout
	}
	errW := cmd.ErrWriter
	if errW == nil {
		errW = os.Stderr
	}

	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	resp, err := unboxexec.SendRequestStream(sigCtx, sockPath, req, outW, errW)
	if err != nil {
		return err
	}

	if resp.Error != "" {
		return fmt.Errorf("daemon error: %s", resp.Error)
	}

	if resp.ExitCode != 0 {
		return cli.Exit("", resp.ExitCode)
	}

	return nil
}
