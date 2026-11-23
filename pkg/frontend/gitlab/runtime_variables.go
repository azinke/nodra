package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	scopedvars "github.com/azinke/nodra/pkg/variables"
)

type VariableSources struct {
	Project  string
	Groups   []string
	Instance bool
}

// LoadRuntimeVariables reads explicitly authorized GitLab variable scopes.
// It keeps values in memory and does not use the source cache.
func (resolver *HTTPSourceResolver) LoadRuntimeVariables(ctx context.Context, sources VariableSources) ([][]scopedvars.Entry, error) {
	if resolver.options.Offline || !resolver.trusted[resolver.endpoint.Host] || resolver.tokens[resolver.endpoint.Host] == "" {
		return nil, errors.New("GitLab variable sources require an online, trusted endpoint and a credential")
	}
	if !validVariableNamespace(sources.Project) || len(sources.Groups) > 20 {
		return nil, errors.New("invalid GitLab variable project path or too many groups")
	}
	groups := append([]string(nil), sources.Groups...)
	sort.Slice(groups, func(i, j int) bool { return len(groups[i]) > len(groups[j]) })
	seen := make(map[string]bool, len(groups))
	endpoints := []string{"/projects/" + url.PathEscape(sources.Project) + "/variables"}
	for _, group := range groups {
		if !validVariableNamespace(group) || !strings.HasPrefix(sources.Project, group+"/") || seen[group] {
			return nil, errors.New("GitLab variable groups must be distinct parents of the selected project")
		}
		seen[group] = true
		endpoints = append(endpoints, "/groups/"+url.PathEscape(group)+"/variables")
	}
	if sources.Instance {
		endpoints = append(endpoints, "/admin/ci/variables")
	}
	remaining := 10000
	layers := make([][]scopedvars.Entry, 0, len(endpoints))
	for _, endpoint := range endpoints {
		entries, err := resolver.variableLayer(ctx, endpoint, remaining)
		if err != nil {
			return nil, err
		}
		remaining -= len(entries)
		layers = append(layers, entries)
	}
	return layers, nil
}

func validVariableNamespace(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || !projectPathSegment.MatchString(part) {
			return false
		}
	}
	return true
}

func (resolver *HTTPSourceResolver) variableLayer(ctx context.Context, endpoint string, limit int) ([]scopedvars.Entry, error) {
	const perPage = 100
	var result []scopedvars.Entry
	for page := 1; page <= 101; page++ {
		address := strings.TrimSuffix(resolver.endpoint.String(), "/") + "/api/v4" + endpoint +
			"?per_page=100&page=" + strconv.Itoa(page)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, errors.New("invalid GitLab variable request")
		}
		request.Header.Set("PRIVATE-TOKEN", resolver.tokens[resolver.endpoint.Host])
		response, err := resolver.client.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("GitLab variable request failed")
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("GitLab variable source %s returned HTTP %d", endpoint, response.StatusCode)
		}
		const maxPageBytes = 2 << 20
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxPageBytes+1))
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil || len(body) > maxPageBytes {
			return nil, errors.New("could not read bounded GitLab variable response")
		}
		entries, err := decodeVariablePage(body, min(perPage, limit-len(result)))
		if err != nil {
			return nil, err
		}
		result = append(result, entries...)
		next := response.Header.Get("X-Next-Page")
		if next == "" && len(entries) < perPage {
			return result, nil
		}
		if next != "" && next != strconv.Itoa(page+1) {
			return nil, errors.New("invalid GitLab variable pagination")
		}
	}
	return nil, errors.New("GitLab variable source exceeded pagination limits")
}

func decodeVariablePage(body []byte, maxEntries int) ([]scopedvars.Entry, error) {
	var records []struct {
		Name      string  `json:"key"`
		Value     *string `json:"value"`
		Type      string  `json:"variable_type"`
		Scope     string  `json:"environment_scope"`
		Protected bool    `json:"protected"`
		Raw       *bool   `json:"raw"`
	}
	if err := json.Unmarshal(body, &records); err != nil || records == nil || len(records) > maxEntries {
		return nil, errors.New("invalid or oversized GitLab variable response")
	}
	result := make([]scopedvars.Entry, 0, len(records))
	for _, record := range records {
		if record.Value == nil || len(*record.Value) > 10000 || record.Type != "" && record.Type != "env_var" && record.Type != "file" {
			return nil, errors.New("GitLab returned an unavailable or invalid variable")
		}
		var value secret.Value
		if *record.Value != "" {
			value, _ = secret.NewValue([]byte(*record.Value))
		}
		result = append(result, scopedvars.Entry{
			Name: record.Name, Scope: record.Scope, Protected: record.Protected,
			Variable: engine.RuntimeVariable{Value: value, File: record.Type == "file", Expand: record.Raw != nil && !*record.Raw},
		})
	}
	return result, nil
}
