package engine

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/template"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

const defaultPromptTemplate = `{{- if .IsFollowUp -}}
New review round arrived for MR !{{ .MR.Key.MRIID }} ({{ .MR.Title }}).
Preserve your prior uncommitted review fixes in this worktree unless explicitly superseded by these new comments.
{{- else -}}
You are the dedicated review fixer for MR !{{ .MR.Key.MRIID }} ({{ .MR.Title }}).
{{- end }}

- **MR:** {{ .MR.WebURL }}
- **Branch:** {{ .MR.SourceBranch }} -> {{ .MR.TargetBranch }}
- **Worktree:** {{ .Worktree.Root }}
- **Trigger:** {{ .TriggerReason }}
{{- if .ReviewerSummary }}
- **Reviewer states:** {{ .ReviewerSummary }}
{{- end }}
{{- if .HeadMismatch }}
- **Warning:** Local HEAD ({{ .Worktree.HeadSHA }}) differs from GitLab MR head ({{ .MR.HeadSHA }}). Verify against current local files before editing.
{{- end }}
{{- if .DirtyBeforeSpawn }}
- **Warning:** This worktree already had uncommitted edits before the first review fix. Do not overwrite or discard unrelated user changes.
{{- end }}

## Instructions
1. **Critique & validate first:** Inspect the actual code, call sites, and tests for every review point below. Do not blindly apply suggestions that are wrong, unnecessary, or introduce regressions.
2. **Implement validated fixes:** Apply clean, minimal changes matching the repository's conventions and run targeted checks/tests for touched code.
3. **Leave all changes uncommitted:** Never run git commit, git push, git reset, or post comments/resolve threads on GitLab.
4. **Report concisely:** Group every discussion below under **Implemented**, **Disagreed / Needs Decision** (with reasoning and a suggested reply), or **Question / Non-actionable** (with a suggested answer).

## Review Discussions
{{- range .Discussions }}

### Discussion {{ .ID }}{{ if .Location }} (` + "`{{ .Location }}`" + `){{ end }}
{{- range .Messages }}
- {{ if .IsNew }}**[NEW]** {{ end }}**@{{ .Author }}** ({{ .Timestamp }}):
{{ .IndentedBody }}
{{- end }}
{{- end }}
`

type PromptRenderer struct {
	tmpl *template.Template
}

func NewPromptRenderer(customTemplatePath string) (*PromptRenderer, error) {
	raw := defaultPromptTemplate
	if strings.TrimSpace(customTemplatePath) != "" {
		content, err := os.ReadFile(customTemplatePath)
		if err != nil {
			return nil, fmt.Errorf("read prompt template %s: %w", customTemplatePath, err)
		}
		raw = string(content)
	}
	tmpl, err := template.New("fixer-prompt").Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse prompt template: %w", err)
	}
	return &PromptRenderer{tmpl: tmpl}, nil
}

type promptView struct {
	MR               domain.MergeRequest
	Worktree         domain.GitWorktree
	TriggerReason    string
	ReviewerSummary  string
	HeadMismatch     bool
	DirtyBeforeSpawn bool
	IsFollowUp       bool
	Discussions      []discussionView
}

type discussionView struct {
	ID       string
	Location string
	Messages []messageView
}

type messageView struct {
	Author       string
	Timestamp    string
	IsNew        bool
	IndentedBody string
}

func (r *PromptRenderer) Render(batch domain.ReviewBatch) (string, error) {
	view := promptView{
		MR:               batch.MR,
		Worktree:         batch.Worktree,
		TriggerReason:    batch.TriggerReason,
		ReviewerSummary:  r.formatReviewers(batch.ReviewerStates),
		HeadMismatch:     batch.MR.HeadSHA != "" && batch.Worktree.HeadSHA != "" && batch.MR.HeadSHA != batch.Worktree.HeadSHA,
		DirtyBeforeSpawn: batch.DirtyBeforeSpawn,
		IsFollowUp:       batch.IsFollowUp,
		Discussions:      r.buildDiscussions(batch),
	}
	var buf bytes.Buffer
	if err := r.tmpl.Execute(&buf, view); err != nil {
		return "", fmt.Errorf("render fixer prompt: %w", err)
	}
	return strings.TrimSpace(buf.String()), nil
}

func (r *PromptRenderer) formatReviewers(states map[string]string) string {
	if len(states) == 0 {
		return ""
	}
	users := make([]string, 0, len(states))
	for u := range states {
		users = append(users, u)
	}
	sort.Strings(users)
	parts := make([]string, 0, len(users))
	for _, u := range users {
		if states[u] != "" {
			parts = append(parts, "@"+u+"="+states[u])
		}
	}
	return strings.Join(parts, ", ")
}

func (r *PromptRenderer) buildDiscussions(batch domain.ReviewBatch) []discussionView {
	out := make([]discussionView, 0, len(batch.Discussions))
	for _, d := range batch.Discussions {
		loc := ""
		msgs := make([]messageView, 0, len(d.Notes))
		for _, n := range d.Notes {
			if n.System {
				continue
			}
			if loc == "" && n.Position != nil {
				loc = r.formatLocation(n.Position)
			}
			msgs = append(msgs, messageView{
				Author:       n.Author,
				Timestamp:    n.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"),
				IsNew:        batch.NewNoteIDs[n.ID],
				IndentedBody: r.indentBody(n.Body),
			})
		}
		if len(msgs) == 0 {
			continue
		}
		out = append(out, discussionView{
			ID:       d.ID,
			Location: loc,
			Messages: msgs,
		})
	}
	return out
}

func (r *PromptRenderer) formatLocation(pos *domain.DiffPosition) string {
	path := pos.NewPath
	if path == "" {
		path = pos.OldPath
	}
	if path == "" {
		return ""
	}
	if pos.NewLine > 0 {
		return fmt.Sprintf("%s:%d", path, pos.NewLine)
	}
	if pos.OldLine > 0 {
		return fmt.Sprintf("%s:%d (old)", path, pos.OldLine)
	}
	return path
}

func (r *PromptRenderer) indentBody(body string) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	for i, line := range lines {
		lines[i] = "  " + line
	}
	return strings.Join(lines, "\n")
}
