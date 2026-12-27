package cache

import (
	"errors"
	"syscall"
)

// errSharingViolation is ERROR_SHARING_VIOLATION, which syscall does not define.
const errSharingViolation = syscall.Errno(32)

// transient reports whether err may go away by itself because it can mean that another program has the file
// open. Virus scanners open files that were just closed, and then renaming fails. Opening a file that is
// deleted but still open elsewhere fails with ERROR_ACCESS_DENIED too.
func transient(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)
}
