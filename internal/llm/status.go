package llm

import "errors"

// HTTPStatusError is implemented by each provider client's API error. It lets
// the session runner ask what kind of refusal it got without importing every
// provider package.
type HTTPStatusError interface {
	error
	// HTTPStatus is the response status, or the status equivalent to an
	// error the provider reported inside an already-open stream. Zero when
	// neither is known.
	HTTPStatus() int
}

// StatusOf returns the HTTP status carried by err, or 0.
func StatusOf(err error) int {
	var status HTTPStatusError
	if errors.As(err, &status) {
		return status.HTTPStatus()
	}
	return 0
}

// MaxErrorBodyBytes caps how much of a failed response's body is read. An
// error body is a short JSON envelope; reading without a limit let a
// misbehaving endpoint — an HTML error page streamed forever, a proxy echoing
// the request — hold the turn and grow memory until the context ended.
const MaxErrorBodyBytes = 1 << 20
