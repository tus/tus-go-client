// Package tusdtest contains the helpers shared by the end-to-end test suites: an embedded tusd server, the
// middlewares wrapping it and the faults they can inject between the client and the server.
//
// The helpers use Ginkgo and Gomega, so they must be called from within the specs.
package tusdtest

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/tus/tusd/v2/pkg/filelocker"
	"github.com/tus/tusd/v2/pkg/filestore"
	"github.com/tus/tusd/v2/pkg/handler"
	"golang.org/x/exp/slog"
)

// BasePath is the path the uploads are created at.
const BasePath = "/files/"

// Server is a tusd instance serving the uploads from a temporary directory.
type Server struct {
	*httptest.Server
	// Dir is the directory where tusd stores the uploads.
	Dir string
	// BaseURL is the URL the uploads are created at.
	BaseURL *url.URL
}

// Middleware wraps the tusd handler, e.g. to inject a fault.
type Middleware func(next http.Handler) http.Handler

// StartServer starts a new tusd instance, which is shut down after the current spec. The configure function, if not
// nil, may adjust the tusd config, and the mw, if not nil, wraps the tusd handler.
func StartServer(configure func(cfg *handler.Config), mw Middleware) *Server {
	GinkgoHelper()

	dir := GinkgoT().TempDir()
	composer := handler.NewStoreComposer()
	filestore.New(dir).UseIn(composer)
	filelocker.New(dir).UseIn(composer)

	cfg := handler.Config{
		BasePath:      BasePath,
		StoreComposer: composer,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if configure != nil {
		configure(&cfg)
	}
	h, err := handler.NewHandler(cfg)
	Expect(err).NotTo(HaveOccurred())

	tusHandler := http.StripPrefix(BasePath, h)
	if mw != nil {
		tusHandler = mw(tusHandler)
	}
	mux := http.NewServeMux()
	mux.Handle(BasePath, tusHandler)
	srv := httptest.NewServer(mux)
	DeferCleanup(srv.Close)

	baseURL, err := url.Parse(srv.URL + BasePath)
	Expect(err).NotTo(HaveOccurred())
	return &Server{Server: srv, Dir: dir, BaseURL: baseURL}
}

// StoredData returns the data the server has stored for the upload at the given location.
func (s *Server) StoredData(location string) []byte {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join(s.Dir, path.Base(location)))
	Expect(err).NotTo(HaveOccurred())
	return data
}

// RandomData returns n random bytes.
func RandomData(n int) []byte {
	GinkgoHelper()
	data := make([]byte, n)
	_, err := rand.Read(data)
	Expect(err).NotTo(HaveOccurred())
	return data
}

// RequestCounter is a middleware that counts the requests with the given method and records their body sizes.
type RequestCounter struct {
	method string
	count  atomic.Int64

	mu    sync.Mutex
	sizes []int64
}

// NewRequestCounter returns a counter of the requests with the given method.
func NewRequestCounter(method string) *RequestCounter {
	return &RequestCounter{method: method}
}

// Count returns the number of requests counted so far.
func (rc *RequestCounter) Count() int64 {
	return rc.count.Load()
}

// Sizes returns the Content-Length of every request counted so far, in the order they were received. The size is the
// one declared by the client, regardless of how much of the body tusd has actually read.
func (rc *RequestCounter) Sizes() []int64 {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return slices.Clone(rc.sizes)
}

// Middleware counts the request and passes it to next.
func (rc *RequestCounter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == rc.method {
			rc.count.Add(1)
			rc.mu.Lock()
			rc.sizes = append(rc.sizes, r.ContentLength)
			rc.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

// Chain combines the middlewares, the first one is the outermost.
func Chain(mws ...Middleware) Middleware {
	return func(next http.Handler) http.Handler {
		for i := len(mws) - 1; i >= 0; i-- {
			next = mws[i](next)
		}
		return next
	}
}

// Fault replaces the handling of a request, it may call next to pass the request to tusd.
type Fault func(next http.Handler, w http.ResponseWriter, r *http.Request)

// InjectFault returns a middleware that applies f to the n-th (counting from 1) request with the given method. All other
// requests are passed to tusd unchanged.
func InjectFault(method string, n int64, f Fault) Middleware {
	var counter atomic.Int64
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == method && counter.Add(1) == n {
				f(next, w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AcceptOnly makes tusd see only the first n bytes of the request body, so that it accepts less data than the client
// has sent and reports the correspondingly smaller offset.
func AcceptOnly(n int64) Fault {
	return func(next http.Handler, w http.ResponseWriter, r *http.Request) {
		r.Body = io.NopCloser(io.LimitReader(r.Body, n))
		next.ServeHTTP(w, r)
	}
}

// ReplyStatus replies with the given status code without passing the request to tusd.
func ReplyStatus(code int) Fault {
	return func(_ http.Handler, w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Tus-Resumable", "1.0.0")
		w.WriteHeader(code)
	}
}

// DropResponse passes the request to tusd, so that the data is stored, but closes the connection instead of sending the
// response. The client gets a network error and does not learn the new offset.
func DropResponse() Fault {
	return func(next http.Handler, w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(httptest.NewRecorder(), r)
		closeConnection(w)
	}
}

// DropFinalResponse is like DropResponse, but lets the interim (1xx) responses through, so that the client receives
// them before the connection is closed.
func DropFinalResponse() Fault {
	return func(next http.Handler, w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&interimOnlyWriter{ResponseWriter: w}, r)
		closeConnection(w)
	}
}

func closeConnection(w http.ResponseWriter) {
	// The handler runs in a server goroutine, where a failed assertion cannot stop the spec, so just panic,
	// which makes the server close the connection as well
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	_ = conn.Close()
}

// interimOnlyWriter passes the interim (1xx) responses to the underlying writer and discards the final response.
type interimOnlyWriter struct {
	http.ResponseWriter
}

func (w *interimOnlyWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *interimOnlyWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

// Unwrap gives tusd access to the underlying connection, e.g. to set the deadlines with http.ResponseController.
func (w *interimOnlyWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
