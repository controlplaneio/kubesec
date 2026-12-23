package rules

import (
	"bytes"

	"github.com/thedevsaddam/gojsonq/v2"
)

func getVolumeClaimTemplates(data []byte) ([]interface{}, bool) {
	raw := gojsonq.New().Reader(bytes.NewReader(data)).
		From("spec.volumeClaimTemplates").Get()
	if raw == nil {
		return nil, true
	}
	claims, ok := raw.([]interface{})
	if !ok {
		return nil, false
	}
	return claims, true
}

func VolumeClaimAccessModeReadWriteOnce(json []byte) int {
	claims, ok := getVolumeClaimTemplates(json)
	if !ok {
		return 0
	}

	// pass test if no PVCs are included in statefulset (which is legal)
	if len(claims) == 0 {
		return 1
	}

	found := 0
	for _, rawClaim := range claims {
		claim, ok := rawClaim.(map[string]interface{})
		if !ok {
			continue
		}
		spec, ok := claim["spec"].(map[string]interface{})
		if !ok {
			continue
		}
		modes, ok := spec["accessModes"].([]interface{})
		if !ok {
			continue
		}
		for _, rawMode := range modes {
			if mode, ok := rawMode.(string); ok && mode == "ReadWriteOnce" {
				found++
				break
			}
		}
	}

	return found
}
