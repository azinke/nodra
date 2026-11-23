// Package variables selects private runtime variables for a job environment.
package variables

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
)

// Entry describes a binding from an operator-authorized source.
type Entry struct {
	Name      string
	Scope     string
	Protected bool
	Variable  engine.RuntimeVariable
}

type Scoped struct {
	defaults map[string]engine.RuntimeVariable
	scoped   map[string][]scopedEntry
}

type scopedEntry struct {
	entry    Entry
	wildcard *regexp.Regexp
	layer    int
}

// NewScoped builds a selector from layers in descending precedence. Within
// each layer, an exact scope wins, then the most specific matching wildcard.
func NewScoped(layers [][]Entry, protected bool) (*Scoped, error) {
	provider := &Scoped{defaults: make(map[string]engine.RuntimeVariable), scoped: make(map[string][]scopedEntry)}
	covered := make(map[string]bool)
	entries, totalBytes := 0, 0
	for priority, layer := range layers {
		seen := make(map[[2]string]bool, len(layer))
		for _, item := range layer {
			entries++
			value := item.Variable.Value.Reveal()
			totalBytes += len(value)
			clear(value)
			if entries > 10000 || totalBytes > 8<<20 {
				return nil, errors.New("runtime variable sources exceed size or entry budget")
			}
			if item.Scope == "" {
				item.Scope = "*"
			}
			if !secret.ValidEnvName(item.Name) || len(item.Scope) > 255 || strings.ContainsRune(item.Scope, 0) {
				return nil, errors.New("invalid runtime variable name or environment scope")
			}
			key := [2]string{item.Name, item.Scope}
			if seen[key] {
				return nil, errors.New("duplicate variable and environment scope in a variable source")
			}
			seen[key] = true
		}
		for _, item := range layer {
			if item.Protected && !protected {
				continue
			}
			if covered[item.Name] {
				continue
			}
			value := scopedEntry{entry: item, layer: priority}
			if item.Scope == "" || item.Scope == "*" {
				// Keep this default at the end of its layer, after more
				// specific entries. Lower layers cannot override it.
				provider.defaults[item.Name] = item.Variable
				continue
			}
			if strings.Contains(item.Scope, "*") {
				value.wildcard = regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(item.Scope), "\\*", ".*") + "$")
			}
			provider.scoped[item.Name] = append(provider.scoped[item.Name], value)
		}
		for name := range provider.defaults {
			covered[name] = true
		}
	}
	for _, entries := range provider.scoped {
		sort.Slice(entries, func(i, j int) bool {
			first, second := entries[i], entries[j]
			if first.layer != second.layer {
				return first.layer < second.layer
			}
			if (first.wildcard == nil) != (second.wildcard == nil) {
				return first.wildcard == nil
			}
			if len(first.entry.Scope) != len(second.entry.Scope) {
				return len(first.entry.Scope) > len(second.entry.Scope)
			}
			return first.entry.Scope < second.entry.Scope
		})
	}
	return provider, nil
}

func (source *Scoped) Variables(ctx context.Context, request engine.VariableRequest) (map[string]engine.RuntimeVariable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make(map[string]engine.RuntimeVariable, len(source.defaults)+len(source.scoped))
	for name, value := range source.defaults {
		result[name] = value
	}
	if request.Environment == "" {
		return result, nil
	}
	for name, candidates := range source.scoped {
		for _, candidate := range candidates {
			if candidate.entry.Scope == request.Environment || candidate.wildcard != nil && candidate.wildcard.MatchString(request.Environment) {
				result[name] = candidate.entry.Variable
				break
			}
		}
	}
	return result, nil
}
