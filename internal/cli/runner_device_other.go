//go:build !linux

package cli

import "os"

func hardwareDeviceKey(os.FileInfo) (string, error) { return "", nil }
