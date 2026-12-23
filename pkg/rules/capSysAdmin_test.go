package rules

import (
	"testing"

	"sigs.k8s.io/yaml"
)

func Test_CapSysAdmin_Pod(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add:
          - SYS_ADMIN
          - SYS_TIME
  - name: c2
    securityContext:
      capabilities:
  - name: c3
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapSysAdmin(json)
	if containers != 1 {
		t.Errorf("Got %v containers wanted %v", containers, 1)
	}
}

func Test_CapSysAdmin_InitContainers(t *testing.T) {
	var data = `
---
apiVersion: v1
kind: Pod
spec:
  initContainers:
  - name: init1
    securityContext:
      capabilities:
        add:
          - SYS_ADMIN
  containers:
  - name: c1
    securityContext:
      capabilities:
        add:
          - SYS_ADMIN
`

	json, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		t.Fatal(err.Error())
	}

	containers := CapSysAdmin(json)
	if containers != 2 {
		t.Errorf("Got %v containers wanted %v", containers, 2)
	}
}

func Test_CapSysAdmin_Missing(t *testing.T) {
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

	containers := CapSysAdmin(json)
	if containers != 0 {
		t.Errorf("Got %v containers wanted %v", containers, 0)
	}
}

func Test_CapSysAdmin_VariantsAndEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		data string
		want int
	}{
		{
			name: "ALL uppercase",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["ALL"]`,
			want: 1,
		},
		{
			name: "all lowercase",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["all"]`,
			want: 1,
		},
		{
			name: "CAP_ALL",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["CAP_ALL"]`,
			want: 1,
		},
		{
			name: "CAP_SYS_ADMIN",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["CAP_SYS_ADMIN"]`,
			want: 1,
		},
		{
			name: "sys_admin lowercase",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["sys_admin"]`,
			want: 1,
		},
		{
			name: "cap_sys_admin lowercase",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["cap_sys_admin"]`,
			want: 1,
		},
		{
			name: "whitespace-padded ALL and SYS_ADMIN still trigger fail-closed penalty",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: [" ALL "]
  - name: c2
    securityContext:
      capabilities:
        add: [" SYS_ADMIN "]`,
			want: 2,
		},
		{
			name: "duplicate matching tokens in one container count once",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["SYS_ADMIN", "ALL", "CAP_SYS_ADMIN"]`,
			want: 1,
		},
		{
			name: "ephemeralContainer with ALL",
			data: `apiVersion: v1
kind: Pod
spec:
  ephemeralContainers:
  - name: debug
    securityContext:
      capabilities:
        add: ["ALL"]
  containers:
  - name: c1`,
			want: 1,
		},
		{
			name: "substring non-match SYS_ADMIN_EXTRA",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["SYS_ADMIN_EXTRA"]`,
			want: 0,
		},
		{
			name: "substring non-match CALL",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["CALL"]`,
			want: 0,
		},
		{
			name: "double CAP_ prefix does not match",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: ["CAP_CAP_SYS_ADMIN"]`,
			want: 0,
		},
		{
			name: "non-string array elements ignored",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: [123, true, null, "NET_ADMIN"]`,
			want: 0,
		},
		{
			name: "scalar string instead of array ignored",
			data: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: c1
    securityContext:
      capabilities:
        add: "ALL"`,
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonBytes, err := yaml.YAMLToJSON([]byte(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			if got := CapSysAdmin(jsonBytes); got != tt.want {
				t.Errorf("CapSysAdmin() = %d, want %d", got, tt.want)
			}
		})
	}
}
