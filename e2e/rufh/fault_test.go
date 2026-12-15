package rufh_test

import (
	"net/http"

	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"
	"github.com/bdragon300/tusgo/v2/rufh"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Fault recovery", func() {
	const dataSize = 10 * 1000

	var data []byte

	BeforeEach(func() {
		data = tusdtest.RandomData(dataSize)
	})

	Context("server fails to handle a request", func() {
		It("should return retryable error from Write and transfer the data on retry", func() {
			srv := startServer(nil, tusdtest.InjectFault(http.MethodPatch, 2, tusdtest.ReplyStatus(http.StatusInternalServerError)))
			cl := newClient(srv)
			u, err := cl.InitiateUpload(dataSize, nil, "", "")
			Expect(err).NotTo(HaveOccurred())
			_, err = u.Write(data[:dataSize/2])
			Expect(err).NotTo(HaveOccurred())

			n, err := u.Write(data[dataSize/2:])
			Expect(err).To(MatchError(rufh.ErrUnexpectedResponse))
			Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusInternalServerError))
			Expect(rufh.IsErrorRetryable(err)).To(BeTrue())
			Expect(n).To(Equal(0))
			Expect(u.Offset).To(BeEquivalentTo(dataSize / 2))

			_, err = u.Finalize(data[u.Offset:])

			Expect(err).NotTo(HaveOccurred())
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})
	})

	Context("response is lost after the server has stored the data", func() {
		It("should adopt the server offset after Sync and continue the transfer", func() {
			srv := startServer(nil, tusdtest.InjectFault(http.MethodPatch, 2, tusdtest.DropResponse()))
			cl := newClient(srv)
			u, err := cl.InitiateUpload(dataSize, nil, "", "")
			Expect(err).NotTo(HaveOccurred())
			_, err = u.Write(data[:1000])
			Expect(err).NotTo(HaveOccurred())

			n, err := u.Write(data[1000:5000])
			Expect(err).To(HaveOccurred())
			Expect(rufh.IsErrorRetryable(err)).To(BeTrue())
			Expect(n).To(Equal(0))
			Expect(u.Offset).To(BeEquivalentTo(1000))

			// The server has already stored the data, so it must not be sent again
			offset, err := u.Sync()
			Expect(err).NotTo(HaveOccurred())
			Expect(offset).To(BeEquivalentTo(5000))
			_, err = u.Finalize(data[u.Offset:])

			Expect(err).NotTo(HaveOccurred())
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})

		It("should return the upload created by InitiateUpload with the location from the interim response", func() {
			srv := startServer(nil, tusdtest.InjectFault(http.MethodPost, 1, tusdtest.DropFinalResponse()))
			cl := newClient(srv)

			u, err := cl.InitiateUpload(dataSize, data[:1000], "", "")
			Expect(err).To(HaveOccurred())
			Expect(rufh.IsErrorRetryable(err)).To(BeTrue())
			Expect(u).NotTo(BeNil())
			Expect(u.ResumableLocation()).To(HavePrefix(srv.BaseURL.String()))
			Expect(u.Offset).To(BeEquivalentTo(0))

			offset, err := u.Sync()
			Expect(err).NotTo(HaveOccurred())
			Expect(offset).To(BeEquivalentTo(1000))
			_, err = u.Finalize(data[u.Offset:])

			Expect(err).NotTo(HaveOccurred())
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})

		It("should return the upload created by SubmitUpload with the location from the interim response", func() {
			srv := startServer(nil, tusdtest.InjectFault(http.MethodPost, 1, tusdtest.DropFinalResponse()))
			cl := newClient(srv)

			u, err := cl.SubmitUpload(data, "", "")
			Expect(err).To(HaveOccurred())
			Expect(rufh.IsErrorRetryable(err)).To(BeTrue())
			Expect(u).NotTo(BeNil())
			Expect(u.Completed()).To(BeFalse())

			// The server has received all data and finalized the upload, so there is nothing to resend
			offset, err := u.Sync()
			Expect(err).NotTo(HaveOccurred())
			Expect(offset).To(BeEquivalentTo(dataSize))
			Expect(u.Completed()).To(BeTrue())
			Expect(srv.StoredData(u.Location())).To(Equal(data))
		})
	})
})
