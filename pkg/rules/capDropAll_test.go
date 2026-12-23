package rules

import (
	"testing"

	"sigs.k8s.io/yaml"
)

func Test_CapDropAll_Pod(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop:
          - ALL
  - name: c2
    securityContext:
      capabilities:
  - name: c3
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapDropAll(json)
	if containers != 1 {
		t.Errorf("Got %v containers wanted %v", containers, 1)
	}
}

func Test_CapDropAllMissing_Pod(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop:
  - name: c2
    securityContext:
      capabilities:
  - name: c3
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapDropAll(json)
	if containers != 0 {
		t.Errorf("Got %v containers wanted %v", containers, 0)
	}
}

func Test_CapDropAll_InitContainers(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  initContainers:
  - name: init1
    securityContext:
      capabilities:
        drop:
          - ALL
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop:
          - ALL
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapDropAll(json)
	if containers != 2 {
		t.Errorf("Got %v containers wanted %v", containers, 2)
	}
}

func Test_CapDropAll_Missing(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  initContainers:
  - name: init1
  containers:
  - name: c1
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapDropAll(json)
	if containers != 0 {
		t.Errorf("Got %v containers wanted %v", containers, 0)
	}
}

func Test_CapDropAll_ExactMatchingAndEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		data string
		want int
	}{
		{
			name: "all lowercase matches",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: ["all"]`,
			want: 1,
		},
		{
			name: "CALL substring does not falsely match",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: ["CALL"]`,
			want: 0,
		},
		{
			name: "FOO_ALL substring does not falsely match",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: ["FOO_ALL"]`,
			want: 0,
		},
		{
			name: "CAP_ALL does not earn positive drop credit",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: ["CAP_ALL"]`,
			want: 0,
		},
		{
			name: "ephemeralContainer dropping ALL counts",
			data: `apiVersion: v1
kind: Pod
spec:
  ephemeralContainers:
  - name: debug
    securityContext:
      capabilities:
        drop: ["ALL"]
  containers:
  - name: c1`,
			want: 1,
		},
		{
			name: "scalar string instead of array does not earn credit",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: "ALL"`,
			want: 0,
		},
		{
			name: "whitespace-padded ALL does not earn positive drop credit",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: [" ALL ", "\tALL", "ALL\n"]`,
			want: 0,
		},
		{
			name: "non-string elements ignored",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        drop: [null, 42, false]`,
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := yaml.YAMLToJSON([]byte(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			if got := CapDropAll(jsonBytes); got != tt.want {
				t.Errorf("CapDropAll() = %d, want %d", got, tt.want)
			}
		})
	}
}
