package ports

import (
	"context"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type ForgeProvider interface {
	Name() string
	CanHandle(remote domain.RepoRemote) bool
	CurrentUser(ctx context.Context, host string) (string, error)
	FindOpenMR(ctx context.Context, remote domain.RepoRemote, branch string, onlyAuthored bool) (*domain.MergeRequest, error)
	FetchReviewSnapshot(ctx context.Context, mr domain.MergeRequest) (*domain.ReviewSnapshot, error)
}
