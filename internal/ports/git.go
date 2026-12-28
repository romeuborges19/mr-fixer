package ports

import (
	"context"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type GitInspector interface {
	Inspect(ctx context.Context, dir string) (*domain.GitWorktree, error)
}
