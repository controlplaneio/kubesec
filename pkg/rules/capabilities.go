package rules

import "strings"

func normalizeCapability(raw string, trimSpace, stripCapPrefix bool) string {
	s := raw
	if trimSpace {
		s = strings.TrimSpace(s)
	}
	s = strings.ToUpper(s)
	if stripCapPrefix {
		s = strings.TrimPrefix(s, "CAP_")
	}
	return s
}

func hasCapability(value interface{}, trimSpace, stripCapPrefix bool, targets ...string) bool {
	values, ok := value.([]interface{})
	if !ok {
		return false
	}

	for _, item := range values {
		capStr, ok := item.(string)
		if !ok {
			continue
		}
		normalized := normalizeCapability(capStr, trimSpace, stripCapPrefix)
		for _, target := range targets {
			if normalized == target {
				return true
			}
		}
	}

	return false
}
