package ruler

import (
	"slices"
	"testing"

	"go.uber.org/zap"
)

func TestRuleset_Run_WorkloadKinds(t *testing.T) {
	podSpec := `{"containers": [{"name": "c1", "securityContext": {"privileged": true, "runAsNonRoot": true}}]}`
	template := `{"template": {"spec": ` + podSpec + `}}`

	tests := []struct {
		kind, spec string
	}{
		{"Pod", podSpec},
		{"Deployment", template},
		{"DaemonSet", template},
		{"ReplicaSet", template},
		{"Job", template},
		{"CronJob", `{"jobTemplate": {"spec": ` + template + `}}`},
	}

	config := NewDefaultSchemaConfig()
	config.DisableValidation = true

	ruleset, err := NewRuleset(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}

	var want []string
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			manifest := `{"kind": "` + tt.kind + `", "spec": ` + tt.spec + `}`

			reports, err := ruleset.Run("kube.json", []byte(manifest), config)
			if err != nil {
				t.Fatal(err)
			}

			// 1 point for RunAsNonRoot and -30 points for Privileged
			if got := reports[0].Score; got != -29 {
				t.Errorf("Got score: %d, expected: -29", got)
			}

			var got []string
			for _, rule := range reports[0].Rules {
				got = append(got, rule.ID)
			}
			slices.Sort(got)

			if want == nil {
				want = got
			}
			if !slices.Equal(got, want) {
				t.Errorf("Got rules: %v, expected: %v", got, want)
			}
		})
	}
}
