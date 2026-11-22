//go:build !windows

package winfont

import "context"

// AcquireFontLock is a no-op off Windows, where no fonts are loaded.
func AcquireFontLock(context.Context, string) error { return nil }
