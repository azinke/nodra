// Package json loads strict versioned provider-neutral workflow documents.
// It reads only the declared local file, performs no network access, and never
// executes commands. Relative command directories resolve from the workspace
// supplied to the execution backend, not from the source file.
package json
