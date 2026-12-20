//go:build !linux

package main

// setSubreaper is a no-op outside Linux; orphans go to init there.
func setSubreaper(bool) error { return nil }

// descendantPIDs is unavailable without /proc; callers fall back to killing
// pi's process group.
func descendantPIDs(int) []int { return nil }
