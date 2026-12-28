package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

type AgentStatus string

const (
	AgentStatusIdle    AgentStatus = "idle"
	AgentStatusDone    AgentStatus = "done"
	AgentStatusWorking AgentStatus = "working"
	AgentStatusBlocked AgentStatus = "blocked"
	AgentStatusError   AgentStatus = "error"
	AgentStatusUnknown AgentStatus = "unknown"
)

func (s AgentStatus) IsReadyForInput() bool {
	return s == AgentStatusIdle || s == AgentStatusDone
}

type RepoRemote struct {
	Host        string
	ProjectPath string
}

func (r RepoRemote) Key() string {
	return strings.ToLower(r.Host) + "/" + strings.Trim(r.ProjectPath, "/")
}

type FixerKey struct {
	Forge       string
	Host        string
	ProjectPath string
	MRIID       int
}

func (k FixerKey) String() string {
	return fmt.Sprintf("%s:%s/%s#%d", k.Forge, strings.ToLower(k.Host), strings.Trim(k.ProjectPath, "/"), k.MRIID)
}

func (k FixerKey) ShortHash() string {
	sum := sha256.Sum256([]byte(k.String()))
	return hex.EncodeToString(sum[:8])
}

type OpenWorkspace struct {
	WorkspaceID string
	CWD         string
	Metadata    map[string]string
}

type GitWorktree struct {
	Root         string
	Branch       string
	HeadSHA      string
	Dirty        bool
	DirtySummary string
	Remote       RepoRemote
}

type ResolvedWorkspace struct {
	Workspace OpenWorkspace
	Worktree  GitWorktree
}

func (w ResolvedWorkspace) BranchKey() string {
	return w.Worktree.Remote.Key() + "@" + w.Worktree.Branch
}

type MergeRequest struct {
	Key          FixerKey
	Title        string
	WebURL       string
	State        string
	SourceBranch string
	TargetBranch string
	Author       string
	HeadSHA      string
}

type DiffPosition struct {
	NewPath      string
	OldPath      string
	NewLine      int
	OldLine      int
	PositionType string
}

type Note struct {
	ID           string
	DiscussionID string
	Author       string
	Body         string
	System       bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Position     *DiffPosition
}

type Discussion struct {
	ID         string
	Resolved   bool
	Resolvable bool
	Notes      []Note
}

type ReviewSnapshot struct {
	MR             MergeRequest
	CurrentUser    string
	ReviewerStates map[string]string
	Discussions    []Discussion
	FetchedAt      time.Time
}

type ReviewBatch struct {
	MR               MergeRequest
	Worktree         GitWorktree
	WorkspaceID      string
	Discussions      []Discussion
	NewNoteIDs       map[string]bool
	ReviewerStates   map[string]string
	TriggerReason    string
	DirtyBeforeSpawn bool
	IsFollowUp       bool
}

type AgentSession struct {
	ID     string
	CWD    string
	Status AgentStatus
	Alive  bool
	Labels map[string]string
}

type SpawnRequest struct {
	Key         FixerKey
	Name        string
	CWD         string
	WorkspaceID string
	Template    string
	InitialMsg  string
	Labels      map[string]string
}

type HarnessEventKind string

const (
	EventWorkspaceChanged HarnessEventKind = "workspace_changed"
	EventAgentStatus      HarnessEventKind = "agent_status"
	EventAgentExited      HarnessEventKind = "agent_exited"
)

type HarnessEvent struct {
	Kind    HarnessEventKind
	AgentID string
	Status  AgentStatus
}
