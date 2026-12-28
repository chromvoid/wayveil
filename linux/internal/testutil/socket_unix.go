//go:build !windows

package testutil

func AllowSocketUser(string) error { return nil }
