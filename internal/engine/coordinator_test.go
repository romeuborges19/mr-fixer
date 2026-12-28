package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
	"github.com/romeuborges19/mr-fixer/internal/store/sqlite"
)

type fakeHarness struct {
	workspaces []domain.OpenWorkspace
	fixer      *domain.AgentSession
	spawned    []domain.SpawnRequest
	sent       []string
	sendErr    error
	events     chan domain.HarnessEvent
}

func (f *fakeHarness) Name() string { return "fake" }
func (f *fakeHarness) ListOpenWorkspaces(context.Context) ([]domain.OpenWorkspace, error) {
	return f.workspaces, nil
}
func (f *fakeHarness) FindFixer(context.Context, domain.FixerKey) (*domain.AgentSession, error) {
	return f.fixer, nil
}
func (f *fakeHarness) SpawnFixer(_ context.Context, req domain.SpawnRequest) (*domain.AgentSession, error) {
	f.spawned = append(f.spawned, req)
	f.fixer = &domain.AgentSession{ID: "t100", CWD: req.CWD, Status: domain.AgentStatusIdle, Alive: true}
	return f.fixer, nil
}
func (f *fakeHarness) GetAgent(context.Context, string) (*domain.AgentSession, error) {
	return f.fixer, nil
}
func (f *fakeHarness) SendMessage(_ context.Context, _ string, msg string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, msg)
	return nil
}
func (f *fakeHarness) UpdateLabels(context.Context, string, map[string]string) error { return nil }
func (f *fakeHarness) SubscribeEvents(context.Context) (<-chan domain.HarnessEvent, error) {
	return f.events, nil
}

type fakeForge struct {
	mr   *domain.MergeRequest
	snap *domain.ReviewSnapshot
}

func (f *fakeForge) Name() string                           { return "gitlab" }
func (f *fakeForge) CanHandle(domain.RepoRemote) bool       { return true }
func (f *fakeForge) CurrentUser(context.Context, string) (string, error) { return "dev", nil }
func (f *fakeForge) FindOpenMR(context.Context, domain.RepoRemote, string, bool) (*domain.MergeRequest, error) {
	return f.mr, nil
}
func (f *fakeForge) FetchReviewSnapshot(context.Context, domain.MergeRequest) (*domain.ReviewSnapshot, error) {
	return f.snap, nil
}

type fakeGit struct {
	wt *domain.GitWorktree
}

func (f *fakeGit) Inspect(context.Context, string) (*domain.GitWorktree, error) {
	return f.wt, nil
}

type fakeNotifier struct {
	titles []string
}

func (f *fakeNotifier) Notify(_ context.Context, title string, _ string) error {
	f.titles = append(f.titles, title)
	return nil
}

func newTestCoordinator(t *testing.T, h *fakeHarness, f *fakeForge, g *fakeGit, n *fakeNotifier, cfgMod func(*config.Config)) (*Coordinator, *time.Time) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default()
	cfg.Polling.MRDiscoveryInterval = 10 * time.Second
	cfg.Polling.MRWatchInterval = 5 * time.Second
	cfg.Polling.DebounceWindow = 60 * time.Second
	cfg.Polling.SubmitGraceWindow = 10 * time.Second
	cfg.Polling.MaxBatchWait = 5 * time.Minute
	if cfgMod != nil {
		cfgMod(&cfg)
	}

	pr, err := NewPromptRenderer("")
	if err != nil {
		t.Fatalf("prompt renderer: %v", err)
	}
	clock := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	coord := NewCoordinator(cfg, h, f, g, st, n, pr, nil)
	coord.now = func() time.Time { return clock }
	return coord, &clock
}

func TestCoordinatorIgnoresClosedWorktreeThenProcessesOnOpenAndReusesFixer(t *testing.T) {
	ctx := context.Background()
	mr := domain.MergeRequest{
		Key:          domain.FixerKey{Forge: "gitlab", Host: "gitlab.test", ProjectPath: "org/app", MRIID: 15},
		Title:        "Add feature",
		WebURL:       "https://gitlab.test/org/app/-/merge_requests/15",
		State:        "opened",
		SourceBranch: "feat-15",
		TargetBranch: "main",
		Author:       "dev",
		HeadSHA:      "sha1",
	}

	h := &fakeHarness{events: make(chan domain.HarnessEvent, 8)}
	f := &fakeForge{
		mr: &mr,
		snap: &domain.ReviewSnapshot{
			MR:             mr,
			CurrentUser:    "dev",
			ReviewerStates: map[string]string{"alice": "REQUESTED_CHANGES"},
			Discussions: []domain.Discussion{
				{
					ID: "d1",
					Notes: []domain.Note{
						{ID: "n1", DiscussionID: "d1", Author: "alice", Body: "Fix nil check", CreatedAt: time.Now()},
					},
				},
			},
		},
	}
	g := &fakeGit{
		wt: &domain.GitWorktree{
			Root:    "/wt/feat-15",
			Branch:  "feat-15",
			HeadSHA: "sha1",
			Remote:  domain.RepoRemote{Host: "gitlab.test", ProjectPath: "org/app"},
		},
	}
	n := &fakeNotifier{}
	coord, clock := newTestCoordinator(t, h, f, g, n, nil)

	coord.Step(ctx)
	if len(h.spawned) != 0 {
		t.Fatal("expected no spawn when worktree is not open")
	}

	h.workspaces = []domain.OpenWorkspace{{WorkspaceID: "sp1", CWD: "/wt/feat-15"}}
	coord.Step(ctx)
	if len(h.spawned) != 0 {
		t.Fatal("expected submit grace window before spawning")
	}

	*clock = clock.Add(12 * time.Second)
	coord.Step(ctx)
	if len(h.spawned) != 1 {
		t.Fatalf("expected 1 spawned fixer, got %d", len(h.spawned))
	}
	if !strings.Contains(h.spawned[0].InitialMsg, "Fix nil check") {
		t.Fatalf("expected initial prompt to include comment, got:\n%s", h.spawned[0].InitialMsg)
	}

	f.snap.Discussions[0].Notes = append(f.snap.Discussions[0].Notes, domain.Note{
		ID: "n2", DiscussionID: "d1", Author: "alice", Body: "Also add a unit test", CreatedAt: time.Now(),
	})
	*clock = clock.Add(10 * time.Second)
	coord.Step(ctx)

	h.sendErr = ports.ErrAgentBusy
	*clock = clock.Add(65 * time.Second)
	coord.Step(ctx)
	if len(h.sent) != 0 {
		t.Fatal("expected review queued while fixer is busy")
	}

	h.sendErr = nil
	coord.handleHarnessEvent(ctx, domain.HarnessEvent{Kind: domain.EventAgentStatus, AgentID: "t100", Status: domain.AgentStatusIdle})
	if len(h.sent) != 1 || len(h.spawned) != 1 {
		t.Fatalf("expected reused fixer to receive follow-up message; spawned=%d sent=%d", len(h.spawned), len(h.sent))
	}
	if !strings.Contains(h.sent[0], "Also add a unit test") {
		t.Fatalf("expected follow-up prompt to include n2, got:\n%s", h.sent[0])
	}
}

func TestCoordinatorHoldsOnDirtyTreeBeforeFirstSpawn(t *testing.T) {
	ctx := context.Background()
	mr := domain.MergeRequest{
		Key:          domain.FixerKey{Forge: "gitlab", Host: "gitlab.test", ProjectPath: "org/app", MRIID: 20},
		Title:        "Dirty test",
		State:        "opened",
		SourceBranch: "feat-20",
		Author:       "dev",
	}
	h := &fakeHarness{
		workspaces: []domain.OpenWorkspace{{WorkspaceID: "sp1", CWD: "/wt/feat-20"}},
		events:     make(chan domain.HarnessEvent, 4),
	}
	f := &fakeForge{
		mr: &mr,
		snap: &domain.ReviewSnapshot{
			MR:          mr,
			CurrentUser: "dev",
			Discussions: []domain.Discussion{
				{ID: "d1", Notes: []domain.Note{{ID: "n1", DiscussionID: "d1", Author: "bob", Body: "Rename var"}}},
			},
		},
	}
	g := &fakeGit{
		wt: &domain.GitWorktree{
			Root:   "/wt/feat-20",
			Branch: "feat-20",
			Dirty:  true,
			Remote: domain.RepoRemote{Host: "gitlab.test", ProjectPath: "org/app"},
		},
	}
	n := &fakeNotifier{}
	coord, clock := newTestCoordinator(t, h, f, g, n, nil)

	coord.Step(ctx)
	*clock = clock.Add(15 * time.Second)
	coord.Step(ctx)

	if len(h.spawned) != 0 {
		t.Fatal("expected dirty worktree to hold before first spawn")
	}
	if len(n.titles) != 1 {
		t.Fatalf("expected 1 dirty-tree notification, got %d", len(n.titles))
	}

	g.wt.Dirty = false
	*clock = clock.Add(5 * time.Second)
	coord.Step(ctx)
	if len(h.spawned) != 1 {
		t.Fatalf("expected spawn once worktree became clean, got %d", len(h.spawned))
	}
}

func TestCoordinatorDoesNotBlindlyResendAfterUncertainDelivery(t *testing.T) {
	ctx := context.Background()
	mr := domain.MergeRequest{
		Key:          domain.FixerKey{Forge: "gitlab", Host: "gitlab.test", ProjectPath: "org/app", MRIID: 21},
		Title:        "Uncertain test",
		State:        "opened",
		SourceBranch: "feat-21",
		Author:       "dev",
	}
	h := &fakeHarness{
		workspaces: []domain.OpenWorkspace{{WorkspaceID: "sp1", CWD: "/wt/feat-21"}},
		fixer:      &domain.AgentSession{ID: "t200", CWD: "/wt/feat-21", Status: domain.AgentStatusIdle, Alive: true},
		sendErr:    ports.ErrDeliveryUncertain,
		events:     make(chan domain.HarnessEvent, 4),
	}
	f := &fakeForge{
		mr: &mr,
		snap: &domain.ReviewSnapshot{
			MR:          mr,
			CurrentUser: "dev",
			Discussions: []domain.Discussion{
				{ID: "d1", Notes: []domain.Note{{ID: "n1", DiscussionID: "d1", Author: "bob", Body: "Check error"}}},
			},
		},
	}
	g := &fakeGit{
		wt: &domain.GitWorktree{
			Root:   "/wt/feat-21",
			Branch: "feat-21",
			Remote: domain.RepoRemote{Host: "gitlab.test", ProjectPath: "org/app"},
		},
	}
	n := &fakeNotifier{}
	coord, clock := newTestCoordinator(t, h, f, g, n, nil)

	coord.Step(ctx)
	*clock = clock.Add(15 * time.Second)
	coord.Step(ctx)
	if len(n.titles) != 1 {
		t.Fatalf("expected 1 uncertain-delivery notification, got %d", len(n.titles))
	}

	h.sendErr = nil
	*clock = clock.Add(5 * time.Second)
	coord.Step(ctx)
	if len(h.sent) != 0 {
		t.Fatalf("expected no blind resend after uncertain delivery, got %d sends", len(h.sent))
	}
}
