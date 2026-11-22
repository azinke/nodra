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
	// Explain retains frontend selection decisions, including excluded jobs.
	Explain   bool
	File      string
	Workspace string
	Offline   bool
	// Variables supplies caller-provided pipeline variables to frontends.
	Variables map[string]string
	// Predefined supplies provider-style predefined variables derived by the
	// caller, such as Git commit context. Frontends give them the lowest
	// precedence and do not treat them as caller-supplied pipeline variables.
	Predefined map[string]string
	// Inputs supplies typed source inputs to frontends.
	Inputs map[string]any
	// JobInputs supplies explicitly typed per-job input overrides.
	JobInputs map[string]map[string]any
	// Context contains explicit repository and event data required by source
	// frontends to evaluate repository-dependent conditions.
	Context InvocationContext
	// RunID is the identity the caller will pass in RunOptions.RunID, letting
	// frontends expose it as a predefined variable. Empty means unknown.
	RunID string
}

// InvocationContext is provider-neutral repository and event data for loading
// a workflow. A nil ChangedPaths slice means unavailable; an empty, non-nil
// slice means the caller knows there are no changed paths.
type InvocationContext struct {
	Ref          string
	Event        string
	ChangedPaths []string
	ChangesByRef map[string][]string
}

type Source struct {
	Identity string `json:"identity"`
	Digest   string `json:"digest"`
}

type LoadResult struct {
	Explanations []JobExplanation
	Workflow     workflow.Workflow
	Diagnostics  []workflow.Diagnostic
	Sources      []Source
	ChildLoader  ChildLoader
}
