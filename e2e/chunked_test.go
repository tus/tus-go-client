package e2e

import (
	"bytes"
	"io"
	"net/http"

	"github.com/bdragon300/tusgo/v2"
	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ChunkedWriter", func() {
	const (
		dataSize  = 100 * 1024
		chunkSize = 16 * 1024
		// 6 full chunks and the rest
		chunks = (dataSize + chunkSize - 1) / chunkSize
	)

	var srv *tusdtest.Server
	var patches *tusdtest.RequestCounter
	var cl *tusgo.Client
	var data []byte
	var u tusgo.Upload

	BeforeEach(func() {
		var err error

		patches = tusdtest.NewRequestCounter(http.MethodPatch)
		srv = tusdtest.StartServer(nil, patches.Middleware)
		cl = newClient(srv)
		data = tusdtest.RandomData(dataSize)
		u, err = cl.CreateUpload(dataSize, false, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should transfer the data in chunks with io.Copy through ReadFrom", func() {
		s, w := newChunkedWriter(cl, u, chunkSize)

		n, err := io.Copy(w, readerOnly{bytes.NewReader(data)})

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(dataSize))
		Expect(s.Tell()).To(BeEquivalentTo(dataSize))
		Expect(w.Buffer()).To(BeEmpty())
		Expect(patches.Count()).To(BeEquivalentTo(chunks))
		Expect(srv.StoredData(u.Location)).To(Equal(data))

		got, err := cl.GetUpload(u.Location)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.RemoteOffset).To(BeEquivalentTo(dataSize))
	})

	It("should transfer the data in chunks with io.Copy through Write", func() {
		s, w := newChunkedWriter(cl, u, chunkSize)

		// bytes.Reader implements io.WriterTo, so io.Copy calls Write instead of ReadFrom
		n, err := io.Copy(w, bytes.NewReader(data))

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(dataSize))
		Expect(s.Tell()).To(BeEquivalentTo(dataSize))
		Expect(patches.Count()).To(BeEquivalentTo(chunks))
		Expect(srv.StoredData(u.Location)).To(Equal(data))
	})

	It("should not limit reading by the upload size, and keep the chunk rejected by the server in the buffer", func() {
		const fullChunksSize = (chunks - 1) * chunkSize
		s, w := newChunkedWriter(cl, u, chunkSize)
		src := append(data, tusdtest.RandomData(1000)...)
		rd := bytes.NewReader(src)

		// The last chunk overflows the upload, so the server rejects it entirely
		n, err := w.ReadFrom(rd)

		Expect(err).To(MatchError(tusgo.ErrTooLarge))
		Expect(n).To(BeEquivalentTo(len(src)))
		Expect(rd.Len()).To(Equal(0))
		Expect(s.Tell()).To(BeEquivalentTo(fullChunksSize))
		Expect(w.Buffer()).To(Equal(src[fullChunksSize:]))
		Expect(patches.Count()).To(BeEquivalentTo(chunks))
		Expect(srv.StoredData(u.Location)).To(Equal(data[:fullChunksSize]))
	})

	It("should transfer the chunks the server accepts and return ErrTooLarge when writing more than the upload size", func() {
		const fullChunksSize = (chunks - 1) * chunkSize
		s, w := newChunkedWriter(cl, u, chunkSize)

		// The last chunk overflows the upload, so the server rejects it entirely
		n, err := w.Write(append(data, 1, 2, 3))

		Expect(err).To(MatchError(tusgo.ErrTooLarge))
		Expect(n).To(Equal(fullChunksSize))
		Expect(s.Tell()).To(BeEquivalentTo(fullChunksSize))
		Expect(patches.Count()).To(BeEquivalentTo(chunks))
		Expect(srv.StoredData(u.Location)).To(Equal(data[:fullChunksSize]))
	})

	It("should transfer the data to an upload with deferred length declared before the transfer", func() {
		deferred, err := cl.CreateUpload(tusgo.SizeUnknown, false, nil)
		Expect(err).NotTo(HaveOccurred())
		s, w := newChunkedWriter(cl, deferred, chunkSize)
		Expect(s.DeclareSize(dataSize)).To(Succeed())

		n, err := w.ReadFrom(readerOnly{bytes.NewReader(data)})

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(dataSize))
		Expect(srv.StoredData(deferred.Location)).To(Equal(data))
	})

	It("should transfer the data to an upload with deferred length declared after the transfer", func() {
		deferred, err := cl.CreateUpload(tusgo.SizeUnknown, false, nil)
		Expect(err).NotTo(HaveOccurred())
		s, w := newChunkedWriter(cl, deferred, chunkSize)

		n, err := w.ReadFrom(readerOnly{bytes.NewReader(data)})
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(dataSize))
		Expect(s.Size()).To(BeEquivalentTo(tusgo.SizeUnknown))

		Expect(s.DeclareSize(dataSize)).To(Succeed())

		got, err := cl.GetUpload(deferred.Location)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.RemoteSize).To(BeEquivalentTo(dataSize))
		Expect(got.RemoteOffset).To(BeEquivalentTo(dataSize))
		Expect(srv.StoredData(deferred.Location)).To(Equal(data))
	})

	It("should detect the offsets out of sync and recover after Sync and Reset", func() {
		_, err := newStream(cl, u).Write(data[:1000])
		Expect(err).NotTo(HaveOccurred())
		s, w := newChunkedWriter(cl, u, chunkSize)
		rd := bytes.NewReader(data)

		n, err := w.ReadFrom(rd)
		Expect(err).To(MatchError(tusgo.ErrOffsetsNotSynced))
		Expect(errResponse(err)).To(HaveHTTPStatus(http.StatusConflict))
		Expect(n).To(BeEquivalentTo(chunkSize))
		Expect(w.Buffer()).To(Equal(data[:chunkSize]))

		// The buffered data was meant for the old offset, drop it and continue from the server offset
		delta, err := s.Sync()
		Expect(err).NotTo(HaveOccurred())
		Expect(delta).To(BeEquivalentTo(1000))
		w.Reset()
		_, err = rd.Seek(s.Tell(), io.SeekStart)
		Expect(err).NotTo(HaveOccurred())

		n, err = w.ReadFrom(rd)

		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(dataSize - 1000))
		Expect(srv.StoredData(u.Location)).To(Equal(data))
	})

	Context("MinWriteSize", func() {
		const (
			fullChunksSize = (chunks - 1) * chunkSize
			// 4096 bytes
			lastChunkSize = dataSize - fullChunksSize
		)

		// fullChunks returns the sizes of n full chunks followed by the given sizes.
		fullChunks := func(n int, rest ...int64) []int64 {
			res := make([]int64, n, n+len(rest))
			for i := range res {
				res[i] = chunkSize
			}
			return append(res, rest...)
		}

		DescribeTable("should transfer all data if the last chunk is not shorter than MinWriteSize",
			func(minWriteSize int) {
				s, w := newChunkedWriter(cl, u, chunkSize)
				w.MinWriteSize = minWriteSize

				n, err := w.ReadFrom(readerOnly{bytes.NewReader(data)})

				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(BeEquivalentTo(dataSize))
				Expect(s.Tell()).To(BeEquivalentTo(dataSize))
				Expect(w.Buffer()).To(BeEmpty())
				Expect(patches.Sizes()).To(Equal(fullChunks(chunks-1, lastChunkSize)))
				Expect(srv.StoredData(u.Location)).To(Equal(data))
			},
			Entry("last chunk longer than MinWriteSize", lastChunkSize-1),
			Entry("last chunk equal to MinWriteSize", lastChunkSize),
		)

		It("should keep the last chunk shorter than MinWriteSize in the buffer and complete the upload with Flush", func() {
			s, w := newChunkedWriter(cl, u, chunkSize)
			w.MinWriteSize = lastChunkSize + 1
			rd := readerOnly{bytes.NewReader(data)}

			n, err := w.ReadFrom(rd)

			Expect(err).To(MatchError(tusgo.ErrInsufficientRead))
			Expect(n).To(BeEquivalentTo(dataSize))
			Expect(s.Tell()).To(BeEquivalentTo(fullChunksSize))
			Expect(w.Buffer()).To(Equal(data[fullChunksSize:]))
			Expect(patches.Sizes()).To(Equal(fullChunks(chunks - 1)))
			Expect(srv.StoredData(u.Location)).To(Equal(data[:fullChunksSize]))

			// The reader is exhausted, so the next call does not send anything and keeps the buffer
			n, err = w.ReadFrom(rd)
			Expect(err).To(MatchError(tusgo.ErrInsufficientRead))
			Expect(n).To(BeEquivalentTo(0))
			Expect(w.Buffer()).To(Equal(data[fullChunksSize:]))
			Expect(patches.Count()).To(BeEquivalentTo(chunks - 1))

			// Flush ignores MinWriteSize
			Expect(w.Flush()).To(Equal(lastChunkSize))

			Expect(s.Tell()).To(BeEquivalentTo(dataSize))
			Expect(w.Buffer()).To(BeEmpty())
			Expect(patches.Sizes()).To(Equal(fullChunks(chunks-1, lastChunkSize)))
			Expect(srv.StoredData(u.Location)).To(Equal(data))

			got, err := cl.GetUpload(u.Location)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.RemoteOffset).To(BeEquivalentTo(dataSize))
		})

		It("should not send anything if the whole data is shorter than MinWriteSize", func() {
			small, err := cl.CreateUpload(1000, false, nil)
			Expect(err).NotTo(HaveOccurred())
			s, w := newChunkedWriter(cl, small, chunkSize)
			w.MinWriteSize = 1001

			n, err := w.ReadFrom(readerOnly{bytes.NewReader(data[:1000])})

			Expect(err).To(MatchError(tusgo.ErrInsufficientRead))
			Expect(n).To(BeEquivalentTo(1000))
			Expect(s.Tell()).To(BeEquivalentTo(0))
			Expect(w.Buffer()).To(Equal(data[:1000]))
			Expect(patches.Count()).To(BeEquivalentTo(0))
			Expect(srv.StoredData(small.Location)).To(BeEmpty())
		})

		It("should not affect Write", func() {
			s, w := newChunkedWriter(cl, u, chunkSize)
			w.MinWriteSize = chunkSize

			n, err := w.Write(data)

			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(dataSize))
			Expect(s.Tell()).To(BeEquivalentTo(dataSize))
			Expect(patches.Sizes()).To(Equal(fullChunks(chunks-1, lastChunkSize)))
			Expect(srv.StoredData(u.Location)).To(Equal(data))
		})

		It("should fill the data left after partial accept up to MinWriteSize from the reader before resending", func() {
			const (
				minWriteSize = chunkSize / 2
				// The server accepts the second chunk except its last 1000 bytes, which is shorter than MinWriteSize
				accepted = 2*chunkSize - 1000
				// The rest of the data after the filled-up request
				rest = dataSize - accepted - minWriteSize
			)
			patches := tusdtest.NewRequestCounter(http.MethodPatch)
			srv := tusdtest.StartServer(nil, tusdtest.Chain(
				patches.Middleware,
				tusdtest.InjectFault(http.MethodPatch, 2, tusdtest.AcceptOnly(chunkSize-1000)),
			))
			cl := newClient(srv)
			u, err := cl.CreateUpload(dataSize, false, nil)
			Expect(err).NotTo(HaveOccurred())
			s, w := newChunkedWriter(cl, u, chunkSize)
			w.MinWriteSize = minWriteSize
			rd := readerOnly{bytes.NewReader(data)}

			n, err := w.ReadFrom(rd)
			Expect(err).To(MatchError(tusgo.ErrIncompleteWrite))
			Expect(n).To(BeEquivalentTo(2 * chunkSize))
			Expect(s.Tell()).To(BeEquivalentTo(accepted))
			Expect(w.Buffer()).To(Equal(data[accepted : 2*chunkSize]))

			n, err = w.ReadFrom(rd)

			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeEquivalentTo(dataSize - 2*chunkSize))
			Expect(s.Tell()).To(BeEquivalentTo(dataSize))
			Expect(w.Buffer()).To(BeEmpty())
			// 1000 bytes left + 7192 bytes read are sent in one request, then the reading goes on in full chunks
			Expect(patches.Sizes()).To(Equal(append(
				fullChunks(2, minWriteSize),
				fullChunks(rest/chunkSize, rest%chunkSize)...,
			)))
			Expect(srv.StoredData(u.Location)).To(Equal(data))
		})

		It("should return ErrInsufficientRead if the reader ends while filling the data left after partial accept", func() {
			const (
				size         = chunkSize + 3000
				minWriteSize = chunkSize / 2
				// The server accepts the first chunk except its last 1000 bytes
				accepted = chunkSize - 1000
			)
			patches := tusdtest.NewRequestCounter(http.MethodPatch)
			srv := tusdtest.StartServer(nil, tusdtest.Chain(
				patches.Middleware,
				tusdtest.InjectFault(http.MethodPatch, 1, tusdtest.AcceptOnly(accepted)),
			))
			cl := newClient(srv)
			u, err := cl.CreateUpload(size, false, nil)
			Expect(err).NotTo(HaveOccurred())
			s, w := newChunkedWriter(cl, u, chunkSize)
			w.MinWriteSize = minWriteSize
			src := data[:size]
			rd := readerOnly{bytes.NewReader(src)}

			_, err = w.ReadFrom(rd)
			Expect(err).To(MatchError(tusgo.ErrIncompleteWrite))
			Expect(s.Tell()).To(BeEquivalentTo(accepted))

			// 1000 bytes left + 3000 bytes read is still shorter than MinWriteSize
			n, err := w.ReadFrom(rd)

			Expect(err).To(MatchError(tusgo.ErrInsufficientRead))
			Expect(n).To(BeEquivalentTo(3000))
			Expect(s.Tell()).To(BeEquivalentTo(accepted))
			Expect(w.Buffer()).To(Equal(src[accepted:]))
			Expect(patches.Sizes()).To(Equal([]int64{chunkSize}))

			Expect(w.Flush()).To(Equal(4000))

			Expect(s.Tell()).To(BeEquivalentTo(size))
			Expect(w.Buffer()).To(BeEmpty())
			Expect(patches.Sizes()).To(Equal([]int64{chunkSize, 4000}))
			Expect(srv.StoredData(u.Location)).To(Equal(src))
		})
	})
})
