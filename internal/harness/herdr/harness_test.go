package herdr

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

type fakeRunner struct {
	calls [][]string
	fn    func(args []string) ([]byte, int, error)
}

func (f *fakeRunner) Run(_ context.Context, args ...string) ([]byte, int, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	return f.fn(args)
}

func (f *fakeRunner) StartStream(_ context.Context, _ ...string) (io.ReadCloser, func() error, error) {
	return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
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

	h := NewWithRunner(config.HerdrConfig{Template: "mr-fixer", AttachToSpace: true}, runner, nil)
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
		h := NewWithRunner(config.HerdrConfig{Template: "mr-fixer"}, runner, nil)
		err := h.SendMessage(context.Background(), "t9", "fix this")
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("status=%s: got err=%v, want %v", tc.status, err, tc.wantErr)
		}
	}
}

func TestSpawnFixerReportsUncertainDelivery(t *testing.T) {
	runner := &fakeRunner{
		fn: func(args []string) ([]byte, int, error) {
			if args[0] != "run" {
				t.Fatalf("expected run, got %v", args)
			}
			return []byte(`{"address":"t50","cwd":"/repo","state":"live","first_message":{"sent":false,"reason":"trust dialog"}}`), 0, nil
		},
	}
	h := NewWithRunner(config.HerdrConfig{Template: "mr-fixer", AttachToSpace: true}, runner, nil)
	sess, err := h.SpawnFixer(context.Background(), domain.SpawnRequest{
		Key:         domain.FixerKey{Forge: "gitlab", Host: "gitlab.example.com", ProjectPath: "org/app", MRIID: 12},
		Name:        "mr-fix-12",
		CWD:         "/repo",
		WorkspaceID: "sp1",
		InitialMsg:  "hello",
	})
	if !errors.Is(err, ports.ErrDeliveryUncertain) {
		t.Fatalf("expected ErrDeliveryUncertain, got %v", err)
	}
	if sess == nil || sess.ID != "t50" {
		t.Fatalf("expected session t50 even on uncertain delivery, got %+v", sess)
	}
}
