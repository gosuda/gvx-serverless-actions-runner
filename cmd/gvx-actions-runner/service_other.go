//go:build !windows

package main

import "context"

// runAsService reports false: only Windows has a service manager protocol that the
// process must speak. systemd and launchd use signals.
func runAsService(func(ctx context.Context) error) (bool, error) { return false, nil }
