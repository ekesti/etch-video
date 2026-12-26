package media

import (
	"errors"
	"fmt"
)

// Sentinel errors returned by media, engine, and view operations.
var (
	ErrUnsupported    = errors.New("etch-video: platform video backend unsupported")
	ErrClosed         = errors.New("etch-video: player is closed")
	ErrNotReady       = errors.New("etch-video: media is not ready")
	ErrInvalidSource  = errors.New("etch-video: invalid media source")
	ErrNoMedia        = errors.New("etch-video: no media source opened")
	ErrDecode         = errors.New("etch-video: media decode error")
	ErrRuntimeMissing = errors.New("etch-video: required OS video runtime unavailable")
)

// Error wraps an operation-scoped video error while preserving errors.Is and
// errors.As unwrapping semantics.
type Error struct {
	Op     string
	Source string
	Err    error
}

// Error formats the structured video error.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Op != "" && e.Source != "":
		return fmt.Sprintf("etch-video %s %q: %v", e.Op, e.Source, e.Err)
	case e.Op != "":
		return fmt.Sprintf("etch-video %s: %v", e.Op, e.Err)
	case e.Source != "":
		return fmt.Sprintf("etch-video %q: %v", e.Source, e.Err)
	default:
		return fmt.Sprintf("etch-video: %v", e.Err)
	}
}

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
