package rufh_test

import (
	"net/http"

	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"
	"github.com/bdragon300/tusgo/v2/rufh"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Upload", func() {
	const dataSize = 100 * 1024

	var srv *tusdtest.Server
	var patches *tusdtest.RequestCounter
	var cl *rufh.Client
	var data []byte
	var u *rufh.Upload

	BeforeEach(func() {
		var err error

		patches = tusdtest.NewRequestCounter(http.MethodPatch)
		srv = startServer(nil, patches.Middleware)
		cl = newClient(srv)
		data = tusdtest.RandomData(dataSize)
		u, err = cl.InitiateUpload(dataSize, nil, "", "")
		Expect(err).NotTo(HaveOccurred())
	})

	It("should transfer the data in a single request and finalize the upload", func() {
		n, err := u.Write(data)

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(dataSize))
		Expect(u.Offset).To(BeEquivalentTo(dataSize))
		Expect(patches.Count()).To(BeEquivalentTo(1))
		Expect(srv.StoredData(u.Location())).To(Equal(data))

		n, err = u.Finalize(nil)

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(0))
		Expect(u.Completed()).To(BeTrue())
		got, err := cl.GetUpload(u.Location())
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Offset).To(BeEquivalentTo(dataSize))
		Expect(got.Completed()).To(BeTrue())
	})

	It("should transfer the data with several Write calls, one request per call", func() {
		var progress []int64
		u.OnProgress = func(offset int64) { progress = append(progress, offset) }

		parts := [][]byte{data[:1], data[1 : dataSize/3], data[dataSize/3:]}
		for _, part := range parts {
			n, err := u.Write(part)
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(len(part)))
		}

		Expect(u.Offset).To(BeEquivalentTo(dataSize))
		Expect(patches.Count()).To(BeEquivalentTo(len(parts)))
		Expect(progress).To(Equal([]int64{1, dataSize / 3, dataSize}))
		Expect(srv.StoredData(u.Location())).To(Equal(data))
	})

	It("should transfer the data and finalize the upload in a single Finalize call", func() {
		n, err := u.Finalize(data)

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(dataSize))
		Expect(u.Offset).To(BeEquivalentTo(dataSize))
		Expect(u.Completed()).To(BeTrue())
		Expect(patches.Count()).To(BeEquivalentTo(1))
		Expect(srv.StoredData(u.Location())).To(Equal(data))
	})

	It("should refuse to transfer the data after the upload is finalized", func() {
		_, err := u.Finalize(data)
		Expect(err).NotTo(HaveOccurred())

		_, err = u.Write(nil)

		Expect(err).To(MatchError(ContainSubstring("already complete")))
		Expect(patches.Count()).To(BeEquivalentTo(1))
	})

	It("should return limits error when writing more than the upload length", func() {
		// Bare upload knows neither the length nor the limits, so the data reaches the server
		bare, err := rufh.NewUpload(u.Location(), *cl)
		Expect(err).NotTo(HaveOccurred())

		n, err := bare.Write(append(data, 1, 2, 3))

		Expect(err).To(MatchError(rufh.ErrLimitsViolation))
		Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusRequestEntityTooLarge))
		Expect(n).To(Equal(0))
		Expect(bare.Offset).To(BeEquivalentTo(0))

		got, err := cl.GetUpload(u.Location())
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Offset).To(BeEquivalentTo(0))
	})

	It("should synchronize a bare upload with the server", func() {
		_, err := u.Write(data[:1000])
		Expect(err).NotTo(HaveOccurred())
		bare, err := rufh.NewUpload(u.Location(), *cl)
		Expect(err).NotTo(HaveOccurred())
		Expect(bare.Bare()).To(BeTrue())

		offset, err := bare.Sync()

		Expect(err).NotTo(HaveOccurred())
		Expect(offset).To(BeEquivalentTo(1000))
		Expect(bare.Bare()).To(BeFalse())
		Expect(bare.Offset).To(BeEquivalentTo(1000))
		Expect(bare.Length()).To(BeEquivalentTo(dataSize))
		Expect(bare.Limits()).To(Equal(&rufh.Limits{MaxSize: ptr(int64(dataSize))}))
		Expect(bare.Completed()).To(BeFalse())

		_, err = bare.Finalize(data[bare.Offset:])

		Expect(err).NotTo(HaveOccurred())
		Expect(srv.StoredData(u.Location())).To(Equal(data))
	})

	Context("unknown length", func() {
		var deferred *rufh.Upload

		BeforeEach(func() {
			var err error
			deferred, err = cl.InitiateUpload(-1, nil, "", "")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should derive the length from the data on finalization", func() {
			_, err := deferred.Write(data[:dataSize/2])
			Expect(err).NotTo(HaveOccurred())

			_, err = deferred.Finalize(data[dataSize/2:])

			Expect(err).NotTo(HaveOccurred())
			Expect(srv.StoredData(deferred.Location())).To(Equal(data))
			got, err := cl.GetUpload(deferred.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Length()).To(BeEquivalentTo(dataSize))
			Expect(got.Offset).To(BeEquivalentTo(dataSize))
			Expect(got.Completed()).To(BeTrue())
		})

		It("should send the length set before the transfer along with the data", func() {
			Expect(deferred.SetLength(dataSize)).To(Succeed())

			_, err := deferred.Write(data[:dataSize/2])
			Expect(err).NotTo(HaveOccurred())

			got, err := cl.GetUpload(deferred.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Length()).To(BeEquivalentTo(dataSize))
			Expect(got.Offset).To(BeEquivalentTo(dataSize / 2))
			// Length is sent only once
			Expect(deferred.SetLength(dataSize)).NotTo(Succeed())

			_, err = deferred.Finalize(data[dataSize/2:])

			Expect(err).NotTo(HaveOccurred())
			Expect(srv.StoredData(deferred.Location())).To(Equal(data))
		})

		It("should send the length set in the middle of the transfer by an empty Write", func() {
			_, err := deferred.Write(data[:dataSize/2])
			Expect(err).NotTo(HaveOccurred())
			Expect(deferred.SetLength(dataSize)).To(Succeed())

			n, err := deferred.Write(nil)

			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(0))
			got, err := cl.GetUpload(deferred.Location())
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Length()).To(BeEquivalentTo(dataSize))
			Expect(got.Offset).To(BeEquivalentTo(dataSize / 2))
		})
	})

	It("should detect the offsets out of sync and recover after Sync", func() {
		u1, err := cl.GetUpload(u.Location())
		Expect(err).NotTo(HaveOccurred())
		u2, err := cl.GetUpload(u.Location())
		Expect(err).NotTo(HaveOccurred())
		_, err = u1.Write(data[:1000])
		Expect(err).NotTo(HaveOccurred())

		_, err = u2.Write(data[:1000])
		Expect(err).To(MatchError(rufh.ErrOffsetsNotSynced))
		Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusConflict))
		Expect(rufh.IsErrorRetryable(err)).To(BeTrue())
		Expect(u2.Offset).To(BeEquivalentTo(0))

		offset, err := u2.Sync()
		Expect(err).NotTo(HaveOccurred())
		Expect(offset).To(BeEquivalentTo(1000))
		_, err = u2.Finalize(data[u2.Offset:])

		Expect(err).NotTo(HaveOccurred())
		Expect(srv.StoredData(u.Location())).To(Equal(data))
	})

	It("should return error when writing to a cancelled upload", func() {
		err := cl.CancelUpload(u.Location())
		Expect(err).NotTo(HaveOccurred())

		_, err = u.Write(data)

		Expect(err).To(MatchError(rufh.ErrUploadDoesNotExist))
		Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusNotFound))
		_, err = u.Sync()
		Expect(err).To(MatchError(rufh.ErrUploadDoesNotExist))
	})
})
