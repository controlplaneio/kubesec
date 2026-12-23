package rules

import (
	"github.com/thedevsaddam/gojsonq/v2"
)

func CapSysAdmin(json []byte) int {
	return checkSecurityContext(
		json,
		false, // not present in PodSecurityContext
		func(jq *gojsonq.JSONQ) checkSecurityContextResult {
			value := jq.From("securityContext.capabilities.add").Get()

			res := checkSecurityContextResult{}
			if value == nil {
				res.unset = true
				return res
			}

			if hasCapability(value, true, true, "SYS_ADMIN", "ALL") {
				res.valid = true
				return res
			}

			return res
		})
}
