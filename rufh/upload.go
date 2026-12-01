package rufh

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
)

var interimResponseHeaderWhitelist = []string{
	"Upload-Offset",
	"Upload-Length",
	"Upload-Limit",
	"Location",
	"Upload-Complete",
}

// NewUpload creates a bare Upload instance with the given location and client. The location must be a valid URL
// (absolute or relative).
//
// Bare Upload instance does not contain any information about the upload state on the server, such as the current
// offset, length, limits, or whether the upload is complete. So, performing the write operation will start from
// the offset 0 and will not check the length or limits.
//
// To fetch the upload state from server, call Upload.Reload(). Alternatively, use [Client.GetUpload] to get a
// fully loaded Upload instance.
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

// Upload represents an upload on the server. It's also used to send the data to the server and control the
// transfer process. Upload is not intended to be used concurrently.
//
// Upload has low-level methods to transfer the data to the server in single request. For more convenient way to
// transfer data in chunks, wrap it in ChunkedWriter.
//
// Upload keeps the data offset updated automatically as the data is transferred.
// But before the first operation the Offset must be synchronized with the offset on the server.
// The simplest way to do that is to call Upload.Reload method, which fetches the upload state from the server
// and adopts it to the current Upload instance.
// Alternatively, use [Client.GetUpload] to get a fully loaded Upload instance. Or to set Offset manually if it's known.
//
// Upload has two methods to transfer the data in one request: [Write] just sends the data starting from the Offset,
// and [Finalize] does the same but also marks the upload as complete on the server. Once upload is marked as complete,
// the server does not accept the data to this upload anymore.
//
// Typical usage:
//
//	upload, _ := NewUpload(location, client)
//	upload.Reload() // synchronize the upload with the server
//	io.Copy(upload, data)
//	upload.Finalize(nil) // mark the upload as complete
//
// Both Write and Finalize methods can accept nil data producing the empty request:
// Write is no-op, and Finalize just marks the upload as complete.
//
// The valid approach to send the data in one request and finalize the upload in another one:
//
//	upload, _ := NewUpload(location, client)
//	upload.Write(nil) // empty request, no-op
//	upload.Write(data)
//	upload.Finalize(nil)
//
// Here is how to send the data and finalize the upload in one request:
//
//	upload, _ := NewUpload(location, client)
//	upload.Finalize(data)
//
// Finalizing the Upload with zero length:
//
//	upload, _ := NewUpload(location, client)
//	upload.SetLength(0)
//	upload.Finalize(nil)
//
// Upload's data length is unknown by default (-1). While it still is unknown, the server reserves the reasonable amount
// of space and receives the data until the upload is finalized. This is suitable for streamed data transfers when
// the upload length can't be gathered in advance.
//
// To set the length, use [SetLength] method. Length can be set in any moment, even just before finalizing the upload.
// Once set, the length cannot be changed, and it will be sent to the server in the next data request, even in empty one.
// Setting the length is optional -- finalizing the upload with unknown length enables the server to automatically
// calculate its length based on the data transferred before.
//
// Note, that filling the upload with data up to its length does not automatically make the upload complete, calling
// Finalize method is mandatory.
//
// While processing the data from request, server may be capable to asynchronously notify its progress sending
// the [Interim HTTP responses] in the same HTTP connection before returning the final response. To get such updates
// use the OnOffsetChange callback.
//
// [Interim HTTP responses]: https://httpwg.org/specs/rfc9110.html#status.1xx
type Upload struct {
	// Offset is the current offset of the upload on the server. It is updated automatically as the data is
	// transferred to the server. It must be synchronized with the server before the first data transfer,
	// use Reload method for that. If it is not synchronized, the transfer attempt will end up with ErrOffsetsNotSynced
	// error.
	Offset int64

	// OnOffsetChange is called when Offset is automatically updated from the server response during the data transfer.
	// It is called on offset updates received from the interim responses (if any) and on the final response.
	// The offset argument is never decreased between calls, it even can be equal in several consecutive calls.
	//
	// This callback should exit quickly to avoid blocking the HTTP connection.
	OnOffsetChange func(offset int64)

	limits            *Limits
	resumableLocation *url.URL
	finalizedLocation string
	length            int64
	complete          bool

	client Client
}

// Write sends p to the server in a single request, starting at the current offset.
// It returns the number of bytes the server has accepted. After the call, the Offset field is incremented by len(p).
// Write does not mark the upload as complete, use [Finalize] method for that.
//
// If len(p) == 0, Write sends an empty request, which is a no-op.
//
// If Offset is not synchronized with the offset on the server side, Write returns [ErrOffsetsNotSynced] error.
// Call Reload method before retrying the transfer.
func (u *Upload) Write(p []byte) (n int, err error) {
	if u.complete {
		return 0, fmt.Errorf("upload is already complete")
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

	if resp.Header.Get("Upload-Complete") == "?1" {
		return advance, newError(ErrProtocol, resp, errors.New("server unexpectedly marked the upload as complete"))
	}

	return advance, nil
}

func (u *Upload) Finalize(p []byte) (n int, err error) {
	if u.complete {
		return 0, fmt.Errorf("upload is already complete")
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

	// Upload is complete regardless the Upload-Complete header in the response
	u.complete = true

	switch resp.Header.Get("Upload-Complete") {
	case "":
		return advance, newError(ErrProtocol, resp, errors.New("missed required header: Upload-Complete"))
	case "?0":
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

func (u *Upload) Reload() (int64, error) {
	res, err := u.client.GetUpload(u.resumableLocation.String())
	if err != nil {
		return 0, err
	}

	u.Offset = res.Offset
	u.length = res.length
	u.complete = res.complete
	u.limits = res.limits

	return u.Offset, nil
}

func (u Upload) Loaded() bool {
	return u.limits != nil
}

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

func (u Upload) Length() int64 {
	return u.length
}

func (u *Upload) SetLength(size int64) error {
	if size < -1 {
		return fmt.Errorf("invalid length: %d", size)
	}
	if u.length != -1 {
		return fmt.Errorf("length is already set")
	}
	if u.limits != nil {
		if u.limits.MaxSize != nil && size > *u.limits.MaxSize {
			return newError(ErrLimitsViolation, nil, fmt.Errorf("length exceeds maximum size %d", *u.limits.MaxSize))
		}
		if size < u.limits.MinSize {
			return newError(ErrLimitsViolation, nil, fmt.Errorf("length is smaller than minimum size %d", u.limits.MinSize))
		}
	}

	u.length = size
	return nil
}

func (u Upload) ResumableLocation() string {
	if u.resumableLocation == nil {
		return ""
	}
	return u.resumableLocation.String()
}

func (u Upload) FinalizedLocation() string {
	return u.finalizedLocation
}

func (u Upload) Location() string {
	if u.finalizedLocation != "" {
		return u.finalizedLocation
	}
	if u.resumableLocation != nil {
		return u.resumableLocation.String()
	}
	return ""
}

func (u Upload) Limits() (Limits, bool) {
	if u.limits == nil {
		return Limits{}, false
	}
	return *u.limits, true
}

func (u Upload) IsComplete() bool {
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

	resp, err := u.client.sendData(p, u.length, req, u)
	defer closeResponseBody(resp)
	// Offset change received from interim responses (if any)
	advance := int(u.Offset - oldOffset)
	if err != nil {
		return nil, advance, err
	}

	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return resp, advance, newError(ErrLimitsViolation, resp, fmt.Errorf("data is too large"))
	case resp.StatusCode == http.StatusConflict:
		if v := resp.Header.Get("Upload-Offset"); v != "" {
			offset, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return resp, advance, newError(ErrProtocol, resp, fmt.Errorf("parse Upload-Offset header: %w", err))
			}
			if offset < 0 {
				return resp, advance, newError(ErrProtocol, resp, errors.New("negative Upload-Offset header"))
			}
			return resp, advance, newError(ErrOffsetsNotSynced, resp, fmt.Errorf("offsets sent=%d, received=%d", oldOffset, offset))
		}
		fallthrough
	case resp.StatusCode >= 400:
		return resp, advance, newError(ErrUnexpectedResponse, resp, nil)
	}

	// Assume all data was accepted if the server did not return an error, regardless of the Upload-Offset header presence
	offset := oldOffset + int64(len(p))
	if u.OnOffsetChange != nil {
		u.OnOffsetChange(offset)
	}
	u.Offset = offset
	advance = int(u.Offset - oldOffset)

	return resp, advance, nil
}

func (u *Upload) on1xxResponse(code int, header textproto.MIMEHeader) error {
	if code != uploadResumptionSupportedStatusCode {
		return nil
	}

	for k, v := range header {
		if !slices.Contains(interimResponseHeaderWhitelist, k) {
			continue
		}
		if len(v) != 1 {
			return fmt.Errorf("more than one values of header %q", k)
		}
		if err := u.processResponseHeader(k, v[0]); err != nil {
			return fmt.Errorf("header %q: %w", k, err)
		}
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

		if u.OnOffsetChange != nil {
			u.OnOffsetChange(offset)
		}
		u.Offset = offset
	case "Upload-Length":
		length, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return err
		}
		if length < 0 {
			return fmt.Errorf("value is negative: %q", value)
		}
		u.length = length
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
	case "Upload-Complete":
		switch value {
		case "?0":
			u.complete = false
		case "?1":
			u.complete = true
		default:
			return fmt.Errorf("unknown value: %q", value)
		}
	}

	return nil
}
