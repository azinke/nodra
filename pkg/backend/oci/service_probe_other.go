//go:build !linux

package oci

import (
	"context"
	"errors"
	"time"
)

func runServiceNamespaceProbe(int, string, string, []int, time.Duration) int { return 3 }

func probeServiceNamespace(context.Context, string, []string, serviceInspection, string, []int) error {
	return errors.New("local service network-namespace probing requires Linux")
}
