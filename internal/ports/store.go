package ports

import (
	"context"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type WatchedMRRecord struct {
	MRKey          string
	Host           string
	ProjectPath    string
	MRIID          int
	SourceBranch   string
	LastState      string
	LastHeadSHA    string
	FixerAgentID   string
	FixerSpawnedAt *time.Time
	UpdatedAt      time.Time
}

type DispatchRecord struct {
	ID        int64
	MRKey     string
	AgentID   string
	NoteIDs   []string
	Status    string
	ErrorText string
	CreatedAt time.Time
}

type StateStore interface {
	Close() error
	UpsertWatchedMR(ctx context.Context, rec WatchedMRRecord) error
	GetWatchedMR(ctx context.Context, mrKey string) (*WatchedMRRecord, error)
	ListWatchedMRs(ctx context.Context) ([]WatchedMRRecord, error)
	MarkNotesProcessed(ctx context.Context, mrKey string, notes map[string]string) error
	GetProcessedNoteIDs(ctx context.Context, mrKey string) (map[string]bool, error)
	GetReviewerStates(ctx context.Context, mrKey string) (map[string]domain.ReviewState, error)
	ReplaceReviewerStates(ctx context.Context, mrKey string, states map[string]domain.ReviewState) error
	RecordDispatch(ctx context.Context, rec DispatchRecord) error
	ListRecentDispatches(ctx context.Context, limit int) ([]DispatchRecord, error)
	PruneClosedMRs(ctx context.Context, updatedBefore time.Time) (int, error)
}
