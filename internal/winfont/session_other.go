//go:build !windows

package winfont

// LogonSessionID is "" off Windows, where no fonts are ever loaded.
func LogonSessionID() string { return "" }
