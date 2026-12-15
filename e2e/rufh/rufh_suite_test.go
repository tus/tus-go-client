// Package rufh_test contains the end-to-end tests of the rufh package against tusd (https://github.com/tus/tusd)
// with the experimental RUFH protocol enabled.
//
// tusd implements an older RUFH draft (interop version 6) and only partially, so the specs cover only the behavior
// tusd supports. For instance, it does not send the interim responses while receiving the data, does not report the
// offset in 409 responses and does not mark the upload complete in the error responses. Such features stay covered by
// the mocked unit tests only.
package rufh_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRUFH(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RUFH E2E Suite")
}
