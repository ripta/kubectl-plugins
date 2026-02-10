package dynaward

import (
	"errors"
	"fmt"
	"net/http"
)

// ForwardError is an error with an associated HTTP status code for
// differentiated error responses to clients.
type ForwardError struct {
	StatusCode int
	Message    string
	Err        error
}

func (e *ForwardError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

func (e *ForwardError) Unwrap() error {
	return e.Err
}

func NewForwardError(statusCode int, message string, err error) *ForwardError {
	return &ForwardError{
		StatusCode: statusCode,
		Message:    message,
		Err:        err,
	}
}

// forwardErrorStatusCode extracts an HTTP status code from a ForwardError,
// falling back to 500 if the error is not a ForwardError.
func forwardErrorStatusCode(err error) int {
	var fe *ForwardError
	if errors.As(err, &fe) {
		return fe.StatusCode
	}
	return http.StatusInternalServerError
}

// isRetryableError returns true if the error is a ForwardError with a 5xx
// status code, indicating a transient failure that may succeed on retry.
func isRetryableError(err error) bool {
	var fe *ForwardError
	if errors.As(err, &fe) {
		return fe.StatusCode >= 500
	}
	return false
}
