package herdr

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	maxEventLine  = 16 * 1024 * 1024
	maxBackoff    = 30 * time.Second
)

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
	res, err := h.run(ctx, h.cfg.CommandTimeout, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var resp lsResponse
	if err := json.Unmarshal(res.Stdout, &resp); err != nil {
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
			return nil, fmt.Errorf("scan workspaces: terminal %s: %w", term.Address, err)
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

		workspaces = append(workspaces, domain.OpenWorkspace{
			WorkspaceID: spaceID,
			CWD:         cwd,
		})
	}
	return workspaces, nil
}

func (h *Harness) FindFixer(ctx context.Context, key domain.FixerKey) (*domain.AgentSession, error) {
	res, err := h.run(ctx, h.cfg.CommandTimeout, "ls", "--json", "--label", labelRole+"="+roleFixer, "--label", labelKey+"="+key.ShortHash())
	if err != nil {
		return nil, err
	}
	var resp lsResponse
	if err := json.Unmarshal(res.Stdout, &resp); err != nil {
		return nil, fmt.Errorf("decode hc ls fixer: %w", err)
	}
	var lookupErr error
	for _, term := range resp.Terminals {
		if term.State != "live" {
			continue
		}
		sess, err := h.getAgent(ctx, term.Address)
		if err != nil {
			lookupErr = errors.Join(lookupErr, fmt.Errorf("inspect fixer %s: %w", term.Address, err))
			continue
		}
		if sess != nil && sess.Alive {
			return sess, nil
		}
	}
	return nil, lookupErr
}

func (h *Harness) SpawnFixer(ctx context.Context, req domain.SpawnRequest) (*domain.AgentSession, error) {
	res, runErr := h.run(ctx, h.cfg.SendTimeout, h.spawnArgs(req)...)
	killed := res.Started && res.ExitCode < 0
	if runErr != nil && !killed {
		return nil, runErr
	}

	var created getTerminal
	err := json.Unmarshal(res.Stdout, &created)
	if err == nil && created.Address == "" {
		err = errors.New("no terminal address")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: decode hc run: %w", ports.ErrDeliveryUncertain, errors.Join(runErr, err))
	}

	sess := h.toSession(&created)
	first := created.FirstMessage
	switch {
	case first != nil && !first.Sent:
		reason := "unknown"
		if first.Reason != nil {
			reason = *first.Reason
		}
		return sess, fmt.Errorf("%w: first_message not sent (%s)", ports.ErrNotDelivered, reason)
	case runErr != nil && first == nil:
		return sess, fmt.Errorf("%w: %w", ports.ErrDeliveryUncertain, runErr)
	}
	return sess, nil
}

func (h *Harness) spawnArgs(req domain.SpawnRequest) []string {
	labels := make(map[string]string, len(req.Labels)+4)
	maps.Copy(labels, req.Labels)
	labels[labelRole] = roleFixer
	labels[labelKey] = req.Key.ShortHash()

	if h.cfg.AttachToSpace && req.WorkspaceID != "" {
		labels[labelSpace] = req.WorkspaceID
		if _, ok := labels[labelTab]; !ok {
			labels[labelTab] = h.randomTabID()
		}
	}

	args := []string{"run", "--json", "--bg", "--keep", "--no-parent", "--name", h.fixerName(req.Key)}
	if req.CWD != "" {
		args = append(args, "--cwd", req.CWD)
	}
	for _, k := range h.sortedKeys(labels) {
		if labels[k] != "" {
			args = append(args, "--label", k+"="+labels[k])
		}
	}
	return append(args, "--", h.cfg.Template, req.InitialMsg)
}

func (h *Harness) fixerName(key domain.FixerKey) string {
	return fmt.Sprintf("mr-%d-%.8s", key.MRIID, key.ShortHash())
}

func (h *Harness) sortedKeys(labels map[string]string) []string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (h *Harness) getAgent(ctx context.Context, id string) (*domain.AgentSession, error) {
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
	sess, err := h.getAgent(ctx, id)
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
	case domain.AgentStatusError:
		return fmt.Errorf("%w: agent status is error", ports.ErrAgentBlocked)
	case domain.AgentStatusIdle, domain.AgentStatusDone:
	default:
		return fmt.Errorf("%w: status=%s", ports.ErrAgentBusy, sess.Status)
	}

	res, err := h.run(ctx, h.cfg.SendTimeout, "send", "--json", "--", id, msg)
	if err == nil {
		return nil
	}
	if !res.Started {
		return err
	}
	switch res.ExitCode {
	case exitBlocked:
		return ports.ErrAgentBlocked
	case exitStatusMis:
		return ports.ErrAgentBusy
	case exitNotFound, exitFinished:
		return ports.ErrAgentGone
	default:
		return fmt.Errorf("%w: %w", ports.ErrDeliveryUncertain, err)
	}
}

func (h *Harness) UpdateLabels(ctx context.Context, id string, labels map[string]string) error {
	if len(labels) == 0 {
		return nil
	}
	args := make([]string, 0, len(labels)+2)
	args = append(args, "label", id)
	for _, k := range h.sortedKeys(labels) {
		args = append(args, k+"="+labels[k])
	}
	_, err := h.run(ctx, h.cfg.CommandTimeout, args...)
	return err
}

func (h *Harness) Diagnose(ctx context.Context) []ports.Diagnostic {
	return []ports.Diagnostic{h.diagnoseBinary(ctx), h.diagnoseTemplate(ctx)}
}

func (h *Harness) diagnoseBinary(ctx context.Context) ports.Diagnostic {
	diag := ports.Diagnostic{Name: "hc"}
	res, err := h.run(ctx, h.cfg.CommandTimeout, "--version")
	if err != nil {
		diag.Err = err
		return diag
	}
	diag.Detail = strings.TrimSpace(string(res.Stdout))
	return diag
}

func (h *Harness) diagnoseTemplate(ctx context.Context) ports.Diagnostic {
	diag := ports.Diagnostic{Name: "herdr template"}
	res, err := h.run(ctx, h.cfg.CommandTimeout, "templates", "--json")
	if err != nil {
		diag.Err = err
		return diag
	}
	var resp templatesResponse
	if err := json.Unmarshal(res.Stdout, &resp); err != nil {
		diag.Err = fmt.Errorf("decode hc templates: %w", err)
		return diag
	}
	for _, t := range resp.Templates {
		if t.Name == h.cfg.Template {
			diag.Detail = fmt.Sprintf("%s (%s)", t.Name, t.Command)
			return diag
		}
	}
	diag.Err = fmt.Errorf("template %q not found", h.cfg.Template)
	return diag
}

func (h *Harness) run(ctx context.Context, timeout time.Duration, args ...string) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return h.runner.Run(ctx, args...)
}

func (h *Harness) SubscribeEvents(ctx context.Context) (<-chan domain.HarnessEvent, error) {
	ch := make(chan domain.HarnessEvent, 64)
	go h.eventLoop(ctx, ch)
	return ch, nil
}

func (h *Harness) eventLoop(ctx context.Context, out chan<- domain.HarnessEvent) {
	defer close(out)
	backoff := time.Second

	for ctx.Err() == nil {
		received, err := h.consumeStream(ctx, out)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.logger.Warn("hc events stream failed", "err", err)
		}
		if received {
			backoff = time.Second
		}
		if !h.sleep(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (h *Harness) consumeStream(ctx context.Context, out chan<- domain.HarnessEvent) (bool, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, wait, err := h.runner.StartStream(streamCtx, "events", "--json")
	if err != nil {
		return false, fmt.Errorf("start events stream: %w", err)
	}
	defer stream.Close()

	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64*1024), maxEventLine)

	received := false
	for scanner.Scan() {
		received = true
		for _, ev := range h.decodeEventLine(scanner.Bytes()) {
			select {
			case out <- ev:
			case <-ctx.Done():
				cancel()
				return received, errors.Join(ctx.Err(), wait())
			}
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		scanErr = fmt.Errorf("read events stream: %w", scanErr)
		cancel()
	}
	return received, errors.Join(scanErr, wait())
}

func (h *Harness) decodeEventLine(line []byte) []domain.HarnessEvent {
	var ev eventLine
	if err := json.Unmarshal(line, &ev); err != nil {
		h.logger.Warn("undecodable hc event line", "err", err)
		return nil
	}
	changed := domain.HarnessEvent{Kind: domain.EventWorkspaceChanged}
	if ev.Terminals != nil || ev.Method == "missed" {
		return []domain.HarnessEvent{changed}
	}
	if ev.Method != "event" {
		return nil
	}

	id := ev.Params.Terminal
	switch ev.Params.Type {
	case "status":
		if id == "" {
			return nil
		}
		status := domain.AgentStatusUnknown
		if ev.Params.Data.Status != nil {
			status = h.mapStatus(ev.Params.Data.Status.State)
		}
		return []domain.HarnessEvent{{Kind: domain.EventAgentStatus, AgentID: id, Status: status}}
	case "finished", "removed", "lost":
		if id == "" {
			return []domain.HarnessEvent{changed}
		}
		return []domain.HarnessEvent{{Kind: domain.EventAgentExited, AgentID: id}, changed}
	case "created", "restarted", "labels":
		return []domain.HarnessEvent{changed}
	default:
		return nil
	}
}

func (h *Harness) getRawTerminal(ctx context.Context, id string) (*getTerminal, error) {
	res, err := h.run(ctx, h.cfg.CommandTimeout, "get", "--json", id)
	if err != nil {
		if res.Started && res.ExitCode == exitNotFound {
			return nil, nil
		}
		return nil, err
	}
	var detail getTerminal
	if err := json.Unmarshal(res.Stdout, &detail); err != nil {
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
	maps.Copy(labels, t.Labels)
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
