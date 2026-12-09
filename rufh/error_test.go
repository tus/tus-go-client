package rufh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"

	"github.com/bdragon300/tusgo/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// closeTrackingBody wraps a response body and records whether it was closed
type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Read(p []byte) (int, error) {
	if b.closed {
		return 0, errors.New("read on closed body")
	}
	return b.Reader.Read(p)
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

// testResponse returns a response with the given status code and body; contentLength -1 means unknown length
func testResponse(status int, body *closeTrackingBody, contentLength int64) *http.Response {
	return &http.Response{StatusCode: status, Body: body, ContentLength: contentLength}
}

var _ = Describe("Error", func() {
	Context("Error", func() {
		It("should join the sentinel message and the inner error", func() {
			err := newError(ErrProtocol, nil, errors.New("boom"))
			Ω(err.Error()).Should(Equal("protocol error: boom"))
		})
		It("should keep the inner error message built by fmt.Errorf", func() {
			err := newError(ErrProtocol, nil, fmt.Errorf("cannot parse %q: %w", "abc", errors.New("bad syntax")))
			Ω(err.Error()).Should(Equal(`protocol error: cannot parse "abc": bad syntax`))
		})
		It("should render a message when a bare sentinel is used", func() {
			Ω(ErrProtocol.Error()).Should(Equal("protocol error"))
		})
		It("should render a message when neither response nor inner error is given", func() {
			Ω(newError(ErrProtocol, nil, nil).Error()).Should(Equal("protocol error"))
		})
		DescribeTable("should include the status code, the content length and the Upload-Complete header of the response, but not the Upload-Offset header",
			func(re Error, status int, contentLength int64, header http.Header, inner error, expect string) {
				resp := testResponse(status, &closeTrackingBody{Reader: strings.NewReader("no such upload")}, contentLength)
				resp.Header = header

				Ω(newError(re, resp, inner).Error()).Should(Equal(expect))
			},
			Entry("no headers", ErrUnexpectedResponse, http.StatusNotFound, int64(14), nil, nil,
				"unexpected response: (HTTP 404: Content-Length=14)"),
			Entry("unknown content length", ErrLimitsViolation, http.StatusRequestEntityTooLarge, int64(-1), nil, nil,
				"limits violation: (HTTP 413: Content-Length=-1)"),
			Entry("Upload-Offset", ErrOffsetsNotSynced, http.StatusConflict, int64(14), http.Header{"Upload-Offset": {"512"}}, nil,
				"offsets not synced: (HTTP 409: Content-Length=14)"),
			Entry("zero Upload-Offset", ErrProtocol, http.StatusNoContent, int64(0), http.Header{"Upload-Offset": {"0"}}, nil,
				"protocol error: (HTTP 204: Content-Length=0)"),
			Entry("malformed Upload-Offset", ErrProtocol, http.StatusNoContent, int64(0), http.Header{"Upload-Offset": {"abc"}}, nil,
				"protocol error: (HTTP 204: Content-Length=0)"),
			Entry("empty Upload-Offset", ErrProtocol, http.StatusNoContent, int64(0), http.Header{"Upload-Offset": {""}}, nil,
				"protocol error: (HTTP 204: Content-Length=0)"),
			Entry("other headers only", ErrProtocol, http.StatusOK, int64(0), http.Header{"Upload-Length": {"1024"}, "X-Foo": {"bar"}}, nil,
				"protocol error: (HTTP 200: Content-Length=0)"),
			Entry("inner error", ErrProtocol, http.StatusOK, int64(0), nil, errors.New("boom"),
				"protocol error: (HTTP 200: Content-Length=0): boom"),
			Entry("Upload-Offset and inner error", ErrProtocol, http.StatusNoContent, int64(0), http.Header{"Upload-Offset": {"100"}}, errors.New("boom"),
				"protocol error: (HTTP 204: Content-Length=0): boom"),
			Entry("true Upload-Complete", ErrUnexpectedResponse, http.StatusBadRequest, int64(14), http.Header{"Upload-Complete": {"?1"}}, nil,
				`unexpected response: (HTTP 400: Content-Length=14, Upload-Complete="?1")`),
			Entry("false Upload-Complete", ErrUnexpectedResponse, http.StatusBadRequest, int64(14), http.Header{"Upload-Complete": {"?0"}}, nil,
				`unexpected response: (HTTP 400: Content-Length=14, Upload-Complete="?0")`),
			Entry("empty Upload-Complete", ErrUnexpectedResponse, http.StatusBadRequest, int64(14), http.Header{"Upload-Complete": {""}}, nil,
				"unexpected response: (HTTP 400: Content-Length=14)"),
			Entry("malformed Upload-Complete is quoted", ErrProtocol, http.StatusOK, int64(0), http.Header{"Upload-Complete": {`a"b`}}, nil,
				`protocol error: (HTTP 200: Content-Length=0, Upload-Complete="a\"b")`),
			Entry("only the first Upload-Complete value", ErrProtocol, http.StatusOK, int64(0), http.Header{"Upload-Complete": {"?0", "?1"}}, nil,
				`protocol error: (HTTP 200: Content-Length=0, Upload-Complete="?0")`),
			Entry("Upload-Complete and Upload-Offset", ErrOffsetsNotSynced, http.StatusConflict, int64(14), http.Header{"Upload-Complete": {"?1"}, "Upload-Offset": {"512"}}, nil,
				`offsets not synced: (HTTP 409: Content-Length=14, Upload-Complete="?1")`),
			Entry("Upload-Complete and inner error", ErrUnexpectedResponse, http.StatusInternalServerError, int64(-1), http.Header{"Upload-Complete": {"?1"}}, errors.New("boom"),
				`unexpected response: (HTTP 500: Content-Length=-1, Upload-Complete="?1"): boom`),
		)
		It("should include the method and the URL of the request", func() {
			resp := testResponse(http.StatusNotFound, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Request = httptest.NewRequest(http.MethodPatch, "http://example.com/files/abc?x=1", nil)

			Ω(newError(ErrUnexpectedResponse, resp, errors.New("boom")).Error()).
				Should(Equal("unexpected response: PATCH http://example.com/files/abc?x=1 (HTTP 404: Content-Length=0): boom"))
		})
		It("should omit the method and the URL if the request has no URL", func() {
			resp := testResponse(http.StatusNotFound, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Request = &http.Request{Method: http.MethodPatch}

			Ω(newError(ErrUnexpectedResponse, resp, nil).Error()).
				Should(Equal("unexpected response: (HTTP 404: Content-Length=0)"))
		})
		It("should not include the response body", func() {
			err := newError(ErrUnexpectedResponse, testResponse(http.StatusNotFound, &closeTrackingBody{Reader: strings.NewReader("no such upload")}, 14), nil)
			Ω(err.Error()).ShouldNot(ContainSubstring("no such upload"))
		})
		It("should not include the Upload-Offset header of a real response", func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("upload-offset", "256")
				w.WriteHeader(http.StatusConflict)
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			Ω(err).ShouldNot(HaveOccurred())
			defer resp.Body.Close()

			Ω(newError(ErrOffsetsNotSynced, resp, nil).Error()).
				Should(Equal("offsets not synced: GET " + srv.URL + " (HTTP 409: Content-Length=0)"))
		})
		It("should include the Upload-Complete header of a real response regardless of its case on the wire", func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["upload-complete"] = []string{"?1"}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			Ω(err).ShouldNot(HaveOccurred())
			defer resp.Body.Close()

			Ω(newError(ErrUnexpectedResponse, resp, nil).Error()).
				Should(Equal("unexpected response: GET " + srv.URL + ` (HTTP 400: Content-Length=0, Upload-Complete="?1")`))
		})
		It("should be usable as a wrapped error message", func() {
			err := fmt.Errorf("upload failed: %w", newError(ErrUnexpectedResponse, nil, errors.New("boom")))
			Ω(err.Error()).Should(Equal("upload failed: unexpected response: boom"))
		})
	})

	Context("Unwrap", func() {
		It("should return the inner error", func() {
			inner := errors.New("boom")
			unwrapped := newError(ErrProtocol, nil, inner).Unwrap()
			Ω(unwrapped).Should(MatchError(inner))
			Ω(unwrapped.Error()).Should(Equal("boom"))
		})
		It("should return nil for a bare sentinel", func() {
			Ω(ErrProtocol.Unwrap()).Should(BeNil())
		})
		It("should return nil if neither response nor inner error is given", func() {
			Ω(newError(ErrProtocol, nil, nil).Unwrap()).Should(BeNil())
		})
		It("should return nil if the response body has been read successfully", func() {
			err := newError(ErrProtocol, testResponse(http.StatusOK, &closeTrackingBody{Reader: strings.NewReader("body")}, 4), nil)
			Ω(err.Unwrap()).Should(BeNil())
		})
	})

	Context("errors.Is", func() {
		It("should match the sentinel it was built from", func() {
			var err error = newError(ErrProtocol, nil, errors.New("boom"))
			Ω(errors.Is(err, ErrProtocol)).Should(BeTrue())
		})
		It("should not match a different sentinel", func() {
			var err error = newError(ErrProtocol, nil, errors.New("boom"))
			Ω(errors.Is(err, ErrUnexpectedResponse)).Should(BeFalse())
		})
		It("should not match an error of another type with the same message", func() {
			var err error = newError(ErrProtocol, nil, errors.New("boom"))
			Ω(tusgo.ErrProtocol.Error()).Should(Equal(ErrProtocol.Error()))
			Ω(errors.Is(err, tusgo.ErrProtocol)).Should(BeFalse())
			Ω(errors.Is(ErrProtocol, tusgo.ErrProtocol)).Should(BeFalse())
			Ω(errors.Is(tusgo.ErrProtocol, ErrProtocol)).Should(BeFalse()) // nolint: staticcheck
		})
		It("should match regardless of the inner error the sentinel carries", func() {
			a := newError(ErrLimitsViolation, nil, errors.New("first"))
			b := newError(ErrLimitsViolation, nil, errors.New("second"))
			Ω(errors.Is(a, b)).Should(BeTrue())
			Ω(errors.Is(b, a)).Should(BeTrue())
		})
		It("should match regardless of the response the sentinel carries", func() {
			var err error = newError(ErrOffsetsNotSynced, testResponse(http.StatusConflict, &closeTrackingBody{Reader: strings.NewReader("offset mismatch")}, 15), nil)
			Ω(errors.Is(err, ErrOffsetsNotSynced)).Should(BeTrue())
			Ω(errors.Is(err, ErrUnexpectedResponse)).Should(BeFalse())
		})
		It("should match a bare sentinel against itself", func() {
			Ω(errors.Is(ErrProtocol, ErrProtocol)).Should(BeTrue())
		})
		It("should not match a bare sentinel against another one", func() {
			Ω(errors.Is(ErrProtocol, ErrLimitsViolation)).Should(BeFalse())
		})
		It("should match the inner error", func() {
			inner := errors.New("boom")
			var err error = newError(ErrProtocol, nil, inner)
			Ω(errors.Is(err, inner)).Should(BeTrue())
		})
		It("should match an error wrapped deeper in the inner chain", func() {
			inner := errors.New("boom")
			var err error = newError(ErrProtocol, nil, fmt.Errorf("context: %w", inner))
			Ω(errors.Is(err, inner)).Should(BeTrue())
		})
		It("should match both sentinels when one Error carries another", func() {
			var err error = newError(ErrProtocol, nil, ErrUnexpectedResponse)
			Ω(errors.Is(err, ErrProtocol)).Should(BeTrue())
			Ω(errors.Is(err, ErrUnexpectedResponse)).Should(BeTrue())
		})
		It("should match an error of another type carried as the inner error", func() {
			var err error = newError(ErrProtocol, nil, tusgo.ErrCannotUpload)
			Ω(errors.Is(err, tusgo.ErrCannotUpload)).Should(BeTrue())
			Ω(errors.Is(err, tusgo.ErrProtocol)).Should(BeFalse())
		})
		It("should survive being wrapped by fmt.Errorf", func() {
			err := fmt.Errorf("upload failed: %w", newError(ErrUnexpectedResponse, nil, errors.New("boom")))
			Ω(errors.Is(err, ErrUnexpectedResponse)).Should(BeTrue())
			Ω(errors.Is(err, ErrProtocol)).Should(BeFalse())
		})
		It("should not match an unrelated error", func() {
			var err error = newError(ErrProtocol, nil, errors.New("boom"))
			Ω(errors.Is(err, io.EOF)).Should(BeFalse())
		})
	})

	Context("errors.As", func() {
		It("should extract a Error with its message, inner error and response", func() {
			inner := errors.New("boom")
			resp := testResponse(http.StatusOK, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			var err error = newError(ErrProtocol, resp, inner)

			var target Error
			Ω(errors.As(err, &target)).Should(BeTrue())
			Ω(target.msg).Should(Equal("protocol error"))
			Ω(target.inner).Should(MatchError(inner))
			Ω(target.Response()).Should(HaveHTTPStatus(http.StatusOK))
		})
		It("should extract a Error wrapped by fmt.Errorf", func() {
			err := fmt.Errorf("upload failed: %w", newError(ErrOffsetsNotSynced, nil, errors.New("boom")))

			var target Error
			Ω(errors.As(err, &target)).Should(BeTrue())
			Ω(target.msg).Should(Equal("offsets not synced"))
		})
		It("should extract the outermost Error of a nested chain", func() {
			var err error = newError(ErrProtocol, nil, ErrUnexpectedResponse)

			var target Error
			Ω(errors.As(err, &target)).Should(BeTrue())
			Ω(target.msg).Should(Equal("protocol error"))
		})
		It("should fail for an error that is not a Error", func() {
			var target Error
			Ω(errors.As(errors.New("boom"), &target)).Should(BeFalse())
		})
		It("should fail for an error of another type with the same message", func() {
			var target Error
			Ω(errors.As(tusgo.ErrProtocol, &target)).Should(BeFalse())
		})
	})

	Context("newError", func() {
		It("should not modify the sentinel it was built from", func() {
			_ = newError(ErrUnexpectedResponse, testResponse(http.StatusNotFound, &closeTrackingBody{Reader: strings.NewReader("no such upload")}, 14), errors.New("boom"))
			Ω(ErrUnexpectedResponse.inner).Should(BeNil())
			Ω(ErrUnexpectedResponse.resp).Should(BeNil())
		})
		It("should join the inner error to the inner error of an already contextualized error", func() {
			first := newError(ErrProtocol, nil, errors.New("first"))
			second := newError(first, nil, errors.New("second"))

			Ω(second.Error()).Should(Equal("protocol error: first\nsecond"))
			Ω(first.Error()).Should(Equal("protocol error: first"))
		})
	})

	Context("Response", func() {
		It("should return nil if no response is given", func() {
			Ω(newError(ErrProtocol, nil, errors.New("boom")).Response()).Should(BeNil())
		})
		It("should return nil for a bare sentinel", func() {
			Ω(ErrProtocol.Response()).Should(BeNil())
		})
		It("should return a copy of the given response with the body read into a buffer", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("no such upload")}
			resp := testResponse(http.StatusNotFound, body, 14)
			resp.Header = http.Header{"X-Foo": {"bar"}}

			err := newError(ErrUnexpectedResponse, resp, nil)
			Ω(err.Response()).ShouldNot(BeIdenticalTo(resp))
			Ω(err.Response()).Should(And(
				HaveHTTPStatus(http.StatusNotFound),
				HaveHTTPHeaderWithValue("X-Foo", "bar"),
				HaveHTTPBody([]byte("no such upload")),
			))
			Ω(err.Response().ContentLength).Should(BeEquivalentTo(14))
		})
		It("should leave the original response body to the caller", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("no such upload")}
			resp := testResponse(http.StatusNotFound, body, 14)

			_ = newError(ErrUnexpectedResponse, resp, nil)
			Ω(resp.Body).Should(BeIdenticalTo(body))
			Ω(body.closed).Should(BeFalse())
		})
		It("should keep an empty body", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("")}
			resp := testResponse(http.StatusNotFound, body, 0)

			err := newError(ErrUnexpectedResponse, resp, nil)
			Ω(err.Unwrap()).Should(BeNil())
			Ω(err.Response()).Should(HaveHTTPBody([]byte{}))
			Ω(body.closed).Should(BeFalse())
		})
		It("should keep a body up to the read limit untruncated", func() {
			data := strings.Repeat("x", bodyReadLimit)
			body := &closeTrackingBody{Reader: strings.NewReader(data)}
			resp := testResponse(http.StatusRequestEntityTooLarge, body, int64(len(data)))

			err := newError(ErrLimitsViolation, resp, nil)
			Ω(err.Unwrap()).Should(BeNil())
			Ω(err.Response()).Should(HaveHTTPBody([]byte(data)))
		})
		It("should truncate a body longer than the read limit and leave the rest in the original body", func() {
			body := &closeTrackingBody{Reader: strings.NewReader(strings.Repeat("x", bodyReadLimit) + strings.Repeat("y", 100))}
			resp := testResponse(http.StatusRequestEntityTooLarge, body, -1)

			err := newError(ErrLimitsViolation, resp, nil)
			Ω(err.Unwrap()).Should(BeNil())
			Ω(err.Response()).Should(HaveHTTPBody([]byte(strings.Repeat("x", bodyReadLimit))))
			Ω(body.closed).Should(BeFalse())
			Ω(resp).Should(HaveHTTPBody([]byte(strings.Repeat("y", 100))))
		})
		It("should only keep the part of the body that has not been read yet", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("no such upload")}
			resp := testResponse(http.StatusNotFound, body, 14)
			Ω(io.ReadFull(resp.Body, make([]byte, len("no such ")))).Should(Equal(len("no such ")))

			err := newError(ErrUnexpectedResponse, resp, nil)
			Ω(err.Response()).Should(HaveHTTPBody([]byte("upload")))
		})
		It("should report a body that cannot be read", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("boom")}
			Ω(body.Close()).Should(Succeed())
			resp := testResponse(http.StatusInternalServerError, body, 4)

			err := newError(ErrUnexpectedResponse, resp, nil)
			Ω(err).Should(And(
				MatchError(ErrUnexpectedResponse),
				MatchError("unexpected response: (HTTP 500: Content-Length=4): read response body: read on closed body"),
			))
			Ω(err.Response()).ShouldNot(BeIdenticalTo(resp))
			Ω(err.Response()).Should(HaveHTTPStatus(http.StatusInternalServerError))
			Ω(err.Response()).Should(HaveHTTPBody([]byte{}))
			Ω(resp.Body).Should(BeIdenticalTo(body))
		})
		It("should report a body that cannot be read along with the inner error", func() {
			body := &closeTrackingBody{Reader: strings.NewReader("boom")}
			Ω(body.Close()).Should(Succeed())
			resp := testResponse(http.StatusOK, body, 4)
			inner := errors.New("bad header")

			err := newError(ErrProtocol, resp, inner)
			Ω(err).Should(And(
				MatchError(ErrProtocol),
				MatchError(inner),
				MatchError("protocol error: (HTTP 200: Content-Length=4): read response body: read on closed body\nbad header"),
			))
		})
	})

	Context("StatusCode", func() {
		It("should return the HTTP status code if response is not nil", func() {
			resp := testResponse(http.StatusInternalServerError, &closeTrackingBody{Reader: strings.NewReader("boom")}, 4)
			err := newError(ErrUnexpectedResponse, resp, nil)
			Ω(err.StatusCode()).Should(Equal(http.StatusInternalServerError))
		})
		It("should return 0 if response is nil", func() {
			err := newError(ErrUnexpectedResponse, nil, nil)
			Ω(err.StatusCode()).Should(Equal(0))
		})
		It("should return 0 for a bare sentinel", func() {
			Ω(ErrProtocol.StatusCode()).Should(Equal(0))
		})
	})

	Context("UploadFinalized", func() {
		It("should return false if response is nil", func() {
			Ω(newError(ErrUnexpectedResponse, nil, errors.New("boom")).UploadFinalized()).Should(BeFalse())
		})
		It("should return false for a bare sentinel", func() {
			Ω(ErrUnexpectedResponse.UploadFinalized()).Should(BeFalse())
		})
		It("should return false if the response has no headers", func() {
			resp := testResponse(http.StatusBadRequest, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			Ω(resp.Header).Should(BeNil())
			Ω(newError(ErrUnexpectedResponse, resp, nil).UploadFinalized()).Should(BeFalse())
		})
		DescribeTable("should report whether the response carries Upload-Complete: ?1",
			func(status int, header http.Header, expect bool) {
				resp := testResponse(status, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
				resp.Header = header

				Ω(newError(ErrUnexpectedResponse, resp, nil).UploadFinalized()).Should(Equal(expect))
			},
			Entry("true value", http.StatusBadRequest, http.Header{"Upload-Complete": {"?1"}}, true),
			Entry("true value on a server error", http.StatusInternalServerError, http.Header{"Upload-Complete": {"?1"}}, true),
			Entry("false value", http.StatusBadRequest, http.Header{"Upload-Complete": {"?0"}}, false),
			Entry("header is absent", http.StatusBadRequest, http.Header{"X-Foo": {"bar"}}, false),
			Entry("empty value", http.StatusBadRequest, http.Header{"Upload-Complete": {""}}, false),
			Entry("non-structured true value", http.StatusBadRequest, http.Header{"Upload-Complete": {"1"}}, false),
			Entry("non-structured boolean literal", http.StatusBadRequest, http.Header{"Upload-Complete": {"true"}}, false),
			Entry("only the first value is considered", http.StatusBadRequest, http.Header{"Upload-Complete": {"?0", "?1"}}, false),
		)
		It("should read the header of a real response regardless of its case on the wire", func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["upload-complete"] = []string{"?1"}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			Ω(err).ShouldNot(HaveOccurred())
			defer resp.Body.Close()

			Ω(newError(ErrUnexpectedResponse, resp, nil).UploadFinalized()).Should(BeTrue())
		})
		It("should not depend on the original response after the error is built", func() {
			resp := testResponse(http.StatusBadRequest, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Header = http.Header{"Upload-Complete": {"?1"}}
			err := newError(ErrUnexpectedResponse, resp, nil)

			resp.Header = http.Header{"Upload-Complete": {"?0"}}
			Ω(err.UploadFinalized()).Should(BeTrue())
		})
		It("should be reachable through errors.As on a wrapped error", func() {
			resp := testResponse(http.StatusBadRequest, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Header = http.Header{"Upload-Complete": {"?1"}}
			err := fmt.Errorf("upload failed: %w", newError(ErrUnexpectedResponse, resp, nil))

			var target Error
			Ω(errors.As(err, &target)).Should(BeTrue())
			Ω(target.UploadFinalized()).Should(BeTrue())
		})
	})

	Context("UploadOffset", func() {
		It("should return -1 if response is nil", func() {
			Ω(newError(ErrOffsetsNotSynced, nil, errors.New("boom")).UploadOffset()).Should(BeEquivalentTo(-1))
		})
		It("should return -1 for a bare sentinel", func() {
			Ω(ErrOffsetsNotSynced.UploadOffset()).Should(BeEquivalentTo(-1))
		})
		It("should return -1 if the response has no headers", func() {
			resp := testResponse(http.StatusConflict, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			Ω(resp.Header).Should(BeNil())
			Ω(newError(ErrOffsetsNotSynced, resp, nil).UploadOffset()).Should(BeEquivalentTo(-1))
		})
		DescribeTable("should parse the Upload-Offset header",
			func(status int, header http.Header, expect int64) {
				resp := testResponse(status, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
				resp.Header = header

				Ω(newError(ErrOffsetsNotSynced, resp, nil).UploadOffset()).Should(Equal(expect))
			},
			Entry("positive value", http.StatusConflict, http.Header{"Upload-Offset": {"50"}}, int64(50)),
			Entry("zero", http.StatusConflict, http.Header{"Upload-Offset": {"0"}}, int64(0)),
			Entry("leading zeros", http.StatusConflict, http.Header{"Upload-Offset": {"007"}}, int64(7)),
			Entry("max int64", http.StatusConflict, http.Header{"Upload-Offset": {"9223372036854775807"}}, int64(math.MaxInt64)),
			Entry("non-409 status", http.StatusBadRequest, http.Header{"Upload-Offset": {"50"}}, int64(50)),
			Entry("only the first value is considered", http.StatusConflict, http.Header{"Upload-Offset": {"50", "60"}}, int64(50)),
			Entry("header is absent", http.StatusConflict, http.Header{"X-Foo": {"bar"}}, int64(-1)),
			Entry("empty value", http.StatusConflict, http.Header{"Upload-Offset": {""}}, int64(-1)),
			Entry("not a number", http.StatusConflict, http.Header{"Upload-Offset": {"abc"}}, int64(-1)),
			Entry("fractional number", http.StatusConflict, http.Header{"Upload-Offset": {"1.5"}}, int64(-1)),
			Entry("surrounding whitespace", http.StatusConflict, http.Header{"Upload-Offset": {" 50 "}}, int64(-1)),
			Entry("int64 overflow", http.StatusConflict, http.Header{"Upload-Offset": {"9223372036854775808"}}, int64(-1)),
			Entry("negative value", http.StatusConflict, http.Header{"Upload-Offset": {"-5"}}, int64(-1)),
			Entry("negative one", http.StatusConflict, http.Header{"Upload-Offset": {"-1"}}, int64(-1)),
			Entry("explicit plus sign", http.StatusConflict, http.Header{"Upload-Offset": {"+5"}}, int64(5)),
		)
		It("should read the header of a real response regardless of its case on the wire", func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["upload-offset"] = []string{"50"}
				w.WriteHeader(http.StatusConflict)
			}))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			Ω(err).ShouldNot(HaveOccurred())
			defer resp.Body.Close()

			Ω(newError(ErrOffsetsNotSynced, resp, nil).UploadOffset()).Should(BeEquivalentTo(50))
		})
		It("should not depend on the original response after the error is built", func() {
			resp := testResponse(http.StatusConflict, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Header = http.Header{"Upload-Offset": {"50"}}
			err := newError(ErrOffsetsNotSynced, resp, nil)

			resp.Header = http.Header{"Upload-Offset": {"60"}}
			Ω(err.UploadOffset()).Should(BeEquivalentTo(50))
		})
		It("should be reachable through errors.As on a wrapped error", func() {
			resp := testResponse(http.StatusConflict, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
			resp.Header = http.Header{"Upload-Offset": {"50"}}
			err := fmt.Errorf("upload failed: %w", newError(ErrOffsetsNotSynced, resp, nil))

			var target Error
			Ω(errors.Is(err, ErrOffsetsNotSynced)).Should(BeTrue())
			Ω(errors.As(err, &target)).Should(BeTrue())
			Ω(target.UploadOffset()).Should(BeEquivalentTo(50))
		})
	})
})

var _ = Describe("IsErrorRetryable", func() {
	// withResponse returns the error built from the sentinel with a response of the given status and headers
	withResponse := func(re Error, status int, header http.Header) Error {
		resp := testResponse(status, &closeTrackingBody{Reader: strings.NewReader("")}, 0)
		resp.Header = header
		return newError(re, resp, nil)
	}
	withStatus := func(re Error, status int) Error {
		return withResponse(re, status, http.Header{})
	}
	finalized := http.Header{"Upload-Complete": {"?1"}}

	DescribeTable("should classify errors",
		func(err error, expect bool) {
			Ω(IsErrorRetryable(err)).Should(Equal(expect))
		},
		Entry("nil", nil, false),
		Entry("unrelated error", errors.New("boom"), false),

		Entry("ErrOffsetsNotSynced", withStatus(ErrOffsetsNotSynced, http.StatusConflict), true),
		Entry("bare sentinel", ErrOffsetsNotSynced, true),
		Entry("Error wrapped by fmt.Errorf", fmt.Errorf("write: %w", withStatus(ErrOffsetsNotSynced, http.StatusConflict)), true),

		Entry("ErrLimitsViolation", withStatus(ErrLimitsViolation, http.StatusRequestEntityTooLarge), false),
		Entry("ErrUploadDoesNotExist", withStatus(ErrUploadDoesNotExist, http.StatusNotFound), false),
		Entry("ErrProtocol", withStatus(ErrProtocol, http.StatusOK), false),
		Entry("non-retryable Error carrying a retryable one", newError(ErrProtocol, nil, ErrOffsetsNotSynced), false),

		Entry("ErrUnexpectedResponse 408", withStatus(ErrUnexpectedResponse, http.StatusRequestTimeout), true),
		Entry("ErrUnexpectedResponse 423", withStatus(ErrUnexpectedResponse, http.StatusLocked), true),
		Entry("ErrUnexpectedResponse 429", withStatus(ErrUnexpectedResponse, http.StatusTooManyRequests), true),
		Entry("ErrUnexpectedResponse 500", withStatus(ErrUnexpectedResponse, http.StatusInternalServerError), true),
		Entry("ErrUnexpectedResponse 502", withStatus(ErrUnexpectedResponse, http.StatusBadGateway), true),
		Entry("ErrUnexpectedResponse 503", withStatus(ErrUnexpectedResponse, http.StatusServiceUnavailable), true),
		Entry("ErrUnexpectedResponse 504", withStatus(ErrUnexpectedResponse, http.StatusGatewayTimeout), true),
		Entry("ErrUnexpectedResponse 400", withStatus(ErrUnexpectedResponse, http.StatusBadRequest), false),
		Entry("ErrUnexpectedResponse 501", withStatus(ErrUnexpectedResponse, http.StatusNotImplemented), false),
		Entry("ErrUnexpectedResponse without response", ErrUnexpectedResponse, false),

		Entry("ErrUnexpectedResponse 500 with upload finalized",
			withResponse(ErrUnexpectedResponse, http.StatusInternalServerError, finalized), false),
		Entry("ErrUnexpectedResponse 503 with upload finalized",
			withResponse(ErrUnexpectedResponse, http.StatusServiceUnavailable, finalized), false),
		Entry("ErrOffsetsNotSynced with upload finalized", withResponse(ErrOffsetsNotSynced, http.StatusConflict, finalized), false),
		Entry("ErrUnexpectedResponse 500 with Upload-Complete ?0",
			withResponse(ErrUnexpectedResponse, http.StatusInternalServerError, http.Header{"Upload-Complete": {"?0"}}), true),

		Entry("context.Canceled", fmt.Errorf("do request: %w", context.Canceled), false),
		Entry("context.DeadlineExceeded", fmt.Errorf("do request: %w", context.DeadlineExceeded), false),
		Entry("context.DeadlineExceeded in url.Error",
			&url.Error{Op: "Patch", URL: "http://example.com", Err: context.DeadlineExceeded}, false),
		Entry("connection refused",
			&url.Error{Op: "Patch", URL: "http://example.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}, true),
		Entry("connection closed by the server", &url.Error{Op: "Patch", URL: "http://example.com", Err: io.EOF}, true),
		Entry("connection closed unexpectedly", &url.Error{Op: "Patch", URL: "http://example.com", Err: io.ErrUnexpectedEOF}, true),
		Entry("io.ErrUnexpectedEOF outside url.Error", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), false),
		Entry("temporary DNS failure",
			&url.Error{Op: "Patch", URL: "http://example.com", Err: &net.DNSError{Err: "server misbehaving", IsTemporary: true}}, true),
		Entry("host not found",
			&url.Error{Op: "Patch", URL: "http://example.com", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}, false),
	)
})
