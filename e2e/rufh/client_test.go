package rufh_test

import (
	"context"
	"net/http"
	"net/textproto"
	"net/url"
	"path"

	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"
	"github.com/bdragon300/tusgo/v2/rufh"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/tus/tusd/v2/pkg/handler"
)

var _ = Describe("Client", func() {
	Context("server limits", func() {
		It("should obtain the server limits", func() {
			srv := startServer(func(cfg *handler.Config) { cfg.MaxSize = 1024 }, nil)
			cl := newClient(srv)

			limits, err := cl.GetServerLimits()

			Expect(err).NotTo(HaveOccurred())
			Expect(limits).To(Equal(rufh.Limits{MaxSize: ptr(int64(1024))}))
		})

		It("should obtain the server limits without maximum size", func() {
			srv := startServer(nil, nil)
			cl := newClient(srv)

			limits, err := cl.GetServerLimits()

			Expect(err).NotTo(HaveOccurred())
			Expect(limits).To(Equal(rufh.Limits{}))
		})

		It("should return protocol error if the server does not support RUFH", func() {
			srv := tusdtest.StartServer(nil, nil)
			cl := newClient(srv)

			_, err := cl.GetServerLimits()

			Expect(err).To(MatchError(rufh.ErrProtocol))
			Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusOK))
		})
	})

	Context("sending requests", func() {
		It("should use http.DefaultClient if neither Client nor DoRequest is set", func() {
			srv := startServer(nil, nil)
			cl, err := rufh.NewClient(srv.BaseURL)
			Expect(err).NotTo(HaveOccurred())
			cl.ExtraHeaders.Set("Upload-Draft-Interop-Version", interopVersion)

			u, err := cl.InitiateUpload(10, nil, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(u.ResumableLocation()).To(HavePrefix(srv.BaseURL.String()))
		})

		It("should send all requests, including the upload ones, via DoRequest with ExtraHeaders", func() {
			srv := startServer(nil, nil)
			cl := newClient(srv)
			cl.ExtraHeaders.Set("X-Foo", "bar")
			var methods []string
			cl.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
				Expect(req.Header.Get("X-Foo")).To(Equal("bar"))
				methods = append(methods, req.Method)
				return srv.Client().Do(req)
			}

			_, err := cl.GetServerLimits()
			Expect(err).NotTo(HaveOccurred())
			u, err := cl.InitiateUpload(1000, nil, "", "")
			Expect(err).NotTo(HaveOccurred())
			_, err = u.Sync()
			Expect(err).NotTo(HaveOccurred())
			_, err = u.Write(tusdtest.RandomData(1000))
			Expect(err).NotTo(HaveOccurred())
			err = cl.CancelUpload(u.Location())

			Expect(err).NotTo(HaveOccurred())
			Expect(methods).To(Equal([]string{
				http.MethodOptions, http.MethodPost, http.MethodHead, http.MethodPatch, http.MethodDelete,
			}))
		})

		It("should receive the interim responses when DoRequest replaces the request context", func() {
			srv := startServer(nil, nil)
			cl := newClient(srv)
			var codes []int
			cl.DoRequest = func(req *http.Request, on1xx func(int, textproto.MIMEHeader) error) (*http.Response, error) {
				// Rebuild the request with a new context, so the interim responses must be passed to on1xx explicitly
				ctx := httptraceContext(func(code int, header textproto.MIMEHeader) error {
					codes = append(codes, code)
					return on1xx(code, header)
				})
				return srv.Client().Do(req.WithContext(ctx))
			}

			u, err := cl.InitiateUpload(1000, nil, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(codes).To(Equal([]int{104}))
			Expect(u.ResumableLocation()).To(HavePrefix(srv.BaseURL.String()))
		})

		It("should cancel the transfer by the request context set in DoRequest", func() {
			srv := startServer(nil, nil)
			cl := newClient(srv)
			u, err := cl.InitiateUpload(1000, nil, "", "")
			Expect(err).NotTo(HaveOccurred())

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			uploadCl := newClient(srv)
			uploadCl.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
				return srv.Client().Do(req.WithContext(ctx))
			}
			uu, err := rufh.NewUpload(u.ResumableLocation(), *uploadCl)
			Expect(err).NotTo(HaveOccurred())
			_, err = uu.Write(tusdtest.RandomData(1000))

			Expect(err).To(MatchError(context.Canceled))
			Expect(rufh.IsErrorRetryable(err)).To(BeFalse())
			got, err := cl.GetUpload(u.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Offset).To(BeEquivalentTo(0))
		})
	})

	Context("upload lifecycle", func() {
		var srv *tusdtest.Server
		var cl *rufh.Client

		BeforeEach(func() {
			srv = startServer(func(cfg *handler.Config) { cfg.MaxSize = 1024 * 1024 }, nil)
			cl = newClient(srv)
		})

		It("should initiate an upload of known length and get it back", func() {
			created, err := cl.InitiateUpload(1024, nil, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(created.ResumableLocation()).To(HavePrefix(srv.BaseURL.String()))
			Expect(created.FinalizedLocation()).To(BeEmpty())
			Expect(created.Offset).To(BeEquivalentTo(0))
			Expect(created.Length()).To(BeEquivalentTo(1024))
			Expect(created.Limits()).To(Equal(&rufh.Limits{MaxSize: ptr(int64(1024 * 1024))}))
			Expect(created.Completed()).To(BeFalse())

			got, err := cl.GetUpload(created.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ResumableLocation()).To(Equal(created.ResumableLocation()))
			Expect(got.Offset).To(BeEquivalentTo(0))
			Expect(got.Length()).To(BeEquivalentTo(1024))
			Expect(got.Limits()).To(Equal(&rufh.Limits{MaxSize: ptr(int64(1024 * 1024))}))
			Expect(got.Completed()).To(BeFalse())
		})

		It("should initiate an upload of unknown length and get it back", func() {
			created, err := cl.InitiateUpload(-1, nil, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(created.Length()).To(BeEquivalentTo(-1))
			got, err := cl.GetUpload(created.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Length()).To(BeEquivalentTo(-1))
			Expect(got.Offset).To(BeEquivalentTo(0))
			Expect(got.Completed()).To(BeFalse())
		})

		It("should get an upload by the location relative to the client endpoint", func() {
			created, err := cl.InitiateUpload(1024, nil, "", "")
			Expect(err).NotTo(HaveOccurred())

			loc, err := url.Parse(created.Location())
			Expect(err).NotTo(HaveOccurred())

			got, err := cl.GetUpload(path.Base(loc.Path))

			Expect(err).NotTo(HaveOccurred())
			Expect(got.ResumableLocation()).To(Equal(path.Base(loc.Path)))
			Expect(got.Length()).To(BeEquivalentTo(1024))
		})

		It("should return limits error if the upload length exceeds the server limit", func() {
			u, err := cl.InitiateUpload(1024*1024+1, nil, "", "")

			Expect(err).To(MatchError(rufh.ErrLimitsViolation))
			Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusRequestEntityTooLarge))
			Expect(u).To(BeNil())
		})

		It("should return error when getting a non-existent upload", func() {
			_, err := cl.GetUpload(srv.BaseURL.String() + "nonexistent")

			Expect(err).To(MatchError(rufh.ErrUploadDoesNotExist))
			Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusNotFound))
		})

		It("should cancel an upload", func() {
			u, err := cl.InitiateUpload(1024, nil, "", "")
			Expect(err).NotTo(HaveOccurred())

			err = cl.CancelUpload(u.Location())

			Expect(err).NotTo(HaveOccurred())
			_, err = cl.GetUpload(u.Location())
			Expect(err).To(MatchError(rufh.ErrUploadDoesNotExist))
			err = cl.CancelUpload(u.Location())
			Expect(err).To(MatchError(rufh.ErrUploadDoesNotExist))
			Expect(errResponse(err)).To(And(
				HaveHTTPStatus(http.StatusNotFound),
				HaveHTTPBody(ContainSubstring("ERR_UPLOAD_NOT_FOUND")),
			))
		})
	})

	Context("creation with data", func() {
		var srv *tusdtest.Server
		var cl *rufh.Client

		BeforeEach(func() {
			srv = startServer(nil, nil)
			cl = newClient(srv)
		})

		It("should initiate an upload with the beginning of its data and continue with Write and Finalize", func() {
			data := tusdtest.RandomData(1000)

			u, err := cl.InitiateUpload(int64(len(data)), data[:300], "text/plain", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(u.Offset).To(BeEquivalentTo(300))
			Expect(u.Completed()).To(BeFalse())

			_, err = u.Write(data[u.Offset:600])
			Expect(err).NotTo(HaveOccurred())
			_, err = u.Finalize(data[u.Offset:])

			Expect(err).NotTo(HaveOccurred())
			Expect(u.Completed()).To(BeTrue())
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})

		// Unspecified behavior: the protocol does not allow the server to complete the upload unless the client
		// requests it (Upload-Complete: ?1), but tusd implicitly completes the upload when it gets filled up.
		It("should report the upload filled up by InitiateUpload as complete after Sync", func() {
			data := tusdtest.RandomData(1000)

			u, err := cl.InitiateUpload(int64(len(data)), data, "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(u.Offset).To(BeEquivalentTo(len(data)))

			_, err = u.Sync()

			Expect(err).NotTo(HaveOccurred())
			Expect(u.Completed()).To(BeTrue())
			Expect(u.Offset).To(BeEquivalentTo(len(data)))
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})

		It("should submit an upload with all its data in one request", func() {
			data := tusdtest.RandomData(1000)

			u, err := cl.SubmitUpload(data, "text/plain", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(u).NotTo(BeNil())
			Expect(u.Completed()).To(BeTrue())
			Expect(u.Offset).To(BeEquivalentTo(len(data)))
			Expect(u.FinalizedLocation()).To(HavePrefix(srv.BaseURL.String()))
			Expect(srv.StoredData(u.Location())).To(Equal(data))

			got, err := cl.GetUpload(u.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Completed()).To(BeTrue())
			Expect(got.Offset).To(BeEquivalentTo(len(data)))
			Expect(got.Length()).To(BeEquivalentTo(len(data)))
		})

		It("should submit an empty upload", func() {
			u, err := cl.SubmitUpload(nil, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(u).NotTo(BeNil())
			Expect(u.Completed()).To(BeTrue())
			Expect(srv.StoredData(u.Location())).To(BeEmpty())

			got, err := cl.GetUpload(u.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Completed()).To(BeTrue())
			Expect(got.Length()).To(BeEquivalentTo(0))
		})
	})
})
