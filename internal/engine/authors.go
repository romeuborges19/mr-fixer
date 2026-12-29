package engine

import (
	"strings"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type authorPolicy struct {
	ignored  map[string]bool
	allowed  map[string]bool
	minLevel domain.AccessLevel
}

func (p authorPolicy) trusts(note domain.Note, currentUser string) bool {
	if currentUser != "" && strings.EqualFold(note.Author, currentUser) {
		return false
	}
	author := strings.ToLower(note.Author)
	if p.ignored[author] {
		return false
	}
	if len(p.allowed) > 0 {
		return p.allowed[author]
	}
	return note.AuthorAccessLevel >= p.minLevel
}
