//go:build !windows

package cache

// transient reports whether err may go away by itself. Other programs that have a file open do not get in
// the way here, unlike on Windows.
func transient(error) bool { return false }
