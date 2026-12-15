package rufh

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vitorsalgado/mocha/v3"
	"github.com/vitorsalgado/mocha/v3/expect"
	"github.com/vitorsalgado/mocha/v3/reply"
)

const (
	tBadLimit   = "max-size=abc"
	tErrBody    = "server says"
	tUploadPath = "/uploads"
)

var tData = []byte("hello world")

type limitSample struct {
	header string
	limits Limits
}

var (
	tLimitSamples = []limitSample{
		{"max-size=1000", Limits{MaxSize: new(int64(1000))}},
		{"min-size=1, max-append-size=500", Limits{MinSize: 1, MaxAppendSize: new(int64(500))}},
		{
			"max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600",
			Limits{MaxSize: new(int64(1000)), MinSize: 10, MaxAppendSize: new(int64(500)), MinAppendSize: 5, MaxAge: time.Hour},
		},
	}
	tLimitOther = limitSample{"max-size=2000, max-age=60", Limits{MaxSize: new(int64(2000)), MaxAge: time.Minute}}
)

// interimResponse is a 1xx response the test server sends before the final response
type interimResponse struct {
	code   int
	header http.Header
}

// i104 returns the 104 interim response with headers given as key-value pairs
func i104(kv ...string) interimResponse {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return interimResponse{code: uploadResumptionSupportedStatusCode, header: h}
}

// serverScript is a mock server middleware that records the request bodies, sends the interim responses
// and optionally drops the connection instead of passing the request to the mock handler.
type serverScript struct {
	mu      sync.Mutex
	interim []interimResponse
	drop    bool
	bodies  [][]byte
}

// set sets the interim responses to send, and whether to drop the connection after them without the final response
func (s *serverScript) set(drop bool, interim ...interimResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interim = interim
	s.drop = drop
}

func (s *serverScript) receivedBodies() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies
}

func (s *serverScript) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the whole body before replying, so the client finishes sending it before receiving the responses
		body, err := io.ReadAll(r.Body)
		Ω(err).ShouldNot(HaveOccurred())
		r.Body = io.NopCloser(bytes.NewReader(body))

		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		interim, drop := s.interim, s.drop
		s.mu.Unlock()

		for _, ir := range interim {
			for k, vs := range ir.header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(ir.code)
			// Go keeps the header map after sending an interim response, clear it for the next responses
			for k := range ir.header {
				w.Header().Del(k)
			}
		}

		if drop {
			conn, _, err := http.NewResponseController(w).Hijack()
			Ω(err).ShouldNot(HaveOccurred())
			Ω(conn.Close()).Should(Succeed())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tRequest returns the mock of the request with given method and path, that asserts the absence of emptyHeaders
func tRequest(method, path string, emptyHeaders ...string) *mocha.MockBuilder {
	b := mocha.Request().URL(expect.URLPath(path)).Method(method)
	for _, h := range emptyHeaders {
		b = b.Header(h, expect.ToBeEmpty())
	}
	return b
}

// tReply returns the reply with given status, body tErrBody and headers given as key-value pairs
func tReply(status int, kv ...string) *reply.StdReply {
	r := reply.Status(status).Body([]byte(tErrBody))
	for i := 0; i < len(kv); i += 2 {
		r = r.Header(kv[i], kv[i+1])
	}
	return r
}

// tErrResponse returns the response kept by the Error found in err chain, or nil
func tErrResponse(err error) *http.Response {
	var re Error
	if errors.As(err, &re) {
		return re.Response()
	}
	return nil
}

// tDoFunc is the HTTPClient calling the function
type tDoFunc func(*http.Request) (*http.Response, error)

func (f tDoFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// tRoundTripFunc is the http.RoundTripper calling the function
type tRoundTripFunc func(*http.Request) (*http.Response, error)

func (f tRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

var _ = Describe("Client", func() {
	var testClient *Client
	var testURL *url.URL
	var srvMock *mocha.Mocha
	var script *serverScript

	BeforeEach(func() {
		script = &serverScript{}
		srvMock = mocha.New(GinkgoT(), mocha.Configure().Middlewares(script.middleware).Build())
		srvMock.Start()
		var err error
		testURL, err = url.Parse(srvMock.URL() + tUploadPath)
		Ω(err).ShouldNot(HaveOccurred())
		testClient, err = NewClient(testURL)
		Ω(err).ShouldNot(HaveOccurred())
	})
	AfterEach(func() {
		Ω(srvMock.Close()).Should(Succeed()) // waits for the in-flight handlers
		srvMock.AssertCalled(GinkgoT())
	})

	// expectNoRequest makes the client fail the spec if any request is sent
	expectNoRequest := func() {
		testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
			Fail("unexpected request")
			return nil, nil
		}
	}

	Context("NewClient", func() {
		It("should correct set initial values", func() {
			cl, err := NewClient(testURL)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(cl.endpoint).Should(BeIdenticalTo(testURL))
			Ω(cl.ExtraHeaders).ShouldNot(BeNil())
			Ω(cl.ExtraHeaders).Should(BeEmpty())
			Ω(cl.DoRequest).Should(BeNil())
			Ω(cl.Client).Should(BeNil())
			Ω(cl.CreateUploadMethod).Should(BeEmpty())
			Ω(cl.GetUploadMethod).Should(BeEmpty())
		})
		It("should panic if endpoint is nil", func() {
			Ω(func() { _, _ = NewClient(nil) }).Should(PanicWith("endpoint is nil"))
		})
	})

	Context("SubmitUpload", func() {
		Context("happy path", func() {
			Context("request", func() {
				DescribeTable("should send the data with upload length and Upload-Complete=?1",
					func(data []byte, contentType, contentEncoding string) {
						m := tRequest(http.MethodPost, tUploadPath).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Upload-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						for k, v := range map[string]string{"Content-Type": contentType, "Content-Encoding": contentEncoding} {
							if v == "" {
								m = m.Header(k, expect.ToBeEmpty())
							} else {
								m = m.Header(k, expect.ToEqual(v))
							}
						}
						srvMock.AddMocks(m.Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))

						u, err := testClient.SubmitUpload(data, contentType, contentEncoding)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(BeEmpty())
						Ω(u.FinalizedLocation()).Should(Equal("/uploads/1"))
						Ω(u.Offset).Should(BeEquivalentTo(len(data)))
						Ω(u.length).Should(BeEquivalentTo(len(data)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(BeNil())
						Ω(u.lengthSent).Should(BeTrue())
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
					},
					Entry(`len(data)=0, content type "", content encoding ""`, nil, "", ""),
					Entry(`len(data)=0, content type "", content encoding "gzip"`, nil, "", "gzip"),
					Entry(`len(data)=0, content type "text/plain", content encoding ""`, nil, "text/plain", ""),
					Entry(`len(data)=0, content type "text/plain", content encoding "gzip"`, nil, "text/plain", "gzip"),
					Entry(`len(data)=11, content type "", content encoding ""`, tData, "", ""),
					Entry(`len(data)=11, content type "", content encoding "gzip"`, tData, "", "gzip"),
					Entry(`len(data)=11, content type "text/plain", content encoding ""`, tData, "text/plain", ""),
					Entry(`len(data)=11, content type "text/plain", content encoding "gzip"`, tData, "text/plain", "gzip"),
				)
				DescribeTable("should use CreateUploadMethod or POST if it is empty",
					func(createUploadMethod, expectMethod string) {
						srvMock.AddMocks(tRequest(expectMethod, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))
						testClient.CreateUploadMethod = createUploadMethod

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u).ShouldNot(BeNil())
					},
					Entry("empty", "", http.MethodPost),
					Entry("PUT", http.MethodPut, http.MethodPut),
				)
				DescribeTable("should append ExtraHeaders",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Header("X-Extra", expect.ToEqual("extra")).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))
						testClient.ExtraHeaders = http.Header{"X-Extra": {"extra"}}

						_, err := testClient.SubmitUpload(data, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(testClient.ExtraHeaders).Should(Equal(http.Header{"X-Extra": {"extra"}}))
					},
					Entry("empty data", nil),
					Entry("with data", tData),
				)
			})
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (finalized upload, nil) on 2xx with Location",
					func(loc string, lim *limitSample) {
						kv := []string{"Location", loc}
						var expectLimits *Limits
						if lim != nil {
							kv = append(kv, "Upload-Limit", lim.header)
							expectLimits = new(lim.limits)
						}
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(BeEmpty())
						Ω(u.FinalizedLocation()).Should(Equal(loc))
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry(`Location https://storage.example.com/uploads/1, no Upload-Limit`, "https://storage.example.com/uploads/1", nil),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000"`, "https://storage.example.com/uploads/1", &tLimitSamples[0]),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "min-size=1, max-append-size=500"`, "https://storage.example.com/uploads/1", &tLimitSamples[1]),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "https://storage.example.com/uploads/1", &tLimitSamples[2]),
					Entry(`Location /uploads/1, no Upload-Limit`, "/uploads/1", nil),
					Entry(`Location uploads/1, no Upload-Limit`, "uploads/1", nil),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000"`, "/uploads/1", &tLimitSamples[0]),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000"`, "uploads/1", &tLimitSamples[0]),
					Entry(`Location /uploads/1, Upload-Limit "min-size=1, max-append-size=500"`, "/uploads/1", &tLimitSamples[1]),
					Entry(`Location uploads/1, Upload-Limit "min-size=1, max-append-size=500"`, "uploads/1", &tLimitSamples[1]),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "/uploads/1", &tLimitSamples[2]),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "uploads/1", &tLimitSamples[2]),
				)
				DescribeTable("should return (nil, nil) on 2xx without Location",
					func(status int, kv ...string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(status, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u).Should(BeNil())
					},
					Entry("201 without headers", http.StatusCreated),
					Entry("200 without headers", http.StatusOK),
					Entry("201 with Upload-Limit", http.StatusCreated, "Upload-Limit", tLimitSamples[2].header),
				)
				DescribeTable("should ignore Upload-Complete in 2xx response with Location",
					func(uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Upload-Complete", uploadComplete, "Location", "/uploads/1")))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(BeEmpty())
						Ω(u.FinalizedLocation()).Should(Equal("/uploads/1"))
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(BeNil())
					},
					Entry("?1", "?1"),
					Entry("?0", "?0"),
				)
				DescribeTable("should ignore Upload-Complete in 2xx response without Location",
					func(uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Upload-Complete", uploadComplete)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u).Should(BeNil())
					},
					Entry("?1", "?1"),
					Entry("?0", "?0"),
				)
				It("should not be affected by other headers", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated,
						"Location", "https://storage.example.com/uploads/1",
						"Upload-Offset", "3",
						"Upload-Length", "999",
						"Content-Location", "/other",
						"Cache-Control", "no-store",
						"X-Foo", "bar",
					)))

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(BeEmpty())
					Ω(u.FinalizedLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(len(tData)))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(BeNil())
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (upload with resumable location from 104, nil) on 2xx without headers",
					func(loc string) {
						script.set(false, i104("Location", loc, "Upload-Limit", tLimitSamples[0].header))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal(loc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("absolute Location", "https://storage.example.com/uploads/1"),
					Entry("relative Location", "/uploads/1"),
					Entry("path-relative Location", "uploads/1"),
				)
				DescribeTable("should return (upload with resumable location from 104 and finalized location from 2xx, nil)",
					func(limitIn104, limitIn2xx bool) {
						h104 := []string{"Location", "/uploads/1"}
						h2xx := []string{"Location", "https://cdn.example.com/files/1"}
						var expectLimits *Limits
						if limitIn104 {
							h104 = append(h104, "Upload-Limit", tLimitSamples[0].header)
							expectLimits = new(tLimitSamples[0].limits)
						}
						if limitIn2xx {
							h2xx = append(h2xx, "Upload-Limit", tLimitOther.header)
							expectLimits = new(tLimitOther.limits)
						}
						script.set(false, i104(h104...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, h2xx...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("/uploads/1"))
						Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/1"))
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("Upload-Limit in 104", true, false),
					Entry("Upload-Limit in 2xx", false, true),
					Entry("Upload-Limit in both", true, true),
				)
				DescribeTable("should take the last values from several 104 responses",
					func(interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "https://cdn.example.com/files/1", "Upload-Limit", tLimitOther.header)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/2"))
						Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/1"))
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitOther.limits)))
					},
					Entry("all in one response",
						i104("Location", "https://storage.example.com/uploads/2", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3")),
					Entry("one per response",
						i104("Location", "https://storage.example.com/uploads/2"), i104("Upload-Limit", tLimitSamples[0].header), i104("Upload-Offset", "3")),
					Entry("one per response, reversed order",
						i104("Upload-Offset", "3"), i104("Upload-Limit", tLimitSamples[0].header), i104("Location", "https://storage.example.com/uploads/2")),
					Entry("two per response",
						i104("Location", "https://storage.example.com/uploads/2", "Upload-Limit", tLimitSamples[0].header), i104("Upload-Offset", "3")),
					Entry("two per response, other order",
						i104("Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3"), i104("Location", "https://storage.example.com/uploads/2")),
					Entry("values replaced by the next responses",
						i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3"),
						i104("Location", "/uploads/2", "Upload-Offset", "5"),
						i104("Upload-Limit", tLimitSamples[1].header, "Location", "https://storage.example.com/uploads/2", "Upload-Offset", "8")),
				)
				DescribeTable("should return (nil, nil) when no Location was received",
					func(interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u).Should(BeNil())
					},
					Entry("one 104 without headers", i104()),
					Entry("one 104 with Upload-Limit", i104("Upload-Limit", tLimitSamples[0].header)),
					Entry("one 104 with Upload-Offset", i104("Upload-Offset", "3")),
					Entry("several 104 with Upload-Limit and Upload-Offset",
						i104("Upload-Limit", tLimitSamples[0].header), i104("Upload-Offset", "3"), i104("Upload-Offset", "5")),
				)
				It("should ignore other 1xx responses", func() {
					other := interimResponse{code: http.StatusEarlyHints, header: http.Header{
						"Location":      {"/wrong"},
						"Upload-Limit":  {tBadLimit},
						"Upload-Offset": {"100"},
						"Link":          {"</style.css>; rel=preload"},
					}}
					script.set(false,
						interimResponse{code: http.StatusProcessing, header: http.Header{"Location": {"http://[::1/x"}}},
						i104("Location", "https://storage.example.com/uploads/1", "Upload-Offset", "3"),
						other,
						i104("Upload-Limit", tLimitSamples[0].header),
						other,
					)
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated)))

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(len(tData)))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should ignore Upload-Complete in 2xx response",
					func(uploadComplete string) {
						script.set(false, i104("Location", "https://storage.example.com/uploads/1"))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Upload-Complete", uploadComplete)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(BeNil())
					},
					Entry("?1", "?1"),
					Entry("?0", "?0"),
				)
				It("should set offset to len(data) regardless of Upload-Offset headers", func() {
					script.set(false, i104("Location", "https://storage.example.com/uploads/1", "Upload-Offset", "3"), i104("Upload-Offset", "5"))
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Upload-Offset", "4")))

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
				})
				It("should not be affected by other headers", func() {
					// Interim responses cannot contain Upload-Complete, so it is ignored regardless of its value
					script.set(false,
						i104("Location", "https://storage.example.com/uploads/1", "Content-Location", "/other", "X-Foo", "bar", "Upload-Complete", "?0"),
						i104("Cache-Control", "no-store", "Upload-Limit", tLimitSamples[0].header, "Upload-Complete", "yes"),
					)
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
						Reply(tReply(http.StatusCreated, "Content-Location", "/other", "X-Foo", "bar", "Cache-Control", "no-store")))

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(len(tData)))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("other", func() {
				It("should use DoRequest", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))
					var calls []string
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						calls = append(calls, req.Method+" "+req.URL.String())
						return http.DefaultClient.Do(req)
					}

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u).ShouldNot(BeNil())
					Ω(calls).Should(Equal([]string{http.MethodPost + " " + testURL.String()}))
				})
				It("should pass the request with the upload's 1xx callback in httptrace", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))
					var trace *httptrace.ClientTrace
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						trace = httptrace.ContextClientTrace(req.Context())
						return http.DefaultClient.Do(req)
					}

					_, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(trace).ShouldNot(BeNil())
					Ω(trace.Got1xxResponse).ShouldNot(BeNil())
				})
			})
		})
		Context("error path", func() {
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (nil, error) on 4xx and 5xx",
					func(status int, uploadComplete string, expectErr error) {
						var kv []string
						if uploadComplete != "" {
							kv = []string{"Upload-Complete", uploadComplete}
						}
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(status, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(expectErr))
						Ω(u).Should(BeNil())
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
					},
					Entry("413", http.StatusRequestEntityTooLarge, "", ErrLimitsViolation),
					Entry("413 with Upload-Complete=?1", http.StatusRequestEntityTooLarge, "?1", ErrLimitsViolation),
					Entry("400", http.StatusBadRequest, "", ErrUnexpectedResponse),
					Entry("403", http.StatusForbidden, "", ErrUnexpectedResponse),
					Entry("409", http.StatusConflict, "", ErrUnexpectedResponse),
					Entry("500", http.StatusInternalServerError, "", ErrUnexpectedResponse),
					Entry("503", http.StatusServiceUnavailable, "", ErrUnexpectedResponse),
					Entry("400 with Upload-Complete=?1", http.StatusBadRequest, "?1", ErrUnexpectedResponse),
					Entry("500 with Upload-Complete=?1", http.StatusInternalServerError, "?1", ErrUnexpectedResponse),
				)
				DescribeTable("should return (nil, protocol error) on 2xx without correct Location",
					func(kv ...string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).Should(BeNil())
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
					},
					Entry("without Upload-Limit", "Location", "http://[::1/x"),
					Entry("with incorrect Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
					Entry("no Location, Upload-Limit not a dictionary of integers", "Upload-Limit", tBadLimit),
					Entry("no Location, Upload-Limit negative value", "Upload-Limit", "max-size=-1"),
					Entry("no Location, Upload-Limit min greater than max", "Upload-Limit", "min-size=10, max-size=5"),
				)
				DescribeTable("should return (finalized upload, protocol error) on 2xx with correct Location and incorrect Upload-Limit",
					func(limit string) {
						const loc = "https://storage.example.com/uploads/1"
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", loc, "Upload-Limit", limit)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
						// Correct Location in 2xx makes the upload finalized despite the incorrect Upload-Limit
						Ω(u).ShouldNot(BeNil())
						Ω(u.ResumableLocation()).Should(BeEmpty())
						Ω(u.FinalizedLocation()).Should(Equal(loc))
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(BeNil())
					},
					Entry("not a dictionary of integers", tBadLimit),
					Entry("negative value", "max-size=-1"),
					Entry("min greater than max", "min-size=10, max-size=5"),
				)
				It("should return (nil, error) on connection loss", func() {
					script.set(true)

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).Should(HaveOccurred())
					Ω(u).Should(BeNil())
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (resumable upload, error) unless the error response completed it",
					func(status int, uploadComplete, loc string, expectErr error) {
						var kv []string
						if uploadComplete != "" {
							kv = []string{"Upload-Complete", uploadComplete}
						}
						script.set(false, i104("Location", loc, "Upload-Limit", tLimitSamples[1].header), i104("Upload-Offset", "5"))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(status, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(expectErr))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						if uploadComplete == "?1" {
							Ω(u).Should(BeNil()) // completed upload cannot be resumed
						} else {
							Ω(u.ResumableLocation()).Should(Equal(loc))
							Ω(u.FinalizedLocation()).Should(BeEmpty())
							Ω(u.Offset).Should(BeEquivalentTo(5))
							Ω(u.length).Should(BeEquivalentTo(len(tData)))
							Ω(u.complete).Should(BeFalse())
							Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
						}
					},
					Entry(`413, Upload-Complete "?1", Location https://storage.example.com/uploads/1`, http.StatusRequestEntityTooLarge, "?1", "https://storage.example.com/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location /uploads/1`, http.StatusRequestEntityTooLarge, "?1", "/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location uploads/1`, http.StatusRequestEntityTooLarge, "?1", "uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location https://storage.example.com/uploads/1`, http.StatusRequestEntityTooLarge, "?0", "https://storage.example.com/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location /uploads/1`, http.StatusRequestEntityTooLarge, "?0", "/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location uploads/1`, http.StatusRequestEntityTooLarge, "?0", "uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location https://storage.example.com/uploads/1`, http.StatusRequestEntityTooLarge, "", "https://storage.example.com/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location /uploads/1`, http.StatusRequestEntityTooLarge, "", "/uploads/1", ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location uploads/1`, http.StatusRequestEntityTooLarge, "", "uploads/1", ErrLimitsViolation),
					Entry(`400, Upload-Complete "?1", Location https://storage.example.com/uploads/1`, http.StatusBadRequest, "?1", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location /uploads/1`, http.StatusBadRequest, "?1", "/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location uploads/1`, http.StatusBadRequest, "?1", "uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location https://storage.example.com/uploads/1`, http.StatusBadRequest, "?0", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location /uploads/1`, http.StatusBadRequest, "?0", "/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location uploads/1`, http.StatusBadRequest, "?0", "uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location https://storage.example.com/uploads/1`, http.StatusBadRequest, "", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location /uploads/1`, http.StatusBadRequest, "", "/uploads/1", ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location uploads/1`, http.StatusBadRequest, "", "uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location https://storage.example.com/uploads/1`, http.StatusInternalServerError, "?1", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location /uploads/1`, http.StatusInternalServerError, "?1", "/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location uploads/1`, http.StatusInternalServerError, "?1", "uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location https://storage.example.com/uploads/1`, http.StatusInternalServerError, "?0", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location /uploads/1`, http.StatusInternalServerError, "?0", "/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location uploads/1`, http.StatusInternalServerError, "?0", "uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location https://storage.example.com/uploads/1`, http.StatusInternalServerError, "", "https://storage.example.com/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location /uploads/1`, http.StatusInternalServerError, "", "/uploads/1", ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location uploads/1`, http.StatusInternalServerError, "", "uploads/1", ErrUnexpectedResponse),
				)
				DescribeTable("should return (nil, protocol error) on incorrect headers in 104",
					func(kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "/uploads/1")))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).Should(BeNil())
					},
					Entry("incorrect Location and Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
					Entry("all headers incorrect",
						"Location", "http://[::1/x", "Upload-Limit", tBadLimit, "Upload-Offset", "abc"),
					Entry("all headers violate the validation",
						"Location", "http://[::1/x", "Upload-Limit", "min-size=10, max-size=5", "Upload-Offset", "-1"),
					Entry("duplicated Location", "Location", "https://storage.example.com/uploads/1", "Location", "/uploads/1", "Upload-Limit", tBadLimit),
				)
				DescribeTable("should return (resumable upload, protocol error) on incorrect headers in the next 104",
					func(kv ...string) {
						script.set(false,
							i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "5"),
							i104(kv...),
						)
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						// The request is aborted on the 104, so the final response is never processed
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(5))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("decreased Upload-Offset", "Upload-Offset", "3"),
					Entry("negative Upload-Offset", "Upload-Offset", "-1"),
					Entry("Upload-Offset greater than len(data)", "Upload-Offset", fmt.Sprint(len(tData)+1)),
					Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
					Entry("Upload-Limit is not a dictionary of integers", "Upload-Limit", tBadLimit),
					Entry("Location is not a URL", "Location", "http://[::1/x"),
					Entry("all headers incorrect", "Location", "http://[::1/x", "Upload-Limit", tBadLimit, "Upload-Offset", "abc"),
				)
				DescribeTable("should adopt the correct headers and return (resumable upload, protocol error) on correct Location and incorrect headers in one 104",
					func(expectOffset int64, expectLimits *Limits, kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).ShouldNot(BeNil())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(expectOffset))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("incorrect Upload-Limit", int64(0), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit),
					Entry("incorrect Upload-Offset", int64(0), new(tLimitSamples[0].limits),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "abc"),
					Entry("incorrect Upload-Limit and Upload-Offset", int64(0), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit, "Upload-Offset", "-1"),
					Entry("correct Upload-Offset, incorrect Upload-Limit", int64(5), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit, "Upload-Offset", "5"),
				)
				DescribeTable("should return (upload, protocol error) on 2xx with incorrect Location",
					func(kv ...string) {
						script.set(false, i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "5"))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, kv...)))

						u, err := testClient.SubmitUpload(tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
						// 2xx response means the upload is complete
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("without Upload-Limit", "Location", "http://[::1/x"),
					Entry("with incorrect Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
				)
				It("should return (resumable upload, error) on connection loss after 104", func() {
					script.set(true, i104("Location", "https://storage.example.com/uploads/1"))

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).Should(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeZero())
					Ω(u.length).Should(BeEquivalentTo(len(tData)))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
				})
			})
			Context("other", func() {
				It("should return (nil, error returned by DoRequest)", func() {
					doErr := errors.New("boom")
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						return nil, doErr
					}

					u, err := testClient.SubmitUpload(tData, "", "")
					Ω(err).Should(MatchError(doErr))
					Ω(u).Should(BeNil())
				})
			})
		})
	})

	Context("InitiateUpload", func() {
		Context("happy path", func() {
			Context("request", func() {
				DescribeTable("should send the data with Upload-Complete=?0 and without Upload-Length if length is unknown",
					func(data []byte, contentType, contentEncoding string) {
						m := tRequest(http.MethodPost, tUploadPath, "Upload-Length").
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						for k, v := range map[string]string{"Content-Type": contentType, "Content-Encoding": contentEncoding} {
							if v == "" {
								m = m.Header(k, expect.ToBeEmpty())
							} else {
								m = m.Header(k, expect.ToEqual(v))
							}
						}
						srvMock.AddMocks(m.Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))

						u, err := testClient.InitiateUpload(-1, data, contentType, contentEncoding)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(data)))
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
						Ω(u.lengthSent).Should(BeFalse()) // length can be declared later
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
					},
					Entry(`len(data)=0, content type "", content encoding ""`, nil, "", ""),
					Entry(`len(data)=0, content type "", content encoding "gzip"`, nil, "", "gzip"),
					Entry(`len(data)=0, content type "text/plain", content encoding ""`, nil, "text/plain", ""),
					Entry(`len(data)=0, content type "text/plain", content encoding "gzip"`, nil, "text/plain", "gzip"),
					Entry(`len(data)=11, content type "", content encoding ""`, tData, "", ""),
					Entry(`len(data)=11, content type "", content encoding "gzip"`, tData, "", "gzip"),
					Entry(`len(data)=11, content type "text/plain", content encoding ""`, tData, "text/plain", ""),
					Entry(`len(data)=11, content type "text/plain", content encoding "gzip"`, tData, "text/plain", "gzip"),
				)
				DescribeTable("should send the data with Upload-Complete=?0 and Upload-Length if length is known",
					func(data []byte, length int64, contentType, contentEncoding string) {
						m := tRequest(http.MethodPost, tUploadPath).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Upload-Length", expect.ToEqual(fmt.Sprint(length))).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						for k, v := range map[string]string{"Content-Type": contentType, "Content-Encoding": contentEncoding} {
							if v == "" {
								m = m.Header(k, expect.ToBeEmpty())
							} else {
								m = m.Header(k, expect.ToEqual(v))
							}
						}
						srvMock.AddMocks(m.Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))

						u, err := testClient.InitiateUpload(length, data, contentType, contentEncoding)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(data)))
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
						Ω(u.lengthSent).Should(BeTrue()) // length cannot be changed once sent
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
					},
					Entry(`len(data)=0, length 0, content type "", content encoding ""`, nil, int64(0), "", ""),
					Entry(`len(data)=0, length 0, content type "", content encoding "gzip"`, nil, int64(0), "", "gzip"),
					Entry(`len(data)=0, length 0, content type "text/plain", content encoding ""`, nil, int64(0), "text/plain", ""),
					Entry(`len(data)=0, length 0, content type "text/plain", content encoding "gzip"`, nil, int64(0), "text/plain", "gzip"),
					Entry(`len(data)=0, length 12345, content type "", content encoding ""`, nil, int64(12345), "", ""),
					Entry(`len(data)=0, length 12345, content type "", content encoding "gzip"`, nil, int64(12345), "", "gzip"),
					Entry(`len(data)=0, length 12345, content type "text/plain", content encoding ""`, nil, int64(12345), "text/plain", ""),
					Entry(`len(data)=0, length 12345, content type "text/plain", content encoding "gzip"`, nil, int64(12345), "text/plain", "gzip"),
					Entry(`len(data)=11, length 11, content type "", content encoding ""`, tData, int64(len(tData)), "", ""),
					Entry(`len(data)=11, length 11, content type "", content encoding "gzip"`, tData, int64(len(tData)), "", "gzip"),
					Entry(`len(data)=11, length 11, content type "text/plain", content encoding ""`, tData, int64(len(tData)), "text/plain", ""),
					Entry(`len(data)=11, length 11, content type "text/plain", content encoding "gzip"`, tData, int64(len(tData)), "text/plain", "gzip"),
					Entry(`len(data)=11, length 12345, content type "", content encoding ""`, tData, int64(12345), "", ""),
					Entry(`len(data)=11, length 12345, content type "", content encoding "gzip"`, tData, int64(12345), "", "gzip"),
					Entry(`len(data)=11, length 12345, content type "text/plain", content encoding ""`, tData, int64(12345), "text/plain", ""),
					Entry(`len(data)=11, length 12345, content type "text/plain", content encoding "gzip"`, tData, int64(12345), "text/plain", "gzip"),
				)
				DescribeTable("should use CreateUploadMethod or POST if it is empty",
					func(createUploadMethod, expectMethod string) {
						srvMock.AddMocks(tRequest(expectMethod, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))
						testClient.CreateUploadMethod = createUploadMethod

						u, err := testClient.InitiateUpload(-1, tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u).ShouldNot(BeNil())
					},
					Entry("empty", "", http.MethodPost),
					Entry("PUT", http.MethodPut, http.MethodPut),
				)
				DescribeTable("should append ExtraHeaders",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Header("X-Extra", expect.ToEqual("extra")).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))
						testClient.ExtraHeaders = http.Header{"X-Extra": {"extra"}}

						_, err := testClient.InitiateUpload(-1, data, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(testClient.ExtraHeaders).Should(Equal(http.Header{"X-Extra": {"extra"}}))
					},
					Entry("empty data", nil),
					Entry("with data", tData),
				)
			})
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (resumable upload, nil) on 2xx with Location and Upload-Limit",
					func(loc string, lim limitSample, length int64) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", loc, "Upload-Limit", lim.header)))

						u, err := testClient.InitiateUpload(length, tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal(loc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(lim.limits)))
					},
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000", length -1`, "https://storage.example.com/uploads/1", tLimitSamples[0], int64(-1)),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000", length 100`, "https://storage.example.com/uploads/1", tLimitSamples[0], int64(100)),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "min-size=1, max-append-size=500", length -1`, "https://storage.example.com/uploads/1", tLimitSamples[1], int64(-1)),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "min-size=1, max-append-size=500", length 100`, "https://storage.example.com/uploads/1", tLimitSamples[1], int64(100)),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length -1`, "https://storage.example.com/uploads/1", tLimitSamples[2], int64(-1)),
					Entry(`Location https://storage.example.com/uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length 100`, "https://storage.example.com/uploads/1", tLimitSamples[2], int64(100)),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000", length -1`, "/uploads/1", tLimitSamples[0], int64(-1)),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000", length -1`, "uploads/1", tLimitSamples[0], int64(-1)),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000", length 100`, "/uploads/1", tLimitSamples[0], int64(100)),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000", length 100`, "uploads/1", tLimitSamples[0], int64(100)),
					Entry(`Location /uploads/1, Upload-Limit "min-size=1, max-append-size=500", length -1`, "/uploads/1", tLimitSamples[1], int64(-1)),
					Entry(`Location uploads/1, Upload-Limit "min-size=1, max-append-size=500", length -1`, "uploads/1", tLimitSamples[1], int64(-1)),
					Entry(`Location /uploads/1, Upload-Limit "min-size=1, max-append-size=500", length 100`, "/uploads/1", tLimitSamples[1], int64(100)),
					Entry(`Location uploads/1, Upload-Limit "min-size=1, max-append-size=500", length 100`, "uploads/1", tLimitSamples[1], int64(100)),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length -1`, "/uploads/1", tLimitSamples[2], int64(-1)),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length -1`, "uploads/1", tLimitSamples[2], int64(-1)),
					Entry(`Location /uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length 100`, "/uploads/1", tLimitSamples[2], int64(100)),
					Entry(`Location uploads/1, Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600", length 100`, "uploads/1", tLimitSamples[2], int64(100)),
				)
				// Unspecified behavior: the protocol does not allow the server to complete the upload unless the client
				// requests it (Upload-Complete: ?1), but some servers implicitly complete the upload when it gets filled up.
				DescribeTable("should return (resumable upload, nil) and mark the upload complete on 2xx with Upload-Complete=?1",
					func(length int64) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Complete", "?1")))

						u, err := testClient.InitiateUpload(length, tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeTrue())
						Ω(u.Completed()).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("filled up the upload", int64(len(tData))),
					Entry("not filled up the upload", int64(100)),
					Entry("unknown length", int64(-1)),
				)
				It("should not be affected by other headers", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated,
						"Location", "https://storage.example.com/uploads/1",
						"Upload-Limit", tLimitSamples[0].header,
						"Upload-Offset", "3",
						"Upload-Complete", "?0",
						"Content-Location", "/other",
						"Cache-Control", "no-store",
						"X-Foo", "bar",
					)))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should take Location and Upload-Limit from 2xx over 104",
					func(limitIn104, limitIn2xx bool, h104 ...string) {
						h2xx := []string{"Location", "https://storage.example.com/uploads/2"}
						var expectLimits *Limits
						if limitIn104 {
							h104 = append(h104, "Upload-Limit", tLimitSamples[0].header)
							expectLimits = new(tLimitSamples[0].limits)
						}
						if limitIn2xx {
							h2xx = append(h2xx, "Upload-Limit", tLimitOther.header)
							expectLimits = new(tLimitOther.limits)
						}
						script.set(false, i104(h104...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, h2xx...)))

						u, err := testClient.InitiateUpload(100, tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/2"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("Location and Upload-Limit in both", true, true, "Location", "https://storage.example.com/uploads/1"),
					Entry("Location in both, Upload-Limit in 104", true, false, "Location", "/uploads/1"),
					Entry("Location in both, Upload-Limit in 2xx", false, true, "Location", "/uploads/1"),
				)
				DescribeTable("should take the last values from several 104 responses",
					func(interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "https://cdn.example.com/files/1", "Upload-Limit", tLimitOther.header)))

						u, err := testClient.InitiateUpload(100, tData, "", "")
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.ResumableLocation()).Should(Equal("https://cdn.example.com/files/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitOther.limits)))
					},
					Entry("all in one response",
						i104("Location", "https://storage.example.com/uploads/2", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3")),
					Entry("one per response",
						i104("Location", "https://storage.example.com/uploads/2"), i104("Upload-Limit", tLimitSamples[0].header), i104("Upload-Offset", "3")),
					Entry("one per response, reversed order",
						i104("Upload-Offset", "3"), i104("Upload-Limit", tLimitSamples[0].header), i104("Location", "https://storage.example.com/uploads/2")),
					Entry("two per response",
						i104("Location", "https://storage.example.com/uploads/2", "Upload-Limit", tLimitSamples[0].header), i104("Upload-Offset", "3")),
					Entry("two per response, other order",
						i104("Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3"), i104("Location", "https://storage.example.com/uploads/2")),
					Entry("values replaced by the next responses",
						i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "3"),
						i104("Location", "/uploads/2", "Upload-Offset", "5"),
						i104("Upload-Limit", tLimitSamples[1].header, "Location", "https://storage.example.com/uploads/2", "Upload-Offset", "8")),
				)
				It("should take Upload-Limit from the last 104 if 2xx has none", func() {
					script.set(false,
						i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header),
						i104("Upload-Limit", tLimitSamples[1].header),
					)
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "/uploads/2")))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("/uploads/2"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				})
				It("should take Upload-Limit from 104 if 2xx has only Location", func() {
					script.set(false, i104("Upload-Limit", tLimitSamples[2].header))
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1")))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[2].limits)))
				})
				It("should ignore other 1xx responses", func() {
					other := interimResponse{code: http.StatusEarlyHints, header: http.Header{
						"Location":      {"/wrong"},
						"Upload-Limit":  {tBadLimit},
						"Upload-Offset": {"100"},
						"Link":          {"</style.css>; rel=preload"},
					}}
					script.set(false,
						interimResponse{code: http.StatusProcessing, header: http.Header{"Location": {"http://[::1/x"}}},
						i104("Location", "https://storage.example.com/uploads/1", "Upload-Offset", "3"),
						other,
						i104("Upload-Limit", tLimitSamples[0].header),
						other,
					)
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/2")))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/2"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				It("should set offset to len(data) regardless of Upload-Offset headers", func() {
					script.set(false, i104("Location", "https://storage.example.com/uploads/1", "Upload-Offset", "3"), i104("Upload-Offset", "5"))
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
						Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "4")))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
				})
				It("should not be affected by other headers", func() {
					// Interim responses cannot contain Upload-Complete, so it is ignored regardless of its value
					script.set(false,
						i104("Location", "https://storage.example.com/uploads/1", "Content-Location", "/other", "X-Foo", "bar", "Upload-Complete", "?1"),
						i104("Cache-Control", "no-store", "Upload-Limit", tLimitSamples[0].header, "Upload-Complete", "yes"),
					)
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
						Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1", "Content-Location", "/other", "X-Foo", "bar", "Cache-Control", "no-store")))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("other", func() {
				It("should use DoRequest", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
						Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))
					var calls []string
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						calls = append(calls, req.Method+" "+req.URL.String())
						return http.DefaultClient.Do(req)
					}

					u, err := testClient.InitiateUpload(-1, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u).ShouldNot(BeNil())
					Ω(calls).Should(Equal([]string{http.MethodPost + " " + testURL.String()}))
				})
				It("should pass the request with the upload's 1xx callback in httptrace", func() {
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
						Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))
					var trace *httptrace.ClientTrace
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						trace = httptrace.ContextClientTrace(req.Context())
						return http.DefaultClient.Do(req)
					}

					_, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).ShouldNot(HaveOccurred())
					Ω(trace).ShouldNot(BeNil())
					Ω(trace.Got1xxResponse).ShouldNot(BeNil())
				})
			})
		})
		Context("error path", func() {
			Context("request", func() {
				DescribeTable("should return (nil, error) without sending a request on invalid length",
					func(length int64, data []byte) {
						expectNoRequest()

						u, err := testClient.InitiateUpload(length, data, "", "")
						Ω(err).Should(HaveOccurred())
						Ω(u).Should(BeNil())
					},
					Entry("length < -1", int64(-2), nil),
					Entry("length < len(data)", int64(len(tData)-1), tData),
					Entry("length 0 with data", int64(0), tData),
				)
			})
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (nil, error) on 4xx and 5xx",
					func(status int, uploadComplete string, expectErr error) {
						var kv []string
						if uploadComplete != "" {
							kv = []string{"Upload-Complete", uploadComplete}
						}
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(status, kv...)))

						u, err := testClient.InitiateUpload(-1, tData, "", "")
						Ω(err).Should(MatchError(expectErr))
						Ω(u).Should(BeNil())
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
					},
					Entry("413", http.StatusRequestEntityTooLarge, "", ErrLimitsViolation),
					Entry("413 with Upload-Complete=?1", http.StatusRequestEntityTooLarge, "?1", ErrLimitsViolation),
					Entry("400", http.StatusBadRequest, "", ErrUnexpectedResponse),
					Entry("403", http.StatusForbidden, "", ErrUnexpectedResponse),
					Entry("409", http.StatusConflict, "", ErrUnexpectedResponse),
					Entry("500", http.StatusInternalServerError, "", ErrUnexpectedResponse),
					Entry("503", http.StatusServiceUnavailable, "", ErrUnexpectedResponse),
					Entry("400 with Upload-Complete=?1", http.StatusBadRequest, "?1", ErrUnexpectedResponse),
					Entry("500 with Upload-Complete=?1", http.StatusInternalServerError, "?1", ErrUnexpectedResponse),
				)
				DescribeTable("should return (nil, protocol error) on 2xx with missing or incorrect Location",
					func(kv ...string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, kv...)))

						u, err := testClient.InitiateUpload(-1, tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).Should(BeNil())
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
					},
					Entry("incorrect Location", "Location", "http://[::1/x"),
					Entry("incorrect Location and Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
					Entry("incorrect Location, correct Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tLimitSamples[0].header),
					Entry("missing Location", "Upload-Limit", tLimitSamples[0].header),
				)
				DescribeTable("should return (upload, protocol error) on 2xx with correct Location and incorrect or missing Upload-Limit",
					func(kv ...string) {
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, append([]string{"Location", "https://storage.example.com/uploads/1"}, kv...)...)))

						u, err := testClient.InitiateUpload(100, tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(BeNil())
					},
					Entry("incorrect Upload-Limit", "Upload-Limit", tBadLimit),
					Entry("missing Upload-Limit"),
				)
				It("should return (nil, error) on connection loss", func() {
					script.set(true)

					u, err := testClient.InitiateUpload(-1, tData, "", "")
					Ω(err).Should(HaveOccurred())
					Ω(u).Should(BeNil())
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (upload, error)",
					func(status int, uploadComplete, loc string, length int64, expectErr error) {
						var kv []string
						if uploadComplete != "" {
							kv = []string{"Upload-Complete", uploadComplete}
						}
						script.set(false, i104("Location", loc, "Upload-Limit", tLimitSamples[1].header), i104("Upload-Offset", "5"))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(status, kv...)))

						u, err := testClient.InitiateUpload(length, tData, "", "")
						Ω(err).Should(MatchError(expectErr))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						Ω(u.ResumableLocation()).Should(Equal(loc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(5))
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
					},
					Entry(`413, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?1", "https://storage.example.com/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?1", "https://storage.example.com/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location /uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?1", "/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?1", "uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location /uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?1", "/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?1", Location uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?1", "uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?0", "https://storage.example.com/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?0", "https://storage.example.com/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location /uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?0", "/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location uploads/1, length -1`, http.StatusRequestEntityTooLarge, "?0", "uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location /uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?0", "/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "?0", Location uploads/1, length 100`, http.StatusRequestEntityTooLarge, "?0", "uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location https://storage.example.com/uploads/1, length -1`, http.StatusRequestEntityTooLarge, "", "https://storage.example.com/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location https://storage.example.com/uploads/1, length 100`, http.StatusRequestEntityTooLarge, "", "https://storage.example.com/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location /uploads/1, length -1`, http.StatusRequestEntityTooLarge, "", "/uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location uploads/1, length -1`, http.StatusRequestEntityTooLarge, "", "uploads/1", int64(-1), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location /uploads/1, length 100`, http.StatusRequestEntityTooLarge, "", "/uploads/1", int64(100), ErrLimitsViolation),
					Entry(`413, Upload-Complete "", Location uploads/1, length 100`, http.StatusRequestEntityTooLarge, "", "uploads/1", int64(100), ErrLimitsViolation),
					Entry(`400, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length -1`, http.StatusBadRequest, "?1", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length 100`, http.StatusBadRequest, "?1", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location /uploads/1, length -1`, http.StatusBadRequest, "?1", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location uploads/1, length -1`, http.StatusBadRequest, "?1", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location /uploads/1, length 100`, http.StatusBadRequest, "?1", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?1", Location uploads/1, length 100`, http.StatusBadRequest, "?1", "uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length -1`, http.StatusBadRequest, "?0", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length 100`, http.StatusBadRequest, "?0", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location /uploads/1, length -1`, http.StatusBadRequest, "?0", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location uploads/1, length -1`, http.StatusBadRequest, "?0", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location /uploads/1, length 100`, http.StatusBadRequest, "?0", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "?0", Location uploads/1, length 100`, http.StatusBadRequest, "?0", "uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location https://storage.example.com/uploads/1, length -1`, http.StatusBadRequest, "", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location https://storage.example.com/uploads/1, length 100`, http.StatusBadRequest, "", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location /uploads/1, length -1`, http.StatusBadRequest, "", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location uploads/1, length -1`, http.StatusBadRequest, "", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location /uploads/1, length 100`, http.StatusBadRequest, "", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`400, Upload-Complete "", Location uploads/1, length 100`, http.StatusBadRequest, "", "uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length -1`, http.StatusInternalServerError, "?1", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location https://storage.example.com/uploads/1, length 100`, http.StatusInternalServerError, "?1", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location /uploads/1, length -1`, http.StatusInternalServerError, "?1", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location uploads/1, length -1`, http.StatusInternalServerError, "?1", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location /uploads/1, length 100`, http.StatusInternalServerError, "?1", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?1", Location uploads/1, length 100`, http.StatusInternalServerError, "?1", "uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length -1`, http.StatusInternalServerError, "?0", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location https://storage.example.com/uploads/1, length 100`, http.StatusInternalServerError, "?0", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location /uploads/1, length -1`, http.StatusInternalServerError, "?0", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location uploads/1, length -1`, http.StatusInternalServerError, "?0", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location /uploads/1, length 100`, http.StatusInternalServerError, "?0", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "?0", Location uploads/1, length 100`, http.StatusInternalServerError, "?0", "uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location https://storage.example.com/uploads/1, length -1`, http.StatusInternalServerError, "", "https://storage.example.com/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location https://storage.example.com/uploads/1, length 100`, http.StatusInternalServerError, "", "https://storage.example.com/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location /uploads/1, length -1`, http.StatusInternalServerError, "", "/uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location uploads/1, length -1`, http.StatusInternalServerError, "", "uploads/1", int64(-1), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location /uploads/1, length 100`, http.StatusInternalServerError, "", "/uploads/1", int64(100), ErrUnexpectedResponse),
					Entry(`500, Upload-Complete "", Location uploads/1, length 100`, http.StatusInternalServerError, "", "uploads/1", int64(100), ErrUnexpectedResponse),
				)
				DescribeTable("should return (nil, protocol error) on incorrect headers in 104",
					func(kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)))

						u, err := testClient.InitiateUpload(-1, tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).Should(BeNil())
					},
					Entry("incorrect Location and Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
					Entry("all headers incorrect",
						"Location", "http://[::1/x", "Upload-Limit", tBadLimit, "Upload-Offset", "abc"),
					Entry("all headers violate the validation",
						"Location", "http://[::1/x", "Upload-Limit", "min-size=10, max-size=5", "Upload-Offset", "-1"),
					Entry("duplicated Location", "Location", "https://storage.example.com/uploads/1", "Location", "/uploads/1", "Upload-Limit", tBadLimit),
				)
				DescribeTable("should return (upload, protocol error) on incorrect headers in the next 104",
					func(kv ...string) {
						script.set(false,
							i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "5"),
							i104(kv...),
						)
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).
							Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header)))

						u, err := testClient.InitiateUpload(int64(len(tData)), tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						// The request is aborted on the 104, so the final response is never processed
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(5))
						Ω(u.length).Should(BeEquivalentTo(len(tData)))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("decreased Upload-Offset", "Upload-Offset", "3"),
					Entry("negative Upload-Offset", "Upload-Offset", "-1"),
					Entry("Upload-Offset greater than length", "Upload-Offset", fmt.Sprint(len(tData)+1)),
					Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
					Entry("Upload-Limit is not a dictionary of integers", "Upload-Limit", tBadLimit),
					Entry("Location is not a URL", "Location", "http://[::1/x"),
					Entry("all headers incorrect", "Location", "http://[::1/x", "Upload-Limit", tBadLimit, "Upload-Offset", "abc"),
				)
				DescribeTable("should adopt the correct headers and return (resumable upload, protocol error) on correct Location and incorrect headers in one 104",
					func(expectOffset int64, expectLimits *Limits, kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header)))

						u, err := testClient.InitiateUpload(100, tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(u).ShouldNot(BeNil())
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(expectOffset))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("incorrect Upload-Limit", int64(0), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit),
					Entry("incorrect Upload-Offset", int64(0), new(tLimitSamples[0].limits),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "abc"),
					Entry("incorrect Upload-Limit and Upload-Offset", int64(0), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit, "Upload-Offset", "-1"),
					Entry("correct Upload-Offset, incorrect Upload-Limit", int64(5), (*Limits)(nil),
						"Location", "https://storage.example.com/uploads/1", "Upload-Limit", tBadLimit, "Upload-Offset", "5"),
				)
				DescribeTable("should return (upload, protocol error) on 2xx with incorrect Location",
					func(kv ...string) {
						script.set(false, i104("Location", "https://storage.example.com/uploads/1", "Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "5"))
						srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, kv...)))

						u, err := testClient.InitiateUpload(100, tData, "", "")
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
						Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("without Upload-Limit", "Location", "http://[::1/x"),
					Entry("with incorrect Upload-Limit", "Location", "http://[::1/x", "Upload-Limit", tBadLimit),
				)
				It("should return (upload, protocol error) on Location in 104 and 2xx without Location", func() {
					script.set(false, i104("Location", "https://storage.example.com/uploads/1"))
					srvMock.AddMocks(tRequest(http.MethodPost, tUploadPath).Reply(tReply(http.StatusCreated, "Upload-Limit", tLimitSamples[0].header)))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusCreated), HaveHTTPBody([]byte(tErrBody))))
					// Location is checked before Upload-Limit, so the limits from 2xx are not applied
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(len(tData)))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
				})
				It("should return (upload, error) on connection loss after 104", func() {
					script.set(true, i104("Location", "https://storage.example.com/uploads/1"))

					u, err := testClient.InitiateUpload(100, tData, "", "")
					Ω(err).Should(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal("https://storage.example.com/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeZero())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
				})
			})
			Context("other", func() {
				It("should return (nil, error returned by DoRequest)", func() {
					doErr := errors.New("boom")
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						return nil, doErr
					}

					u, err := testClient.InitiateUpload(-1, tData, "", "")
					Ω(err).Should(MatchError(doErr))
					Ω(u).Should(BeNil())
				})
			})
		})
	})

	Context("GetUpload", func() {
		var location string

		BeforeEach(func() {
			location = srvMock.URL() + "/uploads/1"
		})

		Context("happy path", func() {
			DescribeTable("should return (upload, nil) on 2xx with Upload-Offset",
				func(uploadComplete, length string, lim *limitSample) {
					kv := []string{"Upload-Offset", "10"}
					expectLength := -1
					var expectLimits *Limits
					if uploadComplete != "" {
						kv = append(kv, "Upload-Complete", uploadComplete)
					}
					if length != "" {
						kv = append(kv, "Upload-Length", length)
						expectLength = 100
					}
					if lim != nil {
						kv = append(kv, "Upload-Limit", lim.header)
						expectLimits = new(lim.limits)
					}
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK, kv...)))

					u, err := testClient.GetUpload(location)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal(location))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.length).Should(BeEquivalentTo(expectLength))
					Ω(u.complete).Should(Equal(uploadComplete == "?1"))
					Ω(u.limits).Should(Equal(expectLimits))
					Ω(u.lengthSent).Should(Equal(length != "")) // length reported by the server cannot be changed
				},
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit ""`, "", "", nil),
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "", "", &tLimitSamples[2]),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit ""`, "", "100", nil),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "", "100", &tLimitSamples[2]),
				Entry(`Upload-Complete "?0", Upload-Length "", Upload-Limit ""`, "?0", "", nil),
				Entry(`Upload-Complete "?0", Upload-Length "", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "?0", "", &tLimitSamples[2]),
				Entry(`Upload-Complete "?0", Upload-Length "100", Upload-Limit ""`, "?0", "100", nil),
				Entry(`Upload-Complete "?0", Upload-Length "100", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "?0", "100", &tLimitSamples[2]),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit ""`, "?1", "", nil),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "?1", "", &tLimitSamples[2]),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit ""`, "?1", "100", nil),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, "?1", "100", &tLimitSamples[2]),
			)
			DescribeTable("should use GetUploadMethod or HEAD if it is empty",
				func(getUploadMethod, expectMethod string) {
					srvMock.AddMocks(tRequest(expectMethod, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Offset", "10")))
					testClient.GetUploadMethod = getUploadMethod

					u, err := testClient.GetUpload(location)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.Offset).Should(BeEquivalentTo(10))
				},
				Entry("empty", "", http.MethodHead),
				Entry("GET", http.MethodGet, http.MethodGet),
			)
			DescribeTable("should resolve the location against the endpoint and keep it as is in the upload",
				func(endpointPath, loc string, absolute bool, expectPath string) {
					if absolute {
						loc = srvMock.URL() + loc
					}
					srvMock.AddMocks(tRequest(http.MethodHead, expectPath).Reply(tReply(http.StatusOK, "Upload-Offset", "10")))
					endpoint, err := url.Parse(srvMock.URL() + endpointPath)
					Ω(err).ShouldNot(HaveOccurred())
					testClient.endpoint = endpoint

					u, err := testClient.GetUpload(loc)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.length).Should(BeEquivalentTo(-1))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
				},
				Entry(`endpoint "/uploads", absolute location`, tUploadPath, "/files/1", true, "/files/1"),
				Entry(`endpoint "/uploads", location "/files/1"`, tUploadPath, "/files/1", false, "/files/1"),
				Entry(`endpoint "/uploads", location "files/1"`, tUploadPath, "files/1", false, "/files/1"),
				Entry(`endpoint "/uploads/", absolute location`, tUploadPath+"/", "/files/1", true, "/files/1"),
				Entry(`endpoint "/uploads/", location "/files/1"`, tUploadPath+"/", "/files/1", false, "/files/1"),
				Entry(`endpoint "/uploads/", location "files/1"`, tUploadPath+"/", "files/1", false, "/uploads/files/1"),
			)
			It("should not be affected by other headers", func() {
				srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK,
					"Upload-Offset", "10",
					"Location", "https://storage.example.com/uploads/2",
					"Content-Location", "/other",
					"Cache-Control", "no-store",
					"X-Foo", "bar",
				)))

				u, err := testClient.GetUpload(location)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.ResumableLocation()).Should(Equal(location))
				Ω(u.FinalizedLocation()).Should(BeEmpty())
				Ω(u.Offset).Should(BeEquivalentTo(10))
				Ω(u.length).Should(BeEquivalentTo(-1))
				Ω(u.complete).Should(BeFalse())
				Ω(u.limits).Should(BeNil())
			})
			It("should ignore 104 responses", func() {
				script.set(false, i104("Upload-Limit", tBadLimit, "Upload-Offset", "abc", "Location", "http://[::1/x"))
				srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Offset", "10")))

				u, err := testClient.GetUpload(location)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.ResumableLocation()).Should(Equal(location))
				Ω(u.FinalizedLocation()).Should(BeEmpty())
				Ω(u.Offset).Should(BeEquivalentTo(10))
				Ω(u.length).Should(BeEquivalentTo(-1))
				Ω(u.complete).Should(BeFalse())
				Ω(u.limits).Should(BeNil())
			})
		})
		Context("error path", func() {
			DescribeTable("should return error on 4xx and 5xx",
				func(status int, expectErr error) {
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(status)))

					u, err := testClient.GetUpload(location)
					Ω(err).Should(MatchError(expectErr))
					Ω(u).Should(BeNil())
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(status))
				},
				Entry("404", http.StatusNotFound, ErrUploadDoesNotExist),
				Entry("400", http.StatusBadRequest, ErrUnexpectedResponse),
				Entry("403", http.StatusForbidden, ErrUnexpectedResponse),
				Entry("410", http.StatusGone, ErrUnexpectedResponse),
				Entry("500", http.StatusInternalServerError, ErrUnexpectedResponse),
				Entry("503", http.StatusServiceUnavailable, ErrUnexpectedResponse),
			)
			DescribeTable("should return protocol error on 2xx without Upload-Offset",
				func(uploadComplete, length, limit string) {
					var kv []string
					for k, v := range map[string]string{"Upload-Complete": uploadComplete, "Upload-Length": length, "Upload-Limit": limit} {
						if v != "" {
							kv = append(kv, k, v)
						}
					}
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK, kv...)))

					u, err := testClient.GetUpload(location)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(u).Should(BeNil())
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(http.StatusOK))
				},
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit ""`, "", "", ""),
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit "max-size=1000"`, "", "", tLimitSamples[0].header),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit ""`, "", "100", ""),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit "max-size=1000"`, "", "100", tLimitSamples[0].header),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit ""`, "?1", "", ""),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit "max-size=1000"`, "?1", "", tLimitSamples[0].header),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit ""`, "?1", "100", ""),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit "max-size=1000"`, "?1", "100", tLimitSamples[0].header),
			)
			DescribeTable("should return protocol error on 2xx with incorrect headers",
				func(kv ...string) {
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK, kv...)))

					u, err := testClient.GetUpload(location)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(u).Should(BeNil())
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(http.StatusOK))
				},
				Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
				Entry("Upload-Offset is negative", "Upload-Offset", "-1"),
				Entry("Upload-Offset is greater than Upload-Length", "Upload-Offset", "101", "Upload-Length", "100"),
				Entry("Upload-Length is not a number", "Upload-Offset", "10", "Upload-Length", "abc"),
				Entry("Upload-Length is negative", "Upload-Offset", "10", "Upload-Length", "-1"),
				Entry("Upload-Limit", "Upload-Offset", "10", "Upload-Limit", tBadLimit),
			)
			It("should return error without sending a request on incorrect location", func() {
				expectNoRequest()

				u, err := testClient.GetUpload("http://[::1/x")
				Ω(err).Should(MatchError(ContainSubstring("parse location")))
				Ω(u).Should(BeNil())
			})
		})
	})

	Context("CancelUpload", func() {
		var location string

		BeforeEach(func() {
			location = srvMock.URL() + "/uploads/1"
		})

		Context("happy path", func() {
			DescribeTable("should cancel the upload on 2xx",
				func(status int) {
					srvMock.AddMocks(tRequest(http.MethodDelete, "/uploads/1").Reply(tReply(status)))

					Ω(testClient.CancelUpload(location)).Should(Succeed())
				},
				Entry("204", http.StatusNoContent),
				Entry("200", http.StatusOK),
			)
			It("should not be affected by other headers", func() {
				srvMock.AddMocks(tRequest(http.MethodDelete, "/uploads/1").Reply(tReply(http.StatusNoContent,
					"Upload-Offset", "abc", "Upload-Complete", "yes", "Upload-Limit", tBadLimit, "Location", "http://[::1/x", "X-Foo", "bar")))

				Ω(testClient.CancelUpload(location)).Should(Succeed())
			})
			It("should ignore 104 responses", func() {
				script.set(false, i104("Upload-Limit", tBadLimit, "Upload-Offset", "abc", "Location", "http://[::1/x"))
				srvMock.AddMocks(tRequest(http.MethodDelete, "/uploads/1").Reply(tReply(http.StatusNoContent)))

				Ω(testClient.CancelUpload(location)).Should(Succeed())
			})
			DescribeTable("should resolve the location against the endpoint",
				func(endpointPath, loc string, absolute bool, expectPath string) {
					if absolute {
						loc = srvMock.URL() + loc
					}
					srvMock.AddMocks(tRequest(http.MethodDelete, expectPath).Reply(tReply(http.StatusNoContent)))
					endpoint, err := url.Parse(srvMock.URL() + endpointPath)
					Ω(err).ShouldNot(HaveOccurred())
					testClient.endpoint = endpoint

					Ω(testClient.CancelUpload(loc)).Should(Succeed())
				},
				Entry(`endpoint "/uploads", absolute location`, tUploadPath, "/files/1", true, "/files/1"),
				Entry(`endpoint "/uploads", location "/files/1"`, tUploadPath, "/files/1", false, "/files/1"),
				Entry(`endpoint "/uploads", location "files/1"`, tUploadPath, "files/1", false, "/files/1"),
				Entry(`endpoint "/uploads/", absolute location`, tUploadPath+"/", "/files/1", true, "/files/1"),
				Entry(`endpoint "/uploads/", location "/files/1"`, tUploadPath+"/", "/files/1", false, "/files/1"),
				Entry(`endpoint "/uploads/", location "files/1"`, tUploadPath+"/", "files/1", false, "/uploads/files/1"),
			)
		})
		Context("error path", func() {
			DescribeTable("should return error on 4xx and 5xx",
				func(status int, expectErr error) {
					srvMock.AddMocks(tRequest(http.MethodDelete, "/uploads/1").Reply(tReply(status)))

					err := testClient.CancelUpload(location)
					Ω(err).Should(MatchError(expectErr))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
				},
				Entry("404", http.StatusNotFound, ErrUploadDoesNotExist),
				Entry("400", http.StatusBadRequest, ErrUnexpectedResponse),
				Entry("403", http.StatusForbidden, ErrUnexpectedResponse),
				Entry("410", http.StatusGone, ErrUnexpectedResponse),
				Entry("500", http.StatusInternalServerError, ErrUnexpectedResponse),
				Entry("503", http.StatusServiceUnavailable, ErrUnexpectedResponse),
			)
			It("should return error without sending a request on incorrect location", func() {
				expectNoRequest()

				Ω(testClient.CancelUpload("http://[::1/x")).Should(MatchError(ContainSubstring("parse location")))
			})
		})
	})

	Context("GetServerLimits", func() {
		Context("happy path", func() {
			DescribeTable("should return (limits, nil) on 2xx with Upload-Limit",
				func(lim limitSample) {
					srvMock.AddMocks(tRequest(http.MethodOptions, tUploadPath).Reply(tReply(http.StatusOK, "Upload-Limit", lim.header)))

					Ω(testClient.GetServerLimits()).Should(Equal(lim.limits))
				},
				Entry(`Upload-Limit "max-size=1000"`, tLimitSamples[0]),
				Entry(`Upload-Limit "min-size=1, max-append-size=500"`, tLimitSamples[1]),
				Entry(`Upload-Limit "max-size=1000, min-size=10, max-append-size=500, min-append-size=5, max-age=3600"`, tLimitSamples[2]),
			)
			It("should not be affected by other headers", func() {
				srvMock.AddMocks(tRequest(http.MethodOptions, tUploadPath).Reply(tReply(http.StatusNoContent,
					"Upload-Limit", tLimitSamples[0].header, "Upload-Offset", "abc", "Location", "http://[::1/x", "Allow", "POST, OPTIONS")))

				Ω(testClient.GetServerLimits()).Should(Equal(tLimitSamples[0].limits))
			})
			It("should ignore 104 responses", func() {
				script.set(false, i104("Upload-Limit", tBadLimit, "Upload-Offset", "abc", "Location", "http://[::1/x"))
				srvMock.AddMocks(tRequest(http.MethodOptions, tUploadPath).Reply(tReply(http.StatusOK, "Upload-Limit", tLimitSamples[0].header)))

				Ω(testClient.GetServerLimits()).Should(Equal(tLimitSamples[0].limits))
			})
		})
		Context("error path", func() {
			DescribeTable("should return error",
				func(status int, expectErr error, kv ...string) {
					srvMock.AddMocks(tRequest(http.MethodOptions, tUploadPath).Reply(tReply(status, kv...)))

					l, err := testClient.GetServerLimits()
					Ω(err).Should(MatchError(expectErr))
					Ω(l).Should(BeZero())
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
				},
				Entry("400", http.StatusBadRequest, ErrUnexpectedResponse),
				Entry("404", http.StatusNotFound, ErrUnexpectedResponse),
				Entry("405", http.StatusMethodNotAllowed, ErrUnexpectedResponse),
				Entry("500", http.StatusInternalServerError, ErrUnexpectedResponse),
				Entry("503", http.StatusServiceUnavailable, ErrUnexpectedResponse),
				Entry("2xx without Upload-Limit", http.StatusOK, ErrProtocol),
				Entry("2xx with incorrect Upload-Limit", http.StatusOK, ErrProtocol, "Upload-Limit", tBadLimit),
				Entry("2xx with Upload-Limit failing validation", http.StatusOK, ErrProtocol, "Upload-Limit", "min-size=10, max-size=5"),
			)
		})
	})

	Context("rufhRequest", Serial, func() { // replaces the global http.DefaultClient
		var req *http.Request

		BeforeEach(func() {
			defaultClient := http.DefaultClient
			http.DefaultClient = &http.Client{Transport: tRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				Ω(r).Should(BeIdenticalTo(req))
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
			})}
			DeferCleanup(func() { http.DefaultClient = defaultClient })
			var err error
			req, err = http.NewRequest(http.MethodGet, testURL.String(), nil)
			Ω(err).ShouldNot(HaveOccurred())
		})

		It("should send the request with http.DefaultClient if neither Client nor DoRequest is set", func() {
			resp, err := testClient.rufhRequest(req, dummy1xxCb)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(resp).Should(HaveHTTPStatus(http.StatusOK))
		})
		It("should send the request with Client over http.DefaultClient", func() {
			testClient.Client = tDoFunc(func(r *http.Request) (*http.Response, error) {
				Ω(r).Should(BeIdenticalTo(req))
				return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody, Request: r}, nil
			})

			resp, err := testClient.rufhRequest(req, dummy1xxCb)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(resp).Should(HaveHTTPStatus(http.StatusCreated))
		})
		It("should send the request with DoRequest over Client and http.DefaultClient", func() {
			testClient.Client = tDoFunc(func(*http.Request) (*http.Response, error) {
				Fail("Client must not be used")
				return nil, nil
			})
			var on1xxCalled bool
			on1xx := func(int, textproto.MIMEHeader) error {
				on1xxCalled = true
				return nil
			}
			testClient.DoRequest = func(r *http.Request, cb func(int, textproto.MIMEHeader) error) (*http.Response, error) {
				Ω(r).Should(BeIdenticalTo(req))
				Ω(cb(uploadResumptionSupportedStatusCode, nil)).Should(Succeed())
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: r}, nil
			}

			resp, err := testClient.rufhRequest(req, on1xx)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(resp).Should(HaveHTTPStatus(http.StatusAccepted))
			Ω(on1xxCalled).Should(BeTrue()) // the passed callback is handed to DoRequest
		})
	})
})
