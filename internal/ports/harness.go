package ports

import (
	"context"
	"errors"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

var (
	ErrAgentBusy         = errors.New("agent is currently working")
	ErrAgentBlocked      = errors.New("agent needs user attention")
	ErrAgentGone         = errors.New("agent is no longer running")
	ErrNotDelivered      = errors.New("message was not delivered")
	ErrDeliveryUncertain = errors.New("message delivery status is uncertain")
)

type WorkspaceHarness interface {
	Name() string
	ListOpenWorkspaces(ctx context.Context) ([]domain.OpenWorkspace, error)
	FindFixer(ctx context.Context, key domain.FixerKey) (*domain.AgentSession, error)
	SpawnFixer(ctx context.Context, req domain.SpawnRequest) (*domain.AgentSession, error)
	SendMessage(ctx context.Context, id string, msg string) error
	UpdateLabels(ctx context.Context, id string, labels map[string]string) error
	SubscribeEvents(ctx context.Context) (<-chan domain.HarnessEvent, error)
}
