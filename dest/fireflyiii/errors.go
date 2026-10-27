package fireflyiii

import (
	"errors"
	"fmt"
)

var (
	ErrMappingNotFound  = errors.New("no Firefly III asset account is mapped to this monobank account")
	ErrMappingAmbiguous = errors.New("monobank account is mapped by more than one Firefly III account")
	ErrMappingInactive  = errors.New("mapped Firefly III account is inactive")
	ErrInvalidEvent     = errors.New("invalid transaction event")
)

// HTTPError is a non-successful Firefly III response. It never contains
// request headers, so it is safe to log.
type HTTPError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("firefly-iii %s %s: status %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// retryable reports whether the request may succeed when repeated
func (e *HTTPError) retryable() bool {
	switch {
	case e.Status == 401, e.Status == 403: // token can be fixed without losing events
		return true
	case e.Status == 408, e.Status == 425, e.Status == 429:
		return true
	case e.Status >= 300 && e.Status < 400: // misconfigured URL, keep the event
		return true
	case e.Status >= 500:
		return true
	}
	return false
}
