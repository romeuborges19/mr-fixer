package herdr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

type Runner interface {
	Run(ctx context.Context, args ...string) ([]byte, int, error)
	StartStream(ctx context.Context, args ...string) (io.ReadCloser, func() error, error)
}

type ExecRunner struct {
	Bin string
}

func (r *ExecRunner) binary() string {
	if strings.TrimSpace(r.Bin) == "" {
		return "hc"
	}
	return r.Bin
}

func (r *ExecRunner) Run(ctx context.Context, args ...string) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, r.binary(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			return stdout.Bytes(), exitErr.ExitCode(), fmt.Errorf("hc %s (exit %d): %s", strings.Join(args, " "), exitErr.ExitCode(), msg)
		}
		return nil, -1, fmt.Errorf("hc %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), 0, nil
}

func (r *ExecRunner) StartStream(ctx context.Context, args ...string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, r.binary(), args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	wait := func() error {
		return cmd.Wait()
	}
	return stdout, wait, nil
}

type lsResponse struct {
	Terminals []lsTerminal `json:"terminals"`
}

type lsTerminal struct {
	Address string  `json:"address"`
	Agent   string  `json:"agent"`
	CWD     string  `json:"cwd"`
	Name    *string `json:"name"`
	Parent  *string `json:"parent"`
	State   string  `json:"state"`
	Status  *string `json:"status"`
}

type getTerminal struct {
	Address      string            `json:"address"`
	CWD          string            `json:"cwd"`
	Foreground   *foregroundInfo   `json:"foreground"`
	Labels       map[string]string `json:"labels"`
	Name         *string           `json:"name"`
	Parent       *string           `json:"parent"`
	State        string            `json:"state"`
	Status       *statusInfo       `json:"status"`
	FirstMessage *firstMessageInfo `json:"first_message"`
}

type foregroundInfo struct {
	CWD  string `json:"cwd"`
	Name string `json:"name"`
}

type statusInfo struct {
	App   string `json:"app"`
	State string `json:"state"`
	Title string `json:"title"`
}

type firstMessageInfo struct {
	Sent   bool    `json:"sent"`
	Reason *string `json:"reason"`
}
