package e2e

import (
	"errors"
	"io"
	"net/http"

	"github.com/bdragon300/tusgo/v2"
	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// newClient returns a new client working with the server.
func newClient(srv *tusdtest.Server) *tusgo.Client {
	cl := tusgo.NewClient(srv.BaseURL)
	cl.Client = srv.Client()
	return cl
}

// newStream returns a new stream transferring the data to the upload in a single request per Write call.
func newStream(cl *tusgo.Client, u tusgo.Upload) *tusgo.Stream {
	GinkgoHelper()
	s, err := tusgo.NewStream(cl, u)
	Expect(err).NotTo(HaveOccurred())
	return s
}

// newChunkedWriter returns a new stream and a writer on top of it transferring the data in chunks of chunkSize bytes.
func newChunkedWriter(cl *tusgo.Client, u tusgo.Upload, chunkSize int) (*tusgo.Stream, *tusgo.ChunkedWriter) {
	GinkgoHelper()
	s := newStream(cl, u)
	return s, tusgo.NewChunkedWriter(s, chunkSize)
}

// readerOnly hides all methods of the underlying reader except Read, such as io.WriterTo, so that
// io.Copy(dst, readerOnly{r}) calls dst.ReadFrom.
type readerOnly struct {
	io.Reader
}

// errResponse returns the response kept by the tusgo.TusError found in err chain, or nil.
func errResponse(err error) *http.Response {
	var te tusgo.TusError
	if errors.As(err, &te) {
		return te.Response()
	}
	return nil
}
