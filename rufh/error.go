package rufh

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

var (
	ErrIncompleteWrite    = Error{msg: "incomplete write"}
	ErrProtocolError      = Error{msg: "protocol error"}
	ErrTooLarge           = Error{msg: "too large"}
	ErrUnexpectedResponse = Error{msg: "unexpected response"}
	ErrOffsetsNotSynced   = Error{msg: "offsets not synced"}
)

// bodyReadLimit is the maximum number of the response body bytes included in an error message
const bodyReadLimit = 2 * 1024 // 2 KiB

// Error represents an error occurred during a RUFH operation. It also may contain the HTTP response that caused the
// error, if any.
type Error struct {
	inner error
	resp  *http.Response
	msg   string
}

func (e Error) Error() string {
	var b strings.Builder

	b.WriteString(e.msg)
	if e.resp != nil {
		b.WriteRune(':')
		if e.resp.Request != nil && e.resp.Request.URL != nil {
			fmt.Fprintf(&b, " %s %s", e.resp.Request.Method, e.resp.Request.URL)
		}
		fmt.Fprintf(&b, " (HTTP %d: Content-Length=%d)", e.resp.StatusCode, e.resp.ContentLength)
	}
	if e.inner != nil {
		fmt.Fprintf(&b, ": %s", e.inner.Error())
	}
	return b.String()
}

func (e Error) Unwrap() error {
	return e.inner
}

// Is reports whether the error is equal to the target error.
func (e Error) Is(err error) bool {
	v, ok := err.(Error)
	return ok && v.msg == e.msg || errors.Is(e.inner, err)
}

// Response returns the copy of the HTTP response that caused the error, or nil if no response has been made.
// The response body is already closed and contains up to first 2KiB of the original response body if it was available.
func (e Error) Response() *http.Response {
	return e.resp
}

// StatusCode is a convenience method that returns the HTTP status code of the response that caused the error,
// or 0 if no response has been made.
//
// Typical usage:
//
//	var re rufh.Error
//	if errors.As(err, &re) && re.StatusCode() == http.StatusInternalServerError {
//	    log.Printf("internal server error: %v", re)
//	}
func (e Error) StatusCode() int {
	if e.resp != nil {
		return e.resp.StatusCode
	}
	return 0
}

// UploadClosed reports whether the server has forcibly marked the upload as completed due to an error while decoding
// the data representation from the request or by the internal reasons. The server accepts no further data to the
// closed upload, so the caller must not retry or resume it.
//
// UploadClosed returns false if the Error contains no response.
func (e Error) UploadClosed() bool {
	if e.resp == nil {
		return false
	}
	return e.resp.Header.Get("Upload-Complete") == "?1"
}

func newError(re Error, r *http.Response, e error) Error {
	// Read the response body up to bodyReadLimit byte
	if r != nil {
		r2 := *r
		re.resp = &r2

		b := make([]byte, bodyReadLimit)
		if l, err := io.ReadFull(r2.Body, b); err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			r2.Body = io.NopCloser(bytes.NewReader(b[:l]))
		} else {
			re.inner = fmt.Errorf("read response body: %w", err)
			r2.Body = io.NopCloser(bytes.NewReader(nil))
		}
	}

	if e != nil {
		re.inner = errors.Join(re.inner, e)
	}

	return re
}
