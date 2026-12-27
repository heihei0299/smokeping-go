package server

import (
	"errors"
	"fmt"
)

// ErrReloadPrunePending classifies a reload that took effect but could not
// prune obsolete alert state. The prune is retried in the background with the
// then-current configuration, so callers must not report the previous
// configuration as still active.
var ErrReloadPrunePending = errors.New("reload applied but alert state prune pending retry")

// ReloadPruneError wraps a failed post-reload prune while preserving the
// underlying error and reporting the applied-but-pending classification via
// errors.Is(err, ErrReloadPrunePending) and errors.As.
type ReloadPruneError struct {
	Err error
}

func (e *ReloadPruneError) Error() string {
	return fmt.Sprintf("%s: %v", ErrReloadPrunePending, e.Err)
}

func (e *ReloadPruneError) Unwrap() error { return e.Err }

func (e *ReloadPruneError) Is(target error) bool { return target == ErrReloadPrunePending }
