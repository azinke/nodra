package liveattach

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func platformError() error {
	version := windows.RtlGetVersion()
	if version.MajorVersion < 10 || version.MajorVersion == 10 && version.BuildNumber < 17763 {
		return errors.New("live shell attachment requires Windows 10 version 1809 or Windows Server 2019 or later")
	}
	return nil
}

func defaultLocalShell() (string, error) {
	directory, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("locate the Windows system shell: %w", err)
	}
	return filepath.Join(directory, "cmd.exe"), nil
}
