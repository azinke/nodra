// Package settings loads version 1 CLI settings. Environment contains literal,
// non-secret workflow variable values. The GitLab frontend uses them during
// variable expansion and job selection; other frontends forward them to child
// processes. SecretProvider selects "env" or "keyring" (default); SecretEnv
// maps SCOPE/NAME references to portable environment variable names, and
// SecretGrants maps JOB/BINDING pairs to SCOPE/NAME references. Secret mapping
// fields and secret_provider are accepted only in user configuration;
// secret_provider may also be overridden with NOD_SECRET_PROVIDER. Project
// configuration may set environment.
//
// Precedence is flags, NOD_* environment variables, project configuration, user
// configuration, then defaults. Sources uses the labels "flag", "env", "project",
// "user", and "default", keyed by the YAML field name (including "storage_root").
// Maps are replaced as a whole when a higher-precedence layer provides that
// field, except when project configuration opts into environment_merge. In
// that case project environment entries overlay the user environment map.
// Individual environment and secret mapping entries can be updated with
// Set using field.NAME or field.SCOPE/NAME keys.
// Paths declared in configuration are relative to that file's directory; flag
// and environment paths are relative to Options.Dir. The default workspace is
// Options.Dir; the default workflow file is nod.workflow.json in the effective
// workspace. The project file is selected using workspace
// from flags, environment, or user configuration before loading project settings.
//
// The default project and user files are .nod.yaml and
// os.UserConfigDir()/nod/config.yaml. If either is absent, its .yml counterpart
// is used; .yaml takes precedence when both exist. Explicit paths are exact.
// On Linux and other
// Unix systems the storage default is $XDG_STATE_HOME/nod, or
// $HOME/.local/state/nod when XDG_STATE_HOME is unset. On macOS it is
// $HOME/Library/Application Support/nod; on Windows it is
// os.UserConfigDir()/nod/state. XDG_STATE_HOME must be absolute when supplied.
// Loading never creates storage or retrieves credentials.
// When loading fails after defaults are initialized, the returned Effective
// retains settings from fully validated earlier documents and any valid format
// override from environment or flags. It is suitable only for formatting the
// error, not execution. Malformed documents do not contribute settings.
//
// Set writes only user configuration, using an atomic replacement with file mode
// 0600 and configuration-directory mode 0700. Relative paths passed to Set are
// stored absolute, resolved against the invocation directory. Version is required
// in existing configuration and cannot be changed with Set.
//
// A kernel-managed exclusive lock serializes the entire Set read-modify-write
// transaction across goroutines and processes. The private .nod-config.lock file
// persists in the configuration directory and must not be removed while writers
// may be running. Locks release automatically when the owning process exits.
// Configuration directories and lock files must belong to the current user and
// must not be symlinks; lock files must also have exactly one hard link. Unix uses
// flock and owner-only permissions; Windows uses LockFileEx and an owner-only DACL.
// Unsupported platforms return an explicit infrastructure error rather than
// performing an unlocked update.
package settings
