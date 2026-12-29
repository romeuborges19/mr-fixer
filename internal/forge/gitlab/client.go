package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

const (
	defaultRequestTimeout = 10 * time.Second
	maxNotePages          = 100
)

type Provider struct {
	hosts       map[string]config.GitLabHostConfig
	httpClient  *http.Client
	endpointFmt func(host string) string
	timeout     time.Duration
	logger      *slog.Logger

	mu     sync.Mutex
	tokens map[string]string
}

func New(cfg config.GitLabConfig, logger *slog.Logger) *Provider {
	hosts := make(map[string]config.GitLabHostConfig, len(cfg.Hosts))
	for _, h := range cfg.Hosts {
		key := strings.ToLower(strings.TrimSpace(h.Host))
		h.Host = key
		hosts[key] = h
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		timeout:     timeout,
		logger:      logger,
		hosts:       hosts,
		httpClient:  &http.Client{Timeout: timeout},
		endpointFmt: func(host string) string { return "https://" + host + "/api/graphql" },
		tokens:      make(map[string]string),
	}
}

func (p *Provider) CanHandle(remote domain.RepoRemote) bool {
	_, ok := p.hosts[strings.ToLower(remote.Host)]
	return ok
}

func (p *Provider) CurrentUser(ctx context.Context, host string) (string, error) {
	var data struct {
		CurrentUser *gqlUser `json:"currentUser"`
	}
	if err := p.doGraphQL(ctx, host, currentUserQuery, nil, &data); err != nil {
		return "", err
	}
	return p.requireUser(host, data.CurrentUser)
}

func (p *Provider) Diagnose(ctx context.Context) []ports.Diagnostic {
	diagnostics := make([]ports.Diagnostic, 0, len(p.hosts))
	for _, host := range slices.Sorted(maps.Keys(p.hosts)) {
		diagnostic := ports.Diagnostic{Name: "gitlab " + host}
		user, err := p.CurrentUser(ctx, host)
		if err != nil {
			diagnostic.Err = err
		} else {
			diagnostic.Detail = "authenticated as @" + user
		}
		diagnostics = append(diagnostics, diagnostic)
	}
	return diagnostics
}

func (p *Provider) requireUser(host string, user *gqlUser) (string, error) {
	if user == nil || user.Username == "" {
		return "", fmt.Errorf("gitlab %s: %w: currentUser returned empty username", host, ports.ErrForgeUnavailable)
	}
	return user.Username, nil
}

func (p *Provider) FindOpenMR(ctx context.Context, wt domain.GitWorktree, onlyAuthored bool) (*domain.MergeRequest, error) {
	candidates := []domain.RepoRemote{wt.Remote}
	if wt.Upstream != nil {
		candidates = []domain.RepoRemote{*wt.Upstream, wt.Remote}
	}
	for _, target := range candidates {
		if !p.CanHandle(target) {
			continue
		}
		mr, err := p.findInProject(ctx, target, wt, onlyAuthored)
		if err != nil || mr != nil {
			return mr, err
		}
	}
	return nil, nil
}

func (p *Provider) findInProject(ctx context.Context, target domain.RepoRemote, wt domain.GitWorktree, onlyAuthored bool) (*domain.MergeRequest, error) {
	var data struct {
		CurrentUser *gqlUser `json:"currentUser"`
		Project     *struct {
			MergeRequests struct {
				Nodes []gqlMR `json:"nodes"`
			} `json:"mergeRequests"`
		} `json:"project"`
	}

	vars := map[string]any{
		"projectPath":    strings.Trim(target.ProjectPath, "/"),
		"sourceBranches": []string{wt.Branch},
	}
	if err := p.doGraphQL(ctx, target.Host, findOpenMRQuery, vars, &data); err != nil {
		return nil, err
	}
	if data.Project == nil {
		return nil, nil
	}

	currentUser := ""
	if onlyAuthored {
		user, err := p.requireUser(target.Host, data.CurrentUser)
		if err != nil {
			return nil, err
		}
		currentUser = user
	}

	sourcePath := strings.Trim(wt.Remote.ProjectPath, "/")
	for _, node := range data.Project.MergeRequests.Nodes {
		if node.SourceBranch != wt.Branch {
			continue
		}
		if node.SourceProject == nil || !strings.EqualFold(node.SourceProject.FullPath, sourcePath) {
			continue
		}
		if onlyAuthored && !strings.EqualFold(node.Author.Username, currentUser) {
			continue
		}
		mr, err := p.toMergeRequest(target, node)
		if err != nil {
			return nil, err
		}
		return &mr, nil
	}
	return nil, nil
}

func (p *Provider) FetchReviewSnapshot(ctx context.Context, mr domain.MergeRequest) (*domain.ReviewSnapshot, error) {
	snapshot := &domain.ReviewSnapshot{
		MR:             mr,
		ReviewerStates: make(map[string]domain.ReviewState),
	}
	discussionIndex := make(map[string]int)

	var cursor *string
	for page := 0; page < maxNotePages; page++ {
		node, currentUser, err := p.fetchSnapshotPage(ctx, mr.Key, cursor)
		if err != nil {
			return nil, err
		}
		if page == 0 {
			snapshot.CurrentUser = currentUser
			if err := p.applyMergeRequest(snapshot, node); err != nil {
				return nil, err
			}
		}
		if err := p.appendNotes(snapshot, discussionIndex, node.Notes.Nodes); err != nil {
			return nil, err
		}

		info := node.Notes.PageInfo
		if !info.HasNextPage {
			return snapshot, nil
		}
		if info.EndCursor == "" {
			return nil, fmt.Errorf("merge request %s: notes page has a next page but no cursor", mr.Key.String())
		}
		cursor = &info.EndCursor
	}

	p.logger.Warn("merge request notes truncated at page cap", "mr", mr.Key.String(), "max_pages", maxNotePages)
	return snapshot, nil
}

func (p *Provider) fetchSnapshotPage(ctx context.Context, key domain.FixerKey, cursor *string) (*gqlMRSnapshot, string, error) {
	var data struct {
		CurrentUser *gqlUser `json:"currentUser"`
		Project     *struct {
			MergeRequest *gqlMRSnapshot `json:"mergeRequest"`
		} `json:"project"`
	}

	vars := map[string]any{
		"projectPath": key.ProjectPath,
		"iid":         strconv.Itoa(key.MRIID),
		"after":       cursor,
	}
	if err := p.doGraphQL(ctx, key.Host, reviewSnapshotQuery, vars, &data); err != nil {
		return nil, "", err
	}
	currentUser, err := p.requireUser(key.Host, data.CurrentUser)
	if err != nil {
		return nil, "", err
	}
	if data.Project == nil || data.Project.MergeRequest == nil {
		return nil, "", fmt.Errorf("merge request %s: %w", key.String(), ports.ErrMRNotFound)
	}
	return data.Project.MergeRequest, currentUser, nil
}

func (p *Provider) applyMergeRequest(snapshot *domain.ReviewSnapshot, node *gqlMRSnapshot) error {
	key := snapshot.MR.Key
	mr, err := p.toMergeRequest(domain.RepoRemote{Host: key.Host, ProjectPath: key.ProjectPath}, node.gqlMR)
	if err != nil {
		return err
	}
	snapshot.MR = mr
	for _, reviewer := range node.Reviewers.Nodes {
		if reviewer.Username == "" {
			continue
		}
		state := ""
		if reviewer.MergeRequestInteraction != nil {
			state = reviewer.MergeRequestInteraction.ReviewState
		}
		snapshot.ReviewerStates[reviewer.Username] = domain.ReviewState(strings.ToLower(state))
	}
	return nil
}

func (p *Provider) appendNotes(snapshot *domain.ReviewSnapshot, discussionIndex map[string]int, nodes []gqlNote) error {
	for _, n := range nodes {
		note, err := p.toNote(n)
		if err != nil {
			return err
		}
		i, ok := discussionIndex[note.DiscussionID]
		if !ok {
			i = len(snapshot.Discussions)
			discussionIndex[note.DiscussionID] = i
			snapshot.Discussions = append(snapshot.Discussions, domain.Discussion{
				ID:       note.DiscussionID,
				Resolved: n.Discussion.Resolved,
			})
		}
		snapshot.Discussions[i].Notes = append(snapshot.Discussions[i].Notes, note)
	}
	return nil
}

func (p *Provider) toNote(n gqlNote) (domain.Note, error) {
	createdAt, err := time.Parse(time.RFC3339, n.CreatedAt)
	if err != nil {
		return domain.Note{}, fmt.Errorf("parse createdAt of note %s: %w", n.ID, err)
	}
	updatedAt, err := time.Parse(time.RFC3339, n.UpdatedAt)
	if err != nil {
		return domain.Note{}, fmt.Errorf("parse updatedAt of note %s: %w", n.ID, err)
	}
	level, _ := domain.ParseAccessLevel(n.MaxAccessLevelOfAuthor)
	note := domain.Note{
		ID:                n.ID,
		DiscussionID:      n.Discussion.ID,
		Author:            n.Author.Username,
		AuthorAccessLevel: level,
		Body:              n.Body,
		System:            n.System,
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}
	if n.Position != nil {
		note.Position = &domain.DiffPosition{
			NewPath: n.Position.NewPath,
			OldPath: n.Position.OldPath,
			NewLine: n.Position.NewLine,
			OldLine: n.Position.OldLine,
		}
	}
	return note, nil
}

func (p *Provider) toMergeRequest(remote domain.RepoRemote, node gqlMR) (domain.MergeRequest, error) {
	iid, err := strconv.Atoi(node.IID)
	if err != nil {
		return domain.MergeRequest{}, fmt.Errorf("parse merge request iid %q: %w", node.IID, err)
	}
	return domain.MergeRequest{
		Key: domain.FixerKey{
			Forge:       "gitlab",
			Host:        strings.ToLower(remote.Host),
			ProjectPath: strings.Trim(remote.ProjectPath, "/"),
			MRIID:       iid,
		},
		Title:        node.Title,
		WebURL:       node.WebURL,
		State:        strings.ToLower(node.State),
		SourceBranch: node.SourceBranch,
		TargetBranch: node.TargetBranch,
		Author:       node.Author.Username,
		HeadSHA:      node.DiffHeadSHA,
	}, nil
}

func (p *Provider) doGraphQL(ctx context.Context, host string, query string, variables map[string]any, dest any) error {
	normHost := strings.ToLower(strings.TrimSpace(host))
	token, err := p.resolveToken(ctx, normHost)
	if err != nil {
		return fmt.Errorf("gitlab %s: %w: %w", normHost, ports.ErrForgeUnavailable, err)
	}

	body, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": variables,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpointFmt(normHost), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab graphql %s: %w: %w", normHost, ports.ErrForgeUnavailable, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return fmt.Errorf("read gitlab response from %s: %w: %w", normHost, ports.ErrForgeUnavailable, err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		p.invalidateToken(normHost)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := fmt.Errorf("gitlab graphql %s: http %d: %s", normHost, resp.StatusCode, strings.TrimSpace(string(raw)))
		if p.isHostFailure(resp.StatusCode) {
			return fmt.Errorf("%w: %w", ports.ErrForgeUnavailable, statusErr)
		}
		return statusErr
	}

	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decode gitlab response: %w", err)
	}
	if len(envelope.Errors) > 0 {
		msgs := make([]string, 0, len(envelope.Errors))
		for _, e := range envelope.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("gitlab graphql errors: %s", strings.Join(msgs, "; "))
	}
	if dest == nil {
		return nil
	}
	return json.Unmarshal(envelope.Data, dest)
}

func (p *Provider) isHostFailure(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return status >= http.StatusInternalServerError
}

func (p *Provider) resolveToken(ctx context.Context, host string) (string, error) {
	p.mu.Lock()
	if tok := p.tokens[host]; tok != "" {
		p.mu.Unlock()
		return tok, nil
	}
	p.mu.Unlock()

	hostCfg, ok := p.hosts[host]
	if !ok {
		return "", fmt.Errorf("gitlab host %q not configured", host)
	}

	if hostCfg.TokenEnv != "" {
		if tok := strings.TrimSpace(os.Getenv(hostCfg.TokenEnv)); tok != "" {
			p.cacheToken(host, tok)
			return tok, nil
		}
	}

	if strings.TrimSpace(hostCfg.TokenCommand) != "" {
		cmdStr := strings.ReplaceAll(hostCfg.TokenCommand, "{{.Host}}", host)
		cmdCtx, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, "sh", "-c", cmdStr)
		cmd.WaitDelay = time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("token_command for %s failed: %w (%s)", host, err, strings.TrimSpace(stderr.String()))
		}
		tok := strings.TrimSpace(stdout.String())
		if tok == "" {
			return "", fmt.Errorf("token_command for %s returned empty token", host)
		}
		p.cacheToken(host, tok)
		return tok, nil
	}

	return "", fmt.Errorf("no token configured for gitlab host %s (set %s or token_command)", host, hostCfg.TokenEnv)
}

func (p *Provider) cacheToken(host string, token string) {
	p.mu.Lock()
	p.tokens[host] = token
	p.mu.Unlock()
}

func (p *Provider) invalidateToken(host string) {
	p.mu.Lock()
	delete(p.tokens, host)
	p.mu.Unlock()
}

type gqlUser struct {
	Username string `json:"username"`
}

type gqlMR struct {
	IID           string  `json:"iid"`
	Title         string  `json:"title"`
	WebURL        string  `json:"webUrl"`
	State         string  `json:"state"`
	SourceBranch  string  `json:"sourceBranch"`
	TargetBranch  string  `json:"targetBranch"`
	DiffHeadSHA   string  `json:"diffHeadSha"`
	Author        gqlUser `json:"author"`
	SourceProject *struct {
		FullPath string `json:"fullPath"`
	} `json:"sourceProject"`
}

type gqlMRSnapshot struct {
	gqlMR
	Reviewers struct {
		Nodes []struct {
			Username                string `json:"username"`
			MergeRequestInteraction *struct {
				ReviewState string `json:"reviewState"`
			} `json:"mergeRequestInteraction"`
		} `json:"nodes"`
	} `json:"reviewers"`
	Notes struct {
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []gqlNote `json:"nodes"`
	} `json:"notes"`
}

type gqlNote struct {
	ID                     string  `json:"id"`
	System                 bool    `json:"system"`
	CreatedAt              string  `json:"createdAt"`
	UpdatedAt              string  `json:"updatedAt"`
	Body                   string  `json:"body"`
	Author                 gqlUser `json:"author"`
	MaxAccessLevelOfAuthor string  `json:"maxAccessLevelOfAuthor"`
	Discussion             struct {
		ID       string `json:"id"`
		Resolved bool   `json:"resolved"`
	} `json:"discussion"`
	Position *struct {
		NewPath string `json:"newPath"`
		OldPath string `json:"oldPath"`
		NewLine int    `json:"newLine"`
		OldLine int    `json:"oldLine"`
	} `json:"position"`
}
