//go:build !windows

package liveattach

func defaultLocalShell() (string, error) { return "/bin/sh", nil }
