package rufh

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
)

// interimResponseHeaderWhitelist are the headers processed in interim responses.
var interimResponseHeaderWhitelist = []string{
	"Upload-Offset",
	"Upload-Limit",
	"Location",
}

// NewUpload returns an Upload for the resource at location, which may be an absolute URL or one relative to
// the client endpoint. It returns an error if location cannot be parsed.
//
// NewUpload does not contact the server. The returned Upload has Offset 0, unknown length, and no limits, so
// writes are not validated against the server state. Call [Upload.Sync] to synchronize it, or use
// [Client.GetUpload] to obtain an already synchronized Upload.
func NewUpload(location string, client Client) (*Upload, error) {
	loc, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("parse location: %w", err)
	}

	return &Upload{
		resumableLocation: loc,
		client:            client,
		length:            -1,
	}, nil
}

// Upload represents an upload and its state on the server. It also contains the low-level API to transfer the
// data in a single request. For more convenient way to transfer data in chunks, wrap it in [ChunkedWriter].
// Upload is not intended to be used concurrently.
//
// # Offset synchronization
//
// Offset is advanced automatically as data is transferred, but before the first transfer it must match the offset
// on the server, otherwise the transfer fails with [ErrOffsetsNotSynced]. Possible ways to synchronize offsets are:
//   - use [Error.UploadOffset] to get the correct offset from the error, if the server has reported it
//   - call [Upload.Sync] to adopt the server state
//   - obtain an already synchronized Upload with [Client.GetUpload]
//   - set Offset manually if it is known in advance
//
// # Data transfer
//
// [Upload.Write] appends data at Offset. [Upload.Finalize] does the same and additionally marks the upload as
// complete in the same request, after which the server rejects any further data. Both methods accept empty data:
// Write(nil) sends an empty request which does nothing, and Finalize(nil) only completes the upload.
// Note, writing up to the upload length may not complete the upload automatically, and it may still be necessary to
// call Finalize to mark it as complete.
//
// Typical usage:
//
//	upload, _ := NewUpload(location, client)
//	upload.Sync()
//	io.Copy(upload, data)
//	upload.Finalize(nil)
//
// Sending data and completing the upload in a single request:
//
//	upload, _ := NewUpload(location, client)
//	upload.Finalize(data)
//
// # Upload length
//
// The length is unknown (-1) by default, which suits streamed data whose size cannot be determined in advance.
// It may be declared with [Upload.SetLength] at any point of transfer and is sent with the next request,
// even one without data (and will be resent on error). Once sent, length cannot be changed.
//
// When length of upload is unknown, server reserves the reasonable amount of space for the incoming data until
// the upload will be finalized or the length will be set. Declaring the length is optional: if the upload is
// finalized with an unknown length, the server derives it from the data received.
//
// # Progress reporting
//
// While processing a request, the server may report progress through [interim (1xx) responses] before sending the
// final response. OnProgress is called on each such update including the offset reported in the final response.
//
// # Locations
//
// Before finalization, the upload is addressed by [Upload.ResumableLocation]. Once the upload becomes complete by
// [Upload.Finalize] or [Client.SubmitUpload], the server may want to report the new location of the uploaded data,
// which is returned by [Upload.FinalizedLocation]. For example, if the resumable uploads is served by an
// application server, the finalized location might point to a separate storage service where the uploaded data is hosted.
// To get just the "current location" regardless of upload state, use [Upload.Location].
//
// # Completed state
//
// A completed upload accepts no further data. An upload normally becomes complete through [Upload.Finalize], but
// the server may also complete it on its own, for example when it fails to decode the request content.
// Completion is permanent. Use [Upload.Completed] to check the state.
//
// [interim (1xx) responses]: https://httpwg.org/specs/rfc9110.html#status.1xx
type Upload struct {
	// Offset is the current offset of the upload on the server. It is updated automatically as the data is
	// transferred to the server. It must be synchronized with the server before the first data transfer,
	// use [Error.UploadOffset] or [Upload.Sync] method for that. If it is not synchronized, the transfer
	// attempt will end up with ErrOffsetsNotSynced error.
	Offset int64

	// OnProgress is called on offset updates received from the interim responses (if any) during the transfer,
	// and on the final response from the server. The offset argument is never decreased between calls, it also can
	// be equal in several consecutive calls.
	//
	// This callback should exit quickly to avoid blocking the HTTP connection.
	OnProgress func(offset int64)

	limits            *Limits
	resumableLocation *url.URL
	finalizedLocation string
	length            int64
	complete          bool

	lengthSent bool
	client     Client
}

// Write appends p to the upload at the current Offset in a single request.
// Write does not finalize the upload, use [Upload.Finalize] for that.
//
// Before sending the request, Write validates the data against the limits if they are known and returns
// [ErrLimitsViolation] if the data does not satisfy them. In this case you must adjust the data to satisfy the limits.
// To fetch and populate the upload limits, use Sync method.
// Note, that limits applied to the upload may differ from the server's global limits.
//
// Before the first transfer, Offset field must be equal to the server offset. If they not, Write returns
// [ErrOffsetsNotSynced]. To synchronize the offsets, use [Error.UploadOffset] or [Upload.Sync] method.
//
// If len(p) == 0, Write sends an empty request, which is a no-op.
//
// On success, it's guaranteed the server has confirmed all of p. In this case, Write returns len(p), and Offset
// is advanced by len(p).
//
// Note, that some servers may implicitly mark the upload complete when it gets filled up
// (i.e. Offset reaches the upload length), even though Write does not request that. Check [Upload.Completed]
// to find out.
//
// On failure, Write returns the number of bytes the server confirmed through interim (1xx) responses before the error
// occurred, and Offset is advanced accordingly. Because the server may have persisted more data than it reported,
// n is a lower bound. It's recommended to call [Upload.Sync] to resynchronize Offset before retrying.
//
// On failure, depending on the error nature (e.g. decoding errors), the server might preemptively close the
// upload, marking it complete and rejecting further data transfer attempts to it. If the [Error.UploadFinalized] in the
// returned error is true, the upload has been marked completed because of this error.
//
// If the upload does not exist on the server, Write returns [ErrUploadDoesNotExist].
func (u *Upload) Write(p []byte) (n int, err error) {
	if u.complete {
		return 0, fmt.Errorf("upload is already complete")
	}
	if u.resumableLocation == nil {
		return 0, fmt.Errorf("empty resumable location")
	}
	if u.length >= 0 {
		if u.Offset+int64(len(p)) > u.length {
			return 0, fmt.Errorf("write exceeds upload length")
		}
	}
	if u.limits != nil {
		if u.limits.MaxAppendSize != nil && int64(len(p)) > *u.limits.MaxAppendSize {
			return 0, newError(ErrLimitsViolation, nil, fmt.Errorf("data exceeds maximum append size %d", *u.limits.MaxAppendSize))
		}
		if int64(len(p)) < u.limits.MinAppendSize {
			return 0, newError(ErrLimitsViolation, nil, fmt.Errorf("data is smaller than minimum append size %d", u.limits.MinAppendSize))
		}
	}

	resp, advance, err := u.appendUpload(p, "?0")
	defer closeResponseBody(resp)
	if err != nil {
		return advance, err
	}

	/* 2xx response */

	if resp.Header.Get("Upload-Complete") == "?1" {
		// Although the protocol requires the server to mark the upload complete only on the client's demand,
		// some servers may implicitly mark the upload complete when it gets filled up.
		u.complete = true
	}

	return advance, nil
}

// Finalize appends p to the upload at the current Offset (like Write) and marks the upload as completed at
// the end in the same request.
//
// Before sending the request, Finalize validates the data against the limits if they are known and returns
// [ErrLimitsViolation] if the data does not satisfy them (except for minimum append size limit).
// In this case you must adjust the data to satisfy the limits. To fetch and populate the upload limits, use
// [Upload.Sync] method. Note, that limits applied to the upload may differ from the server's global limits.
//
// Before the first transfer, Offset field must be equal to the server offset. If they not, Finalize returns
// [ErrOffsetsNotSynced]. To synchronize the offsets, use [Error.UploadOffset] or [Upload.Sync] method.
//
// If len(p) == 0, Finalize sends an empty request, which is a no-op.
//
// On success, it's guaranteed the server has confirmed all of p and the upload is marked as completed.
// In this case, Finalize returns len(p), and Offset is advanced by len(p).
//
// On failure, Finalize returns the number of bytes the server confirmed through interim (1xx) responses before
// the error occurred, and Offset is advanced accordingly. Because the server may have persisted more data than
// it reported, n is a lower bound. Also, the error means that the upload might not have been finalized and the
// transfer should be resumed, check [Upload.Completed] to be sure.
// It's recommended to call [Upload.Sync] to resynchronize Offset before retrying.
//
// If the upload does not exist on the server, Finalize returns [ErrUploadDoesNotExist].
func (u *Upload) Finalize(p []byte) (n int, err error) {
	if u.complete {
		return 0, fmt.Errorf("upload is already complete")
	}
	if u.resumableLocation == nil {
		return 0, fmt.Errorf("empty resumable location")
	}
	if u.length >= 0 {
		if u.Offset+int64(len(p)) > u.length {
			return 0, fmt.Errorf("write exceeds upload length")
		}
	}
	if u.limits != nil {
		// When finalizing the upload, the minimum append size limit is not applied.
		if u.limits.MaxAppendSize != nil && int64(len(p)) > *u.limits.MaxAppendSize {
			return 0, newError(ErrLimitsViolation, nil, fmt.Errorf("data exceeds maximum append size %d", *u.limits.MaxAppendSize))
		}
	}

	resp, advance, err := u.appendUpload(p, "?1")
	defer closeResponseBody(resp)
	if err != nil {
		return advance, err
	}

	/* 2xx response */

	// Upload is complete regardless the Upload-Complete header in the response
	u.complete = true

	// Upload-Complete header is optional in the response, but if present, it must not be ?0
	if resp.Header.Get("Upload-Complete") == "?0" {
		return advance, newError(ErrProtocol, resp, errors.New("server unexpectedly did not mark the upload as complete"))
	}

	// Response may contain the optional Location header, treat it as the finalized location
	if v := resp.Header.Get("Location"); v != "" {
		loc, err := url.Parse(v)
		if err != nil {
			return advance, newError(ErrProtocol, resp, fmt.Errorf("parse Location header: %w", err))
		}
		u.finalizedLocation = loc.String()
	}

	return advance, nil
}

// Sync fetches the current upload state from the server and adopts it, replacing the Offset, length, limits,
// and completion status of u. It returns the new Offset.
//
// Use Sync to synchronize a bare Upload created by [NewUpload] before the first transfer, or to resynchronize
// Offset after a failed [Upload.Write] or [Upload.Finalize]. OnProgress is not called.
//
// If the upload does not exist on the server, Sync returns [ErrUploadDoesNotExist].
// On error, u is left unchanged.
func (u *Upload) Sync() (int64, error) {
	if u.resumableLocation == nil {
		return 0, fmt.Errorf("empty resumable location")
	}
	res, err := u.client.GetUpload(u.resumableLocation.String())
	if err != nil {
		return 0, err
	}

	u.Offset = res.Offset
	u.length = res.length
	u.lengthSent = res.lengthSent
	u.complete = res.complete
	u.limits = res.limits

	return u.Offset, nil
}

// Bare reports whether u holds no server state, as is the case for an Upload created by [NewUpload] that has not
// been synchronized yet. Call [Upload.Sync] to synchronize it.
func (u Upload) Bare() bool {
	return u.limits == nil
}

// Seek moves the current stream offset to the given position, interpreted according to whence:
// io.SeekStart means relative to the start of the upload, io.SeekCurrent to the current offset and io.SeekEnd to the
// end of the upload. It returns the new offset.
//
// Note that this only sets the local Offset variable without affecting the offset on the server.
func (u *Upload) Seek(offset int64, whence int) (int64, error) {
	var newOffset int64

	switch whence {
	case io.SeekStart:
		newOffset = offset
	case io.SeekCurrent:
		newOffset = u.Offset + offset
	case io.SeekEnd:
		if u.length == -1 {
			return u.Offset, fmt.Errorf("cannot seek from end of upload with unknown size")
		}
		newOffset = u.length + offset
	default:
		return u.Offset, fmt.Errorf("unknown whence value: %d", whence)
	}
	if u.length != -1 && newOffset >= u.length {
		newOffset = u.length
	}
	if newOffset < 0 {
		return newOffset, fmt.Errorf("offset %d is negative", newOffset)
	}

	u.Offset = newOffset
	return newOffset, nil
}

// Length returns the length has been defined for the upload. If the length is unknown (default value), it returns -1.
func (u Upload) Length() int64 {
	return u.length
}

// SetLength sets the total length of the unfinalized upload in bytes.
//
// SetLength just assigns the value locally, without contacting the server. Length will be actually sent only in the
// next data transfer request. Once the length has been sent to the server and accepted with a 2xx response,
// it won't be sent again and cannot be changed. Length -1 is never sent.
//
// To send the length to the server right away without making other changes, call [Upload.Write] without the data:
//
//	upload.SetLength(123456)
//	upload.Write(nil) // sends an empty request setting the length to 123456
//
// If the upload limits are known, SetLength validates length against them and returns [ErrLimitsViolation] if it
// is out of range. To fetch the limits, use [Upload.Sync].
func (u *Upload) SetLength(length int64) error {
	if length < -1 {
		return fmt.Errorf("invalid length: %d", length)
	}
	if u.lengthSent {
		return fmt.Errorf("length has been already sent to the server")
	}
	if u.limits != nil && length >= 0 {
		if u.limits.MaxSize != nil && length > *u.limits.MaxSize {
			return newError(ErrLimitsViolation, nil, fmt.Errorf("length exceeds maximum size %d", *u.limits.MaxSize))
		}
		if length < u.limits.MinSize {
			return newError(ErrLimitsViolation, nil, fmt.Errorf("length is smaller than minimum size %d", u.limits.MinSize))
		}
	}

	u.length = length
	return nil
}

// ResumableLocation returns the URL of the upload resource that accepts resumable upload requests while the
// upload is not finalized.
//
// The URL may be absolute or relative. It may be empty if the upload has been created already finalized
// (e.g. by [Client.SubmitUpload]).
//
// See [Upload.Location] to simply get the "current data location".
func (u Upload) ResumableLocation() string {
	if u.resumableLocation == nil {
		return ""
	}
	return u.resumableLocation.String()
}

// FinalizedLocation returns the URL of the uploaded data if the server explicitly reported it on upload finalization.
// It may be different from the resumable location, for example, if the uploaded data is hosted by a dedicated storage
// service.
//
// The URL may be absolute or relative. It is empty if the upload is not finalized yet or the server did not report
// a location in finalization response.
//
// See [Upload.Location] to simply get the "current data location".
func (u Upload) FinalizedLocation() string {
	return u.finalizedLocation
}

// Location returns the current location of the uploaded data. This will be the URL accepting resumable upload requests
// while the upload is not finalized. Once the upload is finalized, it may be the same URL or a different one if
// the server explicitly reported it in the finalization response.
//
// The URL may be absolute or relative. If empty, the upload should be considered invalid.
func (u Upload) Location() string {
	if u.finalizedLocation != "" {
		return u.finalizedLocation
	}
	if u.resumableLocation != nil {
		return u.resumableLocation.String()
	}
	return ""
}

// Limits returns the upload limits if they are known, or nil otherwise. To fetch the limits from the server,
// use [Upload.Sync].
func (u Upload) Limits() *Limits {
	return u.limits
}

// Completed returns true if the upload is in completed state, which is either because it was finalized by
// client or forcibly marked as complete by the server because of some error.
func (u Upload) Completed() bool {
	return u.complete
}

func (u *Upload) appendUpload(p []byte, uploadComplete string) (*http.Response, int, error) {
	if u.Offset < 0 {
		return nil, 0, fmt.Errorf("negative offset: %d", u.Offset)
	}
	oldOffset := u.Offset

	loc := u.client.endpoint.ResolveReference(u.resumableLocation)
	req, err := u.client.createRequest(http.MethodPatch, loc.String(), u.on1xxResponse)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/partial-upload")
	req.Header.Set("Upload-Offset", strconv.FormatInt(u.Offset, 10))
	req.Header.Set("Upload-Complete", uploadComplete)

	// The response body is closed by the caller, which may still need it to build an error
	resp, err := u.client.sendData(p, u.length, req, u)
	// Offset change received from interim responses (if any)
	advance := int(u.Offset - oldOffset)
	if err != nil {
		return nil, advance, err
	}

	// Server notifies in the error response that it forcibly finalized the upload which was caused by this request
	if resp.StatusCode >= 400 && resp.Header.Get("Upload-Complete") == "?1" {
		u.complete = true
	}

	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return resp, advance, newError(ErrLimitsViolation, resp, fmt.Errorf("data is too large"))
	case resp.StatusCode == http.StatusNotFound:
		return resp, advance, newError(ErrUploadDoesNotExist, resp, nil)
	case resp.StatusCode == http.StatusConflict:
		// Draft-16 requires the server offset in the 409 response, but servers supporting only older
		// interop versions may not send the Upload-Offset header, so it is optional here.
		v := resp.Header.Get("Upload-Offset")
		if v == "" {
			return resp, advance, newError(ErrOffsetsNotSynced, resp, fmt.Errorf("offsets sent=%d, server offset did not received", oldOffset))
		}
		offset, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return resp, advance, newError(ErrProtocol, resp, fmt.Errorf("parse Upload-Offset header: %w", err))
		}
		if offset < 0 {
			return resp, advance, newError(ErrProtocol, resp, errors.New("negative Upload-Offset header"))
		}
		return resp, advance, newError(ErrOffsetsNotSynced, resp, fmt.Errorf("offsets sent=%d, received=%d", oldOffset, offset))
	case resp.StatusCode >= 300:
		return resp, advance, newError(ErrUnexpectedResponse, resp, nil)
	}

	// Assume all data was accepted if the server did not return an error, regardless of the Upload-Offset header presence
	offset := oldOffset + int64(len(p))
	if u.OnProgress != nil {
		u.OnProgress(offset)
	}
	u.Offset = offset
	advance = int(u.Offset - oldOffset)

	return resp, advance, nil
}

func (u *Upload) on1xxResponse(code int, header textproto.MIMEHeader) error {
	if code != uploadResumptionSupportedStatusCode {
		return nil
	}

	var errs []error
	for _, k := range interimResponseHeaderWhitelist {
		v, ok := header[k]
		if !ok {
			continue
		}
		if len(v) != 1 {
			errs = append(errs, fmt.Errorf("interim response code=%d: header %q: %d values instead of 1", code, k, len(v)))
			continue
		}
		if err := u.processResponseHeader(k, v[0]); err != nil {
			errs = append(errs, fmt.Errorf("interim response code=%d: header %q: %w", code, k, err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return newError(ErrProtocol, nil, err)
	}
	return nil
}

func (u *Upload) processResponseHeader(key, value string) error {
	if value == "" {
		return errors.New("empty value")
	}

	switch key {
	case "Upload-Offset":
		offset, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return err
		}
		switch {
		case offset < 0:
			return fmt.Errorf("value is negative: %q", value)
		case offset < u.Offset:
			return fmt.Errorf("going backwards: offset=%d, newOffset=%d", u.Offset, offset)
		case u.length >= 0 && offset > u.length:
			return fmt.Errorf("advanced too far: offset=%d, newOffset=%d, length=%d", u.Offset, offset, u.length)
		}

		if u.OnProgress != nil {
			u.OnProgress(offset)
		}
		u.Offset = offset
	case "Upload-Limit":
		var limits Limits
		if err := limits.UnmarshalText([]byte(value)); err != nil {
			return fmt.Errorf("parse: %w", err)
		}
		u.limits = &limits
	case "Location":
		loc, err := url.Parse(value)
		if err != nil {
			return fmt.Errorf("parse: %w", err)
		}
		u.resumableLocation = loc
	}

	return nil
}
