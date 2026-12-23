package ruler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
)

// TestValidateSchemaHTTP is a quick test to ensure the schemas
// are fetched from the right location which depends of the GVK and
// if a Kubernetes version is specified. This does not intend to cover
// every possible location as this is already tested in kubeconform,
// just ensuring using SchemaConfig works as expected to pass parameters.
func TestValidateSchemaHTTP(t *testing.T) {
	var tests = []struct {
		name               string
		data               string
		kubernetesVersion  string
		expectedSchemaPath string
		disableValidation  bool
	}{
		{
			name: "kubernetes version not specified",
			data: `
apiVersion: apps/v1
kind: Deployment
metadata:
  creationTimestamp: null
  labels:
    app: test
  name: test
spec:
  replicas: 1
  selector:
    matchLabels:
      app: test
  template:
    metadata:
      labels:
        app: test
    spec:
      containers:
      - image: test
        name: test
`,
			kubernetesVersion:  "",
			expectedSchemaPath: "/master-standalone-strict/deployment-apps-v1.json",
		},
		{
			name: "kubernetes version specified",
			data: `
apiVersion: v1
kind: Pod
metadata:
  creationTimestamp: null
  labels:
    app: test
  name: test
spec:
  replicas: 1
  selector:
    matchLabels:
      app: test
  template:
    metadata:
      labels:
        app: test
    spec:
      containers:
      - image: test
        name: test
`,
			kubernetesVersion:  "1.25.4",
			expectedSchemaPath: "/v1.25.4-standalone-strict/pod-v1.json",
		},
		{
			name: "validation disabled",
			data: `
apiVersion: v1
kind: Pod
metadata:
  creationTimestamp: null
  labels:
    app: test
  name: test
spec:
  replicas: 1
  selector:
    matchLabels:
      app: test
  template:
    metadata:
      labels:
        app: test
    spec:
      containers:
      - image: test
        name: test
`,
			disableValidation: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()

			called := false
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.URL.Path != tt.expectedSchemaPath {
					t.Errorf("Path: expected %s, actual %s", tt.expectedSchemaPath, r.URL.Path)
				}
			})

			config := NewDefaultSchemaConfig()
			config.DisableValidation = tt.disableValidation
			config.Locations = []string{server.URL}
			config.ValidatorOpts.KubernetesVersion = tt.kubernetesVersion

			ruleset, err := NewRuleset(zap.NewNop().Sugar())
			if err != nil {
				t.Fatal(err.Error())
			}
			reports, err := ruleset.Run("kube.yaml", []byte(tt.data), config)
			if err != nil || len(reports) == 0 {
				t.Fatal(err.Error())
			}

			if tt.disableValidation && called {
				t.Error("Validation is disabled but validator tried to fetch a schema")
			}

			// We don't actually test validation with a proper schema
			// as this is already done in the ruleset checks.
		})
	}
}

const minimalPodJSONSchema = `{
  "type": "object",
  "required": ["apiVersion", "kind", "spec"],
  "properties": {
    "apiVersion": {"type": "string"},
    "kind": {"type": "string"},
    "metadata": {"type": "object"},
    "spec": {"type": "object"}
  }
}`

func TestValidateSchemaReusesValidatorWithinScan(t *testing.T) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(minimalPodJSONSchema))
	}))
	defer srv.Close()

	var docs []string
	for i := 0; i < 10; i++ {
		docs = append(docs, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: pod-%d
spec:
  containers:
    - name: app
      image: nginx:1.25
`, i))
	}
	manifest := []byte(strings.Join(docs, "\n---\n"))

	cfg := NewDefaultSchemaConfig()
	cfg.Locations = []string{srv.URL}

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	reports, err := rs.Run("pods.yaml", manifest, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 10 {
		t.Fatalf("got %d reports, want 10", len(reports))
	}
	for i, rep := range reports {
		if !rep.Valid {
			t.Errorf("report[%d] unexpectedly invalid: %s", i, rep.Message)
		}
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("schema fetched %d times for 10 identical-kind docs, want 1", got)
	}
}

func TestValidateResourceAvoidsStreamAllocationAmplification(t *testing.T) {
	// 100 tiny documents (~900 bytes total). Previously kubeconform's
	// Validate/FromStream allocated ~404 MiB (4 MiB per doc).
	payload := []byte(strings.Repeat("a: 1\n---\n", 100))

	cfg := NewDefaultSchemaConfig()
	cfg.Locations = []string{"/nonexistent-schema-dir/{{ .ResourceKind }}.json"}

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)

	reports, err := rs.Run("amp.yaml", payload, cfg)
	if err != nil {
		t.Fatal(err)
	}

	runtime.ReadMemStats(&m2)
	if len(reports) != 100 {
		t.Fatalf("got %d reports, want 100", len(reports))
	}

	allocMiB := float64(m2.TotalAlloc-m1.TotalAlloc) / (1024 * 1024)
	if allocMiB > 25 {
		t.Fatalf("excessive allocation for 100 tiny docs: %.2f MiB (want < 25 MiB)", allocMiB)
	}
}

func TestRunWithOptionsEnforcesLimits(t *testing.T) {
	cfg := NewDefaultSchemaConfig()
	cfg.DisableValidation = true

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("MaxDocuments blocks multi-doc stream", func(t *testing.T) {
		payload := []byte(strings.Repeat(safePodYAML+"\n---\n", 5))
		_, err := rs.RunWithOptions(context.Background(), "multi.yaml", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxDocuments: 3},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("MaxDocuments counts empty separator spam", func(t *testing.T) {
		payload := []byte(strings.Repeat("---\n", 10) + safePodYAML)
		_, err := rs.RunWithOptions(context.Background(), "spam.yaml", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxDocuments: 5},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("MaxDocuments blocks concatenated JSON", func(t *testing.T) {
		one := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p"}}`
		payload := []byte(strings.Repeat(one+"\n", 5))
		_, err := rs.RunWithOptions(context.Background(), "multi.json", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxDocuments: 3},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("MaxResources blocks List expansion amplification", func(t *testing.T) {
		var items []string
		for i := 0; i < 6; i++ {
			items = append(items, fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p-%d"}}`, i))
		}
		payload := []byte(`{"apiVersion":"v1","kind":"List","items":[` + strings.Join(items, ",") + `]}`)
		_, err := rs.RunWithOptions(context.Background(), "list.json", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxDocuments: 10, MaxResources: 4},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("MaxJSONBytes bounds cumulative emitted JSON", func(t *testing.T) {
		payload := []byte(strings.Repeat(safePodYAML+"\n---\n", 3))
		_, err := rs.RunWithOptions(context.Background(), "size.yaml", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxJSONBytes: 256},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("YAML scalar-alias amplification aborts early without huge allocation", func(t *testing.T) {
		bigStr := strings.Repeat("A", 200*1024)
		var b strings.Builder
		b.WriteString("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: bomb\ndata:\n  seed: &big \"")
		b.WriteString(bigStr)
		b.WriteString("\"\n  refs:\n")
		for i := 0; i < 600; i++ {
			b.WriteString("  - *big\n")
		}
		payload := []byte(b.String())

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		_, err := rs.RunWithOptions(context.Background(), "alias-bomb.yaml", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxJSONBytes: 32 << 20},
		})

		runtime.ReadMemStats(&after)
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
		allocBytes := after.TotalAlloc - before.TotalAlloc
		const maxAllowedBytes = 25 << 20
		if allocBytes > maxAllowedBytes {
			t.Fatalf("scalar-alias bomb allocated %.2f MiB (limit %.2f MiB)",
				float64(allocBytes)/(1024*1024), float64(maxAllowedBytes)/(1024*1024))
		}
	})

	t.Run("JSON escape expansion enforces MaxJSONBytes during encoding", func(t *testing.T) {
		// Control characters expand 6x (\u0000) in JSON; ensure bounded encoder rejects it.
		rawVal := strings.Repeat("\x00", 512)
		payload := []byte(fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: esc\ndata:\n  v: %q\n", rawVal))
		_, err := rs.RunWithOptions(context.Background(), "escape.yaml", payload, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxJSONBytes: 1024},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("got err=%v, want *InputLimitError", err)
		}
	})

	t.Run("JSON deep nesting enforces MaxYAMLDepth", func(t *testing.T) {
		// Exact boundary (depth 4 allowed when MaxYAMLDepth=4)
		okJSON := []byte(`{"a":{"b":{"c":{"d":1}}}}`)
		if _, err := rs.RunWithOptions(context.Background(), "ok-depth.json", okJSON, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxYAMLDepth: 4},
		}); err != nil {
			t.Fatalf("exact depth 4 failed: %v", err)
		}

		// MaxYAMLDepth+1 rejected with InputLimitError
		overJSON := []byte(`{"a":{"b":{"c":{"d":{"e":1}}}}}`)
		_, err := rs.RunWithOptions(context.Background(), "over-depth.json", overJSON, ScanOptions{
			Schema: cfg,
			Limits: DecodeLimits{MaxYAMLDepth: 4},
		})
		var limitErr *InputLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("depth 5 with limit 4: got err=%v, want *InputLimitError", err)
		}

		// 5000-level JSON rejected under default MaxYAMLDepth (128)
		deep5000 := []byte(strings.Repeat(`{"a":`, 5000) + `1` + strings.Repeat(`}`, 5000))
		_, err = rs.RunWithOptions(context.Background(), "deep5000.json", deep5000, ScanOptions{
			Schema: cfg,
		})
		if !errors.As(err, &limitErr) {
			t.Fatalf("depth 5000: got err=%v, want *InputLimitError", err)
		}

		// 20000-level JSON (exceeds Go json.Decoder 10000 guard) also returns InputLimitError
		deep20000 := []byte(strings.Repeat(`{"a":`, 20000) + `1` + strings.Repeat(`}`, 20000))
		_, err = rs.RunWithOptions(context.Background(), "deep20000.json", deep20000, ScanOptions{
			Schema: cfg,
		})
		if !errors.As(err, &limitErr) {
			t.Fatalf("depth 20000: got err=%v, want *InputLimitError", err)
		}
	})
}

func TestRunContextCancellation(t *testing.T) {
	t.Run("pre-canceled context performs zero schema fetches", func(t *testing.T) {
		var fetches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetches.Add(1)
			_, _ = w.Write([]byte(minimalPodJSONSchema))
		}))
		defer srv.Close()

		cfg := NewDefaultSchemaConfig()
		cfg.Locations = []string{srv.URL}

		rs, err := NewRuleset(zap.NewNop().Sugar())
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		reports, err := rs.RunContext(ctx, "pod.yaml", []byte(safePodYAML), cfg)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		if len(reports) != 0 {
			t.Fatalf("expected 0 reports, got %d", len(reports))
		}
		if fetches.Load() != 0 {
			t.Fatalf("expected 0 schema fetches, got %d", fetches.Load())
		}
	})

	t.Run("cancellation between documents stops remaining docs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var fetches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetches.Add(1)
			cancel()
			_, _ = w.Write([]byte(minimalPodJSONSchema))
		}))
		defer srv.Close()

		cfg := NewDefaultSchemaConfig()
		cfg.Locations = []string{srv.URL}

		rs, err := NewRuleset(zap.NewNop().Sugar())
		if err != nil {
			t.Fatal(err)
		}

		payload := []byte(safePodYAML + "\n---\n" + evilCRBYAML)
		_, err = rs.RunContext(ctx, "multi.yaml", payload, cfg)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
		if got := fetches.Load(); got != 1 {
			t.Fatalf("expected only 1 schema fetch before cancellation, got %d", got)
		}
	})
}

func TestRunWithOptionsConcurrentScansRaceFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(minimalPodJSONSchema))
	}))
	defer srv.Close()

	cfg := NewDefaultSchemaConfig()
	cfg.Locations = []string{srv.URL}

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte(safePodYAML + "\n---\n" + evilPodYAML)
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports, err := rs.RunWithOptions(context.Background(), "concurrent.yaml", payload, ScanOptions{
				Schema: cfg,
				Limits: DecodeLimits{MaxDocuments: 16, MaxResources: 16},
			})
			if err != nil {
				errCh <- err
				return
			}
			if len(reports) != 2 {
				errCh <- fmt.Errorf("got %d reports, want 2", len(reports))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestSchemaValidatorBoundedRotationAndReuse(t *testing.T) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(minimalPodJSONSchema))
	}))
	defer srv.Close()

	cfg := NewDefaultSchemaConfig()
	cfg.Locations = []string{srv.URL + "/{{ .ResourceKind }}.json"}
	sv := NewSchemaValidator(cfg)
	sv.maxKeys = 3

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	// Same GVK across 5 separate scans reuses the cached validator (1 fetch total).
	for i := 0; i < 5; i++ {
		reports, err := rs.RunWithOptions(context.Background(), "pod.yaml", []byte(safePodYAML), ScanOptions{
			Schema:    cfg,
			Validator: sv,
		})
		if err != nil || len(reports) != 1 || !reports[0].Valid {
			t.Fatalf("scan %d failed: reports=%+v err=%v", i, reports, err)
		}
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("got %d schema fetches across 5 Pod scans, want 1", got)
	}

	// Flooding distinct GVKs rotates the underlying validator so seen stays bounded.
	for i := 0; i < 6; i++ {
		doc := fmt.Sprintf(`{"apiVersion":"v1","kind":"CustomKind%d","metadata":{"name":"x"}}`, i)
		if _, err := rs.RunWithOptions(context.Background(), "custom.json", []byte(doc), ScanOptions{
			Schema:    cfg,
			Validator: sv,
		}); err != nil {
			t.Fatalf("custom scan %d failed: %v", i, err)
		}
	}
	sv.mu.Lock()
	seenCount := len(sv.seen)
	sv.mu.Unlock()
	if seenCount > sv.maxKeys {
		t.Fatalf("SchemaValidator seen=%d exceeds maxKeys=%d", seenCount, sv.maxKeys)
	}
}

func BenchmarkRunMultiDocument(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(minimalPodJSONSchema))
	}))
	defer srv.Close()

	var docs []string
	for i := 0; i < 25; i++ {
		docs = append(docs, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: bench-pod-%d
spec:
  containers:
    - name: app
      image: nginx:1.25
`, i))
	}
	payload := []byte(strings.Join(docs, "\n---\n"))

	cfg := NewDefaultSchemaConfig()
	cfg.Locations = []string{srv.URL}

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reports, err := rs.Run("bench.yaml", payload, cfg)
		if err != nil || len(reports) != 25 {
			b.Fatalf("unexpected result: len=%d err=%v", len(reports), err)
		}
	}
}
