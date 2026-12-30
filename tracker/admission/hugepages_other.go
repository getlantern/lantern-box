//go:build !linux

package admission

func disableHugePages() error { return nil }
