package ruler

import (
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestRuleset_Run(t *testing.T) {
	tests := []struct {
		name, data string
	}{
		{
			name: "valid yaml",
			data: `
---
apiVersion: apps/v1
kind: Deployment
spec:
  selector:
    matchLabels:
      app: podinfo
  template:
    metadata:
      annotations:
        prometheus.io/scrape: "true"
      labels:
        app: podinfo
    spec:
      hostNetwork: true
      initContainers:
        - name: init1
          securityContext:
            readOnlyRootFilesystem: true
        - name: init2
          securityContext:
            readOnlyRootFilesystem: false
        - name: init3
      containers:
        - name: c1
        - name: c2
          securityContext:
            readOnlyRootFilesystem: false
            runAsNonRoot: true
            runAsUser: 1001
        - name: c3
          securityContext:
            readOnlyRootFilesystem: true
`,
		},
		{
			name: "valid json",
			data: `
{
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "spec": {
    "selector": {
      "matchLabels": {
        "app": "podinfo"
      }
    },
    "template": {
      "metadata": {
        "annotations": {
          "prometheus.io/scrape": "true"
        },
        "labels": {
          "app": "podinfo"
        }
      },
      "spec": {
        "hostNetwork": true,
        "initContainers": [
          {
            "name": "init1",
            "securityContext": {
              "readOnlyRootFilesystem": true
            }
          },
          {
            "name": "init2",
            "securityContext": {
              "readOnlyRootFilesystem": false
            }
          },
          {
            "name": "init3"
          }
        ],
        "containers": [
          {
            "name": "c1"
          },
          {
            "name": "c2",
            "securityContext": {
              "readOnlyRootFilesystem": false,
              "runAsNonRoot": true,
              "runAsUser": 1001
            }
          },
          {
            "name": "c3",
            "securityContext": {
              "readOnlyRootFilesystem": true
            }
          }
        ]
      }
    }
  }
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := NewDefaultSchemaConfig()
			ruleset, err := NewRuleset(zap.NewNop().Sugar())
			if err != nil {
				t.Fatal(err.Error())
			}
			reports, err := ruleset.Run("kube.yaml", []byte(tt.data), config)
			if err != nil || len(reports) == 0 {
				t.Fatal(err.Error())
			}

			report := reports[0]

			critical := len(report.Scoring.Critical)
			if critical < 1 {
				t.Errorf("Got %v critical rules wanted many", critical)
			}

			advise := len(report.Scoring.Advise)
			if advise < 1 {
				t.Errorf("Got %v advise rules wanted many", advise)
			}

			if report.Score > 0 {
				t.Errorf("Got score %v wanted a negative value", report.Score)
			}

		})
	}
}

func TestRuleset_Run_NoSchemaValidation(t *testing.T) {
	tests := []struct {
		name, data string
	}{
		{
			name: "missing selectors",
			data: `
---
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      hostNetwork:
      containers:
        - name: c1
          securityContext:
            readOnlyRootFilesystem: true
            runAsNonRoot: true
        - name: c2
          securityContext:
            readOnlyRootFilesystem: true
            runAsNonRoot: true
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := NewDefaultSchemaConfig()
			config.DisableValidation = true

			ruleset, err := NewRuleset(zap.NewNop().Sugar())
			if err != nil {
				t.Fatal(err.Error())
			}
			reports, err := ruleset.Run("kube.yaml", []byte(tt.data), config)
			if err != nil || len(reports) == 0 {
				t.Fatal(err.Error())
			}

			report := reports[0]

			if report.Score != 2 {
				t.Errorf("Got score: %d, expected: 2", report.Score)
			}

		})
	}
}

func TestRuleset_Run_Invalid(t *testing.T) {
	tests := []struct {
		name, data      string
		expectedMessage string
	}{
		{
			name: "missing selectors",
			data: `
---
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      hostNetwork:
      initContainers:
        - name: init1
      containers:
        - name: c1
        - name: c2
`,
			// Got error problem validating schema. Check JSON formatting: jsonschema: '/spec' does not validate with
			// 'https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/master-standalone-strict/deployment-apps-v1.json#' - at '/spec': missing property 'selector'
			expectedMessage: " - at '/spec': missing property 'selector'",
		},
		{
			name: "replicas has wrong type string",
			data: `
---
apiVersion: apps/v1
kind: Deployment
spec:
  replicas: "2"
  selector:
    matchLabels:
      app: podinfo
  template:
    spec:
      initContainers:
        - name: init1
      containers:
        - name: c1
        - name: c2
`,
			// Got error problem validating schema. Check JSON formatting: jsonschema validation failed with
			// 'https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/master-standalone-strict/deployment-apps-v1.json#' - at '/spec/replicas': got string, want null or integer
			expectedMessage: " - at '/spec/replicas': got string, want null or integer",
		},
		{
			name: "resource kind does not exist",
			data: `
---
apiVersion: apps/v1
kind: Deployment2
spec:
  template:
    spec:
      initContainers:
        - name: init1
      containers:
        - name: c1
        - name: c2
`,
			expectedMessage: "could not find schema for Deployment2",
		},
		{
			name: "resource kind is not supported (ConfigMap)",
			data: `
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: config
data:
  color: blue
`,
			expectedMessage: "not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := NewDefaultSchemaConfig()
			ruleset, err := NewRuleset(zap.NewNop().Sugar())
			if err != nil {
				t.Fatal(err.Error())
			}
			reports, err := ruleset.Run("kube.yaml", []byte(tt.data), config)
			if err != nil || len(reports) == 0 {
				t.Fatal(err.Error())
			}

			report := reports[0]

			if report.Message == "" || !strings.Contains(report.Message, tt.expectedMessage) {
				t.Errorf("Got error %v, expected: %v", report.Message, tt.expectedMessage)
			}
		})
	}

}

func TestRuleset_Get_intoto(t *testing.T) {
	var data = `
---
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      hostNetwork: true
      initContainers:
        - name: init1
          securityContext:
            readOnlyRootFilesystem: true
        - name: init2
          securityContext:
            readOnlyRootFilesystem: false
        - name: init3
      containers:
        - name: c1
        - name: c2
          securityContext:
            readOnlyRootFilesystem: false
            runAsNonRoot: true
            runAsUser: 1001
        - name: c3
          securityContext:
            readOnlyRootFilesystem: true

`

	config := NewDefaultSchemaConfig()
	ruleset, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err.Error())
	}
	reports, err := ruleset.Run("kube.yaml", []byte(data), config)
	if err != nil || len(reports) == 0 {
		t.Fatal(err.Error())
	}

	link := GenerateInTotoLink(reports, []byte(data)).Signed.(InTotoLink)

	if len(link.Materials) < 1 || len(link.Products) < 1 {
		t.Errorf("Should have generated a report with at least one material and a product %+v",
			link)
	}
}

func TestRuleset_Run_SpecificRules(t *testing.T) {
	tests := []struct {
		name, data string
	}{
		{
			name: "valid yaml",
			data: `
---
apiVersion: apps/v1
kind: Deployment
spec:
  selector:
    matchLabels:
      app: podinfo
  template:
    metadata:
      annotations:
        prometheus.io/scrape: "true"
      labels:
        app: podinfo
    spec:
      hostNetwork: true
      initContainers:
        - name: init1
          securityContext:
            readOnlyRootFilesystem: true
        - name: init2
          securityContext:
            readOnlyRootFilesystem: false
        - name: init3
      containers:
        - name: c1
        - name: c2
          securityContext:
            readOnlyRootFilesystem: false
            runAsNonRoot: true
            runAsUser: 1001
        - name: c3
          securityContext:
            readOnlyRootFilesystem: true
`,
		},
		{
			name: "valid json",
			data: `
{
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "spec": {
    "selector": {
      "matchLabels": {
        "app": "podinfo"
      }
    },
    "template": {
      "metadata": {
        "annotations": {
          "prometheus.io/scrape": "true"
        },
        "labels": {
          "app": "podinfo"
        }
      },
      "spec": {
        "hostNetwork": true,
        "initContainers": [
          {
            "name": "init1",
            "securityContext": {
              "readOnlyRootFilesystem": true
            }
          },
          {
            "name": "init2",
            "securityContext": {
              "readOnlyRootFilesystem": false
            }
          },
          {
            "name": "init3"
          }
        ],
        "containers": [
          {
            "name": "c1"
          },
          {
            "name": "c2",
            "securityContext": {
              "readOnlyRootFilesystem": false,
              "runAsNonRoot": true,
              "runAsUser": 1001
            }
          },
          {
            "name": "c3",
            "securityContext": {
              "readOnlyRootFilesystem": true
            }
          }
        ]
      }
    }
  }
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := NewDefaultSchemaConfig()
			// Create ruleset with specific rule IDs only
			ruleset, err := NewRuleset(zap.NewNop().Sugar(), "HostNetwork", "RunAsNonRoot", "RunAsUser")
			if err != nil {
				t.Fatal(err.Error())
			}
			reports, err := ruleset.Run("kube.yaml", []byte(tt.data), config)
			if err != nil || len(reports) == 0 {
				t.Fatal(err.Error())
			}

			report := reports[0]

			// Report must be only for the 3 specific rule IDs specified
			if len(report.Rules) != 3 {
				t.Errorf("Got %v rules scanned, wanted exactly %d", len(report.Rules), 3)
			}

			critical := len(report.Scoring.Critical)
			if critical != 1 {
				t.Errorf("Got %v critical rules, wanted exactly %d", critical, 1)
			}

			advise := len(report.Scoring.Advise)
			if advise != 1 {
				t.Errorf("Got %v advise rules, wanted exactly %d", advise, 1)
			}

			passed := len(report.Scoring.Passed)
			if advise != 1 {
				t.Errorf("Got %v passed rules, wanted exactly %d", passed, 1)
			}

			if report.Score > 0 {
				t.Errorf("Got score %v, wanted a negative value", report.Score)
			}

		})
	}
}

func TestNewRulesetDeduplicatesRuleIDs(t *testing.T) {
	t.Run("duplicate positive and negative rule IDs do not inflate score", func(t *testing.T) {
		manifest := []byte(`
apiVersion: v1
kind: Pod
metadata:
  name: dedup-pod
spec:
  hostNetwork: true
  containers:
    - name: app
      image: nginx:1.25
      securityContext:
        readOnlyRootFilesystem: true
`)
		cfg := NewDefaultSchemaConfig()
		cfg.DisableValidation = true

		rsSingle, err := NewRuleset(zap.NewNop().Sugar(), "ReadOnlyRootFilesystem", "HostNetwork")
		if err != nil {
			t.Fatal(err)
		}
		rsDup, err := NewRuleset(
			zap.NewNop().Sugar(),
			"ReadOnlyRootFilesystem",
			"HostNetwork",
			"ReadOnlyRootFilesystem",
			"ReadOnlyRootFilesystem",
			"HostNetwork",
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(rsDup.Rules) != 2 {
			t.Fatalf("got %d rules, want 2", len(rsDup.Rules))
		}
		if rsDup.Rules[0].ID != "ReadOnlyRootFilesystem" || rsDup.Rules[1].ID != "HostNetwork" {
			t.Fatalf("order not preserved: got %q, %q", rsDup.Rules[0].ID, rsDup.Rules[1].ID)
		}

		repSingle, err := rsSingle.Run("pod.yaml", manifest, cfg)
		if err != nil {
			t.Fatal(err)
		}
		repDup, err := rsDup.Run("pod.yaml", manifest, cfg)
		if err != nil {
			t.Fatal(err)
		}

		if repDup[0].Score != repSingle[0].Score {
			t.Fatalf("duplicate rules inflated score: got %d, want %d", repDup[0].Score, repSingle[0].Score)
		}
		if len(repDup[0].Scoring.Passed) != 1 || len(repDup[0].Scoring.Critical) != 1 {
			t.Fatalf("expected 1 passed and 1 critical, got %d passed and %d critical",
				len(repDup[0].Scoring.Passed), len(repDup[0].Scoring.Critical))
		}
	})

	t.Run("duplicate invalid rule IDs reported once", func(t *testing.T) {
		_, err := NewRuleset(zap.NewNop().Sugar(), "BogusRule", "HostNetwork", "BogusRule", "OtherBogus")
		if err == nil {
			t.Fatal("expected error for invalid rule IDs")
		}
		want := "invalid rule IDs requested: BogusRule, OtherBogus"
		if err.Error() != want {
			t.Fatalf("got %q, want %q", err.Error(), want)
		}
	})
}

func TestRulesetRunNoSchemaValidationMalformedFieldTypesDoNotPanic(t *testing.T) {
	cfg := NewDefaultSchemaConfig()
	cfg.DisableValidation = true

	rs, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	manifests := []string{
		`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"bad-pod"},"spec":{"hostNetwork":"true","hostPID":1,"hostIPC":[],"containers":[{"name":"a","securityContext":{"privileged":"yes","capabilities":{"add":123,"drop":"ALL"}}}]}}`,
		`{"apiVersion":"apps/v1","kind":"StatefulSet","metadata":{"name":"bad-sts"},"spec":{"volumeClaimTemplates":"bad"}}`,
	}

	for _, m := range manifests {
		reports, err := rs.Run("malformed.json", []byte(m), cfg)
		if err != nil {
			t.Fatalf("unexpected error on %s: %v", m, err)
		}
		if len(reports) != 1 {
			t.Fatalf("expected 1 report, got %d", len(reports))
		}
	}
}
