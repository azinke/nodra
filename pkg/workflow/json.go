package workflow

import "encoding/json"

// MarshalJSON exposes the immutable snapshot instead of an empty object when a
// workflow is embedded in a trigger in plan output.
func (w Workflow) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name      string               `json:"name,omitempty"`
		Jobs      []Job                `json:"jobs"`
		Variables []VariableDefinition `json:"variables,omitempty"`
		Policies  Policies             `json:"policies,omitempty"`
	}{w.name, w.jobs, w.variables, w.policies})
}
