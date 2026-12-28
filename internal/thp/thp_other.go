//go:build !linux

// Package thp turns transparent huge pages off for the process, where the
// platform has them.
package thp

// Disable does nothing on platforms without transparent huge pages.
func Disable() error { return nil }
