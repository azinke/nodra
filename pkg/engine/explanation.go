package engine

// JobExplanation describes frontend eligibility, independently of subsequent
// plan selection or runtime dependency status. It never contains variable values.
type JobExplanation struct {
	JobID            string            `json:"job_id"`
	Source           string            `json:"source,omitempty"`
	Included         bool              `json:"included"`
	Reason           string            `json:"reason"`
	MissingVariables []string          `json:"missing_variables,omitempty"`
	Rules            []RuleExplanation `json:"rules,omitempty"`
	Variables        []VariableOrigin  `json:"variables,omitempty"`
}

// VariableOrigin lists contributing definition layers in descending precedence.
// Runtime-only sources such as artifact reports resolve after planning.
type VariableOrigin struct {
	Name    string   `json:"name"`
	Sources []string `json:"sources"`
}

// RuleExplanation records a visited rule, including the effective When policy
// of the first matching clause.
type RuleExplanation struct {
	Index      int             `json:"index"`
	Matched    bool            `json:"matched"`
	When       string          `json:"when,omitempty"`
	Conditions []RuleCondition `json:"conditions,omitempty"`
}

// RuleCondition records only evaluated conditions; later conditions in a
// nonmatching clause are deliberately not evaluated for explanation.
type RuleCondition struct {
	Kind    string `json:"kind"`
	Matched bool   `json:"matched"`
}
