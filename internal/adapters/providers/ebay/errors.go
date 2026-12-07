package ebay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	ebaygo "github.com/keithah/ebay-go"
)

// ErrorKind classifies an eBay failure without carrying any of the underlying
// error text.
type ErrorKind string

const (
	ErrorKindAuth        ErrorKind = "auth"
	ErrorKindCaptcha     ErrorKind = "captcha"
	ErrorKindDailyLimit  ErrorKind = "daily_limit"
	ErrorKindRateLimited ErrorKind = "rate_limited"
	ErrorKindAPI         ErrorKind = "api"
	ErrorKindNotFound    ErrorKind = "not_found"
	ErrorKindUnexpected  ErrorKind = "unexpected_response"
	ErrorKindUnsupported ErrorKind = "unsupported_order"
	ErrorKindCookieFile  ErrorKind = "cookie_file"
	ErrorKindCanceled    ErrorKind = "canceled"
	ErrorKindNetwork     ErrorKind = "network"
)

// Error is a telemetry-safe eBay error. Its message is fixed text plus at most
// an HTTP status, so it is safe to print, log, and send to crash reporting.
//
// It deliberately does not unwrap to the original error: error reporters walk
// the Unwrap chain, and file errors can name the user's home directory. The
// one exception is context cancellation, whose text is fixed and which callers
// need to detect with errors.Is.
type Error struct {
	Kind       ErrorKind
	StatusCode int
	msg        string
	ctxErr     error
}

func (e *Error) Error() string { return e.msg }

// Unwrap exposes context.Canceled / context.DeadlineExceeded only.
func (e *Error) Unwrap() error { return e.ctxErr }

// isolated reports whether a failed order-detail request concerns only that
// order. Every other failure would also affect the orders after it.
func (e *Error) isolated() bool {
	switch e.Kind {
	case ErrorKindNotFound, ErrorKindUnsupported, ErrorKindUnexpected:
		return true
	case ErrorKindAPI:
		// A 403 or an unknown redirect means that eBay blocks the session, not
		// the order.
		return e.StatusCode >= 400 && e.StatusCode < 500 && e.StatusCode != http.StatusForbidden
	default:
		return false
	}
}

// explainsOneOrder reports whether the failure is plausible for a single odd
// order. Any other isolated failure suggests that itemize can no longer read
// eBay's pages.
func (e *Error) explainsOneOrder() bool {
	return e.Kind == ErrorKindNotFound || e.Kind == ErrorKindUnsupported
}

// SanitizeError converts any error from ebay-go into an *Error. It returns nil
// for nil and passes an existing *Error through unchanged.
func SanitizeError(err error) error {
	if err == nil {
		return nil
	}
	return sanitize(err)
}

func sanitize(err error) *Error {
	var already *Error
	var apiErr *ebaygo.APIError
	var pathErr *fs.PathError

	switch {
	case errors.As(err, &already):
		return already
	case errors.Is(err, context.Canceled):
		return &Error{Kind: ErrorKindCanceled, msg: "ebay request canceled", ctxErr: context.Canceled}
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: ErrorKindCanceled, msg: "ebay request timed out", ctxErr: context.DeadlineExceeded}
	case errors.Is(err, ebaygo.ErrAuthRequired):
		return &Error{Kind: ErrorKindAuth, msg: "ebay sign-in expired; run `itemize ebay setup` to sign in again"}
	case errors.Is(err, ebaygo.ErrCaptcha):
		return &Error{Kind: ErrorKindCaptcha, msg: "ebay asked for a bot check; open ebay.com in a browser and complete it, then run `itemize ebay setup`"}
	case errors.Is(err, ebaygo.ErrDailyLimit):
		return &Error{Kind: ErrorKindDailyLimit, msg: "ebay daily page limit reached; try again tomorrow"}
	case errors.Is(err, ebaygo.ErrRateLimited):
		return &Error{Kind: ErrorKindRateLimited, StatusCode: http.StatusTooManyRequests, msg: "ebay rate-limited the request; try again later"}
	case errors.Is(err, ebaygo.ErrOrderNotFound):
		return &Error{Kind: ErrorKindNotFound, msg: "ebay has no such order for the signed-in account"}
	case errors.Is(err, ebaygo.ErrUnexpectedResponse):
		return &Error{Kind: ErrorKindUnexpected, msg: "ebay returned data that itemize cannot read; the page may have changed"}
	case errors.Is(err, ebaygo.ErrUnsupportedOrder):
		return &Error{Kind: ErrorKindUnsupported, msg: "the order's amounts do not add up, so it may have a payment line that itemize does not support"}
	case errors.As(err, &apiErr):
		return &Error{Kind: ErrorKindAPI, StatusCode: apiErr.StatusCode, msg: fmt.Sprintf("ebay returned status %d", apiErr.StatusCode)}
	case errors.Is(err, ebaygo.ErrEmptyCookieFile), errors.Is(err, ebaygo.ErrInvalidCookieFile):
		return &Error{Kind: ErrorKindCookieFile, msg: "ebay cookie file is empty or invalid; run `itemize ebay setup`"}
	case errors.Is(err, fs.ErrNotExist):
		return &Error{Kind: ErrorKindCookieFile, msg: "ebay cookie file not found; run `itemize ebay setup`"}
	case errors.As(err, &pathErr):
		return &Error{Kind: ErrorKindCookieFile, msg: "ebay cookie file could not be read; check its permissions"}
	default:
		// ebay-go has a sentinel or type for everything that eBay answers, and
		// it unwraps url.Error. What remains is a transport failure of any
		// type: net.OpError, io.EOF, a TLS error, and so on.
		return &Error{Kind: ErrorKindNetwork, msg: "ebay request failed: network error"}
	}
}
