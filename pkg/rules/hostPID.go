package rules

import (
	"bytes"
	"github.com/thedevsaddam/gojsonq/v2"
)

func HostPID(json []byte) int {
	spec := getSpecSelector(json)

	res := gojsonq.New().Reader(bytes.NewReader(json)).
		From(spec + ".hostPID").Get()

	if enabled, ok := res.(bool); ok && enabled {
		return 1
	}

	return 0
}
