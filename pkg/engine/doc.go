// Package engine plans workflows and schedules their jobs through injected backends.
//
// Secrets require explicit per-job grants in PlanRequest and an injected provider.
// Planning never resolves credentials. Each runnable attempt resolves its own
// approved bindings, registers values with a run-local redactor, and supplies
// ordinary values in JobInvocation.Secrets. File-backed bindings are materialized
// in a private temporary directory on supported platforms and supplied by path in
// JobInvocation.SecretFilePaths.
// All job streams pass through redaction, including library use, but transformed values
// and malicious scripts can leak: this is not a sandbox. Backends must not expose
// credentials in errors or events.
package engine
