package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/controlplaneio/kubesec/v2/pkg/ruler"
	"go.uber.org/zap"
)

const testPodYAML = `apiVersion: v1
kind: Pod
metadata:
  name: test-pod
spec:
  containers:
    - name: app
      image: nginx:1.25
      securityContext:
        readOnlyRootFilesystem: true
`

// statusCountingRecorder wraps httptest.ResponseRecorder to verify that
// handlers never commit multiple HTTP status codes on a single response.
type statusCountingRecorder struct {
	*httptest.ResponseRecorder
	statusWrites int
	failWrite    bool
}

func newStatusCountingRecorder() *statusCountingRecorder {
	return &statusCountingRecorder{
		ResponseRecorder: httptest.NewRecorder(),
	}
}

func (r *statusCountingRecorder) WriteHeader(code int) {
	r.statusWrites++
	r.ResponseRecorder.WriteHeader(code)
}

func (r *statusCountingRecorder) Write(p []byte) (int, error) {
	if r.statusWrites == 0 {
		r.statusWrites++
	}
	if r.failWrite {
		return 0, errors.New("simulated write failure")
	}
	return r.ResponseRecorder.Write(p)
}

func (r *statusCountingRecorder) WriteString(s string) (int, error) {
	if r.statusWrites == 0 {
		r.statusWrites++
	}
	if r.failWrite {
		return 0, errors.New("simulated write failure")
	}
	return r.ResponseRecorder.WriteString(s)
}

type failingReadCloser struct {
	readErr  error
	closeErr error
}

func (f failingReadCloser) Read([]byte) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	return 0, io.EOF
}

func (f failingReadCloser) Close() error {
	return f.closeErr
}

func offlineSchemaConfig() ruler.SchemaConfig {
	cfg := ruler.NewDefaultSchemaConfig()
	cfg.DisableValidation = true
	return cfg
}

func TestHealthzDoesNotPanicAndReturnsOK(t *testing.T) {
	mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())

	for i := 0; i < 3; i++ {
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d: got status %d, want %d", i+1, rec.Code, http.StatusOK)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("attempt %d: got %d status writes, want 1", i+1, rec.statusWrites)
		}
		if rec.Body.String() != "OK\n" {
			t.Fatalf("attempt %d: got body %q, want %q", i+1, rec.Body.String(), "OK\n")
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("attempt %d: got content-type %q, want text/plain", i+1, ct)
		}
	}
}

func TestHealthzWriteFailureDoesNotDoubleWriteHeader(t *testing.T) {
	mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
	rec := newStatusCountingRecorder()
	rec.failWrite = true

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	mux.ServeHTTP(rec, req)

	if rec.statusWrites != 1 {
		t.Fatalf("got %d status writes, want 1", rec.statusWrites)
	}
}

func TestErrorHandlerTypedNilSafety(t *testing.T) {
	h := errorHandler(zap.NewNop().Sugar(), func(w http.ResponseWriter, r *http.Request) *httpError {
		w.WriteHeader(http.StatusNoContent)
		return WrapHTTPError(nil)
	})
	rec := newStatusCountingRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusNoContent)
	}
	if rec.statusWrites != 1 {
		t.Fatalf("got %d status writes, want 1", rec.statusWrites)
	}

	// Nil receiver and nil inner error on Public() must not panic.
	var nilErr *httpError
	if nilErr.Public() != nil {
		t.Fatal("expected nil receiver Public() to return nil")
	}
	emptyErr := (&httpError{statusCode: http.StatusBadRequest}).Public()
	if emptyErr.Status() != http.StatusBadRequest || emptyErr.Msg() != "Bad Request" {
		t.Fatalf("unexpected emptyErr after Public(): status=%d msg=%q", emptyErr.Status(), emptyErr.Msg())
	}
}

func TestRetrieveRequestDataShortBodiesAndPrefixes(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		want []byte
	}{
		{name: "empty", body: []byte{}, want: []byte{}},
		{name: "1 byte", body: []byte("a"), want: []byte("a")},
		{name: "2 bytes", body: []byte("fi"), want: []byte("fi")},
		{name: "4 bytes", body: []byte("file"), want: []byte("file")},
		{name: "exact prefix", body: []byte("file="), want: []byte{}},
		{name: "prefix with payload", body: []byte("file=kind: Pod"), want: []byte("kind: Pod")},
		{name: "near prefix preserved", body: []byte("not-file=kind: Pod"), want: []byte("not-file=kind: Pod")},
		{name: "wrong case prefix preserved", body: []byte("FILE=kind: Pod"), want: []byte("FILE=kind: Pod")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/scan", bytes.NewReader(tt.body))
			got, err := retrieveRequestData(req)
			if err != nil {
				t.Fatalf("retrieveRequestData unexpected error: %v", err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRetrieveRequestDataErrorsAndNilBody(t *testing.T) {
	t.Run("nil body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/scan", nil)
		req.Body = nil
		got, err := retrieveRequestData(req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected empty body, got %q", got)
		}
	})

	t.Run("read error is wrapped", func(t *testing.T) {
		sentinel := errors.New("boom read")
		req := httptest.NewRequest(http.MethodPost, "/scan", failingReadCloser{readErr: sentinel})
		_, err := retrieveRequestData(req)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected wrapped sentinel error, got %v", err)
		}
	})

	t.Run("close error returned when read succeeds", func(t *testing.T) {
		sentinel := errors.New("boom close")
		req := httptest.NewRequest(http.MethodPost, "/scan", failingReadCloser{closeErr: sentinel})
		_, err := retrieveRequestData(req)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected close error, got %v", err)
		}
	})
}

func TestScanHandlerGetRedirects(t *testing.T) {
	mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
	for _, path := range []string{"/", "/scan"} {
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: got status %d, want %d", path, rec.Code, http.StatusSeeOther)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("%s: got %d status writes, want 1", path, rec.statusWrites)
		}
		if loc := rec.Header().Get("Location"); loc != "https://kubesec.io" {
			t.Fatalf("%s: got Location %q, want https://kubesec.io", path, loc)
		}
	}
}

func TestScanHandlerPostSuccessAndFormPrefix(t *testing.T) {
	mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{name: "root raw yaml", path: "/", body: testPodYAML},
		{name: "scan raw yaml", path: "/scan", body: testPodYAML},
		{name: "scan file= prefix", path: "/scan", body: "file=" + testPodYAML},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newStatusCountingRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
			}
			if rec.statusWrites != 1 {
				t.Fatalf("got %d status writes, want 1", rec.statusWrites)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("got content-type %q, want application/json", ct)
			}
			if !strings.HasSuffix(rec.Body.String(), "\n") {
				t.Fatalf("expected trailing newline in response")
			}

			var reports []ruler.Report
			if err := json.Unmarshal(rec.Body.Bytes(), &reports); err != nil {
				t.Fatalf("failed decoding response JSON: %v", err)
			}
			if len(reports) != 1 || reports[0].Object != "Pod/test-pod.default" {
				t.Fatalf("unexpected reports: %+v", reports)
			}
		})
	}
}

func TestScanHandlerErrorsSingleStatusWrite(t *testing.T) {
	t.Run("invalid rule ID returns 400", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan?rule=DoesNotExist", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusBadRequest)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
		if !strings.Contains(rec.Body.String(), "invalid rule IDs requested: DoesNotExist") {
			t.Fatalf("unexpected error body: %q", rec.Body.String())
		}
	})

	t.Run("empty body returns 400 Invalid input", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(""))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusBadRequest)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
		if strings.TrimSpace(rec.Body.String()) != "Invalid input" {
			t.Fatalf("got body %q, want %q", rec.Body.String(), "Invalid input")
		}
	})

	t.Run("read failure returns 400", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan", failingReadCloser{readErr: errors.New("read failed")})
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusBadRequest)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("in-toto without keypath returns 500 with single status write", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan?in-toto=true", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("in-toto with missing key file returns 500", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "/nonexistent/key.pem", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan?in-toto=true", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("in-toto with malformed key file returns 500", func(t *testing.T) {
		badKey := filepath.Join(t.TempDir(), "bad.pem")
		if err := os.WriteFile(badKey, []byte("not a pem"), 0o600); err != nil {
			t.Fatal(err)
		}
		mux := newMux(zap.NewNop().Sugar(), badKey, offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan?in-toto=true", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("response write failure after 200 does not double write header", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		rec.failWrite = true
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})
}

func TestScanHandlerInTotoSuccess(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	keyFile := filepath.Join(t.TempDir(), "ed25519.pem")
	if err := os.WriteFile(keyFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	mux := newMux(zap.NewNop().Sugar(), keyFile, offlineSchemaConfig())
	rec := newStatusCountingRecorder()
	req := httptest.NewRequest(http.MethodPost, "/scan?in-toto=true", strings.NewReader(testPodYAML))
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	if rec.statusWrites != 1 {
		t.Fatalf("got %d status writes, want 1", rec.statusWrites)
	}

	var resp struct {
		Reports []ruler.Report        `json:"reports"`
		Link    ruler.InTotoMetablock `json:"link"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed decoding in-toto response: %v", err)
	}
	if len(resp.Reports) != 1 || len(resp.Link.Signatures) != 1 {
		t.Fatalf("expected 1 report and 1 signature, got %d reports and %d sigs", len(resp.Reports), len(resp.Link.Signatures))
	}
}

func TestScanHandlerDeduplicatesRuleQueryParams(t *testing.T) {
	mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())

	runScan := func(query string) ruler.Report {
		t.Helper()
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan"+query, strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("query %s: got status %d, body=%s", query, rec.Code, rec.Body.String())
		}
		var reports []ruler.Report
		if err := json.Unmarshal(rec.Body.Bytes(), &reports); err != nil {
			t.Fatal(err)
		}
		if len(reports) != 1 {
			t.Fatalf("expected 1 report, got %d", len(reports))
		}
		return reports[0]
	}

	single := runScan("?rule=ReadOnlyRootFilesystem")
	repeated := runScan("?rule=ReadOnlyRootFilesystem&rule=ReadOnlyRootFilesystem&rule=ReadOnlyRootFilesystem")

	if repeated.Score != single.Score {
		t.Fatalf("repeated query param inflated score: got %d, want %d", repeated.Score, single.Score)
	}
	if len(repeated.Scoring.Passed) != len(single.Scoring.Passed) {
		t.Fatalf("repeated query param duplicated passed entries: got %d, want %d",
			len(repeated.Scoring.Passed), len(single.Scoring.Passed))
	}
}

func TestScanHandlerEnforcesBodyAndDocumentLimits(t *testing.T) {
	t.Run("exact body limit accepted and limit+1 returns 413", func(t *testing.T) {
		exactBody := "file=" + testPodYAML
		limits := DefaultLimits()
		limits.MaxBodyBytes = int64(len(exactBody))

		mux := newMuxWithLimits(zap.NewNop().Sugar(), "", offlineSchemaConfig(), limits)

		recOK := newStatusCountingRecorder()
		reqOK := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(exactBody))
		mux.ServeHTTP(recOK, reqOK)
		if recOK.Code != http.StatusOK {
			t.Fatalf("exact limit: got status %d, want %d (body=%s)", recOK.Code, http.StatusOK, recOK.Body.String())
		}

		recOver := newStatusCountingRecorder()
		reqOver := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(exactBody+"\n"))
		mux.ServeHTTP(recOver, reqOver)
		if recOver.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("limit+1: got status %d, want %d (body=%s)", recOver.Code, http.StatusRequestEntityTooLarge, recOver.Body.String())
		}
		if recOver.statusWrites != 1 {
			t.Fatalf("limit+1: got %d status writes, want 1", recOver.statusWrites)
		}
	})

	t.Run("oversized body returns 413 Request Entity Too Large", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxBodyBytes = 128

		mux := newMuxWithLimits(zap.NewNop().Sugar(), "", offlineSchemaConfig(), limits)
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader("file="+strings.Repeat("a", 200)))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("excess YAML documents return 413", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Decode.MaxDocuments = 2

		mux := newMuxWithLimits(zap.NewNop().Sugar(), "", offlineSchemaConfig(), limits)
		rec := newStatusCountingRecorder()
		body := strings.Repeat(testPodYAML+"\n---\n", 4)
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(body))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("excess expanded List resources return 413", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Decode.MaxResources = 2

		listBody := `{"apiVersion":"v1","kind":"List","items":[` +
			`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p1"}},` +
			`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p2"}},` +
			`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p3"}}` +
			`]}`

		mux := newMuxWithLimits(zap.NewNop().Sugar(), "", offlineSchemaConfig(), limits)
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(listBody))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("expired request deadline returns 504 Gateway Timeout", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML)).WithContext(ctx)
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusGatewayTimeout, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("client cancellation stops cleanly without writing 400", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML)).WithContext(ctx)
		mux.ServeHTTP(rec, req)

		if rec.statusWrites != 0 {
			t.Fatalf("got %d status writes on canceled request, want 0 (code=%d body=%q)", rec.statusWrites, rec.Code, rec.Body.String())
		}
	})

	t.Run("deeply nested JSON returns 413", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		deepJSON := strings.Repeat(`{"a":`, 5000) + `1` + strings.Repeat(`}`, 5000)
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(deepJSON))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})

	t.Run("YAML scalar-alias amplification returns 413", func(t *testing.T) {
		mux := newMux(zap.NewNop().Sugar(), "", offlineSchemaConfig())
		rec := newStatusCountingRecorder()
		bigStr := strings.Repeat("A", 200*1024)
		var b strings.Builder
		b.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: bomb\ndata:\n  seed: &big \"")
		b.WriteString(bigStr)
		b.WriteString("\"\n  refs:\n")
		for i := 0; i < 600; i++ {
			b.WriteString("  - *big\n")
		}
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(b.String()))
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
		if rec.statusWrites != 1 {
			t.Fatalf("got %d status writes, want 1", rec.statusWrites)
		}
	})
}

func TestScanHandlerReusesSchemaValidatorAcrossRequests(t *testing.T) {
	var fetches atomic.Int32
	schemaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	defer schemaSrv.Close()

	cfg := ruler.NewDefaultSchemaConfig()
	cfg.Locations = []string{schemaSrv.URL + "/{{ .ResourceKind }}.json"}
	mux := newMuxWithLimits(zap.NewNop().Sugar(), "", cfg, DefaultLimits())

	// 5 sequential requests must fetch the schema only once.
	for i := 0; i < 5; i++ {
		rec := newStatusCountingRecorder()
		req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML))
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("sequential request %d: got status %d, want 200 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("got %d schema fetches across 5 sequential requests, want 1", got)
	}

	// 10 concurrent requests against the warm validator must remain race-free and add zero fetches.
	var wg sync.WaitGroup
	errCh := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := newStatusCountingRecorder()
			req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML))
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- errors.New(rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent request failed: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("got %d schema fetches after concurrent warm requests, want 1", got)
	}
}

func TestScanHandlerEnforcesScanTimeoutOnSlowSchemaServer(t *testing.T) {
	unblock := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-time.After(2 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	t.Cleanup(func() {
		close(unblock)
		slowSrv.Close()
	})

	cfg := ruler.NewDefaultSchemaConfig()
	cfg.Locations = []string{slowSrv.URL + "/{{ .ResourceKind }}.json"}
	limits := DefaultLimits()
	limits.ScanTimeout = 60 * time.Millisecond
	mux := newMuxWithLimits(zap.NewNop().Sugar(), "", cfg, limits)

	start := time.Now()
	rec := newStatusCountingRecorder()
	req := httptest.NewRequest(http.MethodPost, "/scan", strings.NewReader(testPodYAML))
	mux.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("got status %d, want %d (body=%s)", rec.Code, http.StatusGatewayTimeout, rec.Body.String())
	}
	if rec.statusWrites != 1 {
		t.Fatalf("got %d status writes, want 1", rec.statusWrites)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("slow schema timeout took %v, expected prompt 504 near %v", elapsed, limits.ScanTimeout)
	}
}
