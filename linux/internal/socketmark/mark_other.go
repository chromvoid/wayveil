//go:build !linux && !windows

package socketmark

import "errors"

func Protect(int) error { return errors.New("Socket marks require Linux.") }
