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
	Explain bool
	// Merged requests merged source content instead of an executable workflow.
	Merged    bool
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
	// InputYAML optionally supplies the original YAML spelling of Inputs for
	// frontends that need to retain mapping insertion order.
	InputYAML map[string]string `json:"-"`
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
	// ResolveChanges can supply missing diff context on demand. An empty ref
	// requests the event's default comparison. The callback must be safe for
	// concurrent deferred child loads.
	ResolveChanges func(ref string) (ChangeSet, error) `json:"-"`
}

// ChangeSet represents an available comparison. All marks an event where
// every change pattern is considered applicable, such as a new branch push.
type ChangeSet struct {
	Paths []string
	All   bool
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
	Merged       *MergedConfiguration
}

// MergedConfiguration is a frontend's source after resolving its includes.
type MergedConfiguration struct {
	MediaType string `json:"media_type"`
	Content   string `json:"content"`
}
