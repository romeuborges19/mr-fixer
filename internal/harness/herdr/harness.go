package herdr

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

const (
	labelRole     = "mr.role"
	labelKey      = "mr.key"
	roleFixer     = "fixer"
	labelSpace    = "herdr.space"
	labelTab      = "herdr.tab"
	exitNotFound  = 3
	exitBlocked   = 9
	exitStatusMis = 10
	exitFinished  = 11
)

var invalidNameChars = regexp.MustCompile(`[^a-z0-9_-]+`)

type Harness struct {
	cfg    config.HerdrConfig
	runner Runner
	logger *slog.Logger
}

func New(cfg config.HerdrConfig, logger *slog.Logger) *Harness {
	return NewWithRunner(cfg, &ExecRunner{Bin: cfg.HCBin}, logger)
}

func NewWithRunner(cfg config.HerdrConfig, runner Runner, logger *slog.Logger) *Harness {
	if logger == nil {
		logger = slog.Default()
	}
	return &Harness{cfg: cfg, runner: runner, logger: logger}
}

func (h *Harness) Name() string {
	return "herdr"
}

func (h *Harness) ListOpenWorkspaces(ctx context.Context) ([]domain.OpenWorkspace, error) {
	out, _, err := h.runner.Run(ctx, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var resp lsResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("decode hc ls: %w", err)
	}

	seen := make(map[string]bool)
	workspaces := make([]domain.OpenWorkspace, 0, len(resp.Terminals))

	for _, term := range resp.Terminals {
		if term.State != "live" {
			continue
		}
		if term.Parent != nil && *term.Parent != "" {
			continue
		}

		detail, err := h.getRawTerminal(ctx, term.Address)
		if err != nil {
			h.logger.Debug("skipping terminal during workspace scan", "terminal", term.Address, "err", err)
			continue
		}
		if detail == nil || detail.State != "live" {
			continue
		}
		if detail.Labels[labelRole] == roleFixer {
			continue
		}

		cwd := h.resolveLiveCWD(detail)
		if cwd == "" {
			continue
		}
		spaceID := detail.Labels[labelSpace]
		dedupeKey := spaceID + "|" + cwd
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true

		meta := map[string]string{"terminal": detail.Address}
		if spaceID != "" {
			meta["herdr.space"] = spaceID
		}
		workspaces = append(workspaces, domain.OpenWorkspace{
			WorkspaceID: spaceID,
			CWD:         cwd,
			Metadata:    meta,
		})
	}
	return workspaces, nil
}

func (h *Harness) FindFixer(ctx context.Context, key domain.FixerKey) (*domain.AgentSession, error) {
	out, _, err := h.runner.Run(ctx, "ls", "--json", "--label", labelRole+"="+roleFixer, "--label", labelKey+"="+key.ShortHash())
	if err != nil {
		return nil, err
	}
	var resp lsResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("decode hc ls fixer: %w", err)
	}
	for _, term := range resp.Terminals {
		if term.State != "live" {
			continue
		}
		sess, err := h.GetAgent(ctx, term.Address)
		if err != nil {
			return nil, err
		}
		if sess != nil && sess.Alive {
			return sess, nil
		}
	}
	return nil, nil
}

func (h *Harness) SpawnFixer(ctx context.Context, req domain.SpawnRequest) (*domain.AgentSession, error) {
	template := req.Template
	if template == "" {
		template = h.cfg.Template
	}

	labels := make(map[string]string, len(req.Labels)+4)
	for k, v := range req.Labels {
		labels[k] = v
	}
	labels[labelRole] = roleFixer
	labels[labelKey] = req.Key.ShortHash()

	if h.cfg.AttachToSpace && req.WorkspaceID != "" {
		labels[labelSpace] = req.WorkspaceID
		if _, ok := labels[labelTab]; !ok {
			labels[labelTab] = h.randomTabID()
		}
	}

	args := []string{"run", "--json", "--bg", "--keep", "--no-parent"}
	if name := h.sanitizeName(req.Name); name != "" {
		args = append(args, "--name", name)
	}
	if req.CWD != "" {
		args = append(args, "--cwd", req.CWD)
	}

	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if labels[k] != "" {
			args = append(args, "--label", k+"="+labels[k])
		}
	}

	args = append(args, template, req.InitialMsg)

	out, _, err := h.runner.Run(ctx, args...)
	if err != nil {
		return nil, err
	}

	var created getTerminal
	if err := json.Unmarshal(out, &created); err != nil {
		return nil, fmt.Errorf("decode hc run: %w", err)
	}
	sess := h.toSession(&created)
	if created.FirstMessage != nil && !created.FirstMessage.Sent {
		reason := "unknown"
		if created.FirstMessage.Reason != nil {
			reason = *created.FirstMessage.Reason
		}
		return sess, fmt.Errorf("%w: first_message not sent (%s)", ports.ErrDeliveryUncertain, reason)
	}
	return sess, nil
}

func (h *Harness) GetAgent(ctx context.Context, id string) (*domain.AgentSession, error) {
	detail, err := h.getRawTerminal(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, nil
	}
	return h.toSession(detail), nil
}

func (h *Harness) SendMessage(ctx context.Context, id string, msg string) error {
	sess, err := h.GetAgent(ctx, id)
	if err != nil {
		return err
	}
	if sess == nil || !sess.Alive {
		return ports.ErrAgentGone
	}
	switch sess.Status {
	case domain.AgentStatusWorking:
		return ports.ErrAgentBusy
	case domain.AgentStatusBlocked:
		return ports.ErrAgentBlocked
	case domain.AgentStatusIdle, domain.AgentStatusDone:
	default:
		return fmt.Errorf("%w: status=%s", ports.ErrAgentBusy, sess.Status)
	}

	_, code, err := h.runner.Run(ctx, "send", "--json", id, msg)
	if err != nil {
		switch code {
		case exitBlocked:
			return ports.ErrAgentBlocked
		case exitStatusMis:
			return ports.ErrAgentBusy
		case exitNotFound, exitFinished:
			return ports.ErrAgentGone
		default:
			return fmt.Errorf("%w: %v", ports.ErrDeliveryUncertain, err)
		}
	}
	return nil
}

func (h *Harness) UpdateLabels(ctx context.Context, id string, labels map[string]string) error {
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	args := make([]string, 0, len(keys)+2)
	args = append(args, "label", id)
	for _, k := range keys {
		args = append(args, k+"="+labels[k])
	}
	_, _, err := h.runner.Run(ctx, args...)
	return err
}

func (h *Harness) SubscribeEvents(ctx context.Context) (<-chan domain.HarnessEvent, error) {
	ch := make(chan domain.HarnessEvent, 64)
	go h.eventLoop(ctx, ch)
	return ch, nil
}

func (h *Harness) eventLoop(ctx context.Context, out chan<- domain.HarnessEvent) {
	defer close(out)
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		stream, wait, err := h.runner.StartStream(ctx, "events", "--json")
		if err != nil {
			h.logger.Warn("hc events stream failed to start", "err", err)
			if !h.sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		backoff = time.Second
		scanner := bufio.NewScanner(stream)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

		for scanner.Scan() {
			for _, ev := range h.decodeEventLine(scanner.Bytes()) {
				select {
				case out <- ev:
				case <-ctx.Done():
					_ = stream.Close()
					_ = wait()
					return
				}
			}
		}
		_ = stream.Close()
		_ = wait()

		if ctx.Err() != nil {
			return
		}
		if !h.sleep(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (h *Harness) decodeEventLine(line []byte) []domain.HarnessEvent {
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil
	}

	kind, _ := raw["event"].(string)
	if kind == "" {
		kind, _ = raw["type"].(string)
	}
	if kind == "" {
		kind, _ = raw["kind"].(string)
	}
	addr, _ := raw["address"].(string)
	if addr == "" {
		addr, _ = raw["terminal"].(string)
	}

	var events []domain.HarnessEvent
	lower := strings.ToLower(kind)
	switch {
	case strings.Contains(lower, "exit") || strings.Contains(lower, "finish") || strings.Contains(lower, "remove"):
		if addr != "" {
			events = append(events, domain.HarnessEvent{Kind: domain.EventAgentExited, AgentID: addr})
		}
		events = append(events, domain.HarnessEvent{Kind: domain.EventWorkspaceChanged})
	case strings.Contains(lower, "status"):
		status := h.extractEventStatus(raw)
		if addr != "" {
			events = append(events, domain.HarnessEvent{Kind: domain.EventAgentStatus, AgentID: addr, Status: status})
		}
	default:
		if addr != "" {
			if status := h.extractEventStatus(raw); status != domain.AgentStatusUnknown {
				events = append(events, domain.HarnessEvent{Kind: domain.EventAgentStatus, AgentID: addr, Status: status})
			}
		}
		events = append(events, domain.HarnessEvent{Kind: domain.EventWorkspaceChanged})
	}
	return events
}

func (h *Harness) extractEventStatus(raw map[string]any) domain.AgentStatus {
	if s, ok := raw["status"].(string); ok {
		return h.mapStatus(s)
	}
	if obj, ok := raw["status"].(map[string]any); ok {
		if s, ok := obj["state"].(string); ok {
			return h.mapStatus(s)
		}
	}
	if term, ok := raw["terminal"].(map[string]any); ok {
		if obj, ok := term["status"].(map[string]any); ok {
			if s, ok := obj["state"].(string); ok {
				return h.mapStatus(s)
			}
		}
	}
	return domain.AgentStatusUnknown
}

func (h *Harness) getRawTerminal(ctx context.Context, id string) (*getTerminal, error) {
	out, code, err := h.runner.Run(ctx, "get", "--json", id)
	if err != nil {
		if code == exitNotFound {
			return nil, nil
		}
		return nil, err
	}
	var detail getTerminal
	if err := json.Unmarshal(out, &detail); err != nil {
		return nil, fmt.Errorf("decode hc get %s: %w", id, err)
	}
	return &detail, nil
}

func (h *Harness) resolveLiveCWD(t *getTerminal) string {
	if t.Foreground != nil && strings.TrimSpace(t.Foreground.CWD) != "" {
		return strings.TrimSpace(t.Foreground.CWD)
	}
	return strings.TrimSpace(t.CWD)
}

func (h *Harness) toSession(t *getTerminal) *domain.AgentSession {
	status := domain.AgentStatusUnknown
	if t.Status != nil {
		status = h.mapStatus(t.Status.State)
	}
	labels := make(map[string]string, len(t.Labels))
	for k, v := range t.Labels {
		labels[k] = v
	}
	return &domain.AgentSession{
		ID:     t.Address,
		CWD:    h.resolveLiveCWD(t),
		Status: status,
		Alive:  t.State == "live",
		Labels: labels,
	}
}

func (h *Harness) mapStatus(s string) domain.AgentStatus {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "idle":
		return domain.AgentStatusIdle
	case "done":
		return domain.AgentStatusDone
	case "working":
		return domain.AgentStatusWorking
	case "blocked":
		return domain.AgentStatusBlocked
	case "error":
		return domain.AgentStatusError
	default:
		return domain.AgentStatusUnknown
	}
}

func (h *Harness) sanitizeName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = invalidNameChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

func (h *Harness) randomTabID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "tb" + hex.EncodeToString(b)
}

func (h *Harness) sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
