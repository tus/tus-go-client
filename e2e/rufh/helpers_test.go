package rufh_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"net/textproto"

	"github.com/bdragon300/tusgo/v2/e2e/internal/tusdtest"
	"github.com/bdragon300/tusgo/v2/rufh"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/tus/tusd/v2/pkg/handler"
)

// interopVersion is the latest RUFH draft interop version supported by tusd. tusd handles a request with the RUFH
// protocol only if it carries this version in the Upload-Draft-Interop-Version header, otherwise it falls back to tus v1.
const interopVersion = "6"

// startServer starts a new tusd instance with the experimental RUFH protocol enabled, see tusdtest.StartServer.
func startServer(configure func(cfg *handler.Config), mw tusdtest.Middleware) *tusdtest.Server {
	GinkgoHelper()
	return tusdtest.StartServer(func(cfg *handler.Config) {
		cfg.EnableExperimentalProtocol = true
		if configure != nil {
			configure(cfg)
		}
	}, mw)
}

// newClient returns a new client working with the server over the RUFH protocol.
func newClient(srv *tusdtest.Server) *rufh.Client {
	GinkgoHelper()
	cl, err := rufh.NewClient(srv.BaseURL)
	Expect(err).NotTo(HaveOccurred())
	cl.Client = srv.Client()
	cl.ExtraHeaders.Set("Upload-Draft-Interop-Version", interopVersion)
	return cl
}

// errResponse returns the response kept by the rufh.Error found in err chain, or nil.
func errResponse(err error) *http.Response {
	var re rufh.Error
	if errors.As(err, &re) {
		return re.Response()
	}
	return nil
}

// httptraceContext returns a new context catching the interim responses with got1xx.
func httptraceContext(got1xx func(code int, header textproto.MIMEHeader) error) context.Context {
	return httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got1xxResponse: got1xx})
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T {
	return &v
}
