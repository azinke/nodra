//go:build !linux && !darwin && !windows

package local

import (
	"context"
	"errors"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

func platformSupportError() error {
	return errors.New("local backend requires Linux: process-group cleanup cannot be guaranteed on this platform")
}

func findExecutable(string, map[string]string, string) (string, error) {
	return "", platformSupportError()
}

func runProcess(context.Context, string, []string, string, []string, engine.JobOutput, time.Duration) (int, bool, error) {
	return 0, false, platformSupportError()
}
