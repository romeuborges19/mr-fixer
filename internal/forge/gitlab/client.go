package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type Provider struct {
	hosts       map[string]config.GitLabHostConfig
	httpClient  *http.Client
	endpointFmt func(host string) string

	mu     sync.Mutex
	tokens map[string]string
}

func New(cfg config.GitLabConfig) *Provider {
	hosts := make(map[string]config.GitLabHostConfig, len(cfg.Hosts))
	for _, h := range cfg.Hosts {
		key := strings.ToLower(strings.TrimSpace(h.Host))
		h.Host = key
		hosts[key] = h
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Provider{
		hosts:       hosts,
		httpClient:  &http.Client{Timeout: timeout},
		endpointFmt: func(host string) string { return "https://" + host + "/api/graphql" },
		tokens:      make(map[string]string),
	}
}

func (p *Provider) Name() string {
	return "gitlab"
}

func (p *Provider) CanHandle(remote domain.RepoRemote) bool {
	_, ok := p.hosts[strings.ToLower(remote.Host)]
	return ok
}

func (p *Provider) CurrentUser(ctx context.Context, host string) (string, error) {
	var data struct {
		CurrentUser *struct {
			Username string `json:"username"`
		} `json:"currentUser"`
	}
	if err := p.doGraphQL(ctx, host, currentUserQuery, nil, &data); err != nil {
		return "", err
	}
	if data.CurrentUser == nil || data.CurrentUser.Username == "" {
		return "", errors.New("gitlab currentUser returned empty username")
	}
	return data.CurrentUser.Username, nil
}

func (p *Provider) FindOpenMR(ctx context.Context, remote domain.RepoRemote, branch string, onlyAuthored bool) (*domain.MergeRequest, error) {
	var data struct {
		CurrentUser *struct {
			Username string `json:"username"`
		} `json:"currentUser"`
		Project *struct {
			MergeRequests struct {
				Nodes []gqlMR `json:"nodes"`
			} `json:"mergeRequests"`
		} `json:"project"`
	}

	vars := map[string]any{
		"projectPath":    remote.ProjectPath,
		"sourceBranches": []string{branch},
	}
	if err := p.doGraphQL(ctx, remote.Host, findOpenMRQuery, vars, &data); err != nil {
		return nil, err
	}
	if data.Project == nil {
		return nil, nil
	}

	currentUser := ""
	if data.CurrentUser != nil {
		currentUser = data.CurrentUser.Username
	}

	for _, node := range data.Project.MergeRequests.Nodes {
		if node.SourceBranch != branch {
			continue
		}
		if onlyAuthored && currentUser != "" && !strings.EqualFold(node.Author.Username, currentUser) {
			continue
		}
		mr := p.toMergeRequest(remote, node)
		return &mr, nil
	}
	return nil, nil
}

func (p *Provider) FetchReviewSnapshot(ctx context.Context, mr domain.MergeRequest) (*domain.ReviewSnapshot, error) {
	remote := domain.RepoRemote{Host: mr.Key.Host, ProjectPath: mr.Key.ProjectPath}
	snapshot := &domain.ReviewSnapshot{
		MR:             mr,
		ReviewerStates: make(map[string]string),
		FetchedAt:      time.Now().UTC(),
	}

	var cursor *string
	for page := 0; page < 20; page++ {
		var data struct {
			CurrentUser *struct {
				Username string `json:"username"`
			} `json:"currentUser"`
			Project *struct {
				MergeRequest *gqlMRWithDiscussions `json:"mergeRequest"`
			} `json:"project"`
		}

		vars := map[string]any{
			"projectPath": mr.Key.ProjectPath,
			"iid":         strconv.Itoa(mr.Key.MRIID),
			"after":       cursor,
		}
		if err := p.doGraphQL(ctx, mr.Key.Host, reviewSnapshotQuery, vars, &data); err != nil {
			return nil, err
		}
		if data.CurrentUser != nil {
			snapshot.CurrentUser = data.CurrentUser.Username
		}
		if data.Project == nil || data.Project.MergeRequest == nil {
			return nil, fmt.Errorf("merge request %s not found", mr.Key.String())
		}

		node := data.Project.MergeRequest
		if page == 0 {
			snapshot.MR = p.toMergeRequest(remote, node.gqlMR)
			for _, rev := range node.Reviewers.Nodes {
				if rev.Username == "" {
					continue
				}
				state := ""
				if rev.MergeRequestInteraction != nil {
					state = rev.MergeRequestInteraction.ReviewState
				}
				snapshot.ReviewerStates[rev.Username] = state
			}
		}

		for _, d := range node.Discussions.Nodes {
			disc := domain.Discussion{
				ID:         d.ID,
				Resolved:   d.Resolved,
				Resolvable: d.Resolvable,
				Notes:      make([]domain.Note, 0, len(d.Notes.Nodes)),
			}
			for _, n := range d.Notes.Nodes {
				createdAt, _ := time.Parse(time.RFC3339, n.CreatedAt)
				updatedAt, _ := time.Parse(time.RFC3339, n.UpdatedAt)
				note := domain.Note{
					ID:           n.ID,
					DiscussionID: d.ID,
					Author:       n.Author.Username,
					Body:         n.Body,
					System:       n.System,
					CreatedAt:    createdAt,
					UpdatedAt:    updatedAt,
				}
				if n.Position != nil {
					note.Position = &domain.DiffPosition{
						NewPath:      n.Position.NewPath,
						OldPath:      n.Position.OldPath,
						NewLine:      n.Position.NewLine,
						OldLine:      n.Position.OldLine,
						PositionType: n.Position.PositionType,
					}
				}
				disc.Notes = append(disc.Notes, note)
			}
			snapshot.Discussions = append(snapshot.Discussions, disc)
		}

		if !node.Discussions.PageInfo.HasNextPage || node.Discussions.PageInfo.EndCursor == "" {
			break
		}
		next := node.Discussions.PageInfo.EndCursor
		cursor = &next
	}

	return snapshot, nil
}

func (p *Provider) toMergeRequest(remote domain.RepoRemote, node gqlMR) domain.MergeRequest {
	iid, _ := strconv.Atoi(node.IID)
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
	}
}

func (p *Provider) doGraphQL(ctx context.Context, host string, query string, variables map[string]any, dest any) error {
	normHost := strings.ToLower(strings.TrimSpace(host))
	token, err := p.resolveToken(ctx, normHost)
	if err != nil {
		return err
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
		return fmt.Errorf("gitlab graphql %s: %w", normHost, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return fmt.Errorf("read gitlab response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		p.invalidateToken(normHost)
		return fmt.Errorf("gitlab graphql %s: unauthorized (401)", normHost)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab graphql %s: http %d: %s", normHost, resp.StatusCode, strings.TrimSpace(string(raw)))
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
		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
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

type gqlAuthor struct {
	Username string `json:"username"`
}

type gqlMR struct {
	IID          string    `json:"iid"`
	Title        string    `json:"title"`
	WebURL       string    `json:"webUrl"`
	State        string    `json:"state"`
	SourceBranch string    `json:"sourceBranch"`
	TargetBranch string    `json:"targetBranch"`
	DiffHeadSHA  string    `json:"diffHeadSha"`
	Author       gqlAuthor `json:"author"`
}

type gqlMRWithDiscussions struct {
	gqlMR
	Reviewers struct {
		Nodes []struct {
			Username                string `json:"username"`
			MergeRequestInteraction *struct {
				ReviewState string `json:"reviewState"`
			} `json:"mergeRequestInteraction"`
		} `json:"nodes"`
	} `json:"reviewers"`
	Discussions struct {
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []struct {
			ID         string `json:"id"`
			Resolved   bool   `json:"resolved"`
			Resolvable bool   `json:"resolvable"`
			Notes      struct {
				Nodes []struct {
					ID        string    `json:"id"`
					System    bool      `json:"system"`
					CreatedAt string    `json:"createdAt"`
					UpdatedAt string    `json:"updatedAt"`
					Body      string    `json:"body"`
					Author    gqlAuthor `json:"author"`
					Position  *struct {
						NewPath      string `json:"newPath"`
						OldPath      string `json:"oldPath"`
						NewLine      int    `json:"newLine"`
						OldLine      int    `json:"oldLine"`
						PositionType string `json:"positionType"`
					} `json:"position"`
				} `json:"nodes"`
			} `json:"notes"`
		} `json:"nodes"`
	} `json:"discussions"`
}
