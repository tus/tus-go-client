package rufh_test

import (
	"errors"
	"io"
	"log"
	"net/url"
	"os"
	"time"

	"github.com/bdragon300/tusgo/v2"
	"github.com/bdragon300/tusgo/v2/rufh"
)

func Example_resumable() {
	endpoint, _ := url.Parse("http://example.com/files/")
	cl, err := rufh.NewClient(endpoint)
	if err != nil {
		log.Fatalf("Failed to create client: %s", err)
	}

	// Assume that the upload has already been created on the server earlier by cl.InitiateUpload.
	// Fetch its current state, including the offset
	u, err := cl.GetUpload("foo/bar")
	if err != nil {
		log.Fatalf("Failed to get upload: %s", err)
	}

	// Open the file to upload
	f, err := os.Open("/tmp/file.txt")
	if err != nil {
		log.Fatalf("Failed to open file: %s", err)
	}
	defer f.Close()

	// Align the file offset with the upload offset reported by the server
	if _, err = f.Seek(u.Offset, io.SeekStart); err != nil {
		log.Fatalf("Failed to seek file: %s", err)
	}

	// Resumable transfer the file in chunks of 2 MiB, one request per chunk. If the offsets get out of sync
	// during the transfer, the server rejects the request and reports its offset in the error, which is then adopted.
	w := tusgo.NewChunkedWriter(u, 2*1024*1024)
	// Server may apply the `min-append-size` limit, set it to the ChunkedWriter to avoid sending smaller chunks
	if u.Limits() != nil {
		w.MinWriteSize = int(u.Limits().MinAppendSize)
	}
	for {
		_, err := io.Copy(w, f)
		if err == nil || errors.Is(err, tusgo.ErrInsufficientRead) {
			// All data is sent, mark the upload as complete
			var n int
			n, err = u.Finalize(w.Buffer())
			w.Advance(int64(n))
			if err == nil {
				break
			}
		}

		switch {
		case errors.Is(err, rufh.ErrOffsetsNotSynced):
			var re rufh.Error
			oldOffset := u.Offset
			// Adopt the server offset from the error. Servers supporting only older interop versions
			// may not report it, so fetch it from the server instead
			if errors.As(err, &re) && re.UploadOffset() >= 0 {
				u.Offset = re.UploadOffset()
			} else if _, err := u.Sync(); err != nil {
				log.Fatalf("Failed to sync upload: %s", err)
			}
			d := u.Offset - oldOffset
			// Skip the buffered data the server already has, or re-read the file from the server offset
			if !w.Advance(d) {
				if _, err := f.Seek(u.Offset, io.SeekStart); err != nil {
					log.Fatalf("Failed to seek file: %s", err)
				}
			}
		case rufh.IsErrorRetryable(err):
			time.Sleep(time.Second)
		default:
			log.Fatalf("Written %d bytes, permanent error: %s", u.Offset, err)
		}
	}
	log.Printf("Written %d bytes, location: %s\n", u.Offset, u.Location())
}

func Example_createAndUpload() {
	endpoint, _ := url.Parse("http://example.com/files/")
	cl, err := rufh.NewClient(endpoint)
	if err != nil {
		log.Fatalf("Failed to create client: %s", err)
	}

	data, err := os.ReadFile("/tmp/file.txt")
	if err != nil {
		log.Fatalf("Failed to read file: %s", err)
	}

	// SubmitUpload does not validate the data against the server limits, so check them beforehand
	limits, err := cl.GetServerLimits()
	if err != nil {
		log.Fatalf("Failed to get server limits: %s", err)
	}
	if limits.MaxSize != nil && int64(len(data)) > *limits.MaxSize {
		log.Fatalf("File size %d exceeds the server maximum %d", len(data), *limits.MaxSize)
	}
	if int64(len(data)) < limits.MinSize {
		log.Fatalf("File size %d is below the server minimum %d", len(data), limits.MinSize)
	}

	// Create the upload, transfer the data and finalize the upload in one request
	u, err := cl.SubmitUpload(data, "text/plain", "")
	for err != nil {
		// The upload can be resumed only if the server has reported its location before the failure
		if u == nil || !rufh.IsErrorRetryable(err) {
			log.Fatalf("Permanent error: %s", err)
		}
		time.Sleep(time.Second)

		// The server may have persisted more data than it confirmed, so fetch its actual state
		if _, err = u.Sync(); err != nil {
			continue
		}
		if u.Completed() {
			break // the server has already received all data and finalized the upload
		}
		// Send the rest of the data and finalize the upload
		_, err = u.Finalize(data[u.Offset:])
	}

	if u != nil {
		log.Printf("Uploaded %d bytes, location: %s\n", len(data), u.Location())
	} else {
		log.Printf("Uploaded %d bytes, server did not report its location\n", len(data))
	}
}
