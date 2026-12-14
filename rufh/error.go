package rufh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var (
	// ErrOffsetsNotSynced indicates that [Upload.Offset] does not match the offset on the server.
	// This error may occur when sending the data from the start to the upload that already contains some data.
	// Or when the server has accepted data, but its response was lost.
	//
	// To fix this error, call [Upload.Sync] method or fetch the upload by [Client.GetUpload], and try again.
	ErrOffsetsNotSynced = Error{msg: "offsets not synced"}

	// ErrLimitsViolation occurs when trying to send the data that does not fit into the server limits.
	// This error may originate either from the preliminary local validation or from the server response.
	// Once this error occurs, adjust the data size to fit the limits and retry.
	ErrLimitsViolation = Error{msg: "limits violation"}

	// ErrUploadDoesNotExist indicates that the upload does not exist.
	ErrUploadDoesNotExist = Error{msg: "upload does not exist"}

	// ErrProtocol is a general error that is returned when an otherwise successful server response contains malformed data.
	// This error may indicate that the server does not support resumable uploads, or server misbehaves.
	ErrProtocol = Error{msg: "protocol error"}

	// ErrUnexpectedResponse is a general error that returned when the server has responded with an unexpected status code.
	// This error may indicate that the server does not support resumable uploads, or the response is originated
	// by a proxy server or CDN. This also includes the 3xx redirect responses that are not handled by the client automatically.
	ErrUnexpectedResponse = Error{msg: "unexpected response"}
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
		fmt.Fprintf(&b, " (HTTP %d: Content-Length=%d", e.resp.StatusCode, e.resp.ContentLength)
		if v := e.resp.Header.Get("Upload-Complete"); v != "" {
			fmt.Fprintf(&b, ", Upload-Complete=%q", v)
		}
		b.WriteString(")")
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

// UploadFinalized reports whether the server forcibly marked the upload as completed (finalized) because of this error
// (e.g. due to a content decoding failure). If true, the error is permanent, the upload accepts no further data and
// must not be retried or resumed.
//
// UploadFinalized returns false if e carries no response.
func (e Error) UploadFinalized() bool {
	if e.resp == nil {
		return false
	}
	return e.resp.Header.Get("Upload-Complete") == "?1"
}

// UploadOffset returns the upload offset reported in the Upload-Offset header of the error response.
// It returns -1 if e carries no response or if the header is absent or not a valid non-negative integer.
//
// On [ErrOffsetsNotSynced] error, UploadOffset returns the non-negative offset, enabling the client to
// resynchronize Upload.Offset directly from the error, avoiding the additional round trip.
// However, the older servers may not support this mechanism, so if UploadOffset returns -1, call [Upload.Sync] instead
// to adopt the server state before retrying the transfer.
//
// Example:
//
//	_, err := upload.Write(data) // Write or Finalize
//	var re rufh.Error
//	if errors.Is(err, rufh.ErrOffsetsNotSynced) {
//		if errors.As(err, &re) && re.UploadOffset() >= 0 {
//			upload.Offset = re.UploadOffset()
//		} else if _, err = upload.Sync(); err != nil {
//			return err
//		}
//	}
func (e Error) UploadOffset() int64 {
	if e.resp == nil {
		return -1
	}
	if v := e.resp.Header.Get("Upload-Offset"); v != "" {
		if offset, err := strconv.ParseInt(v, 10, 64); err == nil && offset >= 0 {
			return offset
		}
	}
	return -1
}

// IsErrorRetryable reports whether the operation that returned err may succeed if repeated.
//
// The following errors are retryable:
//
//   - [ErrOffsetsNotSynced]. Use [Error.UploadOffset] or call [Upload.Sync] before repeating
//   - [ErrUnexpectedResponse] with status 408, 423, 429, 500, 502, 503 or 504
//   - network errors, such as connection failures, timeouts and connections closed by the server
//
// An error for which [Error.UploadFinalized] is true is never retryable, since the upload accepts no further data.
// Other errors, including [context.Canceled] and an expired [context.Context] deadline, are not retryable.
//
// The server may have persisted more data than it confirmed before the failure, so call [Upload.Reload] to
// resynchronize the offset before retrying a data transfer.
func IsErrorRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}

	var re Error
	if errors.As(err, &re) {
		if re.UploadFinalized() {
			return false
		}
		switch re.msg {
		case ErrOffsetsNotSynced.msg:
			return true
		case ErrUnexpectedResponse.msg:
			switch re.StatusCode() {
			case http.StatusRequestTimeout, http.StatusLocked, http.StatusTooManyRequests, http.StatusInternalServerError,
				http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				return true
			}
		}
		return false
	}

	// url.Error, returned by http.Client, implements net.Error itself, so check the error it wraps
	var ue *url.Error
	if errors.As(err, &ue) {
		if errors.Is(ue.Err, io.EOF) || errors.Is(ue.Err, io.ErrUnexpectedEOF) { // Connection closed by the server
			return true
		}
		err = ue.Err
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return !de.IsNotFound
	}
	var ne net.Error
	if errors.As(err, &ne) {
		// context.DeadlineExceeded is a net.Error too, but it means the caller's deadline has passed.
		// http.Client.Timeout is reported with a different error.
		return ne != context.DeadlineExceeded
	}
	return false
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
