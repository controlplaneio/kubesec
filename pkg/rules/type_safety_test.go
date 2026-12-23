package rules

import "testing"

func TestHostNamespaceRulesHandleMalformedTypesWithoutPanic(t *testing.T) {
	malformedManifests := []struct {
		name string
		json string
	}{
		{name: "hostNetwork string", json: `{"kind":"Pod","spec":{"hostNetwork":"true"}}`},
		{name: "hostNetwork number", json: `{"kind":"Pod","spec":{"hostNetwork":1}}`},
		{name: "hostNetwork array", json: `{"kind":"Pod","spec":{"hostNetwork":[true]}}`},
		{name: "hostNetwork object", json: `{"kind":"Pod","spec":{"hostNetwork":{"enabled":true}}}`},
		{name: "hostPID string", json: `{"kind":"Pod","spec":{"hostPID":"true"}}`},
		{name: "hostPID number", json: `{"kind":"Pod","spec":{"hostPID":1}}`},
		{name: "hostPID array", json: `{"kind":"Pod","spec":{"hostPID":[true]}}`},
		{name: "hostIPC string", json: `{"kind":"Pod","spec":{"hostIPC":"true"}}`},
		{name: "hostIPC number", json: `{"kind":"Pod","spec":{"hostIPC":1}}`},
		{name: "hostIPC object", json: `{"kind":"Pod","spec":{"hostIPC":{}}}`},
	}

	for _, tt := range malformedManifests {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte(tt.json)
			if got := HostNetwork(data); got != 0 {
				t.Errorf("HostNetwork(%s) = %d, want 0", tt.json, got)
			}
			if got := HostPID(data); got != 0 {
				t.Errorf("HostPID(%s) = %d, want 0", tt.json, got)
			}
			if got := HostIPC(data); got != 0 {
				t.Errorf("HostIPC(%s) = %d, want 0", tt.json, got)
			}
		})
	}
}

func TestVolumeClaimRulesHandleMalformedTypesWithoutPanic(t *testing.T) {
	malformed := []struct {
		name string
		json string
	}{
		{name: "volumeClaimTemplates string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":"bad"}}`},
		{name: "volumeClaimTemplates object", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":{"spec":{"accessModes":["ReadWriteOnce"]}}}}`},
		{name: "volumeClaimTemplates number", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":42}}`},
		{name: "claim element is string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":["not-a-claim"]}}`},
		{name: "claim spec is string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":"bad"}]}}`},
		{name: "accessModes is string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"accessModes":"ReadWriteOnce"}}]}}`},
		{name: "accessModes contains non-strings", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"accessModes":[123,null,true]}}]}}`},
		{name: "resources is array", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":[]}}]}}`},
		{name: "requests is string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":"1Gi"}}}]}}`},
		{name: "storage is empty string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":""}}}}]}}`},
		{name: "storage is whitespace string", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":"   "}}}}]}}`},
		{name: "storage is boolean", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":true}}}}]}}`},
		{name: "storage is object", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":{}}}}}]}}`},
		{name: "storage is array", json: `{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"resources":{"requests":{"storage":["1Gi"]}}}}]}}`},
	}

	for _, tt := range malformed {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte(tt.json)
			if got := VolumeClaimAccessModeReadWriteOnce(data); got != 0 {
				t.Errorf("VolumeClaimAccessModeReadWriteOnce(%s) = %d, want 0", tt.json, got)
			}
			if got := VolumeClaimRequestsStorage(data); got != 0 {
				t.Errorf("VolumeClaimRequestsStorage(%s) = %d, want 0", tt.json, got)
			}
		})
	}

	t.Run("multiple accessModes including ReadWriteOnce", func(t *testing.T) {
		data := []byte(`{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[{"spec":{"accessModes":["ReadOnlyMany","ReadWriteOnce"]}}]}}`)
		if got := VolumeClaimAccessModeReadWriteOnce(data); got != 1 {
			t.Errorf("got %d, want 1", got)
		}
	})

	t.Run("empty volumeClaimTemplates slice passes legally", func(t *testing.T) {
		data := []byte(`{"kind":"StatefulSet","spec":{"volumeClaimTemplates":[]}}`)
		if got := VolumeClaimAccessModeReadWriteOnce(data); got != 1 {
			t.Errorf("VolumeClaimAccessModeReadWriteOnce got %d, want 1", got)
		}
		if got := VolumeClaimRequestsStorage(data); got != 1 {
			t.Errorf("VolumeClaimRequestsStorage got %d, want 1", got)
		}
	})
}
