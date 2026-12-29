package herdr

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

type fakeRunner struct {
	calls     [][]string
	deadlines []time.Duration
	fn        func(args []string) ([]byte, int, error)
	stream    string
}

func (f *fakeRunner) Run(ctx context.Context, args ...string) (RunResult, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	var left time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	f.deadlines = append(f.deadlines, left)
	out, code, err := f.fn(args)
	return RunResult{Stdout: out, ExitCode: code, Started: !errors.Is(err, errNotStarted)}, err
}

func (f *fakeRunner) StartStream(_ context.Context, _ ...string) (io.ReadCloser, func() error, error) {
	return io.NopCloser(strings.NewReader(f.stream)), func() error { return nil }, nil
}

var errNotStarted = errors.New("exec failed")

func testConfig() config.HerdrConfig {
	return config.HerdrConfig{Template: "mr-fixer", AttachToSpace: true, CommandTimeout: time.Minute, SendTimeout: time.Hour}
}

func TestListOpenWorkspacesSkipsSubAgentsAndFixersAndUsesForegroundCWD(t *testing.T) {
	runner := &fakeRunner{
		fn: func(args []string) ([]byte, int, error) {
			if args[0] == "ls" {
				return []byte(`{"terminals":[
					{"address":"t1","cwd":"/old","state":"live"},
					{"address":"t2","cwd":"/repo","parent":"t1","state":"live"},
					{"address":"t3","cwd":"/repo","state":"live"},
					{"address":"t4","cwd":"/closed","state":"finished"}
				]}`), 0, nil
			}
			if args[0] == "get" && args[2] == "t1" {
				return []byte(`{"address":"t1","cwd":"/old","foreground":{"cwd":"/repo/live"},"labels":{"herdr.space":"sp1"},"state":"live"}`), 0, nil
			}
			if args[0] == "get" && args[2] == "t3" {
				return []byte(`{"address":"t3","cwd":"/repo","labels":{"mr.role":"fixer","herdr.space":"sp1"},"state":"live"}`), 0, nil
			}
			t.Fatalf("unexpected call: %v", args)
			return nil, 1, errors.New("unexpected")
		},
	}

	h := NewWithRunner(testConfig(), runner, nil)
	ws, err := h.ListOpenWorkspaces(context.Background())
	if err != nil {
		t.Fatalf("ListOpenWorkspaces: %v", err)
	}
	if len(ws) != 1 {
		t.Fatalf("expected 1 workspace, got %+v", ws)
	}
	if ws[0].CWD != "/repo/live" || ws[0].WorkspaceID != "sp1" {
		t.Fatalf("unexpected workspace: %+v", ws[0])
	}
}

func TestSendMessageGuardsStatus(t *testing.T) {
	cases := []struct {
		status  string
		wantErr error
	}{
		{status: "idle", wantErr: nil},
		{status: "done", wantErr: nil},
		{status: "working", wantErr: ports.ErrAgentBusy},
		{status: "blocked", wantErr: ports.ErrAgentBlocked},
		{status: "error", wantErr: ports.ErrAgentBlocked},
		{status: "starting", wantErr: ports.ErrAgentBusy},
	}

	for _, tc := range cases {
		runner := &fakeRunner{
			fn: func(args []string) ([]byte, int, error) {
				if args[0] == "get" {
					return []byte(`{"address":"t9","cwd":"/repo","state":"live","status":{"app":"claude-code","state":"` + tc.status + `"}}`), 0, nil
				}
				if args[0] == "send" {
					return []byte(`{"sent":true}`), 0, nil
				}
				return nil, 1, errors.New("unexpected")
			},
		}
		h := NewWithRunner(testConfig(), runner, nil)
		err := h.SendMessage(context.Background(), "t9", "fix this")
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("status=%s: got err=%v, want %v", tc.status, err, tc.wantErr)
		}
	}
}

func TestSpawnFixerArgsAndOutcomes(t *testing.T) {
	key := domain.FixerKey{Forge: "gitlab", Host: "gitlab.example.com", ProjectPath: "org/app", MRIID: 12}
	failed := errors.New("failed")
	session := `{"address":"t50","cwd":"/repo","state":"live"}`
	cases := []struct {
		name     string
		out      string
		code     int
		err      error
		wantSess bool
		wantErr  error
	}{
		{name: "sent", out: `{"address":"t50","first_message":{"sent":true}}`, wantSess: true},
		{name: "not sent", out: `{"address":"t50","first_message":{"sent":false,"reason":"trust dialog"}}`, wantSess: true, wantErr: ports.ErrNotDelivered},
		{name: "garbage", out: "usage", wantErr: ports.ErrDeliveryUncertain},
		{name: "killed without output", code: -1, err: failed, wantErr: ports.ErrDeliveryUncertain},
		{name: "killed with output", out: session, code: -1, err: failed, wantSess: true, wantErr: ports.ErrDeliveryUncertain},
		{name: "exit code", code: 1, err: failed, wantErr: failed},
		{name: "not started", code: -1, err: errNotStarted, wantErr: errNotStarted},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{fn: func([]string) ([]byte, int, error) { return []byte(tc.out), tc.code, tc.err }}
			h := NewWithRunner(testConfig(), runner, nil)
			sess, err := h.SpawnFixer(context.Background(), domain.SpawnRequest{Key: key, CWD: "/repo", InitialMsg: "-hello"})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if (sess != nil) != tc.wantSess {
				t.Fatalf("unexpected session: %+v", sess)
			}
			if tc.wantErr == failed && errors.Is(err, ports.ErrDeliveryUncertain) {
				t.Fatalf("expected plain error, got %v", err)
			}

			args := runner.calls[0]
			if got := args[len(args)-3:]; !slices.Equal(got, []string{"--", "mr-fixer", "-hello"}) {
				t.Fatalf("unexpected positional args: %v", got)
			}
			name := args[slices.Index(args, "--name")+1]
			if name != "mr-12-"+key.ShortHash()[:8] {
				t.Fatalf("unexpected name: %s", name)
			}
			if runner.deadlines[0] <= time.Minute {
				t.Fatalf("run must use the send timeout, got %s", runner.deadlines[0])
			}
		})
	}
}

func TestSendMessageDeliveryErrors(t *testing.T) {
	failed := errors.New("failed")
	cases := []struct {
		name    string
		code    int
		err     error
		wantErr error
	}{
		{name: "blocked", code: 9, err: failed, wantErr: ports.ErrAgentBlocked},
		{name: "busy", code: 10, err: failed, wantErr: ports.ErrAgentBusy},
		{name: "not found", code: 3, err: failed, wantErr: ports.ErrAgentGone},
		{name: "finished", code: 11, err: failed, wantErr: ports.ErrAgentGone},
		{name: "killed", code: -1, err: failed, wantErr: ports.ErrDeliveryUncertain},
		{name: "other exit", code: 1, err: failed, wantErr: ports.ErrDeliveryUncertain},
		{name: "not started", code: -1, err: errNotStarted, wantErr: errNotStarted},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{fn: func(args []string) ([]byte, int, error) {
				if args[0] == "get" {
					return []byte(`{"address":"t9","state":"live","status":{"state":"idle"}}`), 0, nil
				}
				return nil, tc.code, tc.err
			}}
			h := NewWithRunner(testConfig(), runner, nil)
			err := h.SendMessage(context.Background(), "t9", "-hello")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == errNotStarted && errors.Is(err, ports.ErrDeliveryUncertain) {
				t.Fatalf("expected plain error, got %v", err)
			}
			if !slices.Equal(runner.calls[1], []string{"send", "--json", "--", "t9", "-hello"}) {
				t.Fatalf("unexpected args: %v", runner.calls[1])
			}
			if runner.deadlines[0] <= 0 || runner.deadlines[0] > time.Minute || runner.deadlines[1] <= time.Minute {
				t.Fatalf("unexpected timeouts: %v", runner.deadlines)
			}
		})
	}
}

func TestFindFixerSkipsFailingTerminal(t *testing.T) {
	broken := errors.New("broken")
	healthy := true
	runner := &fakeRunner{fn: func(args []string) ([]byte, int, error) {
		switch {
		case args[0] == "ls":
			return []byte(`{"terminals":[{"address":"t1","state":"live"},{"address":"t2","state":"live"}]}`), 0, nil
		case args[2] == "t2" && healthy:
			return []byte(`{"address":"t2","state":"live"}`), 0, nil
		}
		return nil, 1, broken
	}}
	h := NewWithRunner(testConfig(), runner, nil)

	sess, err := h.FindFixer(context.Background(), domain.FixerKey{})
	if err != nil || sess == nil || sess.ID != "t2" {
		t.Fatalf("got sess=%+v err=%v", sess, err)
	}
	healthy = false
	if _, err := h.FindFixer(context.Background(), domain.FixerKey{}); !errors.Is(err, broken) {
		t.Fatalf("got err=%v, want broken", err)
	}
}

func TestDecodeEventLine(t *testing.T) {
	changed := domain.HarnessEvent{Kind: domain.EventWorkspaceChanged}
	event := func(kind string) string {
		return `{"jsonrpc":"2.0","method":"event","params":{"data":{},"seq":437,"terminal":"t88","type":"` + kind + `"}}`
	}
	exited := []domain.HarnessEvent{{Kind: domain.EventAgentExited, AgentID: "t88"}, changed}
	cases := []struct {
		line string
		want []domain.HarnessEvent
	}{
		{line: `{"channel":null,"seq":460,"terminals":[{"address":"t22","cwd":"/repo","foreground":{},"labels":{},"state":"live","status":{"app":"antigravity","state":"done"}}]}`, want: []domain.HarnessEvent{changed}},
		{line: `{"jsonrpc":"2.0","method":"event","params":{"data":{"records":{},"reported":true,"status":{"app":"claude-code","msg":"...","state":"working"},"status_ms":1798513403544},"seq":437,"terminal":"t88","type":"status"}}`, want: []domain.HarnessEvent{{Kind: domain.EventAgentStatus, AgentID: "t88", Status: domain.AgentStatusWorking}}},
		{line: `{"jsonrpc":"2.0","method":"heartbeat","params":{"seq":438}}`},
		{line: `{"jsonrpc":"2.0","method":"missed","params":{}}`, want: []domain.HarnessEvent{changed}},
		{line: event("finished"), want: exited},
		{line: event("removed"), want: exited},
		{line: event("lost"), want: exited},
		{line: event("created"), want: []domain.HarnessEvent{changed}},
		{line: event("restarted"), want: []domain.HarnessEvent{changed}},
		{line: event("labels"), want: []domain.HarnessEvent{changed}},
		{line: event("turn")},
		{line: event("title")},
		{line: event("size")},
		{line: event("keep")},
		{line: event("doc")},
		{line: "not json"},
	}

	h := NewWithRunner(testConfig(), &fakeRunner{}, nil)
	for _, tc := range cases {
		if got := h.decodeEventLine([]byte(tc.line)); !slices.Equal(got, tc.want) {
			t.Errorf("line %s: got %+v, want %+v", tc.line, got, tc.want)
		}
	}
}

func TestSubscribeEventsDeliversAndCloses(t *testing.T) {
	runner := &fakeRunner{stream: `{"seq":1,"terminals":[]}` + "\n"}
	h := NewWithRunner(testConfig(), runner, nil)
	ctx, cancel := context.WithCancel(context.Background())
	events, err := h.SubscribeEvents(ctx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	if ev := <-events; ev.Kind != domain.EventWorkspaceChanged {
		t.Fatalf("unexpected event: %+v", ev)
	}
	cancel()
	for range events {
	}
}

func TestDiagnose(t *testing.T) {
	runner := &fakeRunner{fn: func(args []string) ([]byte, int, error) {
		if args[0] == "--version" {
			return []byte("hc 0.1.23\n"), 0, nil
		}
		return []byte(`{"templates":[{"name":"mr-fixer","command":"claude"}]}`), 0, nil
	}}
	cfg := testConfig()
	diags := NewWithRunner(cfg, runner, nil).Diagnose(context.Background())
	if len(diags) != 2 || diags[0].Err != nil || diags[0].Detail != "hc 0.1.23" || diags[1].Err != nil {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	cfg.Template = "missing"
	if diags := NewWithRunner(cfg, runner, nil).Diagnose(context.Background()); diags[1].Err == nil {
		t.Fatalf("expected missing template error: %+v", diags)
	}
}

func TestExecRunnerDistinguishesNotStartedFromKilled(t *testing.T) {
	res, err := (&ExecRunner{Bin: "/nonexistent/hc"}).Run(context.Background(), "ls")
	if err == nil || res.Started {
		t.Fatalf("expected not started, got %+v %v", res, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, err = (&ExecRunner{Bin: "sleep"}).Run(ctx, "5")
	if !errors.Is(err, context.DeadlineExceeded) || !res.Started || res.ExitCode != -1 {
		t.Fatalf("expected killed, got %+v %v", res, err)
	}
}
