package dcn

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestBundleRequestRetainsETagOnFailure(t *testing.T) {
	invalidDCN := invalidDCNBundleForETagTest(t)
	for _, scenario := range []struct {
		name string
		etag string
	}{
		{name: "initial download"},
		{name: "refresh", etag: `"previous"`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			for _, failure := range []struct {
				name  string
				body  []byte
				stall bool
			}{
				{name: "invalid gzip", body: []byte("not a gzip bundle")},
				{name: "invalid DCN", body: invalidDCN},
				{name: "truncated bundle", body: bundle[:len(bundle)/2]},
				{name: "stalled body", body: bundle[:10], stall: true},
			} {
				t.Run(failure.name, func(t *testing.T) {
					const updatedETag = `"updated"`
					var attempts atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						attempt := attempts.Add(1)
						w.Header().Set("ETag", updatedETag)
						if r.Header.Get("If-None-Match") == updatedETag {
							w.WriteHeader(http.StatusNotModified)
							return
						}
						if got := r.Header.Get("If-None-Match"); got != scenario.etag {
							t.Errorf("If-None-Match = %q, want %q", got, scenario.etag)
						}
						body := bundle
						if attempt == 1 {
							body = failure.body
						}
						if _, err := w.Write(body); err != nil {
							t.Errorf("write bundle: %v", err)
						}
						if attempt == 1 && failure.stall {
							if err := http.NewResponseController(w).Flush(); err != nil {
								t.Errorf("flush bundle: %v", err)
							}
							<-r.Context().Done()
						}
					}))
					t.Cleanup(server.Close)
					client := server.Client()
					client.Timeout = 100 * time.Millisecond
					ctx, cancel := context.WithCancel(context.Background())
					t.Cleanup(cancel)
					bundleURL, err := url.Parse(server.URL)
					if err != nil {
						t.Fatal(err)
					}
					loader := NewBundleLoader(bundleURL, client, time.Ticker{}, nil)
					loader.lastEtag = scenario.etag
					loader.DCNChannel = make(chan DcnContainer, 1)
					loader.AssignmentsChannel = make(chan Assignments, 1)

					err = loader.BundleRequest(ctx, client)
					if err == nil {
						t.Fatal("expected the first download to fail")
					}
					if failure.stall && !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("download error = %v, want deadline exceeded", err)
					}
					if loader.lastEtag != scenario.etag {
						t.Fatalf("failed download changed ETag to %q, want %q", loader.lastEtag, scenario.etag)
					}
					if len(loader.DCNChannel) != 0 || len(loader.AssignmentsChannel) != 0 {
						t.Fatal("failed download published bundle data")
					}
					if err := loader.BundleRequest(ctx, client); err != nil {
						t.Fatalf("retry failed: %v", err)
					}
					if loader.lastEtag != updatedETag {
						t.Fatalf("successful retry ETag = %q, want %q", loader.lastEtag, updatedETag)
					}
					if len(loader.DCNChannel) != 1 || len(loader.AssignmentsChannel) != 1 {
						t.Fatal("successful retry did not publish the bundle")
					}
					if len((<-loader.DCNChannel).Policies) == 0 || len(<-loader.AssignmentsChannel) == 0 {
						t.Fatal("successful retry published empty bundle data")
					}
					if err := loader.BundleRequest(ctx, client); err != nil {
						t.Fatalf("conditional request failed: %v", err)
					}
					if attempts.Load() != 3 || len(loader.DCNChannel) != 0 || len(loader.AssignmentsChannel) != 0 {
						t.Fatal("conditional request did not reuse the successfully loaded ETag")
					}
				})
			}
		})
	}
}

func invalidDCNBundleForETagTest(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	content := []byte(`{"version":0}`)
	if err := tw.WriteHeader(&tar.Header{Name: "invalid.dcn", Size: int64(len(content)), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}
