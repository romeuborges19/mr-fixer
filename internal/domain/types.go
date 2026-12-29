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

const MRStateOpened = "opened"

type ReviewState string

const (
	ReviewStateUnreviewed       ReviewState = "unreviewed"
	ReviewStateReviewStarted    ReviewState = "review_started"
	ReviewStateReviewed         ReviewState = "reviewed"
	ReviewStateRequestedChanges ReviewState = "requested_changes"
	ReviewStateApproved         ReviewState = "approved"
	ReviewStateUnapproved       ReviewState = "unapproved"
)

func (s ReviewState) IsSubmitted() bool {
	return s == ReviewStateReviewed || s == ReviewStateRequestedChanges
}

type AccessLevel int

const (
	AccessLevelNone       AccessLevel = 0
	AccessLevelGuest      AccessLevel = 10
	AccessLevelPlanner    AccessLevel = 15
	AccessLevelReporter   AccessLevel = 20
	AccessLevelDeveloper  AccessLevel = 30
	AccessLevelMaintainer AccessLevel = 40
	AccessLevelOwner      AccessLevel = 50
)

var accessLevelNames = map[string]AccessLevel{
	"":           AccessLevelNone,
	"none":       AccessLevelNone,
	"guest":      AccessLevelGuest,
	"planner":    AccessLevelPlanner,
	"reporter":   AccessLevelReporter,
	"developer":  AccessLevelDeveloper,
	"maintainer": AccessLevelMaintainer,
	"owner":      AccessLevelOwner,
}

func ParseAccessLevel(name string) (AccessLevel, bool) {
	level, ok := accessLevelNames[strings.ToLower(strings.TrimSpace(name))]
	return level, ok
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
}

type GitWorktree struct {
	Root     string
	Branch   string
	HeadSHA  string
	Dirty    bool
	Remote   RepoRemote
	Upstream *RepoRemote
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
	NewPath string
	OldPath string
	NewLine int
	OldLine int
}

type Note struct {
	ID                string
	DiscussionID      string
	Author            string
	AuthorAccessLevel AccessLevel
	Body              string
	System            bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
	Position          *DiffPosition
}

type Discussion struct {
	ID       string
	Resolved bool
	Notes    []Note
}

type ReviewSnapshot struct {
	MR             MergeRequest
	CurrentUser    string
	ReviewerStates map[string]ReviewState
	Discussions    []Discussion
}

type ReviewBatch struct {
	MR               MergeRequest
	Worktree         GitWorktree
	Discussions      []Discussion
	NewNoteIDs       map[string]bool
	ReviewerStates   map[string]ReviewState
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
	CWD         string
	WorkspaceID string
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
