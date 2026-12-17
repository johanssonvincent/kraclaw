package credproxy

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// gzipPayload compresses b, mimicking a provider that honours the client's
// Accept-Encoding: gzip on an error response.
func gzipPayload(t *testing.T, b []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatalf("gzip write: %v", err)
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	return buf.Bytes()
}

// incompressibleBytes returns n pseudo-random bytes (sha256 counter chain) so a
// gzip stream over them stays close to input size. A repeated-character payload
// would compress below the proxy's cap and never exercise the truncation path.
func incompressibleBytes(n int) []byte {
	out := make([]byte, 0, n+sha256.Size)

	seed := sha256.Sum256([]byte("credproxy-error-body-test"))
	for len(out) < n {
		seed = sha256.Sum256(seed[:])
		out = append(out, seed[:]...)
	}

	return out[:n]
}

// TestUpstreamErrorBody_GzipBodyIsNotCorrupted covers the error path where the
// upstream compresses its body because the caller asked for gzip: the response
// must stay a decodable gzip stream. Capping used to close the original body
// and re-serve the cut-off prefix while leaving Content-Encoding: gzip in
// place, so the caller received an undecodable stream instead of the
// provider's error text.
func TestUpstreamErrorBody_GzipBodyIsNotCorrupted(t *testing.T) {
	detail := base64.StdEncoding.EncodeToString(incompressibleBytes(6 * 1024))
	payload := []byte(`{"error":{"type":"invalid_request_error","message":"` + detail + `"}}`)

	compressed := gzipPayload(t, payload)
	if len(compressed) <= maxUpstreamErrorBodyBytes {
		t.Fatalf("compressed body is %d bytes, must exceed the %d byte cap to exercise truncation",
			len(compressed), maxUpstreamErrorBodyBytes)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); !strings.Contains(got, "gzip") {
			t.Errorf("upstream saw Accept-Encoding %q, want it forwarded", got)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(compressed)
	}))
	defer upstream.Close()

	p := newTestProxy(t, upstream.URL, "sk-test")
	rp := p.newReverseProxy()

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))
	req.Header.Set("Accept-Encoding", "gzip")

	w := httptest.NewRecorder()
	rp.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}

	if got := w.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}

	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("response body is not a valid gzip stream (proxy truncated it): %v", err)
	}

	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decode response body: %v", err)
	}

	if !bytes.Equal(got, payload) {
		t.Fatalf("decoded body = %d bytes, want the %d byte upstream payload", len(got), len(payload))
	}
}
