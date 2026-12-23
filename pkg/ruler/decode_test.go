package ruler

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
)

const safePodYAML = `apiVersion: v1
kind: Pod
metadata:
  name: safe-pod
spec:
  containers:
    - name: app
      image: nginx:1.25
      securityContext:
        readOnlyRootFilesystem: true
        runAsNonRoot: true
        runAsUser: 10001
        capabilities:
          drop:
            - ALL
`

const evilPodYAML = `apiVersion: v1
kind: Pod
metadata:
  name: evil-pod
spec:
  hostNetwork: true
  hostPID: true
  containers:
    - name: pwn
      image: alpine:3.20
      securityContext:
        privileged: true
`

const evilCRBYAML = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: evil-anon
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - kind: User
    name: system:anonymous
`

func TestRulesetRunMultiDocBypassVectors(t *testing.T) {
	cfg := NewDefaultSchemaConfig()
	cfg.DisableValidation = true

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name          string
		input         string
		wantObjects   []string
		wantSecondNeg bool
	}{
		{
			name:          "standard separator",
			input:         safePodYAML + "\n---\n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "trailing space on separator",
			input:         safePodYAML + "\n--- \n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "trailing tab on separator",
			input:         safePodYAML + "\n---\t\n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "trailing comment on separator",
			input:         safePodYAML + "\n--- # comment\n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "CRLF line endings",
			input:         strings.ReplaceAll(safePodYAML+"\n---\n"+evilPodYAML, "\n", "\r\n"),
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "mixed CRLF and LF with trailing spaces",
			input:         strings.ReplaceAll(safePodYAML, "\n", "\r\n") + "\r\n---   \r\n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "document end marker followed by trailing-space separator",
			input:         safePodYAML + "\n...\n--- \n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "trailing space before ClusterRoleBinding",
			input:         safePodYAML + "\n--- \n" + evilCRBYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "ClusterRoleBinding/evil-anon.default"},
			wantSecondNeg: true,
		},
		{
			name: "concatenated JSON objects",
			input: `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"safe-pod"},"spec":{"containers":[{"name":"app","image":"nginx","securityContext":{"readOnlyRootFilesystem":true}}]}}` + "\n" +
				`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"evil-pod"},"spec":{"hostNetwork":true,"containers":[{"name":"pwn","image":"alpine","securityContext":{"privileged":true}}]}}`,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name: "JSON document followed by YAML document",
			input: `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"safe-pod"},"spec":{"containers":[{"name":"app","image":"nginx","securityContext":{"readOnlyRootFilesystem":true}}]}}` +
				"\n--- \n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name: "YAML flow mapping",
			input: `{apiVersion: v1, kind: Pod, metadata: {name: safe-pod}, spec: {containers: [{name: app, image: nginx, securityContext: {readOnlyRootFilesystem: true}}]}}` +
				"\n--- \n" + evilPodYAML,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name:          "UTF-8 BOM and leading/consecutive empty docs",
			input:         "\xef\xbb\xbf---\n# comment only\n---\nnull\n--- \n" + safePodYAML + "\n---\n\n--- \n" + evilPodYAML + "\n---\n",
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name: "Kubernetes v1 List in YAML",
			input: `apiVersion: v1
kind: List
items:
  - apiVersion: v1
    kind: Pod
    metadata:
      name: safe-pod
    spec:
      containers:
        - name: app
          image: nginx
          securityContext:
            readOnlyRootFilesystem: true
  - apiVersion: v1
    kind: Pod
    metadata:
      name: evil-pod
    spec:
      hostNetwork: true
      containers:
        - name: pwn
          image: alpine
          securityContext:
            privileged: true
`,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name: "Kubernetes v1 List in JSON",
			input: `{"apiVersion":"v1","kind":"List","items":[` +
				`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"safe-pod"},"spec":{"containers":[{"name":"app","image":"nginx","securityContext":{"readOnlyRootFilesystem":true}}]}},` +
				`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"evil-pod"},"spec":{"hostNetwork":true,"containers":[{"name":"pwn","image":"alpine","securityContext":{"privileged":true}}]}}]}`,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
		{
			name: "Kubernetes typed PodList with omitted item kind/apiVersion",
			input: `apiVersion: v1
kind: PodList
items:
  - metadata:
      name: safe-pod
    spec:
      containers:
        - name: app
          image: nginx
          securityContext:
            readOnlyRootFilesystem: true
  - metadata:
      name: evil-pod
    spec:
      hostNetwork: true
      containers:
        - name: pwn
          image: alpine
          securityContext:
            privileged: true
`,
			wantObjects:   []string{"Pod/safe-pod.default", "Pod/evil-pod.default"},
			wantSecondNeg: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reports, err := rs.Run("manifest.yaml", []byte(tt.input), cfg)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(reports) != len(tt.wantObjects) {
				t.Fatalf("got %d reports, want %d: %+v", len(reports), len(tt.wantObjects), reports)
			}
			for i, wantObj := range tt.wantObjects {
				if reports[i].Object != wantObj {
					t.Errorf("report[%d].Object = %q, want %q", i, reports[i].Object, wantObj)
				}
			}
			if tt.wantSecondNeg && reports[1].Score >= 0 {
				t.Errorf("expected negative score for second malicious manifest, got %d", reports[1].Score)
			}
		})
	}
}

func TestDecodeManifestBytesEdgeCases(t *testing.T) {
	t.Run("block scalar with indented dashes is single document", func(t *testing.T) {
		input := `apiVersion: v1
kind: ConfigMap
metadata:
  name: notes
data:
  doc.md: |
    hello
    ---
    world
`
		var docs [][]byte
		err := decodeManifestBytes(context.Background(), []byte(input), DecodeLimits{}, func(b []byte) error {
			docs = append(docs, b)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(docs) != 1 {
			t.Fatalf("got %d docs, want 1", len(docs))
		}
	})

	t.Run("anchors and merge keys with override work", func(t *testing.T) {
		input := `apiVersion: v1
kind: Pod
metadata:
  name: merge-pod
  labels: &base
    a: "1"
    b: "2"
spec:
  containers:
    - name: app
      image: nginx
      securityContext: &sc
        readOnlyRootFilesystem: true
        privileged: false
    - name: override
      image: nginx
      securityContext:
        <<: *sc
        privileged: true
`
		cfg := NewDefaultSchemaConfig()
		cfg.DisableValidation = true
		rs, _ := NewRuleset(zap.NewNop().Sugar())
		reports, err := rs.Run("merge.yaml", []byte(input), cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(reports) != 1 || reports[0].Score >= 0 {
			t.Fatalf("expected merged override privileged:true to trigger negative score, got %+v", reports)
		}
	})

	t.Run("empty and null streams return InvalidInputError", func(t *testing.T) {
		for _, raw := range []string{
			"",
			"   \n\t\r\n",
			"---",
			"---\n---\n",
			"# just a comment\n",
			"null\n",
			"~\n",
			"apiVersion: v1\nkind: List\nitems: []\n",
			`{"apiVersion":"v1","kind":"List","items":[]}`,
		} {
			err := decodeManifestBytes(context.Background(), []byte(raw), DecodeLimits{}, func([]byte) error { return nil })
			var invErr *InvalidInputError
			if !errors.As(err, &invErr) {
				t.Errorf("input %q: got err=%v, want *InvalidInputError", raw, err)
			}
		}
	})

	t.Run("empty JSON object {} emits one document", func(t *testing.T) {
		var docs [][]byte
		err := decodeManifestBytes(context.Background(), []byte("{}\n"), DecodeLimits{}, func(b []byte) error {
			docs = append(docs, b)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(docs) != 1 || string(docs[0]) != "{}" {
			t.Fatalf("got %q, want single {}", docs)
		}
	})

	t.Run("float64 YAML map keys preserve full 64-bit precision", func(t *testing.T) {
		input := "1.0000001: a\n1.0000002: b\n"
		var docs [][]byte
		err := decodeManifestBytes(context.Background(), []byte(input), DecodeLimits{}, func(b []byte) error {
			docs = append(docs, b)
			return nil
		})
		if err != nil {
			t.Fatalf("distinct float64 keys collided unexpectedly: %v", err)
		}
		if len(docs) != 1 || !strings.Contains(string(docs[0]), `"1.0000001"`) || !strings.Contains(string(docs[0]), `"1.0000002"`) {
			t.Fatalf("lost float64 key precision: %s", docs[0])
		}
	})

	t.Run("empty List or null items in doc 1 does not suppress doc 2", func(t *testing.T) {
		input := "apiVersion: v1\nkind: List\nitems: []\n---\napiVersion: v1\nkind: List\nitems: null\n---\n" + evilPodYAML
		var docs [][]byte
		err := decodeManifestBytes(context.Background(), []byte(input), DecodeLimits{}, func(b []byte) error {
			docs = append(docs, b)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(docs) != 1 || !strings.Contains(string(docs[0]), `"evil-pod"`) {
			t.Fatalf("expected evil-pod from doc 3, got %d docs", len(docs))
		}
	})

	t.Run("typed List preserves existing item apiVersion and fills empty kind", func(t *testing.T) {
		input := `apiVersion: v1
kind: PodList
items:
  - apiVersion: v1
    kind: ""
    metadata:
      name: p1
    spec:
      containers:
        - name: app
          image: nginx
`
		var docs [][]byte
		err := decodeManifestBytes(context.Background(), []byte(input), DecodeLimits{}, func(b []byte) error {
			docs = append(docs, b)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(docs) != 1 || !strings.Contains(string(docs[0]), `"kind":"Pod"`) || !strings.Contains(string(docs[0]), `"apiVersion":"v1"`) {
			t.Fatalf("unexpected typed list item JSON: %s", docs[0])
		}
	})

	t.Run("JSON List case-variant shadowing keys cannot hide real items", func(t *testing.T) {
		const (
			safePodJSON = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"safe-pod"},"spec":{"containers":[{"name":"app","image":"nginx:1.25","securityContext":{"readOnlyRootFilesystem":true,"runAsNonRoot":true,"runAsUser":10001,"capabilities":{"drop":["ALL"]}}}]}}`
			evilPodJSON = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"evil-pod"},"spec":{"hostNetwork":true,"hostPID":true,"containers":[{"name":"pwn","image":"alpine:3.20","securityContext":{"privileged":true}}]}}`
		)
		cases := []struct {
			name  string
			input string
		}{
			{
				name:  "List with Items shadowing items",
				input: `{"apiVersion":"v1","kind":"List","items":[` + evilPodJSON + `],"Items":[` + safePodJSON + `]}`,
			},
			{
				name:  "List with empty Items shadowing items",
				input: `{"apiVersion":"v1","kind":"List","items":[` + evilPodJSON + `],"Items":[]}`,
			},
			{
				name:  "List with Kind shadowing kind",
				input: `{"apiVersion":"v1","kind":"List","Kind":"Pod","items":[` + evilPodJSON + `]}`,
			},
			{
				name:  "PodList with Items shadowing items",
				input: `{"apiVersion":"v1","kind":"PodList","items":[` + evilPodJSON + `],"Items":[` + safePodJSON + `]}`,
			},
			{
				name:  "Nested List with Items shadowing items",
				input: `{"apiVersion":"v1","kind":"List","items":[{"apiVersion":"v1","kind":"List","items":[` + evilPodJSON + `],"Items":[` + safePodJSON + `]}]}`,
			},
		}

		rs, err := NewRuleset(zap.NewNop().Sugar())
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reports, err := rs.Run("shadow.json", []byte(tc.input), SchemaConfig{DisableValidation: true})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(reports) != 1 {
					t.Fatalf("got %d reports, want 1", len(reports))
				}
				if reports[0].Object != "Pod/evil-pod.default" {
					t.Fatalf("got object %q, want Pod/evil-pod.default (shadowing bypass!)", reports[0].Object)
				}
				if reports[0].Score >= 0 {
					t.Fatalf("expected negative score for evil pod, got %d", reports[0].Score)
				}
			})
		}
	})

	t.Run("preserves exact YAML error for form-prefix-not-file.json regression", func(t *testing.T) {
		input := "not-file={\n  \"apiVersion\": \"v1\",\n  \"kind\": \"Pod\"\n}\n"
		err := decodeManifestBytes(context.Background(), []byte(input), DecodeLimits{}, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error")
		}
		want := "yaml: line 2: mapping values are not allowed in this context"
		if err.Error() != want {
			t.Fatalf("got %q, want %q", err.Error(), want)
		}
	})

	t.Run("malformed inputs fail closed", func(t *testing.T) {
		badInputs := []struct {
			name  string
			input string
		}{
			{name: "bare doc end before second doc", input: "a: 1\n...\nb: 2\n"},
			{name: "JSON followed by trailing garbage", input: `{"apiVersion":"v1","kind":"Pod"} garbage`},
			{name: "malformed second YAML doc", input: safePodYAML + "\n---\n:\n  - [unclosed"},
			{name: "YAML alias bomb", input: `
a: &a ["x","x","x","x","x","x","x","x","x"]
b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]
c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]
d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]
e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]
`},
			{name: "key collision int vs string", input: "1: a\n\"1\": b\n"},
			{name: "non-finite float NaN", input: "a: .nan\n"},
			{name: "non-finite float Inf", input: "a: .inf\n"},
			{name: "List with non-array items", input: "apiVersion: v1\nkind: List\nitems: not-a-list\n"},
			{name: "List with non-object item", input: "apiVersion: v1\nkind: List\nitems:\n  - just-a-string\n"},
			{name: "PodList with conflicting item kind", input: "apiVersion: v1\nkind: PodList\nitems:\n  - kind: Service\n    metadata:\n      name: wrong\n"},
			{name: "deeply nested List exceeds depth cap", input: strings.Repeat(`{"apiVersion":"v1","kind":"List","items":[`, 12) + `{"apiVersion":"v1","kind":"Pod"}` + strings.Repeat(`]}`, 12)},
		}

		for _, tc := range badInputs {
			t.Run(tc.name, func(t *testing.T) {
				err := decodeManifestBytes(context.Background(), []byte(tc.input), DecodeLimits{}, func([]byte) error { return nil })
				if err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}
