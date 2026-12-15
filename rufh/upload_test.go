package rufh

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"reflect"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vitorsalgado/mocha/v3"
	"github.com/vitorsalgado/mocha/v3/expect"
)

// tAppendLimits returns the limits with given append limits, and size limits that are valid but violated by any
// write. Write and Finalize must not validate the size limits.
func tAppendLimits(minAppend int64, maxAppend *int64) *Limits {
	return &Limits{MaxSize: new(int64(1)), MinSize: 1, MinAppendSize: minAppend, MaxAppendSize: maxAppend}
}

// t104Offsets returns the 104 responses with Upload-Offset=offset+delta, or without headers if delta is -1
func t104Offsets(offset int64, deltas ...int) []interimResponse {
	var res []interimResponse
	for _, d := range deltas {
		if d == -1 {
			res = append(res, i104())
		} else {
			res = append(res, i104("Upload-Offset", fmt.Sprint(offset+int64(d))))
		}
	}
	return res
}

var _ = Describe("Upload", func() {
	var testClient *Client
	var srvMock *mocha.Mocha
	var script *serverScript

	BeforeEach(func() {
		script = &serverScript{}
		srvMock = mocha.New(GinkgoT(), mocha.Configure().Middlewares(script.middleware).Build())
		srvMock.Start()
		endpoint, err := url.Parse(srvMock.URL() + tUploadPath)
		Ω(err).ShouldNot(HaveOccurred())
		testClient, err = NewClient(endpoint)
		Ω(err).ShouldNot(HaveOccurred())
	})
	AfterEach(func() {
		Ω(srvMock.Close()).Should(Succeed()) // waits for the in-flight handlers
		srvMock.AssertCalled(GinkgoT())
	})

	// newTestUpload returns the upload bound to a copy of testClient, so the client must be set up before the call.
	newTestUpload := func(loc string, offset, length int64) *Upload {
		l, err := url.Parse(loc)
		Ω(err).ShouldNot(HaveOccurred())
		return &Upload{
			Offset:            offset,
			resumableLocation: l,
			length:            length,
			limits:            new(tLimitSamples[0].limits), // affects nothing in Write and Finalize
			client:            *testClient,
		}
	}

	Context("NewUpload", func() {
		Context("happy path", func() {
			It("should return (bare upload, nil) for the given absolute location and client", func() {
				loc := srvMock.URL() + "/uploads/1"

				u, err := NewUpload(loc, *testClient)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.client).Should(Equal(*testClient))
				Ω(u.ResumableLocation()).Should(Equal(loc))
				Ω(u.FinalizedLocation()).Should(BeEmpty())
				Ω(u.Offset).Should(BeZero())
				Ω(u.length).Should(BeEquivalentTo(-1))
				Ω(u.complete).Should(BeFalse())
				Ω(u.limits).Should(BeNil())
				Ω(u.lengthSent).Should(BeFalse())
				Ω(u.OnProgress).Should(BeNil())
			})
			DescribeTable("should return (bare upload, nil) for the given relative location and client",
				func(loc string) {
					u, err := NewUpload(loc, *testClient)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.client).Should(Equal(*testClient))
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.Offset).Should(BeZero())
					Ω(u.length).Should(BeEquivalentTo(-1))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
					Ω(u.lengthSent).Should(BeFalse())
					Ω(u.OnProgress).Should(BeNil())
				},
				Entry(`location "/uploads/1"`, "/uploads/1"),
				Entry(`location "uploads/1"`, "uploads/1"),
			)
		})
		Context("error path", func() {
			It("should return the parse error on incorrect location", func() {
				u, err := NewUpload("http://[::1/x", *testClient)
				Ω(err).Should(MatchError(ContainSubstring("parse location")))
				var ue *url.Error
				Ω(errors.As(err, &ue)).Should(BeTrue())
				Ω(u).Should(BeNil())
			})
		})
	})

	Context("type", func() {
		// Upload holds mutable transfer state, so it must not be compared with == (or used as a map key)
		It("should not be comparable", func() {
			Ω(reflect.TypeFor[Upload]().Comparable()).Should(BeFalse())
		})
	})

	Context("Write", func() {
		Context("happy path", func() {
			Context("request", func() {
				DescribeTable("should send PATCH to the absolute resumable location with the data and Upload-Complete=?0",
					func(data []byte, offset, length int64) {
						m := tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						if length >= 0 {
							m = m.Header("Upload-Length", expect.ToEqual(fmt.Sprint(length)))
						} else {
							m = m.Header("Upload-Length", expect.ToBeEmpty())
						}
						srvMock.AddMocks(m.Reply(tReply(http.StatusOK)))
						loc := srvMock.URL() + "/uploads/1"
						u := newTestUpload(loc, offset, length)

						n, err := u.Write(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
						Ω(u.lengthSent).Should(Equal(length >= 0))
					},
					Entry("len(p)=0, offset 0, length -1", nil, int64(0), int64(-1)),
					Entry("len(p)=0, offset 0, length 0", nil, int64(0), int64(0)),
					Entry("len(p)=0, offset 0, length 100", nil, int64(0), int64(100)),
					Entry("len(p)=0, offset 10, length -1", nil, int64(10), int64(-1)),
					Entry("len(p)=0, offset 10, length 100", nil, int64(10), int64(100)),
					Entry("len(p)=11, offset 0, length -1", tData, int64(0), int64(-1)),
					Entry("len(p)=11, offset 0, length 100", tData, int64(0), int64(100)),
					Entry("len(p)=11, offset 0, length 11", tData, int64(0), int64(len(tData))),
					Entry("len(p)=11, offset 10, length -1", tData, int64(10), int64(-1)),
					Entry("len(p)=11, offset 10, length 100", tData, int64(10), int64(100)),
				)
				DescribeTable("should send PATCH to the relative resumable location with the data and Upload-Complete=?0",
					func(data []byte, offset, length int64) {
						m := tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						if length >= 0 {
							m = m.Header("Upload-Length", expect.ToEqual(fmt.Sprint(length)))
						} else {
							m = m.Header("Upload-Length", expect.ToBeEmpty())
						}
						srvMock.AddMocks(m.Reply(tReply(http.StatusOK)))
						loc := "/uploads/1"
						u := newTestUpload(loc, offset, length)

						n, err := u.Write(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
						Ω(u.lengthSent).Should(Equal(length >= 0))
					},
					Entry("len(p)=0, offset 0, length -1", nil, int64(0), int64(-1)),
					Entry("len(p)=0, offset 0, length 0", nil, int64(0), int64(0)),
					Entry("len(p)=0, offset 0, length 100", nil, int64(0), int64(100)),
					Entry("len(p)=0, offset 10, length -1", nil, int64(10), int64(-1)),
					Entry("len(p)=0, offset 10, length 100", nil, int64(10), int64(100)),
					Entry("len(p)=11, offset 0, length -1", tData, int64(0), int64(-1)),
					Entry("len(p)=11, offset 0, length 100", tData, int64(0), int64(100)),
					Entry("len(p)=11, offset 10, length -1", tData, int64(10), int64(-1)),
					Entry("len(p)=11, offset 10, length 100", tData, int64(10), int64(100)),
				)
				DescribeTable("should send PATCH if the data fits the append limits and ignore the size limits",
					func(data []byte, offset int64, limits *Limits) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding", "Upload-Length").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, -1)
						u.limits = limits

						n, err := u.Write(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
					},
					Entry("len(p)=0, offset 0, append limits are not set", nil, int64(0), tAppendLimits(0, nil)),
					Entry("len(p)=0, offset 0, max-append-size=20", nil, int64(0), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=0, offset 10, append limits are not set", nil, int64(10), tAppendLimits(0, nil)),
					Entry("len(p)=0, offset 10, max-append-size=20", nil, int64(10), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=11, offset 0, append limits are not set", tData, int64(0), tAppendLimits(0, nil)),
					Entry("len(p)=11, offset 0, min-append-size=5", tData, int64(0), tAppendLimits(5, nil)),
					Entry("len(p)=11, offset 0, max-append-size=20", tData, int64(0), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=11, offset 0, min-append-size=5, max-append-size=20", tData, int64(0), tAppendLimits(5, new(int64(20)))),
					Entry("len(p)=11, offset 0, min-append-size=11, max-append-size=11", tData, int64(0), tAppendLimits(11, new(int64(11)))),
					Entry("len(p)=11, offset 10, append limits are not set", tData, int64(10), tAppendLimits(0, nil)),
					Entry("len(p)=11, offset 10, min-append-size=5", tData, int64(10), tAppendLimits(5, nil)),
					Entry("len(p)=11, offset 10, max-append-size=20", tData, int64(10), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=11, offset 10, min-append-size=5, max-append-size=20", tData, int64(10), tAppendLimits(5, new(int64(20)))),
				)
				DescribeTable("should not send Upload-Length if it has been already sent",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding", "Upload-Length").
							Header("Upload-Offset", expect.ToEqual("10")).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						u.lengthSent = true

						n, err := u.Write(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.lengthSent).Should(BeTrue())
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
				DescribeTable("should append ExtraHeaders",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual("10")).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Header("Upload-Length", expect.ToEqual("100")).
							Header("X-Extra", expect.ToEqual("extra")).
							Reply(tReply(http.StatusOK)))
						testClient.ExtraHeaders = http.Header{"X-Extra": {"extra"}}
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						_, err := u.Write(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.client.ExtraHeaders).Should(Equal(http.Header{"X-Extra": {"extra"}}))
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
				It("should not send Content-Encoding even if the upload was created with it", func() {
					srvMock.AddMocks(
						tRequest(http.MethodPost, tUploadPath).
							Header("Content-Encoding", expect.ToEqual("gzip")).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)),
						tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Complete", expect.ToEqual("?0")).
							Reply(tReply(http.StatusOK)),
					)
					u, err := testClient.InitiateUpload(-1, nil, "application/gzip", "gzip")
					Ω(err).ShouldNot(HaveOccurred())

					n, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(script.receivedBodies()).Should(Equal([][]byte{{}, tData}))
				})
			})
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (len(p), nil) and advance the offset by len(p) on 2xx",
					func(offset, length int64, respDelta int, uploadComplete string) {
						var respOffset string
						if respDelta != -1 { // -1 means no Upload-Offset header
							respOffset = fmt.Sprint(offset + int64(respDelta))
						}
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Offset", respOffset, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`offset 0, length -1, no Upload-Offset, Upload-Complete "?0"`, int64(0), int64(-1), -1, "?0"),
					Entry(`offset 0, length -1, no Upload-Offset, no Upload-Complete`, int64(0), int64(-1), -1, ""),
					Entry(`offset 0, length -1, Upload-Offset +len(p), Upload-Complete "?0"`, int64(0), int64(-1), 11, "?0"),
					Entry(`offset 0, length -1, Upload-Offset +len(p), no Upload-Complete`, int64(0), int64(-1), 11, ""),
					Entry(`offset 0, length -1, Upload-Offset +5, Upload-Complete "?0"`, int64(0), int64(-1), 5, "?0"),
					Entry(`offset 0, length -1, Upload-Offset +5, no Upload-Complete`, int64(0), int64(-1), 5, ""),
					Entry(`offset 0, length 100, no Upload-Offset, Upload-Complete "?0"`, int64(0), int64(100), -1, "?0"),
					Entry(`offset 0, length 100, no Upload-Offset, no Upload-Complete`, int64(0), int64(100), -1, ""),
					Entry(`offset 0, length 100, Upload-Offset +len(p), Upload-Complete "?0"`, int64(0), int64(100), 11, "?0"),
					Entry(`offset 0, length 100, Upload-Offset +len(p), no Upload-Complete`, int64(0), int64(100), 11, ""),
					Entry(`offset 0, length 100, Upload-Offset +5, Upload-Complete "?0"`, int64(0), int64(100), 5, "?0"),
					Entry(`offset 0, length 100, Upload-Offset +5, no Upload-Complete`, int64(0), int64(100), 5, ""),
					Entry(`offset 10, length -1, no Upload-Offset, Upload-Complete "?0"`, int64(10), int64(-1), -1, "?0"),
					Entry(`offset 10, length -1, no Upload-Offset, no Upload-Complete`, int64(10), int64(-1), -1, ""),
					Entry(`offset 10, length -1, Upload-Offset +len(p), Upload-Complete "?0"`, int64(10), int64(-1), 11, "?0"),
					Entry(`offset 10, length -1, Upload-Offset +len(p), no Upload-Complete`, int64(10), int64(-1), 11, ""),
					Entry(`offset 10, length -1, Upload-Offset +5, Upload-Complete "?0"`, int64(10), int64(-1), 5, "?0"),
					Entry(`offset 10, length -1, Upload-Offset +5, no Upload-Complete`, int64(10), int64(-1), 5, ""),
					Entry(`offset 10, length 100, no Upload-Offset, Upload-Complete "?0"`, int64(10), int64(100), -1, "?0"),
					Entry(`offset 10, length 100, no Upload-Offset, no Upload-Complete`, int64(10), int64(100), -1, ""),
					Entry(`offset 10, length 100, Upload-Offset +len(p), Upload-Complete "?0"`, int64(10), int64(100), 11, "?0"),
					Entry(`offset 10, length 100, Upload-Offset +len(p), no Upload-Complete`, int64(10), int64(100), 11, ""),
					Entry(`offset 10, length 100, Upload-Offset +5, Upload-Complete "?0"`, int64(10), int64(100), 5, "?0"),
					Entry(`offset 10, length 100, Upload-Offset +5, no Upload-Complete`, int64(10), int64(100), 5, ""),
				)
				DescribeTable("should not take the offset from Upload-Offset in 2xx",
					func(respOffset string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Offset", respOffset, "Upload-Complete", "?0")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(Equal(10 + int64(len(tData))))
					},
					Entry("less than the new offset", "15"),
					Entry("less than the initial offset", "3"),
					Entry("greater than the new offset", "50"),
					Entry("greater than length", "1000"),
					Entry("negative", "-1"),
					Entry("not a number", "abc"),
				)
				// Unspecified behavior: the protocol does not allow the server to complete the upload unless the client
				// requests it (Upload-Complete: ?1), but some servers implicitly complete the upload when it gets filled up.
				DescribeTable("should return (len(p), nil) and mark the upload complete on 2xx with Upload-Complete=?1",
					func(offset, length int64) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeTrue())
						Ω(u.Completed()).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("filled up the upload", int64(89), int64(100)),
					Entry("not filled up the upload", int64(10), int64(100)),
					Entry("unknown length", int64(10), int64(-1)),
				)
				It("should not be affected by other headers", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
						"Location", "https://storage.example.com/uploads/2",
						"Upload-Length", "999",
						"Upload-Limit", tLimitOther.header,
						"Content-Location", "/other",
						"Cache-Control", "no-store",
						"X-Foo", "bar",
					)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (len(p), nil) and advance the offset by len(p) on 2xx without headers",
					func(offset, length int64, deltas ...int) {
						script.set(false, t104Offsets(offset, deltas...)...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
						// OnProgress is called on each 104 with Upload-Offset, and then on the final response
						var expectCalls []int64
						for _, d := range deltas {
							if d != -1 {
								expectCalls = append(expectCalls, offset+int64(d))
							}
						}
						expectCalls = append(expectCalls, offset+int64(len(tData)))
						Ω(calls).Should(Equal(expectCalls))
					},
					Entry("offset 0, length -1, one 104 without Upload-Offset", int64(0), int64(-1), -1),
					Entry("offset 0, length -1, one 104 with Upload-Offset +5", int64(0), int64(-1), 5),
					Entry("offset 0, length -1, one 104 with Upload-Offset +len(p)", int64(0), int64(-1), 11),
					Entry("offset 0, length -1, three 104 without Upload-Offset", int64(0), int64(-1), -1, -1, -1),
					Entry("offset 0, length -1, three 104 with Upload-Offset < +len(p)", int64(0), int64(-1), 2, 5, 8),
					Entry("offset 0, length -1, three 104 with Upload-Offset up to +len(p)", int64(0), int64(-1), 3, 7, 11),
					Entry("offset 0, length 100, one 104 without Upload-Offset", int64(0), int64(100), -1),
					Entry("offset 0, length 100, one 104 with Upload-Offset +5", int64(0), int64(100), 5),
					Entry("offset 0, length 100, one 104 with Upload-Offset +len(p)", int64(0), int64(100), 11),
					Entry("offset 0, length 100, three 104 without Upload-Offset", int64(0), int64(100), -1, -1, -1),
					Entry("offset 0, length 100, three 104 with Upload-Offset < +len(p)", int64(0), int64(100), 2, 5, 8),
					Entry("offset 0, length 100, three 104 with Upload-Offset up to +len(p)", int64(0), int64(100), 3, 7, 11),
					Entry("offset 10, length -1, one 104 without Upload-Offset", int64(10), int64(-1), -1),
					Entry("offset 10, length -1, one 104 with Upload-Offset +5", int64(10), int64(-1), 5),
					Entry("offset 10, length -1, one 104 with Upload-Offset +len(p)", int64(10), int64(-1), 11),
					Entry("offset 10, length -1, three 104 without Upload-Offset", int64(10), int64(-1), -1, -1, -1),
					Entry("offset 10, length -1, three 104 with Upload-Offset < +len(p)", int64(10), int64(-1), 2, 5, 8),
					Entry("offset 10, length -1, three 104 with Upload-Offset up to +len(p)", int64(10), int64(-1), 3, 7, 11),
					Entry("offset 10, length 100, one 104 without Upload-Offset", int64(10), int64(100), -1),
					Entry("offset 10, length 100, one 104 with Upload-Offset +5", int64(10), int64(100), 5),
					Entry("offset 10, length 100, one 104 with Upload-Offset +len(p)", int64(10), int64(100), 11),
					Entry("offset 10, length 100, three 104 without Upload-Offset", int64(10), int64(100), -1, -1, -1),
					Entry("offset 10, length 100, three 104 with Upload-Offset < +len(p)", int64(10), int64(100), 2, 5, 8),
					Entry("offset 10, length 100, three 104 with Upload-Offset up to +len(p)", int64(10), int64(100), 3, 7, 11),
					// One 104 with incremented Upload-Offset, one 104 with the same Upload-Offset
					Entry("offset 0, length -1, two 104 with the same Upload-Offset", int64(0), int64(-1), 5, 5),
					Entry("offset 0, length 100, two 104 with the same Upload-Offset", int64(0), int64(100), 5, 5),
					Entry("offset 10, length -1, two 104 with the same Upload-Offset", int64(10), int64(-1), 5, 5),
					Entry("offset 10, length 100, two 104 with the same Upload-Offset", int64(10), int64(100), 5, 5),
				)
				DescribeTable("should ignore Upload-Complete=?0 in 2xx",
					func(uploadComplete string) {
						script.set(false, t104Offsets(10, 5)...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?0"`, "?0"),
					Entry("no Upload-Complete", ""),
				)
				// Unspecified behavior: the protocol does not allow the server to complete the upload unless the client
				// requests it (Upload-Complete: ?1), but some servers implicitly complete the upload when it gets filled up.
				It("should return (len(p), nil) and mark the upload complete on 104 and 2xx with Upload-Complete=?1", func() {
					script.set(false, i104("Upload-Offset", "94"))
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 89, 100)

					n, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(100))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should not be affected by other headers",
					func(interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
							"Location", "https://storage.example.com/uploads/2",
							"Upload-Length", "999",
							"Upload-Limit", tLimitOther.header,
							"Content-Location", "/other",
							"Cache-Control", "no-store",
							"X-Foo", "bar",
						)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.lengthSent).Should(BeFalse())
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					// Interim responses cannot contain Upload-Complete, so it is ignored regardless of its value
					Entry("unrelated headers and Upload-Complete in 104",
						i104("Upload-Offset", "13", "Content-Location", "/other", "X-Foo", "bar", "Upload-Complete", "?1"),
						i104("Cache-Control", "no-store", "X-Bar", "baz", "Upload-Complete", "yes", "Upload-Complete", "")),
					Entry("Upload-Length in 104", i104("Upload-Length", "100")),
					Entry("Upload-Length in 104, not a number", i104("Upload-Length", "abc")),
					Entry("Upload-Length in 104, negative", i104("Upload-Length", "-1")),
					Entry("Upload-Length in 104, empty", i104("Upload-Length", "")),
					Entry("Upload-Length in 104, duplicated", i104("Upload-Length", "100", "Upload-Length", "100")),
					Entry("Upload-Length in 104, along with Upload-Offset", i104("Upload-Length", "12", "Upload-Offset", "15")),
				)
				// OnProgress is called on each 104 carrying Upload-Offset, and then on the final 2xx response.
				// 104 without Upload-Offset must not trigger it.
				DescribeTable("should call OnProgress with the new offset",
					func(expectCalls []int64, interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }

						_, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(calls).Should(Equal(expectCalls))
					},
					Entry("no 104", []int64{21}),
					Entry("one 104 without headers", []int64{21}, i104()),
					Entry("one 104 without Upload-Offset, with other headers", []int64{21},
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2")),
					Entry("one 104 with Upload-Offset", []int64{15, 21}, i104("Upload-Offset", "15")),
					Entry("one 104 with Upload-Offset +len(p)", []int64{21, 21}, i104("Upload-Offset", "21")),
					Entry("two consecutive 104 with the same Upload-Offset", []int64{15, 15, 21},
						i104("Upload-Offset", "15"), i104("Upload-Offset", "15")),
					Entry("104 with and without Upload-Offset interleaved", []int64{13, 17, 21},
						i104(), i104("Upload-Offset", "13"), i104("X-Foo", "bar"), i104("Upload-Offset", "17"), i104()),
				)
				It("should ignore other 1xx responses", func() {
					other := interimResponse{code: http.StatusEarlyHints, header: http.Header{
						"Location":        {"http://[::1/x"},
						"Upload-Limit":    {tBadLimit},
						"Upload-Offset":   {"1000"},
						"Upload-Complete": {"?1"},
						"Link":            {"</style.css>; rel=preload"},
					}}
					script.set(false,
						interimResponse{code: http.StatusProcessing, header: http.Header{"Upload-Offset": {"abc"}}},
						i104("Upload-Offset", "13"),
						other,
						i104("Upload-Offset", "17"),
						other,
					)
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					var calls []int64
					u.OnProgress = func(offset int64) { calls = append(calls, offset) }

					n, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					Ω(calls).Should(Equal([]int64{13, 17, 10 + int64(len(tData))}))
				})
				DescribeTable("should adopt the headers from 104",
					func(expectLoc string, expectLimits *Limits, expectOffsets []int64, interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }
						if expectLoc == "" { // location is not changed by 104
							expectLoc = srvMock.URL() + "/uploads/1"
						}

						n, err := u.Write(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(expectLoc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
						Ω(calls).Should(Equal(expectOffsets))
					},
					Entry("Upload-Limit",
						"", new(tLimitOther.limits), []int64{21},
						i104("Upload-Limit", tLimitOther.header)),
					Entry("absolute Location",
						"https://storage.example.com/uploads/2", new(tLimitSamples[0].limits), []int64{21},
						i104("Location", "https://storage.example.com/uploads/2")),
					Entry("relative Location",
						"/uploads/2", new(tLimitSamples[0].limits), []int64{21},
						i104("Location", "/uploads/2")),
					Entry("Upload-Offset",
						"", new(tLimitSamples[0].limits), []int64{15, 21},
						i104("Upload-Offset", "15")),
					Entry("all headers in one response",
						"/uploads/2", new(tLimitOther.limits), []int64{15, 21},
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2", "Upload-Offset", "15")),
					Entry("one header per response",
						"/uploads/2", new(tLimitOther.limits), []int64{15, 21},
						i104("Upload-Limit", tLimitOther.header), i104("Location", "/uploads/2"), i104("Upload-Offset", "15")),
					Entry("values replaced by the next responses",
						"/uploads/2", new(tLimitOther.limits), []int64{13, 15, 21},
						i104("Upload-Limit", tLimitSamples[2].header, "Location", "https://storage.example.com/uploads/2", "Upload-Offset", "13"),
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2", "Upload-Offset", "15")),
				)
			})
			Context("other", func() {
				It("should use DoRequest", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
					var calls []string
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						calls = append(calls, req.Method+" "+req.URL.String())
						return http.DefaultClient.Do(req)
					}
					u := newTestUpload("/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(calls).Should(Equal([]string{http.MethodPatch + " " + srvMock.URL() + "/uploads/1"}))
				})
				It("should pass the request with the upload's 1xx callback in httptrace", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
					var trace *httptrace.ClientTrace
					var on1xx func(int, textproto.MIMEHeader) error
					testClient.DoRequest = func(req *http.Request, cb func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						trace = httptrace.ContextClientTrace(req.Context())
						on1xx = cb
						return http.DefaultClient.Do(req)
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					_, err := u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(trace).ShouldNot(BeNil())
					Ω(trace.Got1xxResponse).ShouldNot(BeNil())
					Ω(on1xx).ShouldNot(BeNil())
					// Both callbacks are bound to the upload
					Ω(trace.Got1xxResponse(uploadResumptionSupportedStatusCode, textproto.MIMEHeader{"Upload-Offset": {"30"}})).Should(Succeed())
					Ω(u.Offset).Should(BeEquivalentTo(30))
					Ω(on1xx(uploadResumptionSupportedStatusCode, textproto.MIMEHeader{"Upload-Offset": {"40"}})).Should(Succeed())
					Ω(u.Offset).Should(BeEquivalentTo(40))
				})
			})
		})
		Context("error path", func() {
			Context("request", func() {
				It("should return (0, error) without sending a request if the upload is complete", func() {
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						Fail("unexpected request")
						return nil, nil
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					u.complete = true

					n, err := u.Write(tData)
					Ω(err).Should(MatchError(ContainSubstring("already complete")))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, error) without sending a request if the data does not fit the length",
					func(offset, length int64) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ContainSubstring("exceeds upload length")))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(offset))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("offset 0, length 0", int64(0), int64(0)),
					Entry("offset 0, length 10", int64(0), int64(10)),
					Entry("offset 95, length 100", int64(95), int64(100)),
					Entry("offset 100, length 100", int64(100), int64(100)),
				)
				DescribeTable("should return (0, limits error) without sending a request if the data violates the append limits",
					func(data []byte, limits *Limits) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)
						u.limits = limits

						n, err := u.Write(data)
						Ω(err).Should(MatchError(ErrLimitsViolation))
						Ω(tErrResponse(err)).Should(BeNil())
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(limits))
					},
					Entry("len(p)=0, min-append-size=5", nil, tAppendLimits(5, nil)),
					Entry("len(p)=3, min-append-size=5", tData[:3], tAppendLimits(5, nil)),
					Entry("len(p)=11, max-append-size=10", tData, tAppendLimits(0, new(int64(10)))),
					Entry("len(p)=11, max-append-size=0", tData, tAppendLimits(0, new(int64(0)))),
					Entry("len(p)=0, min-append-size=5, max-append-size=10", nil, tAppendLimits(5, new(int64(10)))),
					Entry("len(p)=3, min-append-size=5, max-append-size=10", tData[:3], tAppendLimits(5, new(int64(10)))),
					Entry("len(p)=11, min-append-size=5, max-append-size=10", tData, tAppendLimits(5, new(int64(10)))),
				)
				It("should return (0, error) without sending a request if the resumable location is nil (invalid case)", func() {
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						Fail("unexpected request")
						return nil, nil
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					u.resumableLocation = nil

					n, err := u.Write(tData)
					Ω(err).Should(MatchError(ContainSubstring("empty resumable location")))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(BeEmpty())
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, error) without sending a request if the offset is negative",
					func(data []byte) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", -1, 100)

						n, err := u.Write(data)
						Ω(err).Should(MatchError(ContainSubstring("negative offset")))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(-1))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
			})
			Context("request+response, no interim responses", func() {
				It("should return (0, upload not found error) on 404", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusNotFound)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).Should(MatchError(ErrUploadDoesNotExist))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusNotFound), HaveHTTPBody([]byte(tErrBody))))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, limits error) on 413",
					func(uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusRequestEntityTooLarge, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrLimitsViolation))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusRequestEntityTooLarge), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1"`, "?1"),
					Entry("no Upload-Complete", ""),
				)
				DescribeTable("should return (0, offsets not synced error) on 409 with or without Upload-Offset",
					func(uploadComplete, limit, offset string, expectOffset int64) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusConflict,
							"Upload-Offset", offset, "Upload-Complete", uploadComplete, "Upload-Limit", limit)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrOffsetsNotSynced))
						var re Error
						Ω(errors.As(err, &re)).Should(BeTrue())
						Ω(re.UploadOffset()).Should(Equal(expectOffset))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusConflict), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						// Upload-Limit in 409 is ignored
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1", no Upload-Limit`, "?1", "", "50", int64(50)),
					Entry("no Upload-Complete, no Upload-Limit", "", "", "50", int64(50)),
					Entry(`Upload-Complete "?1", correct Upload-Limit`, "?1", tLimitOther.header, "50", int64(50)),
					Entry("no Upload-Complete, correct Upload-Limit", "", tLimitOther.header, "50", int64(50)),
					Entry(`Upload-Complete "?1", no Upload-Offset`, "?1", "", "", int64(-1)),
					Entry("no Upload-Complete, no Upload-Offset", "", "", "", int64(-1)),
				)
				DescribeTable("should return (0, protocol error) on 409 with incorrect Upload-Offset",
					func(uploadComplete, offset string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusConflict, "Upload-Offset", offset, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusConflict), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1", Upload-Offset is not a number`, "?1", "abc"),
					Entry("no Upload-Complete, Upload-Offset is not a number", "", "abc"),
					Entry(`Upload-Complete "?1", Upload-Offset is negative`, "?1", "-1"),
					Entry("no Upload-Complete, Upload-Offset is negative", "", "-1"),
				)
				DescribeTable("should return (0, unexpected response error) on 4xx and 5xx",
					func(status int, uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(status, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`400, Upload-Complete "?1"`, http.StatusBadRequest, "?1"),
					Entry("400, no Upload-Complete", http.StatusBadRequest, ""),
					Entry(`403, Upload-Complete "?1"`, http.StatusForbidden, "?1"),
					Entry("403, no Upload-Complete", http.StatusForbidden, ""),
					Entry(`410, Upload-Complete "?1"`, http.StatusGone, "?1"),
					Entry("410, no Upload-Complete", http.StatusGone, ""),
					Entry(`500, Upload-Complete "?1"`, http.StatusInternalServerError, "?1"),
					Entry("500, no Upload-Complete", http.StatusInternalServerError, ""),
					Entry(`503, Upload-Complete "?1"`, http.StatusServiceUnavailable, "?1"),
					Entry("503, no Upload-Complete", http.StatusServiceUnavailable, ""),
				)
				DescribeTable("should return (0, unexpected response error) on 3xx with Location returned by HTTP client",
					func(status int) {
						// HTTP client returning the response as is, without any redirect handling
						testClient.Client = tDoFunc(func(req *http.Request) (*http.Response, error) {
							return http.DefaultTransport.RoundTrip(req)
						})
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(status,
							"Location", "/uploads/redirected", "Upload-Offset", "50", "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(
							HaveHTTPStatus(status),
							HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
							HaveHTTPBody([]byte(tErrBody)),
						))
						Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("301", http.StatusMovedPermanently),
					Entry("302", http.StatusFound),
					Entry("303", http.StatusSeeOther),
					Entry("307", http.StatusTemporaryRedirect),
					Entry("308", http.StatusPermanentRedirect),
				)
				DescribeTable("should return (0, unexpected response error) on 3xx with Location when redirects are disabled in http.Client",
					func(status int) {
						testClient.Client = &http.Client{
							CheckRedirect: func(*http.Request, []*http.Request) error {
								return http.ErrUseLastResponse
							},
						}
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(status,
							"Location", "/uploads/redirected", "Upload-Offset", "50", "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(
							HaveHTTPStatus(status),
							HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
							HaveHTTPBody([]byte(tErrBody)),
						))
						Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("301", http.StatusMovedPermanently),
					Entry("302", http.StatusFound),
					Entry("303", http.StatusSeeOther),
					Entry("307", http.StatusTemporaryRedirect),
					Entry("308", http.StatusPermanentRedirect),
				)
				It("should return (0, error) on connection loss", func() {
					script.set(true)
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).Should(HaveOccurred())
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (confirmed size, unexpected response error) on 4xx and 5xx",
					func(offset int64, delta, status int, uploadComplete string) {
						script.set(false, t104Offsets(offset, delta)...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(status, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(Equal(delta))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(delta)))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`offset 0, 104 Upload-Offset +5, 400, Upload-Complete "?1"`, int64(0), 5, http.StatusBadRequest, "?1"),
					Entry(`offset 0, 104 Upload-Offset +5, 400, Upload-Complete "?0"`, int64(0), 5, http.StatusBadRequest, "?0"),
					Entry(`offset 0, 104 Upload-Offset +5, 400, no Upload-Complete`, int64(0), 5, http.StatusBadRequest, ""),
					Entry(`offset 0, 104 Upload-Offset +5, 500, Upload-Complete "?1"`, int64(0), 5, http.StatusInternalServerError, "?1"),
					Entry(`offset 0, 104 Upload-Offset +5, 500, Upload-Complete "?0"`, int64(0), 5, http.StatusInternalServerError, "?0"),
					Entry(`offset 0, 104 Upload-Offset +5, 500, no Upload-Complete`, int64(0), 5, http.StatusInternalServerError, ""),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, Upload-Complete "?1"`, int64(0), 11, http.StatusBadRequest, "?1"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, Upload-Complete "?0"`, int64(0), 11, http.StatusBadRequest, "?0"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, no Upload-Complete`, int64(0), 11, http.StatusBadRequest, ""),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, Upload-Complete "?1"`, int64(0), 11, http.StatusInternalServerError, "?1"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, Upload-Complete "?0"`, int64(0), 11, http.StatusInternalServerError, "?0"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, no Upload-Complete`, int64(0), 11, http.StatusInternalServerError, ""),
					Entry(`offset 10, 104 Upload-Offset +5, 400, Upload-Complete "?1"`, int64(10), 5, http.StatusBadRequest, "?1"),
					Entry(`offset 10, 104 Upload-Offset +5, 400, Upload-Complete "?0"`, int64(10), 5, http.StatusBadRequest, "?0"),
					Entry(`offset 10, 104 Upload-Offset +5, 400, no Upload-Complete`, int64(10), 5, http.StatusBadRequest, ""),
					Entry(`offset 10, 104 Upload-Offset +5, 500, Upload-Complete "?1"`, int64(10), 5, http.StatusInternalServerError, "?1"),
					Entry(`offset 10, 104 Upload-Offset +5, 500, Upload-Complete "?0"`, int64(10), 5, http.StatusInternalServerError, "?0"),
					Entry(`offset 10, 104 Upload-Offset +5, 500, no Upload-Complete`, int64(10), 5, http.StatusInternalServerError, ""),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, Upload-Complete "?1"`, int64(10), 11, http.StatusBadRequest, "?1"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, Upload-Complete "?0"`, int64(10), 11, http.StatusBadRequest, "?0"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, no Upload-Complete`, int64(10), 11, http.StatusBadRequest, ""),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, Upload-Complete "?1"`, int64(10), 11, http.StatusInternalServerError, "?1"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, Upload-Complete "?0"`, int64(10), 11, http.StatusInternalServerError, "?0"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, no Upload-Complete`, int64(10), 11, http.StatusInternalServerError, ""),
				)
				DescribeTable("should return (0, protocol error) on incorrect Upload-Offset in 104",
					func(offset string) {
						script.set(false, i104("Upload-Offset", offset))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("not a number", "abc"),
					Entry("negative", "-1"),
					Entry("less than the offset", "9"),
					Entry("greater than length", "101"),
				)
				It("should return (confirmed size, error) on connection loss after 104", func() {
					script.set(true, i104("Upload-Offset", "15"))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).Should(HaveOccurred())
					Ω(n).Should(Equal(5))
					Ω(u.Offset).Should(BeEquivalentTo(15))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (confirmed size, protocol error) on incorrect headers in the next 104",
					func(kv ...string) {
						script.set(false,
							i104("Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
							i104(kv...),
						)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(Equal(5))
						Ω(u.Offset).Should(BeEquivalentTo(15))
						Ω(u.ResumableLocation()).Should(Equal("/uploads/2"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitOther.limits)))
					},
					Entry("empty Upload-Offset", "Upload-Offset", ""),
					Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
					Entry("decreased Upload-Offset", "Upload-Offset", "12"),
					Entry("negative Upload-Offset", "Upload-Offset", "-1"),
					Entry("Upload-Offset greater than length", "Upload-Offset", "101"),
					Entry("empty Upload-Limit", "Upload-Limit", ""),
					Entry("Upload-Limit is not a dictionary of integers", "Upload-Limit", tBadLimit),
					Entry("Upload-Limit with min-size > max-size", "Upload-Limit", "min-size=10, max-size=5"),
					Entry("Upload-Limit with negative value", "Upload-Limit", "max-size=-1"),
					Entry("empty Location", "Location", ""),
					Entry("Location is not a URL", "Location", "http://[::1/x"),
					Entry("all headers incorrect", "Upload-Offset", "abc", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"),
				)
				DescribeTable("should adopt the correct headers and return (confirmed size, protocol error) on correct and incorrect headers in one 104",
					func(expectOffset int64, expectLoc string, expectLimits *Limits, kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						if expectLoc == "" { // location is not changed by 104
							expectLoc = srvMock.URL() + "/uploads/1"
						}

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(BeEquivalentTo(expectOffset - 10))
						Ω(u.Offset).Should(BeEquivalentTo(expectOffset))
						Ω(u.ResumableLocation()).Should(Equal(expectLoc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("incorrect Upload-Offset",
						int64(10), "/uploads/2", new(tLimitOther.limits),
						"Upload-Offset", "abc", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
					Entry("incorrect Upload-Limit",
						int64(15), "/uploads/2", new(tLimitSamples[0].limits),
						"Upload-Offset", "15", "Upload-Limit", tBadLimit, "Location", "/uploads/2"),
					Entry("incorrect Location",
						int64(15), "", new(tLimitOther.limits),
						"Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "http://[::1/x"),
					Entry("only Upload-Offset is correct",
						int64(15), "", new(tLimitSamples[0].limits),
						"Upload-Offset", "15", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"),
					Entry("duplicated Upload-Offset",
						int64(10), "/uploads/2", new(tLimitOther.limits),
						"Upload-Offset", "15", "Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
				)
				It("should report all incorrect headers in one 104", func() {
					script.set(false, i104("Upload-Offset", "abc", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"))
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					_, err := u.Write(tData)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(err.Error()).Should(And(
						ContainSubstring(`header "Upload-Offset"`),
						ContainSubstring(`header "Upload-Limit"`),
						ContainSubstring(`header "Location"`),
					))
				})
				DescribeTable("should return (0, protocol error) on duplicated header in 104",
					func(key, value string) {
						script.set(false, i104(key, value, key, value))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil())
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("Upload-Offset", "Upload-Offset", "15"),
					Entry("Upload-Limit", "Upload-Limit", tLimitOther.header),
					Entry("Location", "Location", "/uploads/2"),
				)
				DescribeTable("should return (confirmed size, protocol error) on Upload-Offset beyond the upload length in the next 104",
					func(length int64, beyondOffset string) {
						// The first 104 offset is between the current offset and offset+len(p), the second one is beyond the length
						script.set(false, i104("Upload-Offset", "15"), i104("Upload-Offset", beyondOffset))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, length)

						n, err := u.Write(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(Equal(5))
						Ω(u.Offset).Should(BeEquivalentTo(15))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("length 21 (offset+len(p)), Upload-Offset 22", int64(21), "22"),
					Entry("length 100, Upload-Offset 101", int64(100), "101"),
					Entry("length 100, Upload-Offset 1000", int64(100), "1000"),
				)
			})
			Context("other", func() {
				It("should return (0, error returned by DoRequest)", func() {
					doErr := errors.New("boom")
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						return nil, doErr
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Write(tData)
					Ω(err).Should(MatchError(doErr))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
		})
	})

	Context("Finalize", func() {
		Context("happy path", func() {
			Context("request", func() {
				DescribeTable("should send PATCH to the absolute resumable location with the data and Upload-Complete=?1",
					func(data []byte, offset, length int64) {
						m := tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						if length >= 0 {
							m = m.Header("Upload-Length", expect.ToEqual(fmt.Sprint(length)))
						} else {
							m = m.Header("Upload-Length", expect.ToBeEmpty())
						}
						srvMock.AddMocks(m.
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						loc := srvMock.URL() + "/uploads/1"
						u := newTestUpload(loc, offset, length)

						n, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
						Ω(u.lengthSent).Should(Equal(length >= 0))
					},
					Entry("len(p)=0, offset 0, length -1", nil, int64(0), int64(-1)),
					Entry("len(p)=0, offset 0, length 0", nil, int64(0), int64(0)),
					Entry("len(p)=0, offset 0, length 100", nil, int64(0), int64(100)),
					Entry("len(p)=0, offset 10, length -1", nil, int64(10), int64(-1)),
					Entry("len(p)=0, offset 10, length 100", nil, int64(10), int64(100)),
					Entry("len(p)=11, offset 0, length -1", tData, int64(0), int64(-1)),
					Entry("len(p)=11, offset 0, length 100", tData, int64(0), int64(100)),
					Entry("len(p)=11, offset 0, length 11", tData, int64(0), int64(len(tData))),
					Entry("len(p)=11, offset 10, length -1", tData, int64(10), int64(-1)),
					Entry("len(p)=11, offset 10, length 100", tData, int64(10), int64(100)),
				)
				DescribeTable("should send PATCH to the relative resumable location with the data and Upload-Complete=?1",
					func(data []byte, offset, length int64) {
						m := tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data))))
						if length >= 0 {
							m = m.Header("Upload-Length", expect.ToEqual(fmt.Sprint(length)))
						} else {
							m = m.Header("Upload-Length", expect.ToBeEmpty())
						}
						srvMock.AddMocks(m.
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						loc := "/uploads/1"
						u := newTestUpload(loc, offset, length)

						n, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
						Ω(u.lengthSent).Should(Equal(length >= 0))
					},
					Entry("len(p)=0, offset 0, length -1", nil, int64(0), int64(-1)),
					Entry("len(p)=0, offset 0, length 0", nil, int64(0), int64(0)),
					Entry("len(p)=0, offset 0, length 100", nil, int64(0), int64(100)),
					Entry("len(p)=0, offset 10, length -1", nil, int64(10), int64(-1)),
					Entry("len(p)=0, offset 10, length 100", nil, int64(10), int64(100)),
					Entry("len(p)=11, offset 0, length -1", tData, int64(0), int64(-1)),
					Entry("len(p)=11, offset 0, length 100", tData, int64(0), int64(100)),
					Entry("len(p)=11, offset 10, length -1", tData, int64(10), int64(-1)),
					Entry("len(p)=11, offset 10, length 100", tData, int64(10), int64(100)),
				)
				DescribeTable("should send PATCH if the data fits the max append limit and ignore the other limits",
					func(data []byte, offset int64, limits *Limits) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding", "Upload-Length").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(offset))).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, -1)
						u.limits = limits

						n, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(script.receivedBodies()).Should(Equal([][]byte{append([]byte{}, data...)}))
					},
					Entry("len(p)=0, offset 0, append limits are not set", nil, int64(0), tAppendLimits(0, nil)),
					Entry("len(p)=0, offset 0, min-append-size=5", nil, int64(0), tAppendLimits(5, nil)),
					Entry("len(p)=0, offset 0, max-append-size=20", nil, int64(0), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=0, offset 0, min-append-size=5, max-append-size=20", nil, int64(0), tAppendLimits(5, new(int64(20)))),
					Entry("len(p)=0, offset 10, append limits are not set", nil, int64(10), tAppendLimits(0, nil)),
					Entry("len(p)=0, offset 10, min-append-size=5", nil, int64(10), tAppendLimits(5, nil)),
					Entry("len(p)=0, offset 10, max-append-size=20", nil, int64(10), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=0, offset 10, min-append-size=5, max-append-size=20", nil, int64(10), tAppendLimits(5, new(int64(20)))),
					Entry("len(p)=11, offset 0, append limits are not set", tData, int64(0), tAppendLimits(0, nil)),
					Entry("len(p)=11, offset 0, min-append-size=5", tData, int64(0), tAppendLimits(5, nil)),
					Entry("len(p)=11, offset 0, max-append-size=20", tData, int64(0), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=11, offset 0, min-append-size=5, max-append-size=20", tData, int64(0), tAppendLimits(5, new(int64(20)))),
					Entry("len(p)=11, offset 0, max-append-size=11", tData, int64(0), tAppendLimits(0, new(int64(11)))),
					Entry("len(p)=11, offset 10, append limits are not set", tData, int64(10), tAppendLimits(0, nil)),
					Entry("len(p)=11, offset 10, min-append-size=5", tData, int64(10), tAppendLimits(5, nil)),
					Entry("len(p)=11, offset 10, max-append-size=20", tData, int64(10), tAppendLimits(0, new(int64(20)))),
					Entry("len(p)=11, offset 10, min-append-size=5, max-append-size=20", tData, int64(10), tAppendLimits(5, new(int64(20)))),
				)
				DescribeTable("should send PATCH regardless the min append limit",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding", "Upload-Length").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual("10")).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)
						u.limits = tAppendLimits(20, nil)

						n, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
					},
					Entry("len(p)=0, min-append-size=20", nil),
					Entry("len(p)=11, min-append-size=20", tData),
				)
				DescribeTable("should not send Upload-Length if it has been already sent",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding", "Upload-Length").
							Header("Upload-Offset", expect.ToEqual("10")).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						u.lengthSent = true

						n, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(data)))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.lengthSent).Should(BeTrue())
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
				DescribeTable("should append ExtraHeaders",
					func(data []byte) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Offset", expect.ToEqual("10")).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(data)))).
							Header("Upload-Length", expect.ToEqual("100")).
							Header("X-Extra", expect.ToEqual("extra")).
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						testClient.ExtraHeaders = http.Header{"X-Extra": {"extra"}}
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						_, err := u.Finalize(data)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(u.client.ExtraHeaders).Should(Equal(http.Header{"X-Extra": {"extra"}}))
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
				It("should not send Content-Encoding even if the upload was created with it", func() {
					srvMock.AddMocks(
						tRequest(http.MethodPost, tUploadPath).
							Header("Content-Encoding", expect.ToEqual("gzip")).
							Reply(tReply(http.StatusCreated, "Location", "/uploads/1", "Upload-Limit", tLimitSamples[0].header)),
						tRequest(http.MethodPatch, "/uploads/1", "Content-Encoding").
							Header("Content-Type", expect.ToEqual("application/partial-upload")).
							Header("Upload-Complete", expect.ToEqual("?1")).
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1")),
					)
					u, err := testClient.InitiateUpload(-1, nil, "application/gzip", "gzip")
					Ω(err).ShouldNot(HaveOccurred())

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(script.receivedBodies()).Should(Equal([][]byte{{}, tData}))
				})
			})
			Context("request+response, no interim responses", func() {
				DescribeTable("should return (len(p), nil), advance the offset and complete the upload with finalized location on 2xx",
					func(offset, length int64, respDelta int) {
						var respOffset string
						if respDelta != -1 { // -1 means no Upload-Offset header
							respOffset = fmt.Sprint(offset + int64(respDelta))
						}
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
							"Upload-Offset", respOffset, "Upload-Complete", "?1", "Location", "https://cdn.example.com/files/1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/1"))
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
						Ω(u.Location()).Should(Equal("https://cdn.example.com/files/1"))
					},
					Entry("offset 0, length -1, no Upload-Offset", int64(0), int64(-1), -1),
					Entry("offset 0, length -1, Upload-Offset +len(p)", int64(0), int64(-1), 11),
					Entry("offset 0, length -1, Upload-Offset +5", int64(0), int64(-1), 5),
					Entry("offset 0, length 100, no Upload-Offset", int64(0), int64(100), -1),
					Entry("offset 0, length 100, Upload-Offset +len(p)", int64(0), int64(100), 11),
					Entry("offset 0, length 100, Upload-Offset +5", int64(0), int64(100), 5),
					Entry("offset 10, length -1, no Upload-Offset", int64(10), int64(-1), -1),
					Entry("offset 10, length -1, Upload-Offset +len(p)", int64(10), int64(-1), 11),
					Entry("offset 10, length -1, Upload-Offset +5", int64(10), int64(-1), 5),
					Entry("offset 10, length 100, no Upload-Offset", int64(10), int64(100), -1),
					Entry("offset 10, length 100, Upload-Offset +len(p)", int64(10), int64(100), 11),
					Entry("offset 10, length 100, Upload-Offset +5", int64(10), int64(100), 5),
				)
				It("should return (len(p), nil), advance the offset and complete the upload with finalized location on 2xx without Upload-Complete", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
						"Upload-Offset", "21", "Location", "https://cdn.example.com/files/1")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/1"))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should keep the finalized location on 2xx without Location",
					func(finalizedLocation string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Offset", "21", "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						u.finalizedLocation = finalizedLocation

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(Equal(finalizedLocation))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("empty finalized location", ""),
					Entry("non-empty finalized location", "https://cdn.example.com/files/old"),
				)
				DescribeTable("should not take the offset from Upload-Offset in 2xx",
					func(respOffset string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Offset", respOffset, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(Equal(10 + int64(len(tData))))
					},
					Entry("less than the new offset", "15"),
					Entry("less than the initial offset", "3"),
					Entry("greater than the new offset", "50"),
					Entry("greater than length", "1000"),
					Entry("negative", "-1"),
					Entry("not a number", "abc"),
				)
				It("should not be affected by other headers", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
						"Upload-Complete", "?1",
						"Upload-Length", "999",
						"Upload-Limit", tLimitOther.header,
						"Content-Location", "/other",
						"Cache-Control", "no-store",
						"X-Foo", "bar",
					)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (len(p), nil), advance the offset and complete the upload on 2xx with Upload-Complete=?1",
					func(offset, length int64, deltas ...int) {
						script.set(false, t104Offsets(offset, deltas...)...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
						// OnProgress is called on each 104 with Upload-Offset, and then on the final response
						var expectCalls []int64
						for _, d := range deltas {
							if d != -1 {
								expectCalls = append(expectCalls, offset+int64(d))
							}
						}
						expectCalls = append(expectCalls, offset+int64(len(tData)))
						Ω(calls).Should(Equal(expectCalls))
					},
					Entry("offset 0, length -1, one 104 without Upload-Offset", int64(0), int64(-1), -1),
					Entry("offset 0, length -1, one 104 with Upload-Offset +5", int64(0), int64(-1), 5),
					Entry("offset 0, length -1, one 104 with Upload-Offset +len(p)", int64(0), int64(-1), 11),
					Entry("offset 0, length -1, three 104 without Upload-Offset", int64(0), int64(-1), -1, -1, -1),
					Entry("offset 0, length -1, three 104 with Upload-Offset < +len(p)", int64(0), int64(-1), 2, 5, 8),
					Entry("offset 0, length -1, three 104 with Upload-Offset up to +len(p)", int64(0), int64(-1), 3, 7, 11),
					Entry("offset 0, length 100, one 104 without Upload-Offset", int64(0), int64(100), -1),
					Entry("offset 0, length 100, one 104 with Upload-Offset +5", int64(0), int64(100), 5),
					Entry("offset 0, length 100, one 104 with Upload-Offset +len(p)", int64(0), int64(100), 11),
					Entry("offset 0, length 100, three 104 without Upload-Offset", int64(0), int64(100), -1, -1, -1),
					Entry("offset 0, length 100, three 104 with Upload-Offset < +len(p)", int64(0), int64(100), 2, 5, 8),
					Entry("offset 0, length 100, three 104 with Upload-Offset up to +len(p)", int64(0), int64(100), 3, 7, 11),
					Entry("offset 10, length -1, one 104 without Upload-Offset", int64(10), int64(-1), -1),
					Entry("offset 10, length -1, one 104 with Upload-Offset +5", int64(10), int64(-1), 5),
					Entry("offset 10, length -1, one 104 with Upload-Offset +len(p)", int64(10), int64(-1), 11),
					Entry("offset 10, length -1, three 104 without Upload-Offset", int64(10), int64(-1), -1, -1, -1),
					Entry("offset 10, length -1, three 104 with Upload-Offset < +len(p)", int64(10), int64(-1), 2, 5, 8),
					Entry("offset 10, length -1, three 104 with Upload-Offset up to +len(p)", int64(10), int64(-1), 3, 7, 11),
					Entry("offset 10, length 100, one 104 without Upload-Offset", int64(10), int64(100), -1),
					Entry("offset 10, length 100, one 104 with Upload-Offset +5", int64(10), int64(100), 5),
					Entry("offset 10, length 100, one 104 with Upload-Offset +len(p)", int64(10), int64(100), 11),
					Entry("offset 10, length 100, three 104 without Upload-Offset", int64(10), int64(100), -1, -1, -1),
					Entry("offset 10, length 100, three 104 with Upload-Offset < +len(p)", int64(10), int64(100), 2, 5, 8),
					Entry("offset 10, length 100, three 104 with Upload-Offset up to +len(p)", int64(10), int64(100), 3, 7, 11),
					// One 104 with incremented Upload-Offset, one 104 with the same Upload-Offset
					Entry("offset 0, length -1, two 104 with the same Upload-Offset", int64(0), int64(-1), 5, 5),
					Entry("offset 0, length 100, two 104 with the same Upload-Offset", int64(0), int64(100), 5, 5),
					Entry("offset 10, length -1, two 104 with the same Upload-Offset", int64(10), int64(-1), 5, 5),
					Entry("offset 10, length 100, two 104 with the same Upload-Offset", int64(10), int64(100), 5, 5),
				)
				It("should return (len(p), nil), advance the offset and complete the upload on 104 and 2xx without Upload-Complete", func() {
					script.set(false, i104("Upload-Offset", "15"))
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					var calls []int64
					u.OnProgress = func(offset int64) { calls = append(calls, offset) }

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					Ω(calls).Should(Equal([]int64{15, 10 + int64(len(tData))}))
				})
				DescribeTable("should not be affected by other headers",
					func(interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK,
							"Upload-Complete", "?1",
							"Upload-Length", "999",
							"Upload-Limit", tLimitOther.header,
							"Content-Location", "/other",
							"Cache-Control", "no-store",
							"X-Foo", "bar",
						)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.lengthSent).Should(BeFalse())
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					// Interim responses cannot contain Upload-Complete, so it is ignored regardless of its value
					Entry("unrelated headers and Upload-Complete in 104",
						i104("Upload-Offset", "13", "Content-Location", "/other", "X-Foo", "bar", "Upload-Complete", "?0"),
						i104("Cache-Control", "no-store", "X-Bar", "baz", "Upload-Complete", "yes", "Upload-Complete", "")),
					Entry("Upload-Length in 104", i104("Upload-Length", "100")),
					Entry("Upload-Length in 104, not a number", i104("Upload-Length", "abc")),
					Entry("Upload-Length in 104, negative", i104("Upload-Length", "-1")),
					Entry("Upload-Length in 104, empty", i104("Upload-Length", "")),
					Entry("Upload-Length in 104, duplicated", i104("Upload-Length", "100", "Upload-Length", "100")),
					Entry("Upload-Length in 104, along with Upload-Offset", i104("Upload-Length", "12", "Upload-Offset", "15")),
				)
				// OnProgress is called on each 104 carrying Upload-Offset, and then on the final 2xx response.
				// 104 without Upload-Offset must not trigger it.
				DescribeTable("should call OnProgress with the new offset",
					func(expectCalls []int64, interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }

						_, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(calls).Should(Equal(expectCalls))
					},
					Entry("no 104", []int64{21}),
					Entry("one 104 without headers", []int64{21}, i104()),
					Entry("one 104 without Upload-Offset, with other headers", []int64{21},
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2")),
					Entry("one 104 with Upload-Offset", []int64{15, 21}, i104("Upload-Offset", "15")),
					Entry("one 104 with Upload-Offset +len(p)", []int64{21, 21}, i104("Upload-Offset", "21")),
					Entry("two consecutive 104 with the same Upload-Offset", []int64{15, 15, 21},
						i104("Upload-Offset", "15"), i104("Upload-Offset", "15")),
					Entry("104 with and without Upload-Offset interleaved", []int64{13, 17, 21},
						i104(), i104("Upload-Offset", "13"), i104("X-Foo", "bar"), i104("Upload-Offset", "17"), i104()),
				)
				It("should ignore other 1xx responses", func() {
					other := interimResponse{code: http.StatusEarlyHints, header: http.Header{
						"Location":        {"http://[::1/x"},
						"Upload-Limit":    {tBadLimit},
						"Upload-Offset":   {"1000"},
						"Upload-Complete": {"yes"},
						"Link":            {"</style.css>; rel=preload"},
					}}
					script.set(false,
						interimResponse{code: http.StatusProcessing, header: http.Header{"Upload-Offset": {"abc"}}},
						i104("Upload-Offset", "13"),
						other,
						i104("Upload-Offset", "17"),
						other,
					)
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					var calls []int64
					u.OnProgress = func(offset int64) { calls = append(calls, offset) }

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					Ω(calls).Should(Equal([]int64{13, 17, 10 + int64(len(tData))}))
				})
				DescribeTable("should adopt the headers from 104",
					func(expectLoc string, expectLimits *Limits, expectOffsets []int64, interim ...interimResponse) {
						script.set(false, interim...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)
						var calls []int64
						u.OnProgress = func(offset int64) { calls = append(calls, offset) }
						if expectLoc == "" { // location is not changed by 104
							expectLoc = srvMock.URL() + "/uploads/1"
						}

						n, err := u.Finalize(tData)
						Ω(err).ShouldNot(HaveOccurred())
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(expectLoc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(expectLimits))
						Ω(calls).Should(Equal(expectOffsets))
					},
					Entry("Upload-Limit",
						"", new(tLimitOther.limits), []int64{21},
						i104("Upload-Limit", tLimitOther.header)),
					Entry("absolute Location",
						"https://storage.example.com/uploads/2", new(tLimitSamples[0].limits), []int64{21},
						i104("Location", "https://storage.example.com/uploads/2")),
					Entry("relative Location",
						"/uploads/2", new(tLimitSamples[0].limits), []int64{21},
						i104("Location", "/uploads/2")),
					Entry("Upload-Offset",
						"", new(tLimitSamples[0].limits), []int64{15, 21},
						i104("Upload-Offset", "15")),
					Entry("all headers in one response",
						"/uploads/2", new(tLimitOther.limits), []int64{15, 21},
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2", "Upload-Offset", "15")),
					Entry("one header per response",
						"/uploads/2", new(tLimitOther.limits), []int64{15, 21},
						i104("Upload-Limit", tLimitOther.header), i104("Location", "/uploads/2"), i104("Upload-Offset", "15")),
					Entry("values replaced by the next responses",
						"/uploads/2", new(tLimitOther.limits), []int64{13, 15, 21},
						i104("Upload-Limit", tLimitSamples[2].header, "Location", "https://storage.example.com/uploads/2", "Upload-Offset", "13"),
						i104("Upload-Limit", tLimitOther.header, "Location", "/uploads/2", "Upload-Offset", "15")),
				)
			})
			Context("other", func() {
				It("should use DoRequest", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
					var calls []string
					testClient.DoRequest = func(req *http.Request, _ func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						calls = append(calls, req.Method+" "+req.URL.String())
						return http.DefaultClient.Do(req)
					}
					u := newTestUpload("/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(n).Should(Equal(len(tData)))
					Ω(calls).Should(Equal([]string{http.MethodPatch + " " + srvMock.URL() + "/uploads/1"}))
				})
				It("should pass the request with the upload's 1xx callback in httptrace", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
					var trace *httptrace.ClientTrace
					var on1xx func(int, textproto.MIMEHeader) error
					testClient.DoRequest = func(req *http.Request, cb func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						trace = httptrace.ContextClientTrace(req.Context())
						on1xx = cb
						return http.DefaultClient.Do(req)
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					_, err := u.Finalize(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(trace).ShouldNot(BeNil())
					Ω(trace.Got1xxResponse).ShouldNot(BeNil())
					Ω(on1xx).ShouldNot(BeNil())
					// Both callbacks are bound to the upload
					Ω(trace.Got1xxResponse(uploadResumptionSupportedStatusCode, textproto.MIMEHeader{"Upload-Offset": {"30"}})).Should(Succeed())
					Ω(u.Offset).Should(BeEquivalentTo(30))
					Ω(on1xx(uploadResumptionSupportedStatusCode, textproto.MIMEHeader{"Upload-Offset": {"40"}})).Should(Succeed())
					Ω(u.Offset).Should(BeEquivalentTo(40))
				})
			})
		})
		Context("error path", func() {
			Context("request", func() {
				It("should return (0, error) without sending a request if the upload is complete", func() {
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						Fail("unexpected request")
						return nil, nil
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					u.complete = true

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ContainSubstring("already complete")))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, error) without sending a request if the data does not fit the length",
					func(offset, length int64) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, length)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ContainSubstring("exceeds upload length")))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(offset))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("offset 0, length 0", int64(0), int64(0)),
					Entry("offset 0, length 10", int64(0), int64(10)),
					Entry("offset 95, length 100", int64(95), int64(100)),
					Entry("offset 100, length 100", int64(100), int64(100)),
				)
				DescribeTable("should return (0, limits error) without sending a request if the data violates the max append limit",
					func(limits *Limits) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)
						u.limits = limits

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrLimitsViolation))
						Ω(tErrResponse(err)).Should(BeNil())
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(-1))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(limits))
					},
					Entry("len(p)=11, max-append-size=10", tAppendLimits(0, new(int64(10)))),
					Entry("len(p)=11, max-append-size=0", tAppendLimits(0, new(int64(0)))),
					Entry("len(p)=11, min-append-size=5, max-append-size=10", tAppendLimits(5, new(int64(10)))),
				)
				It("should return (0, error) without sending a request if the resumable location is nil (invalid case)", func() {
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						Fail("unexpected request")
						return nil, nil
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
					u.resumableLocation = nil

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ContainSubstring("empty resumable location")))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(BeEmpty())
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, error) without sending a request if the offset is negative",
					func(data []byte) {
						testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
							Fail("unexpected request")
							return nil, nil
						}
						u := newTestUpload(srvMock.URL()+"/uploads/1", -1, 100)

						n, err := u.Finalize(data)
						Ω(err).Should(MatchError(ContainSubstring("negative offset")))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(-1))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("len(p)=0", nil),
					Entry("len(p)=11", tData),
				)
			})
			Context("request+response, no interim responses", func() {
				It("should return (len(p), protocol error) and complete the upload on 2xx with Upload-Complete=?0", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
						Reply(tReply(http.StatusOK, "Upload-Complete", "?0", "Location", "https://cdn.example.com/files/1")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody([]byte(tErrBody))))
					Ω(n).Should(Equal(len(tData)))
					// Location is not processed
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (len(p), protocol error) and complete the upload on 2xx with incorrect Location",
					func(finalizedLocation string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusOK, "Upload-Complete", "?1", "Location", "http://[::1/x")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						u.finalizedLocation = finalizedLocation

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(Equal(len(tData)))
						Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(Equal(finalizedLocation))
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeTrue())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("empty finalized location", ""),
					Entry("non-empty finalized location", "https://cdn.example.com/files/old"),
				)
				It("should return (0, upload not found error) on 404", func() {
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusNotFound)))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ErrUploadDoesNotExist))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusNotFound), HaveHTTPBody([]byte(tErrBody))))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (0, limits error) on 413",
					func(uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusRequestEntityTooLarge, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrLimitsViolation))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusRequestEntityTooLarge), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1"`, "?1"),
					Entry("no Upload-Complete", ""),
				)
				DescribeTable("should return (0, offsets not synced error) on 409 with or without Upload-Offset",
					func(uploadComplete, limit, offset string, expectOffset int64) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusConflict,
							"Upload-Offset", offset, "Upload-Complete", uploadComplete, "Upload-Limit", limit)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrOffsetsNotSynced))
						var re Error
						Ω(errors.As(err, &re)).Should(BeTrue())
						Ω(re.UploadOffset()).Should(Equal(expectOffset))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusConflict), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						// Upload-Limit in 409 is ignored
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1", no Upload-Limit`, "?1", "", "50", int64(50)),
					Entry("no Upload-Complete, no Upload-Limit", "", "", "50", int64(50)),
					Entry(`Upload-Complete "?1", correct Upload-Limit`, "?1", tLimitOther.header, "50", int64(50)),
					Entry("no Upload-Complete, correct Upload-Limit", "", tLimitOther.header, "50", int64(50)),
					Entry(`Upload-Complete "?1", no Upload-Offset`, "?1", "", "", int64(-1)),
					Entry("no Upload-Complete, no Upload-Offset", "", "", "", int64(-1)),
				)
				DescribeTable("should return (0, protocol error) on 409 with incorrect Upload-Offset",
					func(uploadComplete, offset string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(http.StatusConflict, "Upload-Offset", offset, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusConflict), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`Upload-Complete "?1", Upload-Offset is not a number`, "?1", "abc"),
					Entry("no Upload-Complete, Upload-Offset is not a number", "", "abc"),
					Entry(`Upload-Complete "?1", Upload-Offset is negative`, "?1", "-1"),
					Entry("no Upload-Complete, Upload-Offset is negative", "", "-1"),
				)
				DescribeTable("should return (0, unexpected response error) on 4xx and 5xx",
					func(status int, uploadComplete string) {
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(status, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`400, Upload-Complete "?1"`, http.StatusBadRequest, "?1"),
					Entry("400, no Upload-Complete", http.StatusBadRequest, ""),
					Entry(`403, Upload-Complete "?1"`, http.StatusForbidden, "?1"),
					Entry("403, no Upload-Complete", http.StatusForbidden, ""),
					Entry(`410, Upload-Complete "?1"`, http.StatusGone, "?1"),
					Entry("410, no Upload-Complete", http.StatusGone, ""),
					Entry(`500, Upload-Complete "?1"`, http.StatusInternalServerError, "?1"),
					Entry("500, no Upload-Complete", http.StatusInternalServerError, ""),
					Entry(`503, Upload-Complete "?1"`, http.StatusServiceUnavailable, "?1"),
					Entry("503, no Upload-Complete", http.StatusServiceUnavailable, ""),
				)
				DescribeTable("should return (0, unexpected response error) on 3xx with Location returned by HTTP client",
					func(status int) {
						// HTTP client returning the response as is, without any redirect handling
						testClient.Client = tDoFunc(func(req *http.Request) (*http.Response, error) {
							return http.DefaultTransport.RoundTrip(req)
						})
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(status,
							"Location", "/uploads/redirected", "Upload-Offset", "50")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(
							HaveHTTPStatus(status),
							HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
							HaveHTTPBody([]byte(tErrBody)),
						))
						Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty()) // Location in 3xx is not the finalized location
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("301", http.StatusMovedPermanently),
					Entry("302", http.StatusFound),
					Entry("303", http.StatusSeeOther),
					Entry("307", http.StatusTemporaryRedirect),
					Entry("308", http.StatusPermanentRedirect),
				)
				DescribeTable("should return (0, unexpected response error) on 3xx with Location when redirects are disabled in http.Client",
					func(status int) {
						testClient.Client = &http.Client{
							CheckRedirect: func(*http.Request, []*http.Request) error {
								return http.ErrUseLastResponse
							},
						}
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(status,
							"Location", "/uploads/redirected", "Upload-Offset", "50")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(
							HaveHTTPStatus(status),
							HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
							HaveHTTPBody([]byte(tErrBody)),
						))
						Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty()) // Location in 3xx is not the finalized location
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("301", http.StatusMovedPermanently),
					Entry("302", http.StatusFound),
					Entry("303", http.StatusSeeOther),
					Entry("307", http.StatusTemporaryRedirect),
					Entry("308", http.StatusPermanentRedirect),
				)
				It("should return (0, error) on connection loss", func() {
					script.set(true)
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(HaveOccurred())
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
			Context("request+response+interim responses", func() {
				DescribeTable("should return (confirmed size, unexpected response error) on 4xx and 5xx",
					func(offset int64, delta, status int, uploadComplete string) {
						script.set(false, t104Offsets(offset, delta)...)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
							Reply(tReply(status, "Upload-Complete", uploadComplete)))
						u := newTestUpload(srvMock.URL()+"/uploads/1", offset, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrUnexpectedResponse))
						Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(status), HaveHTTPBody([]byte(tErrBody))))
						Ω(n).Should(Equal(delta))
						Ω(u.Offset).Should(BeEquivalentTo(offset + int64(delta)))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(Equal(uploadComplete == "?1"))
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry(`offset 0, 104 Upload-Offset +5, 400, Upload-Complete "?1"`, int64(0), 5, http.StatusBadRequest, "?1"),
					Entry(`offset 0, 104 Upload-Offset +5, 400, Upload-Complete "?0"`, int64(0), 5, http.StatusBadRequest, "?0"),
					Entry(`offset 0, 104 Upload-Offset +5, 400, no Upload-Complete`, int64(0), 5, http.StatusBadRequest, ""),
					Entry(`offset 0, 104 Upload-Offset +5, 500, Upload-Complete "?1"`, int64(0), 5, http.StatusInternalServerError, "?1"),
					Entry(`offset 0, 104 Upload-Offset +5, 500, Upload-Complete "?0"`, int64(0), 5, http.StatusInternalServerError, "?0"),
					Entry(`offset 0, 104 Upload-Offset +5, 500, no Upload-Complete`, int64(0), 5, http.StatusInternalServerError, ""),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, Upload-Complete "?1"`, int64(0), 11, http.StatusBadRequest, "?1"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, Upload-Complete "?0"`, int64(0), 11, http.StatusBadRequest, "?0"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 400, no Upload-Complete`, int64(0), 11, http.StatusBadRequest, ""),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, Upload-Complete "?1"`, int64(0), 11, http.StatusInternalServerError, "?1"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, Upload-Complete "?0"`, int64(0), 11, http.StatusInternalServerError, "?0"),
					Entry(`offset 0, 104 Upload-Offset +len(p), 500, no Upload-Complete`, int64(0), 11, http.StatusInternalServerError, ""),
					Entry(`offset 10, 104 Upload-Offset +5, 400, Upload-Complete "?1"`, int64(10), 5, http.StatusBadRequest, "?1"),
					Entry(`offset 10, 104 Upload-Offset +5, 400, Upload-Complete "?0"`, int64(10), 5, http.StatusBadRequest, "?0"),
					Entry(`offset 10, 104 Upload-Offset +5, 400, no Upload-Complete`, int64(10), 5, http.StatusBadRequest, ""),
					Entry(`offset 10, 104 Upload-Offset +5, 500, Upload-Complete "?1"`, int64(10), 5, http.StatusInternalServerError, "?1"),
					Entry(`offset 10, 104 Upload-Offset +5, 500, Upload-Complete "?0"`, int64(10), 5, http.StatusInternalServerError, "?0"),
					Entry(`offset 10, 104 Upload-Offset +5, 500, no Upload-Complete`, int64(10), 5, http.StatusInternalServerError, ""),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, Upload-Complete "?1"`, int64(10), 11, http.StatusBadRequest, "?1"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, Upload-Complete "?0"`, int64(10), 11, http.StatusBadRequest, "?0"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 400, no Upload-Complete`, int64(10), 11, http.StatusBadRequest, ""),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, Upload-Complete "?1"`, int64(10), 11, http.StatusInternalServerError, "?1"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, Upload-Complete "?0"`, int64(10), 11, http.StatusInternalServerError, "?0"),
					Entry(`offset 10, 104 Upload-Offset +len(p), 500, no Upload-Complete`, int64(10), 11, http.StatusInternalServerError, ""),
				)
				DescribeTable("should return (0, protocol error) on incorrect Upload-Offset in 104",
					func(offset string) {
						script.set(false, i104("Upload-Offset", offset))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("not a number", "abc"),
					Entry("negative", "-1"),
					Entry("less than the offset", "9"),
					Entry("greater than length", "101"),
				)
				It("should return (len(p), protocol error) and complete the upload on 104 and 2xx with Upload-Complete=?0", func() {
					script.set(false, i104("Upload-Offset", "15"))
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
						Reply(tReply(http.StatusOK, "Upload-Complete", "?0")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(tErrResponse(err)).Should(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody([]byte(tErrBody))))
					Ω(n).Should(Equal(len(tData)))
					Ω(u.Offset).Should(BeEquivalentTo(10 + int64(len(tData))))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				It("should return (confirmed size, error) on connection loss after 104", func() {
					script.set(true, i104("Upload-Offset", "15"))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(HaveOccurred())
					Ω(n).Should(Equal(5))
					Ω(u.Offset).Should(BeEquivalentTo(15))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
				DescribeTable("should return (confirmed size, protocol error) on incorrect headers in the next 104",
					func(kv ...string) {
						script.set(false,
							i104("Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
							i104(kv...),
						)
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(Equal(5))
						Ω(u.Offset).Should(BeEquivalentTo(15))
						Ω(u.ResumableLocation()).Should(Equal("/uploads/2"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitOther.limits)))
					},
					Entry("empty Upload-Offset", "Upload-Offset", ""),
					Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
					Entry("decreased Upload-Offset", "Upload-Offset", "12"),
					Entry("negative Upload-Offset", "Upload-Offset", "-1"),
					Entry("Upload-Offset greater than length", "Upload-Offset", "101"),
					Entry("empty Upload-Limit", "Upload-Limit", ""),
					Entry("Upload-Limit is not a dictionary of integers", "Upload-Limit", tBadLimit),
					Entry("Upload-Limit with min-size > max-size", "Upload-Limit", "min-size=10, max-size=5"),
					Entry("Upload-Limit with negative value", "Upload-Limit", "max-size=-1"),
					Entry("empty Location", "Location", ""),
					Entry("Location is not a URL", "Location", "http://[::1/x"),
					Entry("all headers incorrect", "Upload-Offset", "abc", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"),
				)
				DescribeTable("should adopt the correct headers and return (confirmed size, protocol error) on correct and incorrect headers in one 104",
					func(expectOffset int64, expectLoc string, expectLimits *Limits, kv ...string) {
						script.set(false, i104(kv...))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
						if expectLoc == "" { // location is not changed by 104
							expectLoc = srvMock.URL() + "/uploads/1"
						}

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(BeEquivalentTo(expectOffset - 10))
						Ω(u.Offset).Should(BeEquivalentTo(expectOffset))
						Ω(u.ResumableLocation()).Should(Equal(expectLoc))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(expectLimits))
					},
					Entry("incorrect Upload-Offset",
						int64(10), "/uploads/2", new(tLimitOther.limits),
						"Upload-Offset", "abc", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
					Entry("incorrect Upload-Limit",
						int64(15), "/uploads/2", new(tLimitSamples[0].limits),
						"Upload-Offset", "15", "Upload-Limit", tBadLimit, "Location", "/uploads/2"),
					Entry("incorrect Location",
						int64(15), "", new(tLimitOther.limits),
						"Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "http://[::1/x"),
					Entry("only Upload-Offset is correct",
						int64(15), "", new(tLimitSamples[0].limits),
						"Upload-Offset", "15", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"),
					Entry("duplicated Upload-Offset",
						int64(10), "/uploads/2", new(tLimitOther.limits),
						"Upload-Offset", "15", "Upload-Offset", "15", "Upload-Limit", tLimitOther.header, "Location", "/uploads/2"),
				)
				It("should report all incorrect headers in one 104", func() {
					script.set(false, i104("Upload-Offset", "abc", "Upload-Limit", tBadLimit, "Location", "http://[::1/x"))
					srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					_, err := u.Finalize(tData)
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(err.Error()).Should(And(
						ContainSubstring(`header "Upload-Offset"`),
						ContainSubstring(`header "Upload-Limit"`),
						ContainSubstring(`header "Location"`),
					))
				})
				DescribeTable("should return (0, protocol error) on duplicated header in 104",
					func(key, value string) {
						script.set(false, i104(key, value, key, value))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil())
						Ω(n).Should(BeZero())
						Ω(u.Offset).Should(BeEquivalentTo(10))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(100))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("Upload-Offset", "Upload-Offset", "15"),
					Entry("Upload-Limit", "Upload-Limit", tLimitOther.header),
					Entry("Location", "Location", "/uploads/2"),
				)
				DescribeTable("should return (confirmed size, protocol error) on Upload-Offset beyond the upload length in the next 104",
					func(length int64, beyondOffset string) {
						// The first 104 offset is between the current offset and offset+len(p), the second one is beyond the length
						script.set(false, i104("Upload-Offset", "15"), i104("Upload-Offset", beyondOffset))
						srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
						u := newTestUpload(srvMock.URL()+"/uploads/1", 10, length)

						n, err := u.Finalize(tData)
						Ω(err).Should(MatchError(ErrProtocol))
						Ω(tErrResponse(err)).Should(BeNil()) // not caused by the final response
						Ω(n).Should(Equal(5))
						Ω(u.Offset).Should(BeEquivalentTo(15))
						Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
						Ω(u.FinalizedLocation()).Should(BeEmpty())
						Ω(u.length).Should(BeEquivalentTo(length))
						Ω(u.complete).Should(BeFalse())
						Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
					},
					Entry("length 21 (offset+len(p)), Upload-Offset 22", int64(21), "22"),
					Entry("length 100, Upload-Offset 101", int64(100), "101"),
					Entry("length 100, Upload-Offset 1000", int64(100), "1000"),
				)
			})
			Context("other", func() {
				It("should return (0, error returned by DoRequest)", func() {
					doErr := errors.New("boom")
					testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
						return nil, doErr
					}
					u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)

					n, err := u.Finalize(tData)
					Ω(err).Should(MatchError(doErr))
					Ω(n).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(Equal(new(tLimitSamples[0].limits)))
				})
			})
		})
	})

	Context("Sync", func() {
		// newSyncUpload returns the upload with arbitrary state, that differs from the state reported by the server
		newSyncUpload := func(loc string) *Upload {
			u := newTestUpload(loc, 7, 50)
			u.complete = true
			u.limits = new(tLimitSamples[1].limits)
			u.finalizedLocation = "https://cdn.example.com/files/old"
			u.OnProgress = func(int64) { Fail("OnProgress must not be called") }
			return u
		}

		Context("happy path", func() {
			DescribeTable("should adopt the upload state from 2xx with Upload-Offset and return (new offset, nil) for the absolute location",
				func(uploadComplete, length string, lim *limitSample) {
					var limitHeader string
					var expectLimits *Limits
					if lim != nil {
						limitHeader = lim.header
						expectLimits = new(lim.limits)
					}
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK,
						"Upload-Offset", "10", "Upload-Complete", uploadComplete, "Upload-Length", length, "Upload-Limit", limitHeader)))
					loc := srvMock.URL() + "/uploads/1"
					u := newSyncUpload(loc)
					expectLength := -1
					if length != "" {
						expectLength = 100
					}

					offset, err := u.Sync()
					Ω(err).ShouldNot(HaveOccurred())
					Ω(offset).Should(BeEquivalentTo(10))
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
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
			DescribeTable("should adopt the upload state from 2xx with Upload-Offset and return (new offset, nil) for the relative location",
				func(uploadComplete, length string, lim *limitSample) {
					var limitHeader string
					var expectLimits *Limits
					if lim != nil {
						limitHeader = lim.header
						expectLimits = new(lim.limits)
					}
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK,
						"Upload-Offset", "10", "Upload-Complete", uploadComplete, "Upload-Length", length, "Upload-Limit", limitHeader)))
					loc := "/uploads/1"
					u := newSyncUpload(loc)
					expectLength := -1
					if length != "" {
						expectLength = 100
					}

					offset, err := u.Sync()
					Ω(err).ShouldNot(HaveOccurred())
					Ω(offset).Should(BeEquivalentTo(10))
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(expectLength))
					Ω(u.complete).Should(Equal(uploadComplete == "?1"))
					Ω(u.limits).Should(Equal(expectLimits))
					Ω(u.lengthSent).Should(Equal(length != "")) // length reported by the server cannot be changed
				},
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit ""`, "", "", nil),
			)
			DescribeTable("should use GetUploadMethod or HEAD if it is empty",
				func(getUploadMethod, expectMethod string) {
					srvMock.AddMocks(tRequest(expectMethod, "/uploads/1").Reply(tReply(http.StatusOK, "Upload-Offset", "10")))
					testClient.GetUploadMethod = getUploadMethod
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).ShouldNot(HaveOccurred())
					Ω(offset).Should(BeEquivalentTo(10))
				},
				Entry("empty", "", http.MethodHead),
				Entry("GET", http.MethodGet, http.MethodGet),
			)
			DescribeTable("should request the absolute location resolved against the endpoint and keep it as is in the upload",
				func(endpointPath, loc, expectPath string) {
					loc = srvMock.URL() + loc
					srvMock.AddMocks(tRequest(http.MethodHead, expectPath).Reply(tReply(http.StatusOK, "Upload-Offset", "10")))
					endpoint, err := url.Parse(srvMock.URL() + endpointPath)
					Ω(err).ShouldNot(HaveOccurred())
					testClient.endpoint = endpoint
					u := newTestUpload(loc, 0, -1)

					offset, err := u.Sync()
					Ω(err).ShouldNot(HaveOccurred())
					Ω(offset).Should(BeEquivalentTo(10))
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(-1))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
					Ω(u.ResumableLocation()).Should(Equal(loc))
				},
				Entry(`endpoint "/uploads"`, tUploadPath, "/files/1", "/files/1"),
				Entry(`endpoint "/uploads/"`, tUploadPath+"/", "/files/1", "/files/1"),
			)
			DescribeTable("should request the relative location resolved against the endpoint and keep it as is in the upload",
				func(endpointPath, loc, expectPath string) {
					srvMock.AddMocks(tRequest(http.MethodHead, expectPath).Reply(tReply(http.StatusOK, "Upload-Offset", "10")))
					endpoint, err := url.Parse(srvMock.URL() + endpointPath)
					Ω(err).ShouldNot(HaveOccurred())
					testClient.endpoint = endpoint
					u := newTestUpload(loc, 0, -1)

					offset, err := u.Sync()
					Ω(err).ShouldNot(HaveOccurred())
					Ω(offset).Should(BeEquivalentTo(10))
					Ω(u.Offset).Should(BeEquivalentTo(10))
					Ω(u.ResumableLocation()).Should(Equal(loc))
					Ω(u.FinalizedLocation()).Should(BeEmpty())
					Ω(u.length).Should(BeEquivalentTo(-1))
					Ω(u.complete).Should(BeFalse())
					Ω(u.limits).Should(BeNil())
					Ω(u.ResumableLocation()).Should(Equal(loc))
				},
				Entry(`endpoint "/uploads", location "/files/1"`, tUploadPath, "/files/1", "/files/1"),
				Entry(`endpoint "/uploads", location "files/1"`, tUploadPath, "files/1", "/files/1"),
				Entry(`endpoint "/uploads/", location "/files/1"`, tUploadPath+"/", "/files/1", "/files/1"),
				Entry(`endpoint "/uploads/", location "files/1"`, tUploadPath+"/", "files/1", "/uploads/files/1"),
			)
		})
		Context("error path", func() {
			It("should return (0, error) without sending a request if the resumable location is nil (invalid case)", func() {
				testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
					Fail("unexpected request")
					return nil, nil
				}
				u := newSyncUpload(srvMock.URL() + "/uploads/1")
				u.resumableLocation = nil

				offset, err := u.Sync()
				Ω(err).Should(MatchError(ContainSubstring("empty resumable location")))
				Ω(offset).Should(BeZero())
				Ω(u.Offset).Should(BeEquivalentTo(7))
				Ω(u.ResumableLocation()).Should(BeEmpty())
				Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
				Ω(u.length).Should(BeEquivalentTo(50))
				Ω(u.complete).Should(BeTrue())
				Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
			})
			DescribeTable("should return (0, error) on 4xx and 5xx",
				func(status int, expectErr error) {
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(status, "Upload-Offset", "10")))
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).Should(MatchError(expectErr))
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(status)) // HEAD response has no body
					Ω(offset).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(7))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				},
				Entry("404", http.StatusNotFound, ErrUploadDoesNotExist),
				Entry("400", http.StatusBadRequest, ErrUnexpectedResponse),
				Entry("403", http.StatusForbidden, ErrUnexpectedResponse),
				Entry("410", http.StatusGone, ErrUnexpectedResponse),
				Entry("500", http.StatusInternalServerError, ErrUnexpectedResponse),
				Entry("503", http.StatusServiceUnavailable, ErrUnexpectedResponse),
			)
			DescribeTable("should return (0, unexpected response error) on 3xx with Location returned by HTTP client",
				func(status int) {
					// HTTP client returning the response as is, without any redirect handling
					testClient.Client = tDoFunc(func(req *http.Request) (*http.Response, error) {
						return http.DefaultTransport.RoundTrip(req)
					})
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(status,
						"Location", "/uploads/redirected", "Upload-Offset", "10", "Upload-Length", "100", "Upload-Complete", "?0")))
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).Should(MatchError(ErrUnexpectedResponse))
					Ω(tErrResponse(err)).Should(And( // HEAD response has no body
						HaveHTTPStatus(status),
						HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
					))
					Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
					Ω(offset).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(7))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				},
				Entry("301", http.StatusMovedPermanently),
				Entry("302", http.StatusFound),
				Entry("303", http.StatusSeeOther),
				Entry("307", http.StatusTemporaryRedirect),
				Entry("308", http.StatusPermanentRedirect),
			)
			DescribeTable("should return (0, unexpected response error) on 3xx with Location when redirects are disabled in http.Client",
				func(status int) {
					testClient.Client = &http.Client{
						CheckRedirect: func(*http.Request, []*http.Request) error {
							return http.ErrUseLastResponse
						},
					}
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(status,
						"Location", "/uploads/redirected", "Upload-Offset", "10", "Upload-Length", "100", "Upload-Complete", "?0")))
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).Should(MatchError(ErrUnexpectedResponse))
					Ω(tErrResponse(err)).Should(And( // HEAD response has no body
						HaveHTTPStatus(status),
						HaveHTTPHeaderWithValue("Location", "/uploads/redirected"),
					))
					Ω(script.receivedBodies()).Should(HaveLen(1)) // redirect is not followed
					Ω(offset).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(7))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				},
				Entry("301", http.StatusMovedPermanently),
				Entry("302", http.StatusFound),
				Entry("303", http.StatusSeeOther),
				Entry("307", http.StatusTemporaryRedirect),
				Entry("308", http.StatusPermanentRedirect),
			)
			DescribeTable("should return (0, protocol error) on 2xx without Upload-Offset",
				func(uploadComplete, length, limit string) {
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK,
						"Upload-Complete", uploadComplete, "Upload-Length", length, "Upload-Limit", limit)))
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(http.StatusOK))
					Ω(offset).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(7))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				},
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit ""`, "", "", ""),
				Entry(`Upload-Complete "", Upload-Length "", Upload-Limit "max-size=1000"`, "", "", tLimitSamples[0].header),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit ""`, "", "100", ""),
				Entry(`Upload-Complete "", Upload-Length "100", Upload-Limit "max-size=1000"`, "", "100", tLimitSamples[0].header),
				Entry(`Upload-Complete "?0", Upload-Length "", Upload-Limit ""`, "?0", "", ""),
				Entry(`Upload-Complete "?0", Upload-Length "100", Upload-Limit "max-size=1000"`, "?0", "100", tLimitSamples[0].header),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit ""`, "?1", "", ""),
				Entry(`Upload-Complete "?1", Upload-Length "", Upload-Limit "max-size=1000"`, "?1", "", tLimitSamples[0].header),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit ""`, "?1", "100", ""),
				Entry(`Upload-Complete "?1", Upload-Length "100", Upload-Limit "max-size=1000"`, "?1", "100", tLimitSamples[0].header),
			)
			DescribeTable("should return (0, protocol error) on 2xx with incorrect headers",
				func(kv ...string) {
					srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").Reply(tReply(http.StatusOK, kv...)))
					u := newSyncUpload(srvMock.URL() + "/uploads/1")

					offset, err := u.Sync()
					Ω(err).Should(MatchError(ErrProtocol))
					Ω(tErrResponse(err)).Should(HaveHTTPStatus(http.StatusOK))
					Ω(offset).Should(BeZero())
					Ω(u.Offset).Should(BeEquivalentTo(7))
					Ω(u.ResumableLocation()).Should(Equal(srvMock.URL() + "/uploads/1"))
					Ω(u.FinalizedLocation()).Should(Equal("https://cdn.example.com/files/old"))
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.complete).Should(BeTrue())
					Ω(u.limits).Should(Equal(new(tLimitSamples[1].limits)))
				},
				Entry("Upload-Offset is not a number", "Upload-Offset", "abc"),
				Entry("Upload-Offset is negative", "Upload-Offset", "-1"),
				Entry("Upload-Offset is greater than Upload-Length", "Upload-Offset", "101", "Upload-Length", "100"),
				Entry("Upload-Length is not a number", "Upload-Offset", "10", "Upload-Length", "abc"),
				Entry("Upload-Length is negative", "Upload-Offset", "10", "Upload-Length", "-1"),
				Entry("Upload-Limit", "Upload-Offset", "10", "Upload-Limit", tBadLimit),
				Entry("all headers incorrect", "Upload-Offset", "abc", "Upload-Complete", "yes", "Upload-Length", "-1", "Upload-Limit", tBadLimit),
			)
		})
	})

	Context("Bare", func() {
		It("should return true for the upload created by NewUpload", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Bare()).Should(BeTrue())
		})
		DescribeTable("should return true if limits are not known regardless of other state",
			func(u Upload) {
				Ω(u.Bare()).Should(BeTrue())
			},
			Entry("zero value", Upload{}),
			Entry("offset, length, completed, finalized location are set",
				Upload{Offset: 10, length: 100, complete: true, lengthSent: true, finalizedLocation: "/files/1"}),
		)
		DescribeTable("should return false if limits are known",
			func(limits *Limits) {
				u := Upload{limits: limits, length: -1}
				Ω(u.Bare()).Should(BeFalse())
			},
			Entry("empty limits", &Limits{}),
			Entry("max-size=1000", new(tLimitSamples[0].limits)),
			Entry("all limits", new(tLimitSamples[2].limits)),
		)
		It("should return false after the upload is synchronized", func() {
			srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").
				Reply(tReply(http.StatusOK, "Upload-Offset", "10", "Upload-Limit", tLimitSamples[0].header)))
			u, err := NewUpload(srvMock.URL()+"/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())

			_, err = u.Sync()
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Bare()).Should(BeFalse())
		})
	})

	Context("Seek", func() {
		Context("happy path", func() {
			DescribeTable("should set and return the new offset",
				func(offset, length, seekOffset int64, whence int, expect int64) {
					u := Upload{Offset: offset, length: length}

					res, err := u.Seek(seekOffset, whence)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(res).Should(Equal(expect))
					Ω(u.Offset).Should(Equal(expect))
					Ω(u.length).Should(Equal(length))
				},
				// io.SeekStart
				Entry("SeekStart, length -1, to 0", int64(10), int64(-1), int64(0), io.SeekStart, int64(0)),
				Entry("SeekStart, length -1, to 5", int64(10), int64(-1), int64(5), io.SeekStart, int64(5)),
				Entry("SeekStart, length -1, to 1000", int64(10), int64(-1), int64(1000), io.SeekStart, int64(1000)),
				Entry("SeekStart, length 100, to 0", int64(10), int64(100), int64(0), io.SeekStart, int64(0)),
				Entry("SeekStart, length 100, to 50", int64(10), int64(100), int64(50), io.SeekStart, int64(50)),
				Entry("SeekStart, length 100, to 100", int64(10), int64(100), int64(100), io.SeekStart, int64(100)),
				Entry("SeekStart, length 100, beyond length is clamped", int64(10), int64(100), int64(150), io.SeekStart, int64(100)),
				Entry("SeekStart, length 0, beyond length is clamped", int64(0), int64(0), int64(5), io.SeekStart, int64(0)),
				// io.SeekCurrent
				Entry("SeekCurrent, length -1, +0", int64(10), int64(-1), int64(0), io.SeekCurrent, int64(10)),
				Entry("SeekCurrent, length -1, +5", int64(10), int64(-1), int64(5), io.SeekCurrent, int64(15)),
				Entry("SeekCurrent, length -1, -10", int64(10), int64(-1), int64(-10), io.SeekCurrent, int64(0)),
				Entry("SeekCurrent, length 100, +5", int64(10), int64(100), int64(5), io.SeekCurrent, int64(15)),
				Entry("SeekCurrent, length 100, -5", int64(10), int64(100), int64(-5), io.SeekCurrent, int64(5)),
				Entry("SeekCurrent, length 100, up to length", int64(10), int64(100), int64(90), io.SeekCurrent, int64(100)),
				Entry("SeekCurrent, length 100, beyond length is clamped", int64(10), int64(100), int64(200), io.SeekCurrent, int64(100)),
				// io.SeekEnd
				Entry("SeekEnd, length 100, +0", int64(10), int64(100), int64(0), io.SeekEnd, int64(100)),
				Entry("SeekEnd, length 100, -30", int64(10), int64(100), int64(-30), io.SeekEnd, int64(70)),
				Entry("SeekEnd, length 100, -100", int64(10), int64(100), int64(-100), io.SeekEnd, int64(0)),
				Entry("SeekEnd, length 100, beyond length is clamped", int64(10), int64(100), int64(5), io.SeekEnd, int64(100)),
				Entry("SeekEnd, length 0, +0", int64(0), int64(0), int64(0), io.SeekEnd, int64(0)),
			)
			It("should not call OnProgress and not contact the server", func() {
				testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
					Fail("unexpected request")
					return nil, nil
				}
				u := newTestUpload(srvMock.URL()+"/uploads/1", 10, 100)
				u.OnProgress = func(int64) { Fail("OnProgress must not be called") }

				res, err := u.Seek(20, io.SeekStart)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(res).Should(BeEquivalentTo(20))
			})
		})
		Context("error path", func() {
			DescribeTable("should return (current offset, error) and keep the offset",
				func(length, seekOffset int64, whence int, errSubstr string) {
					u := Upload{Offset: 10, length: length}

					res, err := u.Seek(seekOffset, whence)
					Ω(err).Should(MatchError(ContainSubstring(errSubstr)))
					Ω(res).Should(BeEquivalentTo(10))
					Ω(u.Offset).Should(BeEquivalentTo(10))
				},
				Entry("SeekEnd, length -1", int64(-1), int64(0), io.SeekEnd, "unknown size"),
				Entry("SeekEnd, length -1, negative offset", int64(-1), int64(-5), io.SeekEnd, "unknown size"),
				Entry("unknown whence, length -1", int64(-1), int64(0), 3, "unknown whence"),
				Entry("unknown whence, length 100", int64(100), int64(0), -1, "unknown whence"),
			)
			DescribeTable("should return (negative offset, error) and keep the offset if the result is negative",
				func(length, seekOffset int64, whence int, expect int64) {
					u := Upload{Offset: 10, length: length}

					res, err := u.Seek(seekOffset, whence)
					Ω(err).Should(MatchError(ContainSubstring("negative")))
					Ω(res).Should(Equal(expect))
					Ω(u.Offset).Should(BeEquivalentTo(10))
				},
				Entry("SeekStart, length -1", int64(-1), int64(-1), io.SeekStart, int64(-1)),
				Entry("SeekStart, length 100", int64(100), int64(-5), io.SeekStart, int64(-5)),
				Entry("SeekCurrent, length -1", int64(-1), int64(-11), io.SeekCurrent, int64(-1)),
				Entry("SeekCurrent, length 100", int64(100), int64(-20), io.SeekCurrent, int64(-10)),
				Entry("SeekEnd, length 100", int64(100), int64(-101), io.SeekEnd, int64(-1)),
			)
		})
	})

	Context("Length", func() {
		It("should return -1 for the upload created by NewUpload", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Length()).Should(BeEquivalentTo(-1))
		})
		DescribeTable("should return the length",
			func(length int64) {
				u := Upload{length: length}
				Ω(u.Length()).Should(Equal(length))
			},
			Entry("unknown", int64(-1)),
			Entry("zero", int64(0)),
			Entry("100", int64(100)),
		)
		It("should return the length set by SetLength", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())

			Ω(u.SetLength(100)).Should(Succeed())
			Ω(u.Length()).Should(BeEquivalentTo(100))
		})
	})

	Context("SetLength", func() {
		Context("happy path", func() {
			DescribeTable("should set the length if limits are unknown",
				func(initial, length int64) {
					u := Upload{length: initial}

					Ω(u.SetLength(length)).Should(Succeed())
					Ω(u.length).Should(Equal(length))
					Ω(u.lengthSent).Should(BeFalse())
				},
				Entry("from -1 to -1", int64(-1), int64(-1)),
				Entry("from -1 to 0", int64(-1), int64(0)),
				Entry("from -1 to 100", int64(-1), int64(100)),
				Entry("from 100 to 200", int64(100), int64(200)),
				Entry("from 100 to -1", int64(100), int64(-1)),
			)
			DescribeTable("should set the length if it fits the size limits and ignore the append limits",
				func(length int64, limits *Limits) {
					u := Upload{length: -1, limits: limits}

					Ω(u.SetLength(length)).Should(Succeed())
					Ω(u.length).Should(Equal(length))
					Ω(u.limits).Should(Equal(limits))
				},
				Entry("empty limits, length 0", int64(0), &Limits{}),
				Entry("max-size=1000, length 1000", int64(1000), new(tLimitSamples[0].limits)),
				Entry("max-size=1000, length 0", int64(0), new(tLimitSamples[0].limits)),
				Entry("min-size=10, max-size=1000, length 10", int64(10), new(tLimitSamples[2].limits)),
				Entry("min-size=10, max-size=1000, length 1000", int64(1000), new(tLimitSamples[2].limits)),
				Entry("min-size=10, max-size=1000, length 500", int64(500), new(tLimitSamples[2].limits)),
				Entry("append limits violated by length",
					int64(3), &Limits{MinAppendSize: 5, MaxAppendSize: new(int64(1))}),
			)
			DescribeTable("should reset the length to unknown ignoring the size limits",
				func(limits *Limits) {
					u := Upload{length: 100, limits: limits}

					Ω(u.SetLength(-1)).Should(Succeed())
					Ω(u.length).Should(BeEquivalentTo(-1))
					Ω(u.limits).Should(Equal(limits))
				},
				Entry("empty limits", &Limits{}),
				Entry("max-size=1000", new(tLimitSamples[0].limits)),
				Entry("min-size=10, max-size=1000", new(tLimitSamples[2].limits)),
				Entry("max-size=0", &Limits{MaxSize: new(int64(0))}),
			)
			It("should not contact the server", func() {
				testClient.DoRequest = func(*http.Request, func(int, textproto.MIMEHeader) error) (*http.Response, error) {
					Fail("unexpected request")
					return nil, nil
				}
				u := newTestUpload(srvMock.URL()+"/uploads/1", 10, -1)

				Ω(u.SetLength(100)).Should(Succeed())
				Ω(u.length).Should(BeEquivalentTo(100))
			})
			It("should send the length only in the next request, even without data, and not in the subsequent ones", func() {
				srvMock.AddMocks(
					tRequest(http.MethodPatch, "/uploads/1").
						Header("Upload-Offset", expect.ToEqual("0")).
						Header("Content-Length", expect.ToEqual("0")).
						Header("Upload-Length", expect.ToEqual("100")).
						Repeat(1).
						Reply(tReply(http.StatusOK)),
					tRequest(http.MethodPatch, "/uploads/1", "Upload-Length").
						Header("Upload-Offset", expect.ToEqual("0")).
						Header("Upload-Complete", expect.ToEqual("?0")).
						Repeat(1).
						Reply(tReply(http.StatusOK)),
					tRequest(http.MethodPatch, "/uploads/1", "Upload-Length").
						Header("Upload-Offset", expect.ToEqual(fmt.Sprint(len(tData)))).
						Header("Upload-Complete", expect.ToEqual("?1")).
						Repeat(1).
						Reply(tReply(http.StatusOK, "Upload-Complete", "?1")),
				)
				u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

				Ω(u.SetLength(100)).Should(Succeed())
				_, err := u.Write(nil)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.lengthSent).Should(BeTrue())
				_, err = u.Write(tData)
				Ω(err).ShouldNot(HaveOccurred())
				_, err = u.Finalize(nil)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.length).Should(BeEquivalentTo(100))
			})
		})
		Context("error path", func() {
			DescribeTable("should resend the length if the previous request has failed",
				func(code int, kv ...string) {
					srvMock.AddMocks(
						tRequest(http.MethodPatch, "/uploads/1").
							Header("Upload-Offset", expect.ToEqual("0")).
							Header("Content-Length", expect.ToEqual("0")).
							Header("Upload-Length", expect.ToEqual("100")).
							Repeat(1).
							Reply(tReply(code, kv...)),
						tRequest(http.MethodPatch, "/uploads/1").
							Header("Upload-Offset", expect.ToEqual("0")).
							Header("Content-Length", expect.ToEqual(fmt.Sprint(len(tData)))).
							Header("Upload-Length", expect.ToEqual("100")).
							Repeat(1).
							Reply(tReply(http.StatusOK)),
						tRequest(http.MethodPatch, "/uploads/1", "Upload-Length").
							Header("Upload-Offset", expect.ToEqual(fmt.Sprint(len(tData)))).
							Repeat(1).
							Reply(tReply(http.StatusOK)),
					)
					u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

					Ω(u.SetLength(100)).Should(Succeed())
					_, err := u.Write(nil)
					Ω(err).Should(HaveOccurred())
					Ω(u.lengthSent).Should(BeFalse())
					_, err = u.Write(tData)
					Ω(err).ShouldNot(HaveOccurred())
					Ω(u.lengthSent).Should(BeTrue())
					_, err = u.Write(nil)
					Ω(err).ShouldNot(HaveOccurred())
				},
				Entry("404", http.StatusNotFound),
				Entry("409", http.StatusConflict, "Upload-Offset", "0"),
				Entry("413", http.StatusRequestEntityTooLarge),
				Entry("500", http.StatusInternalServerError),
				Entry("308", http.StatusPermanentRedirect),
			)
			It("should resend the length if the previous request has lost the connection", func() {
				script.set(true)
				u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

				Ω(u.SetLength(100)).Should(Succeed())
				_, err := u.Write(nil)
				Ω(err).Should(HaveOccurred())
				Ω(u.lengthSent).Should(BeFalse())

				script.set(false)
				srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
					Header("Upload-Length", expect.ToEqual("100")).
					Reply(tReply(http.StatusOK)))
				_, err = u.Write(nil)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.lengthSent).Should(BeTrue())
			})
			It("should allow changing the length after a failed request", func() {
				srvMock.AddMocks(
					tRequest(http.MethodPatch, "/uploads/1").
						Header("Upload-Length", expect.ToEqual("100")).
						Repeat(1).
						Reply(tReply(http.StatusInternalServerError)),
					tRequest(http.MethodPatch, "/uploads/1").
						Header("Upload-Length", expect.ToEqual("200")).
						Repeat(1).
						Reply(tReply(http.StatusOK)),
				)
				u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

				Ω(u.SetLength(100)).Should(Succeed())
				_, err := u.Write(nil)
				Ω(err).Should(HaveOccurred())
				Ω(u.SetLength(200)).Should(Succeed())
				_, err = u.Write(nil)
				Ω(err).ShouldNot(HaveOccurred())
				Ω(u.SetLength(300)).Should(MatchError(ContainSubstring("already sent")))
				Ω(u.length).Should(BeEquivalentTo(200))
			})
			DescribeTable("should return error and keep the length if the length is invalid",
				func(length int64) {
					u := Upload{length: 100}

					err := u.SetLength(length)
					Ω(err).Should(MatchError(ContainSubstring("invalid length")))
					Ω(u.length).Should(BeEquivalentTo(100))
				},
				Entry("-2", int64(-2)),
				Entry("-100", int64(-100)),
			)
			DescribeTable("should return error and keep the length if the length has been sent",
				func(length int64) {
					u := Upload{length: 100, lengthSent: true}

					err := u.SetLength(length)
					Ω(err).Should(MatchError(ContainSubstring("already sent")))
					Ω(u.length).Should(BeEquivalentTo(100))
					Ω(u.lengthSent).Should(BeTrue())
				},
				Entry("same length", int64(100)),
				Entry("other length", int64(200)),
				Entry("unknown length", int64(-1)),
			)
			DescribeTable("should return limits error and keep the length if the length violates the size limits",
				func(length int64, limits *Limits) {
					u := Upload{length: 50, limits: limits}

					err := u.SetLength(length)
					Ω(err).Should(MatchError(ErrLimitsViolation))
					Ω(tErrResponse(err)).Should(BeNil())
					Ω(u.length).Should(BeEquivalentTo(50))
					Ω(u.limits).Should(Equal(limits))
				},
				Entry("max-size=1000, length 1001", int64(1001), new(tLimitSamples[0].limits)),
				Entry("max-size=0, length 1", int64(1), &Limits{MaxSize: new(int64(0))}),
				Entry("min-size=10, max-size=1000, length 9", int64(9), new(tLimitSamples[2].limits)),
				Entry("min-size=10, max-size=1000, length 0", int64(0), new(tLimitSamples[2].limits)),
				Entry("min-size=10, max-size=1000, length 1001", int64(1001), new(tLimitSamples[2].limits)),
			)
		})
	})

	Context("ResumableLocation", func() {
		DescribeTable("should return the resumable location",
			func(loc string) {
				l, err := url.Parse(loc)
				Ω(err).ShouldNot(HaveOccurred())
				u := Upload{resumableLocation: l, finalizedLocation: "https://cdn.example.com/files/1"}

				Ω(u.ResumableLocation()).Should(Equal(loc))
			},
			Entry("absolute", "https://example.com/uploads/1"),
			Entry("absolute with query", "https://example.com/uploads/1?token=abc"),
			Entry("relative with leading slash", "/uploads/1"),
			Entry("relative without leading slash", "uploads/1"),
		)
		It("should return empty string if the resumable location is nil", func() {
			u := Upload{finalizedLocation: "https://cdn.example.com/files/1"}
			Ω(u.ResumableLocation()).Should(BeEmpty())
		})
	})

	Context("FinalizedLocation", func() {
		DescribeTable("should return the finalized location",
			func(loc string) {
				u := Upload{resumableLocation: &url.URL{Path: "/uploads/1"}, finalizedLocation: loc}
				Ω(u.FinalizedLocation()).Should(Equal(loc))
			},
			Entry("absolute", "https://cdn.example.com/files/1"),
			Entry("relative", "/files/1"),
		)
		It("should return empty string for the upload created by NewUpload", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.FinalizedLocation()).Should(BeEmpty())
		})
		It("should return empty string if the upload has no finalized location", func() {
			u := Upload{resumableLocation: &url.URL{Path: "/uploads/1"}, complete: true}
			Ω(u.FinalizedLocation()).Should(BeEmpty())
		})
	})

	Context("Location", func() {
		DescribeTable("should return the location",
			func(resumable, finalized, expect string) {
				u := Upload{finalizedLocation: finalized}
				if resumable != "" {
					l, err := url.Parse(resumable)
					Ω(err).ShouldNot(HaveOccurred())
					u.resumableLocation = l
				}

				Ω(u.Location()).Should(Equal(expect))
			},
			Entry("absolute resumable, no finalized", "https://example.com/uploads/1", "", "https://example.com/uploads/1"),
			Entry("relative resumable, no finalized", "/uploads/1", "", "/uploads/1"),
			Entry("absolute resumable, absolute finalized",
				"https://example.com/uploads/1", "https://cdn.example.com/files/1", "https://cdn.example.com/files/1"),
			Entry("relative resumable, relative finalized", "/uploads/1", "/files/1", "/files/1"),
			Entry("same resumable and finalized", "/uploads/1", "/uploads/1", "/uploads/1"),
			Entry("no resumable, finalized", "", "https://cdn.example.com/files/1", "https://cdn.example.com/files/1"),
			Entry("no resumable, no finalized", "", "", ""),
		)
	})

	Context("Limits", func() {
		It("should return nil for the upload created by NewUpload", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Limits()).Should(BeNil())
		})
		DescribeTable("should return the limits",
			func(limits *Limits) {
				u := Upload{limits: limits}
				Ω(u.Limits()).Should(BeIdenticalTo(limits))
			},
			Entry("empty", &Limits{}),
			Entry("max-size=1000", new(tLimitSamples[0].limits)),
			Entry("all limits", new(tLimitSamples[2].limits)),
		)
		It("should return the limits adopted by Sync", func() {
			srvMock.AddMocks(tRequest(http.MethodHead, "/uploads/1").
				Reply(tReply(http.StatusOK, "Upload-Offset", "10", "Upload-Limit", tLimitSamples[2].header)))
			u, err := NewUpload(srvMock.URL()+"/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())

			_, err = u.Sync()
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Limits()).Should(Equal(new(tLimitSamples[2].limits)))
		})
	})

	Context("Completed", func() {
		It("should return false for the upload created by NewUpload", func() {
			u, err := NewUpload("/uploads/1", *testClient)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Completed()).Should(BeFalse())
		})
		DescribeTable("should return the completion state",
			func(complete bool) {
				u := Upload{complete: complete}
				Ω(u.Completed()).Should(Equal(complete))
			},
			Entry("not completed", false),
			Entry("completed", true),
		)
		It("should return true after Finalize", func() {
			srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
				Reply(tReply(http.StatusOK, "Upload-Complete", "?1")))
			u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

			_, err := u.Finalize(nil)
			Ω(err).ShouldNot(HaveOccurred())
			Ω(u.Completed()).Should(BeTrue())
		})
		It("should return true if the server forcibly completed the upload on error", func() {
			srvMock.AddMocks(tRequest(http.MethodPatch, "/uploads/1").
				Reply(tReply(http.StatusBadRequest, "Upload-Complete", "?1")))
			u := newTestUpload(srvMock.URL()+"/uploads/1", 0, -1)

			_, err := u.Write(tData)
			Ω(err).Should(HaveOccurred())
			Ω(u.Completed()).Should(BeTrue())
		})
	})
})
