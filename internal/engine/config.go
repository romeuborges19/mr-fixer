package engine

import (
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type Config struct {
	WorkspaceReconcile        time.Duration
	MRDiscoveryInterval       time.Duration
	MRWatchInterval           time.Duration
	Batch                     BatchConfig
	IgnoredBranches           []string
	IgnoredAuthors            []string
	AllowedAuthors            []string
	MinAuthorAccessLevel      domain.AccessLevel
	IgnoreResolvedDiscussions bool
	IgnoreExistingBacklog     bool
	RequireCleanTreeOnSpawn   bool
	OnlyAuthoredMRs           bool
	StateRetention            time.Duration
}
