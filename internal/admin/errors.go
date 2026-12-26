package admin

import (
	"errors"
	"fmt"
)

// UsageError reports an invocation problem, such as a missing required option.
// The CLI maps it to exit status 2; every other error maps to status 1.
type UsageError struct {
	msg string
}

func (e *UsageError) Error() string { return e.msg }

func usagef(format string, args ...any) error {
	return &UsageError{msg: fmt.Sprintf(format, args...)}
}

// usageFrom marks an existing error as an invocation error without changing
// its message. The TPM helpers use it for agent configuration load failures,
// which the original CLI also reported with exit status 2.
func usageFrom(err error) error {
	return &UsageError{msg: err.Error()}
}

// IsUsage reports whether err is a UsageError.
func IsUsage(err error) bool {
	var u *UsageError
	return errors.As(err, &u)
}
