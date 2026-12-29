package engine

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

//go:embed prompt.md.tmpl
var defaultPromptTemplate string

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
	r := &PromptRenderer{tmpl: tmpl}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *PromptRenderer) validate() error {
	created := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	sample := domain.ReviewBatch{
		MR: domain.MergeRequest{
			Key:          domain.FixerKey{Forge: "gitlab", Host: "gitlab.example.com", ProjectPath: "group/app", MRIID: 1},
			Title:        "Sample",
			WebURL:       "https://gitlab.example.com/group/app/-/merge_requests/1",
			SourceBranch: "feature",
			TargetBranch: "main",
			HeadSHA:      "remote-sha",
		},
		Worktree:         domain.GitWorktree{Root: "/tmp/app", Branch: "feature", HeadSHA: "local-sha"},
		ReviewerStates:   map[string]domain.ReviewState{"reviewer": domain.ReviewStateRequestedChanges},
		TriggerReason:    reasonDebounce,
		DirtyBeforeSpawn: true,
		NewNoteIDs:       map[string]bool{"n2": true},
		Discussions: []domain.Discussion{{ID: "d1", Notes: []domain.Note{
			{ID: "n1", Author: "reviewer", Body: "First comment", CreatedAt: created, Position: &domain.DiffPosition{NewPath: "app.go", NewLine: 10}},
			{ID: "n2", Author: "reviewer", Body: "Second comment", CreatedAt: created},
		}}},
	}
	for _, followUp := range []bool{false, true} {
		sample.IsFollowUp = followUp
		out, err := r.Render(sample)
		if err != nil {
			return fmt.Errorf("prompt template fails on a sample review (follow-up=%v): %w", followUp, err)
		}
		if out == "" {
			return fmt.Errorf("prompt template renders an empty prompt (follow-up=%v)", followUp)
		}
	}
	return nil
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
	Author    string
	Timestamp string
	IsNew     bool
	Body      string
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

func (r *PromptRenderer) formatReviewers(states map[string]domain.ReviewState) string {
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
			parts = append(parts, "@"+u+"="+string(states[u]))
		}
	}
	return strings.Join(parts, ", ")
}

func (r *PromptRenderer) buildDiscussions(batch domain.ReviewBatch) []discussionView {
	out := make([]discussionView, 0, len(batch.Discussions))
	for _, d := range batch.Discussions {
		loc := ""
		msgs := make([]messageView, 0, len(d.Notes))
		opener := true
		for _, n := range d.Notes {
			if n.System {
				continue
			}
			isOpener := opener
			opener = false
			if batch.IsFollowUp && !batch.NewNoteIDs[n.ID] && !isOpener {
				continue
			}
			if loc == "" && n.Position != nil {
				loc = r.formatLocation(n.Position)
			}
			msgs = append(msgs, messageView{
				Author:    n.Author,
				Timestamp: n.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"),
				IsNew:     batch.NewNoteIDs[n.ID],
				Body:      r.quoteBody(n.Body),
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

func (r *PromptRenderer) quoteBody(body string) string {
	trimmed := strings.TrimSpace(body)
	fence := strings.Repeat("`", max(3, r.longestBacktickRun(trimmed)+1))
	lines := append([]string{fence + "text"}, strings.Split(trimmed, "\n")...)
	lines = append(lines, fence)
	for i, line := range lines {
		lines[i] = "  " + line
	}
	return strings.Join(lines, "\n")
}

func (r *PromptRenderer) longestBacktickRun(s string) int {
	longest, run := 0, 0
	for _, ch := range s {
		if ch == '`' {
			run++
			longest = max(longest, run)
			continue
		}
		run = 0
	}
	return longest
}
