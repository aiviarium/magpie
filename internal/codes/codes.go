// Package codes maps the platform's errors to Sparrow's core status codes,
// for facets and for jobs' failures.
package codes

import (
	"context"
	"errors"

	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
)

// Of returns the core status code of an error.
func Of(err error) status.Code {
	var se *session.Error
	var f *api.FailureError
	switch {
	case err == nil:
		return status.OK
	case errors.As(err, &se):
		return se.Code
	case errors.As(err, &f):
		return status.Code(f.Failure.Code)
	case errors.Is(err, api.ErrNotFound):
		return status.NotFound
	case errors.Is(err, api.ErrExists):
		return status.AlreadyExists
	case errors.Is(err, api.ErrInvalid):
		return status.InvalidArgument
	case errors.Is(err, api.ErrConflict):
		return status.Aborted
	case errors.Is(err, api.ErrPrecondition):
		return status.FailedPrecondition
	case errors.Is(err, api.ErrDenied):
		return status.PermissionDenied
	case errors.Is(err, api.ErrClosed):
		return status.Unavailable
	case errors.Is(err, context.DeadlineExceeded):
		return status.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return status.Cancelled
	}
	return status.Internal
}

// Failure turns an error into a failure, keeping a failure's own reason.
func Failure(err error) *api.Failure {
	if err == nil {
		return nil
	}
	var f *api.FailureError
	if errors.As(err, &f) {
		c := f.Failure
		return &c
	}
	return &api.Failure{Code: uint64(Of(err)), Message: err.Error()}
}

// Permanent reports whether an error says the work cannot succeed by
// trying again: the input or the state is wrong, not the moment.
func Permanent(err error) bool {
	switch Of(err) {
	case status.InvalidArgument, status.NotFound, status.AlreadyExists, status.PermissionDenied,
		status.FailedPrecondition, status.Unimplemented, status.OutOfRange:
		return true
	}
	return false
}
