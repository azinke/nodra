package engine

import (
	"context"

	"github.com/azinke/nodra/pkg/workflow"
)

// Frontend translates declared input into a provider-neutral workflow.
// Implementations must be safe for concurrent calls.
type Frontend interface {
	Load(context.Context, LoadRequest) (LoadResult, error)
}

type LoadRequest struct {
	File      string
	Workspace string
	Offline   bool
}

type Source struct {
	Identity string `json:"identity"`
	Digest   string `json:"digest"`
}

type LoadResult struct {
	Workflow    workflow.Workflow
	Diagnostics []workflow.Diagnostic
	Sources     []Source
}
