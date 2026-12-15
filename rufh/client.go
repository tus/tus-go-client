// Package rufh implements a client for the Resumable Uploads for HTTP (RUFH) protocol, as specified in
// [draft-ietf-httpbis-resumable-upload-16].
//
// RUFH is the IETF successor to TUS, but it differs significantly from TUS v1 and the two are not compatible.
// For TUS v1 servers, use the parent package [github.com/bdragon300/tusgo/v2].
// Unlike TUS v1, RUFH also does not support the parallel uploading.
//
// The package API is built around two types:
//
//   - [Client] manages the upload lifecycle: it creates uploads with [Client.InitiateUpload] and
//     [Client.SubmitUpload], fetches them with [Client.GetUpload], cancels them with [Client.CancelUpload],
//     and retrieves the server limits with [Client.GetServerLimits].
//   - [Upload] represents a single upload and its state on the server. It transfers data with [Upload.Write]
//     and completes the upload with [Upload.Finalize], each in a single request. For chunked transfers, wrap
//     it in [github.com/bdragon300/tusgo/v2.ChunkedWriter].
//
// Uploading data of unknown length:
//
//	client, _ := rufh.NewClient(endpoint)
//	upload, _ := client.InitiateUpload(-1, nil, "", "")
//	io.Copy(upload, data)
//	upload.Finalize(nil)
//
// Upload tracks the transfer offset locally and must be synchronized with the server before resuming an existing
// upload, using [Upload.Sync] or [Client.GetUpload]. Progress reported by the server during a request is
// applied as it arrives and exposed through [Upload.OnProgress]. When the server limits are known, data is
// validated against them before it is sent.
//
// Errors are returned as [Error] values, which can be matched against the package sentinels with [errors.Is] and
// give access to the HTTP response that caused them.
//
// Requests can be customized through [Client.ExtraHeaders], a custom [Client.Client], or [Client.DoRequest],
// which takes over request execution entirely.
//
// [draft-ietf-httpbis-resumable-upload-16]: https://www.ietf.org/archive/id/draft-ietf-httpbis-resumable-upload-16.html
package rufh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strconv"
)

const (
	uploadResumptionSupportedStatusCode = 104
)

var dummy1xxCb = func(code int, header textproto.MIMEHeader) error { return nil }

// NewClient creates a new Client with the given endpoint.
func NewClient(endpoint *url.URL) (*Client, error) {
	if endpoint == nil {
		panic("endpoint is nil")
	}
	return &Client{
		ExtraHeaders: make(http.Header),
		endpoint:     endpoint,
	}, nil
}

// Client manages the uploads using the [Resumable Uploads for HTTP] protocol. It provides the basic methods to
// create, cancel the uploads, and also to get the server limits.
//
// Client is safe for concurrent use by multiple goroutines.
//
// # Timeouts
//
// By default, Client uses [http.DefaultClient] has no timeout, so a request to an unresponsive server may block
// indefinitely. Set [Client.Client] with custom timeout to bound each request, including reading the response body:
//
//	client.Client = &http.Client{Timeout: 30 * time.Second}
//
// Per-request deadlines can be set in [Client.DoRequest] callback. *Do not lose the request context* or use the
// [httptrace.ClientTrace] to handle the interim responses, see [Client.DoRequest] docs for details:
//
//	client.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
//		ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
//		defer cancel()
//		return http.DefaultClient.Do(req.WithContext(ctx))
//	}
//
// # Redirects
//
// [http.Client] follows up to 10 redirects by default, and this library does not change this behavior. However,
// the protocol discourages redirects, so if it's needed to disable them, the standard way is to use
// [http.Client.CheckRedirect]:
//
//	client.Client = &http.Client{
//		CheckRedirect: func(*http.Request, []*http.Request) error {
//			return http.ErrUseLastResponse
//		},
//	}
//
// [Resumable Uploads for HTTP]: https://datatracker.ietf.org/doc/draft-ietf-httpbis-resumable-upload/
type Client struct {
	// ExtraHeaders are the additional HTTP headers sent with every request to the server.
	// They may be used for authentication, cache control, etc.
	ExtraHeaders http.Header

	// DoRequest, if set, sends every request made by Client and its uploads. It receives the prepared request
	// and a handler for interim (1xx) responses, and returns the server response.
	// Client automatically drains and closes the response body if it was not closed in the DoRequest code.
	// If nil, the library uses the Client field or [http.DefaultClient].
	//
	// Because the protocol relies on [Interim HTTP responses], the HTTP client code must be able to work with them.
	// The provided [http.Request] is already has attached the [httptrace.ClientTrace] to its context, so the
	// standard [http.Client] will handle the interim responses automatically.
	//
	// If DoRequest code uses the passed request, the code is simple, just don't lose the request's context:
	//
	//  client.DoRequest := func(req *http.Request, _ func(code int, header textproto.MIMEHeader) error) (*http.Response, error) {
	//      req = req.WithContext(context.WithValue(req.Context(), "my-key", "my-value"))
	//      return http.DefaultClient.Do(req)
	//  }
	//
	// However, if DoRequest handles the interim responses or reconstructs the request, it must use the passed second
	// parameter. The standard [http.Client] uses the [httptrace.ClientTrace] to catch the interim responses. So, the
	// simple code collecting the metrics may look like this:
	//
	//  client.DoRequest := func(req *http.Request, on1xx func(code int, header textproto.MIMEHeader) error) (*http.Response, error) {
	//      ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
	//          Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
	//              httpResponsesMetric.WithLabelValues(req.Method, req.URL.Path, fmt.Sprintf("%d", code)).Inc()
	//              return on1xx(code, header)
	//          },
	//      })
	//      newReq, _ := http.NewRequestWithContext(ctx, req.Method, req.URL.String(), req.Body)
	//      newReq.Header = req.Header.Clone()
	//      resp, err := http.DefaultClient.Do(newReq)
	//      if err == nil {
	//          httpResponsesMetric.WithLabelValues(req.Method, req.URL.Path, fmt.Sprintf("%d", resp.StatusCode)).Inc()
	//      }
	//      return resp, err
	//  }
	//
	// DoRequest code must be safe for concurrent use by multiple goroutines.
	//
	// DoRequest may be used for testing, logging, collecting the metrics, shaping the connection speed,
	// modifying the request before sending, etc.
	//
	// [Interim HTTP responses]: https://httpwg.org/specs/rfc9110.html#status.1xx
	DoRequest DoRequestFunc

	// Client is the HTTP client used to send requests to the server. If nil, [http.DefaultClient] is used.
	// This field is ignored if DoRequest is set.
	Client HTTPClient

	// CreateUploadMethod is the HTTP method used to create a new upload resource in [Client.InitiateUpload] and
	// [Client.SubmitUpload] methods. If empty, POST is used.
	CreateUploadMethod string

	// GetUploadMethod is the HTTP method used to get the upload resource in [Client.GetUpload] method.
	// If empty, HEAD is used.
	GetUploadMethod string

	endpoint *url.URL
}

type DoRequestFunc func(*http.Request, func(code int, header textproto.MIMEHeader) error) (*http.Response, error)

type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// GetUpload returns the upload for the given location. The upload may be already finalized or not, depending on the
// server state.
//
// Avoid calling GetUpload while data is being transferred to the same upload: the server may not support
// concurrent requests and may abort the in-progress transfer or even cancel the upload at all.
//
// If the upload does not exist on the server, GetUpload returns [ErrUploadDoesNotExist].
func (c Client) GetUpload(location string) (*Upload, error) {
	method := c.GetUploadMethod
	if method == "" {
		method = http.MethodHead
	}
	loc, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("parse location: %w", err)
	}
	// Location may be relative to the endpoint
	req, err := c.createRequest(method, c.endpoint.ResolveReference(loc).String(), dummy1xxCb)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.rufhRequest(req, dummy1xxCb)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer closeResponseBody(resp)

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, newError(ErrUploadDoesNotExist, resp, nil)
	case resp.StatusCode >= 300:
		return nil, newError(ErrUnexpectedResponse, resp, nil)
	}

	// Length stays unknown if the server does not report it
	upload := Upload{client: c, resumableLocation: loc, length: -1}

	if v := resp.Header.Get("Upload-Length"); v != "" {
		length, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, newError(ErrProtocol, resp, fmt.Errorf("header %q: %w", "Upload-Length", err))
		}
		if length < 0 {
			return nil, newError(ErrProtocol, resp, fmt.Errorf("header %q: value is negative: %q", "Upload-Length", v))
		}
		upload.length = length
		upload.lengthSent = true // the server already knows the length, so it cannot be changed
	}
	if resp.Header.Get("Upload-Complete") == "?1" {
		upload.complete = true
	}
	if err := processResponseHeader(resp, "Upload-Limit", false, &upload); err != nil {
		return nil, newError(ErrProtocol, resp, err)
	}
	// Processed after Upload-Length, since the offset must not exceed the length
	if err := processResponseHeader(resp, "Upload-Offset", true, &upload); err != nil {
		return nil, newError(ErrProtocol, resp, err)
	}

	return &upload, nil
}

// SubmitUpload creates a new upload resource, sends the data to it (if any), and marks the upload as complete
// (finalizes) in one request. On success, returns the finalized Upload or nil (see below), which means the server
// has created an upload and confirmed all data sent in the request.
//
// If len(data) == 0, the upload is created empty with length == 0.
//
// Content type and content encoding will be attached to the request if they are not empty. The server may ignore them..
//
// Returned values combinations in `upload, err := SubmitUpload(...)` indicate the operation result precisely:
//   - `upload == nil && err == nil` -- the server confirmed it wrote the data and finalized the upload, but didn't
//     provide any additional information
//   - `upload != nil && err == nil` -- the server confirmed it wrote the data and finalized the upload, but
//     additionally provided at least the location of the upload resource
//   - `upload == nil && err != nil` -- the server encountered a fatal error, upload cannot be resumed
//   - `upload != nil && err != nil` -- connection error or the server has started the operation but encountered an
//     error before the upload was finalized, upload may be resumed
//
// So, the common usage pattern is:
//
//	u, err := client.SubmitUpload(data, "", "")
//	if err != nil {
//		if u != nil && rufh.IsErrorResumable(err) {
//			// resume the upload with u
//		}
//		log.Fatalf("upload failed: %v", err)
//	}
//
// Before starting the transfer, it's recommended to check data against the server limits returned by
// [Client.GetServerLimits], because SubmitUpload does not do this. Server may also apply different
// limits depending on the content type if it's specified. If server rejected the data because
// of limits violation, SubmitUpload returns [ErrLimitsViolation] error.
func (c Client) SubmitUpload(data []byte, contentType, contentEncoding string) (*Upload, error) {
	var resumableUpload *Upload

	resp, upload, err := c.createUpload(int64(len(data)), data, contentType, contentEncoding, "?1")
	defer closeResponseBody(resp)
	if upload.resumableLocation != nil {
		resumableUpload = &upload // Location was received in the interim responses
	}
	if err != nil {
		if !upload.complete {
			return resumableUpload, err
		}
		return nil, err // Upload cannot be resumed: no location or it was marked as complete in the error response
	}

	/* 2xx response */

	// Upload is complete regardless the presence of the Upload-Complete header in the response
	upload.complete = true

	// Response may contain the optional Location header, treat it as the finalized location
	if v := resp.Header.Get("Location"); v != "" {
		loc, err := url.Parse(v)
		if err != nil {
			return resumableUpload, newError(ErrProtocol, resp, err)
		}
		upload.finalizedLocation = loc.String()
		resumableUpload = &upload
	}

	// Upload-Limit is optional header as well, read it if present
	if err := processResponseHeader(resp, "Upload-Limit", false, &upload); err != nil {
		return resumableUpload, newError(ErrProtocol, resp, err)
	}

	return resumableUpload, err
}

// InitiateUpload creates a new upload of given length in bytes and sends the data (if any) in one request.
//
// If length is -1, the upload is created with unknown length, that enables the server to reserve the reasonable amount
// of space for the incoming data until the upload will be finalized or the length will be set by [Upload.SetLength]
// method.
//
// If len(data) == 0, the server just creates the upload with given length (or unknown for length -1). This is useful,
// for example, when it's needed to know the upload location in advance without starting the data transfer.
//
// Content type and content encoding will be attached to the request if they are not empty. The server may ignore them.
//
// On success, InitiateUpload returns the unfinalized Upload, which means the server has created an upload and
// confirmed all data sent in the request and the upload is resumable.
//
// On failure, InitiateUpload returns the Upload if server confirmed it created the upload, but encountered an error
// before the operation was finished. In this case, Upload may be resumed if it was not marked as complete by server
// because of this error. Otherwise, if server encountered an early fatal error before the upload was created,
// InitiateUpload returns nil and the error, since it's nothing to resume.
//
// Before starting the transfer, it's recommended to check data against the server limits returned by
// [Client.GetServerLimits], because InitiateUpload does not do this. Server may also apply different
// limits depending on the content type if it's specified. If server rejected the data because
// of limits violation, InitiateUpload returns [ErrLimitsViolation] error.
//
// Note, that transferring the full data length in InitiateUpload should not automatically finalize the upload,
// you must do this explicitly by [Upload.Finalize] method, or use [Client.SubmitUpload] method instead.
// However, some servers may do this anyway automatically, so check [Upload.Completed] to find out.
//
// On failure, depending on the error nature (e.g. decoding errors), the server might preemptively close the
// upload, marking it complete and rejecting further data transfer attempts to it. If the [Error.UploadFinalized] in the
// returned error is true, the upload has been marked completed because of this error.
func (c Client) InitiateUpload(length int64, data []byte, contentType, contentEncoding string) (*Upload, error) {
	var resumableUpload *Upload

	if length < -1 {
		return nil, fmt.Errorf("invalid length: %d", length)
	} else if length != -1 && length < int64(len(data)) { // unknown length (-1) fits any data
		return nil, fmt.Errorf("data with length %d does not fit into length %d", len(data), length)
	}

	resp, upload, err := c.createUpload(length, data, contentType, contentEncoding, "?0")
	defer closeResponseBody(resp)
	if upload.resumableLocation != nil {
		resumableUpload = &upload // Location was received in the interim responses
	}
	if err != nil {
		return resumableUpload, err
	}

	/* 2xx response */

	if err := processResponseHeader(resp, "Location", true, &upload); err != nil {
		return resumableUpload, newError(ErrProtocol, resp, err)
	}

	// Once the Location header is present and correct, the upload is resumable, even if the server does not support interim responses
	if err := processResponseHeader(resp, "Upload-Limit", false, &upload); err != nil {
		return &upload, newError(ErrProtocol, resp, err)
	}
	// On success, server is required to set the upload limits either in the interim responses or in the final response.
	// This is less strict than the protocol spec requires, where both interim and final responses have to contain the upload limits.
	if upload.limits == nil {
		return &upload, newError(ErrProtocol, resp, errors.New("did not receive the header: Upload-Limit"))
	}

	if resp.Header.Get("Upload-Complete") == "?1" {
		// Although the protocol requires the server to mark the upload complete only on the client's demand,
		// some servers may implicitly mark the upload complete when it gets filled up.
		upload.complete = true
	}

	return &upload, err
}

// CancelUpload cancels the upload at the given location. The server will delete the upload resource and reject any
// further data transfer attempts to it.
//
// If the upload does not exist on the server, CancelUpload returns [ErrUploadDoesNotExist].
func (c Client) CancelUpload(location string) error {
	loc, err := url.Parse(location)
	if err != nil {
		return fmt.Errorf("parse location: %w", err)
	}
	// Location may be relative to the endpoint
	req, err := c.createRequest(http.MethodDelete, c.endpoint.ResolveReference(loc).String(), dummy1xxCb)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := c.rufhRequest(req, dummy1xxCb)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer closeResponseBody(resp)

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return newError(ErrUploadDoesNotExist, resp, nil)
	case resp.StatusCode >= 300:
		return newError(ErrUnexpectedResponse, resp, nil)
	}
	return nil
}

// GetServerLimits fetches the default server limits applied to all uploads.
//
// Note, that the server may apply different limits to certain uploads depending on their content type if it was
// specified. To get the upload-specific limits, use [Upload.Limits] method.
func (c Client) GetServerLimits() (Limits, error) {
	req, err := c.createRequest(http.MethodOptions, c.endpoint.String(), dummy1xxCb)
	if err != nil {
		return Limits{}, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.rufhRequest(req, dummy1xxCb)
	if err != nil {
		return Limits{}, fmt.Errorf("request: %w", err)
	}
	defer closeResponseBody(resp)

	if resp.StatusCode >= 300 {
		return Limits{}, newError(ErrUnexpectedResponse, resp, nil)
	}

	var res Limits
	if v := resp.Header.Get("Upload-Limit"); v == "" {
		return Limits{}, newError(ErrProtocol, resp, errors.New("server does not support the upload creation or resumable uploads"))
	} else if err := res.UnmarshalText([]byte(v)); err != nil {
		return Limits{}, newError(ErrProtocol, resp, fmt.Errorf("unmarshal Upload-Limit: %w", err))
	}

	return res, nil
}

func (c Client) createUpload(length int64, data []byte, contentType, contentEncoding, uploadComplete string) (*http.Response, Upload, error) {
	method := c.CreateUploadMethod
	if method == "" {
		method = http.MethodPost
	}

	upload := Upload{length: length, client: c}
	req, err := c.createRequest(method, c.endpoint.String(), upload.on1xxResponse)
	if err != nil {
		return nil, upload, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Upload-Complete", uploadComplete)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}

	resp, err := c.sendData(data, length, req, &upload)
	if err != nil {
		return nil, upload, err
	}

	// Server notifies in the error response that it forcibly finalized the upload which was caused by this request
	if resp.StatusCode >= 400 && resp.Header.Get("Upload-Complete") == "?1" {
		upload.complete = true
	}

	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return resp, upload, newError(ErrLimitsViolation, resp, fmt.Errorf("data is too large"))
	case resp.StatusCode >= 300:
		return resp, upload, newError(ErrUnexpectedResponse, resp, nil)
	}

	// Assume all data has been confirmed even if the server doesn't support the interim responses carrying the offset changes.
	upload.Offset = int64(len(data))

	return resp, upload, nil
}

func (c Client) sendData(data []byte, length int64, req *http.Request, upload *Upload) (*http.Response, error) {
	// Send the length only if it was not confirmed by the server in any 2xx response before.
	sendLength := length >= 0 && !upload.lengthSent
	if sendLength {
		req.Header.Set("Upload-Length", fmt.Sprintf("%d", length))
	}
	req.ContentLength = int64(len(data))
	if len(data) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(data))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}
	} else {
		req.Body = http.NoBody
	}

	resp, err := c.rufhRequest(req, upload.on1xxResponse)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	// Once got a 2xx response, freeze the length
	if sendLength && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		upload.lengthSent = true
	}

	return resp, nil
}

func (c Client) createRequest(method, url string, on1xx func(code int, header textproto.MIMEHeader) error) (*http.Request, error) {
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		Got1xxResponse: on1xx,
	})
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}

	if len(c.ExtraHeaders) > 0 {
		req.Header = c.ExtraHeaders.Clone()
	}

	return req, nil
}

func (c Client) rufhRequest(req *http.Request, on1xx func(code int, header textproto.MIMEHeader) error) (*http.Response, error) {
	var resp *http.Response
	var err error

	if c.DoRequest != nil {
		resp, err = c.DoRequest(req, on1xx)
	} else {
		cl := c.Client
		if cl == nil {
			cl = http.DefaultClient
		}
		resp, err = cl.Do(req)
	}
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	return resp, nil
}

func processResponseHeader(resp *http.Response, header string, required bool, upload *Upload) error {
	v := resp.Header.Get(header)
	if v == "" {
		if required {
			return fmt.Errorf("missing required header: %s", header)
		}
		return nil // optional header is absent
	}
	if err := upload.processResponseHeader(header, v); err != nil {
		return fmt.Errorf("header %q: %w", header, err)
	}
	return nil
}

func closeResponseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
}
