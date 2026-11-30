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

type Upload struct {
	Offset int64

	limits            *Limits
	resumableLocation *url.URL
	finalizedLocation string
	length            int64
	complete          bool

	client Client
}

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
			return 0, fmt.Errorf("write exceeds maximum append size")
		}
		if int64(len(p)) < u.limits.MinAppendSize {
			return 0, fmt.Errorf("write is smaller than minimum append size")
		}
	}

	resp, advance, err := u.appendUpload(p, "?0")
	defer closeResponseBody(resp)
	if err != nil {
		return advance, err
	}

	if resp.Header.Get("Upload-Complete") == "?1" {
		return advance, newError(ErrProtocolError, resp, errors.New("server unexpectedly marked the upload as complete"))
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
		if u.limits.MaxAppendSize != nil && int64(len(p)) > *u.limits.MaxAppendSize {
			return 0, fmt.Errorf("write exceeds maximum append size")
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
		return advance, newError(ErrProtocolError, resp, errors.New("missed required header: Upload-Complete"))
	case "?0":
		return advance, newError(ErrProtocolError, resp, errors.New("server unexpectedly did not mark the upload as complete"))
	}

	// Response may contain the optional Location header, treat it as the finalized location
	if v := resp.Header.Get("Location"); v != "" {
		loc, err := url.Parse(v)
		if err != nil {
			return advance, newError(ErrProtocolError, resp, fmt.Errorf("parse Location header: %w", err))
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
			return fmt.Errorf("length exceeds maximum size")
		}
		if size < u.limits.MinSize {
			return fmt.Errorf("length is smaller than minimum size")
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
		return resp, advance, newError(ErrTooLarge, resp, nil)
	case resp.StatusCode == http.StatusConflict:
		if v := resp.Header.Get("Upload-Offset"); v != "" {
			offset, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return resp, advance, newError(ErrProtocolError, resp, fmt.Errorf("parse Upload-Offset header: %w", err))
			}
			if offset < 0 {
				return resp, advance, newError(ErrProtocolError, resp, errors.New("negative Upload-Offset header"))
			}
			return resp, advance, newError(ErrOffsetsNotSynced, resp, nil)
		}
		fallthrough
	case resp.StatusCode >= 500 && advance > 0 && advance < len(p):
		return resp, advance, newError(ErrIncompleteWrite, resp, nil)
	case resp.StatusCode >= 400:
		return resp, advance, newError(ErrUnexpectedResponse, resp, nil)
	}

	// Assume all data was accepted if the server did not return an error, regardless of the Upload-Offset header presence
	advance = len(p)
	u.Offset += int64(advance)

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
