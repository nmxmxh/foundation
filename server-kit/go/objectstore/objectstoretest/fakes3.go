// Package objectstoretest provides a fake S3 server for tests of objectstore and its consumers.
//
// The server speaks enough path-style S3 for the real SDK client: PUT, GET with Range, HEAD,
// DELETE, and the four multipart calls. A test can make any request fail with an S3 error,
// and can read request, part, and abort counts.
// It does not import objectstore, so objectstore tests can use it without an import cycle.
package objectstoretest

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// FailFunc returns the HTTP status and S3 error code for request n, or status 0 to serve it.
type FailFunc func(r *http.Request, n int64) (status int, code string)

// Server is a fake S3 server. Its URL is the endpoint for objectstore.New.
type Server struct {
	*httptest.Server

	mu      sync.Mutex
	objects map[string]object
	uploads map[string]*upload

	fail     atomic.Pointer[FailFunc]
	hold     atomic.Int64
	requests atomic.Int64
	inflight atomic.Int64
	peak     atomic.Int64
	parts    atomic.Int64
	aborts   atomic.Int64
}

type object struct {
	body        []byte
	contentType string
	meta        http.Header
}

type upload struct {
	key   string
	head  object
	parts map[int][]byte
}

// NewServer starts a fake S3 server. The test cleanup closes it.
func NewServer(t testing.TB) *Server {
	t.Helper()
	server := &Server{objects: map[string]object{}, uploads: map[string]*upload{}}
	server.Server = httptest.NewServer(server)
	t.Cleanup(server.Close)
	return server
}

// SetFail makes requests fail as fail decides. Nil serves every request.
func (s *Server) SetFail(fail FailFunc) {
	if fail == nil {
		s.fail.Store(nil)
		return
	}
	s.fail.Store(&fail)
}

// SetHold delays every request by d, so concurrent requests overlap.
func (s *Server) SetHold(d time.Duration) { s.hold.Store(int64(d)) }

// Requests returns the number of requests received.
func (s *Server) Requests() int64 { return s.requests.Load() }

// PeakInflight returns the most requests in flight at one time.
func (s *Server) PeakInflight() int64 { return s.peak.Load() }

// Parts returns the number of multipart part uploads received.
func (s *Server) Parts() int64 { return s.parts.Load() }

// Aborts returns the number of aborted multipart uploads.
func (s *Server) Aborts() int64 { return s.aborts.Load() }

// OpenUploads returns the multipart uploads that were neither completed nor aborted.
func (s *Server) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// ServeHTTP answers one S3 request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := s.requests.Add(1)
	current := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	s.recordPeak(current)
	body, _ := io.ReadAll(r.Body)
	if hold := time.Duration(s.hold.Load()); hold > 0 {
		time.Sleep(hold)
	}
	if fail := s.fail.Load(); fail != nil {
		if status, code := (*fail)(r, n); status != 0 {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
			return
		}
	}
	key := r.URL.Path
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		s.serveRead(w, r, key)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.serveMultipart(w, r, key, body) {
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.objects[key] = object{body: body, contentType: r.Header.Get("Content-Type"), meta: amzMeta(r.Header)}
		w.Header().Set("ETag", `"etag"`)
	case http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// recordPeak raises the in-flight high-water mark to current. Each failed swap means another
// request raised it, so the loop ends after at most one attempt for each concurrent request.
func (s *Server) recordPeak(current int64) {
	for peak := s.peak.Load(); current > peak; peak = s.peak.Load() {
		if s.peak.CompareAndSwap(peak, current) {
			return
		}
	}
}

// serveRead answers GET and HEAD outside the lock, with Range support.
// A client may hold one response open while it requests the next, as bulk does across parts.
func (s *Server) serveRead(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	stored, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	maps.Copy(w.Header(), stored.meta)
	w.Header().Set("Content-Type", stored.contentType)
	w.Header().Set("ETag", `"etag"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(stored.body))
}

// serveMultipart answers the four multipart calls. The caller holds s.mu.
func (s *Server) serveMultipart(w http.ResponseWriter, r *http.Request, key string, body []byte) bool {
	query := r.URL.Query()
	uploadID := query.Get("uploadId")
	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		id := fmt.Sprintf("upload-%d", s.requests.Load())
		s.uploads[id] = &upload{key: key, head: object{contentType: r.Header.Get("Content-Type"), meta: amzMeta(r.Header)}, parts: map[int][]byte{}}
		writeXML(w, initiateResult{Bucket: "bucket", Key: key, UploadID: id})
	case uploadID != "" && s.uploads[uploadID] == nil:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPut && uploadID != "":
		var number int
		_, _ = fmt.Sscan(query.Get("partNumber"), &number)
		s.uploads[uploadID].parts[number] = body
		s.parts.Add(1)
		w.Header().Set("ETag", fmt.Sprintf(`"p%d"`, number))
	case r.Method == http.MethodPost && uploadID != "":
		s.completeUpload(w, uploadID, string(body))
	case r.Method == http.MethodDelete && uploadID != "":
		delete(s.uploads, uploadID)
		s.aborts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	default:
		return false
	}
	return true
}

// completeUpload joins the parts in number order. It refuses a part list with a gap.
func (s *Server) completeUpload(w http.ResponseWriter, uploadID, body string) {
	pending := s.uploads[uploadID]
	joined := pending.head
	joined.body = nil
	for number := 1; number <= len(pending.parts); number++ {
		if !strings.Contains(body, fmt.Sprintf("<PartNumber>%d</PartNumber>", number)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		joined.body = append(joined.body, pending.parts[number]...)
	}
	s.objects[pending.key] = joined
	delete(s.uploads, uploadID)
	writeXML(w, completeResult{Location: "http://fake" + pending.key, ETag: `"multi"`})
}

func amzMeta(header http.Header) http.Header {
	meta := http.Header{}
	for name, values := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-meta-") {
			meta[name] = values
		}
	}
	return meta
}

// initiateResult is the CreateMultipartUpload response body.
type initiateResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

// completeResult is the CompleteMultipartUpload response body.
type completeResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Location string   `xml:"Location"`
	ETag     string   `xml:"ETag"`
}

// writeXML encodes v with XML escaping. A key can hold any character.
func writeXML(w http.ResponseWriter, v any) {
	_ = xml.NewEncoder(w).Encode(v)
}
