package herdr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

const waitDelay = time.Second

type RunResult struct {
	Stdout   []byte
	Started  bool
	ExitCode int
}

type Runner interface {
	Run(ctx context.Context, args ...string) (RunResult, error)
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

func (r *ExecRunner) Run(ctx context.Context, args ...string) (RunResult, error) {
	cmd := exec.CommandContext(ctx, r.binary(), args...)
	cmd.WaitDelay = waitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return RunResult{ExitCode: -1}, fmt.Errorf("start hc %s: %w", r.subcommand(args), err)
	}
	err := cmd.Wait()
	res := RunResult{Stdout: stdout.Bytes(), Started: true, ExitCode: cmd.ProcessState.ExitCode()}
	if err == nil || (errors.Is(err, exec.ErrWaitDelay) && res.ExitCode == 0) {
		return res, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = errors.Join(ctxErr, err)
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	return res, fmt.Errorf("hc %s (exit %d): %w: %s", r.subcommand(args), res.ExitCode, err, msg)
}

func (r *ExecRunner) subcommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func (r *ExecRunner) StartStream(ctx context.Context, args ...string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, r.binary(), args...)
	cmd.WaitDelay = waitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	wait := func() error {
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("hc %s: %w: %s", r.subcommand(args), err, strings.TrimSpace(stderr.String()))
		}
		return nil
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

type templatesResponse struct {
	Templates []templateInfo `json:"templates"`
}

type templateInfo struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

type eventLine struct {
	Method    string          `json:"method"`
	Params    eventParams     `json:"params"`
	Terminals json.RawMessage `json:"terminals"`
}

type eventParams struct {
	Type     string    `json:"type"`
	Terminal string    `json:"terminal"`
	Data     eventData `json:"data"`
}

type eventData struct {
	Status *statusInfo `json:"status"`
}
