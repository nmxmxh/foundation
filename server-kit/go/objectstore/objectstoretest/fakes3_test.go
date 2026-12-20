package objectstoretest

import (
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

func do(t *testing.T, server *Server, method, path, body string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(resp.Body)
	return resp, string(payload)
}

func TestServerStoresReadsRangesAndDeletes(t *testing.T) {
	server := NewServer(t)
	resp, _ := do(t, server, http.MethodPut, "/bucket/k", "0123456789", http.Header{
		"Content-Type": {"text/plain"}, "X-Amz-Meta-Owner": {"tests"}, "Other": {"dropped"},
	})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != `"etag"` {
		t.Fatalf("PUT = %d %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
	resp, body := do(t, server, http.MethodGet, "/bucket/k", "", http.Header{"Range": {"bytes=2-4"}})
	if resp.StatusCode != http.StatusPartialContent || body != "234" || resp.Header.Get("X-Amz-Meta-Owner") != "tests" || resp.Header.Get("Other") != "" {
		t.Fatalf("ranged GET = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	resp, _ = do(t, server, http.MethodHead, "/bucket/k", "", nil)
	if resp.StatusCode != http.StatusOK || resp.ContentLength != 10 || resp.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("HEAD = %d %d", resp.StatusCode, resp.ContentLength)
	}
	if resp, _ = do(t, server, http.MethodDelete, "/bucket/k", "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE = %d", resp.StatusCode)
	}
	if resp, _ = do(t, server, http.MethodGet, "/bucket/k", "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after DELETE = %d", resp.StatusCode)
	}
	if resp, _ = do(t, server, http.MethodPatch, "/bucket/k", "", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH = %d", resp.StatusCode)
	}
	if server.Requests() != 6 || server.PeakInflight() < 1 {
		t.Fatalf("requests = %d, peak = %d", server.Requests(), server.PeakInflight())
	}
}

func TestServerFailsHoldsAndCountsConcurrency(t *testing.T) {
	server := NewServer(t)
	server.SetFail(func(_ *http.Request, n int64) (int, string) {
		if n == 1 {
			return http.StatusForbidden, "AccessDenied"
		}
		return 0, ""
	})
	resp, body := do(t, server, http.MethodPut, "/bucket/k", "v", nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "<Code>AccessDenied</Code>") {
		t.Fatalf("failed PUT = %d %q", resp.StatusCode, body)
	}
	server.SetFail(nil)
	server.SetHold(20 * time.Millisecond)
	done := make(chan struct{}, 3)
	for range 3 {
		go func() {
			req, _ := http.NewRequest(http.MethodPut, server.URL+"/bucket/c", strings.NewReader("v"))
			if resp, err := server.Client().Do(req); err == nil {
				_ = resp.Body.Close()
			}
			done <- struct{}{}
		}()
	}
	for range 3 {
		<-done
	}
	if server.PeakInflight() < 2 {
		t.Fatalf("held requests must overlap, peak = %d", server.PeakInflight())
	}
}

func TestServerMultipartLifecycle(t *testing.T) {
	server := NewServer(t)
	_, created := do(t, server, http.MethodPost, "/bucket/m?uploads", "", http.Header{"Content-Type": {"application/zstd"}})
	id := between(created, "<UploadId>", "</UploadId>")
	if id == "" || server.OpenUploads() != 1 {
		t.Fatalf("create = %q, open = %d", created, server.OpenUploads())
	}
	do(t, server, http.MethodPut, "/bucket/m?partNumber=2&uploadId="+id, "-world", nil)
	resp, _ := do(t, server, http.MethodPut, "/bucket/m?partNumber=1&uploadId="+id, "hello", nil)
	if resp.Header.Get("ETag") != `"p1"` || server.Parts() != 2 {
		t.Fatalf("part ETag = %q, parts = %d", resp.Header.Get("ETag"), server.Parts())
	}
	if resp, _ = do(t, server, http.MethodPost, "/bucket/m?uploadId="+id, "<PartNumber>1</PartNumber>", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("complete with a gap = %d, want 400", resp.StatusCode)
	}
	_, completed := do(t, server, http.MethodPost, "/bucket/m?uploadId="+id, "<PartNumber>1</PartNumber><PartNumber>2</PartNumber>", nil)
	if !strings.Contains(completed, "<Location>http://fake/bucket/m</Location>") || server.OpenUploads() != 0 {
		t.Fatalf("complete = %q", completed)
	}
	if _, body := do(t, server, http.MethodGet, "/bucket/m", "", nil); body != "hello-world" {
		t.Fatalf("joined object = %q", body)
	}
	if resp, _ = do(t, server, http.MethodPut, "/bucket/m?partNumber=1&uploadId="+id, "x", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("part for a closed upload = %d, want 404", resp.StatusCode)
	}
	_, created = do(t, server, http.MethodPost, "/bucket/a?uploads", "", nil)
	id = between(created, "<UploadId>", "</UploadId>")
	if resp, _ = do(t, server, http.MethodDelete, "/bucket/a?uploadId="+id, "", nil); resp.StatusCode != http.StatusNoContent || server.Aborts() != 1 || server.OpenUploads() != 0 {
		t.Fatalf("abort = %d, aborts = %d", resp.StatusCode, server.Aborts())
	}
}

func between(s, open, close string) string {
	start := strings.Index(s, open)
	end := strings.Index(s, close)
	if start < 0 || end < start {
		return ""
	}
	return s[start+len(open) : end]
}
