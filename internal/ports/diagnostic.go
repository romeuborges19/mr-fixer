package ports

import "context"

type Diagnostic struct {
	Name   string
	Detail string
	Err    error
}

type Diagnoser interface {
	Diagnose(ctx context.Context) []Diagnostic
}
