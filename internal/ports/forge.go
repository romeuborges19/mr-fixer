package ports

import (
	"context"
	"errors"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

var (
	ErrForgeUnavailable = errors.New("forge host is unavailable")
	ErrMRNotFound       = errors.New("merge request not found")
)

type ForgeProvider interface {
	CanHandle(remote domain.RepoRemote) bool
	FindOpenMR(ctx context.Context, wt domain.GitWorktree, onlyAuthored bool) (*domain.MergeRequest, error)
	FetchReviewSnapshot(ctx context.Context, mr domain.MergeRequest) (*domain.ReviewSnapshot, error)
}
