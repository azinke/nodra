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
