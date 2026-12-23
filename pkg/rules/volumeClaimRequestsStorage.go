package rules

import (
	"encoding/json"
	"strings"
)

func isValidStorageQuantity(v interface{}) bool {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) != ""
	case float64, int, int64, uint64, json.Number:
		return true
	default:
		return false
	}
}

func VolumeClaimRequestsStorage(json []byte) int {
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
		resources, ok := spec["resources"].(map[string]interface{})
		if !ok {
			continue
		}
		requests, ok := resources["requests"].(map[string]interface{})
		if !ok {
			continue
		}
		if storage, exists := requests["storage"]; exists && isValidStorageQuantity(storage) {
			found++
		}
	}

	return found
}
