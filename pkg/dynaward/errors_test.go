package dynaward

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

type forwardErrorErrorTest struct {
	name string
	fe   *ForwardError
	want string
}

var forwardErrorErrorTests = []forwardErrorErrorTest{
	{
		name: "with wrapped error",
		fe:   NewForwardError(http.StatusNotFound, "not found", fmt.Errorf("inner")),
		want: "not found: inner",
	},
	{
		name: "without wrapped error",
		fe:   NewForwardError(http.StatusForbidden, "forbidden", nil),
		want: "forbidden",
	},
}

func TestForwardError_Error(t *testing.T) {
	for _, tt := range forwardErrorErrorTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.fe.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestForwardError_Unwrap(t *testing.T) {
	inner := fmt.Errorf("inner cause")
	fe := NewForwardError(http.StatusBadGateway, "gateway", inner)

	if got := fe.Unwrap(); got != inner {
		t.Errorf("Unwrap() = %v, want %v", got, inner)
	}

	feNil := NewForwardError(http.StatusBadRequest, "bad", nil)
	if got := feNil.Unwrap(); got != nil {
		t.Errorf("Unwrap() = %v, want nil", got)
	}
}

func TestForwardError_ErrorsAs(t *testing.T) {
	inner := fmt.Errorf("wrapped")
	fe := NewForwardError(http.StatusNotFound, "not found", inner)

	wrapped := fmt.Errorf("outer: %w", fe)

	var target *ForwardError
	if !errors.As(wrapped, &target) {
		t.Fatal("errors.As should find ForwardError in chain")
	}
	if target.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want %d", target.StatusCode, http.StatusNotFound)
	}
}

type forwardErrorStatusCodeTest struct {
	name string
	err  error
	want int
}

var forwardErrorStatusCodeTests = []forwardErrorStatusCodeTest{
	{
		name: "ForwardError 400",
		err:  NewForwardError(http.StatusBadRequest, "bad", nil),
		want: http.StatusBadRequest,
	},
	{
		name: "ForwardError 502",
		err:  NewForwardError(http.StatusBadGateway, "gw", nil),
		want: http.StatusBadGateway,
	},
	{
		name: "wrapped ForwardError",
		err:  fmt.Errorf("wrap: %w", NewForwardError(http.StatusNotFound, "nf", nil)),
		want: http.StatusNotFound,
	},
	{
		name: "plain error",
		err:  fmt.Errorf("plain"),
		want: http.StatusInternalServerError,
	},
}

func TestForwardErrorStatusCode(t *testing.T) {
	for _, tt := range forwardErrorStatusCodeTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := forwardErrorStatusCode(tt.err); got != tt.want {
				t.Errorf("forwardErrorStatusCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

type isRetryableErrorTest struct {
	name string
	err  error
	want bool
}

var isRetryableErrorTests = []isRetryableErrorTest{
	{
		name: "5xx is retryable",
		err:  NewForwardError(http.StatusBadGateway, "gw", nil),
		want: true,
	},
	{
		name: "503 is retryable",
		err:  NewForwardError(http.StatusServiceUnavailable, "unavail", nil),
		want: true,
	},
	{
		name: "4xx is not retryable",
		err:  NewForwardError(http.StatusNotFound, "nf", nil),
		want: false,
	},
	{
		name: "400 is not retryable",
		err:  NewForwardError(http.StatusBadRequest, "bad", nil),
		want: false,
	},
	{
		name: "403 is not retryable",
		err:  NewForwardError(http.StatusForbidden, "forbidden", nil),
		want: false,
	},
	{
		name: "plain error is not retryable",
		err:  fmt.Errorf("plain"),
		want: false,
	},
	{
		name: "wrapped 5xx is retryable",
		err:  fmt.Errorf("wrap: %w", NewForwardError(http.StatusBadGateway, "gw", nil)),
		want: true,
	},
}

func TestIsRetryableError(t *testing.T) {
	for _, tt := range isRetryableErrorTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryableError(tt.err); got != tt.want {
				t.Errorf("isRetryableError() = %v, want %v", got, tt.want)
			}
		})
	}
}
