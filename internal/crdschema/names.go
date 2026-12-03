package crdschema

import (
	"strings"
	"unicode"
)

// nameOverrides fixes JSON keys whose mixed-case acronyms do not split
// readably by the generic rule.
var nameOverrides = map[string]string{
	"memoryGiBHour":    "memory_gib_hour",
	"storageGiBMonth":  "storage_gib_month",
	"bucketGiBMonth":   "bucket_gib_month",
	"externalIPMonth":  "external_ip_month",
	"readAPIURL":       "read_api_url",
	"changeAPIURL":     "change_api_url",
	"openChoreoAPI":    "openchoreo_api",
	"aep-cp":           "aep_cp",
	"vcpuHour":         "vcpu_hour",
	"baseUrl":          "base_url",
	"vendorUrl":        "vendor_url",
	"cliClientID":      "cli_client_id",
	"clientID":         "client_id",
	"wellKnownURL":     "well_known_url",
	"authorizationURL": "authorization_url",
	"tokenURL":         "token_url",
	"jwksURL":          "jwks_url",
}

// TFName converts a JSON (camelCase) key into a Terraform attribute name.
// Runs of capitals are one word: "apiVersion" → "api_version",
// "publisherClientIDTemplate" → "publisher_client_id_template".
func TFName(jsonName string) string {
	if v, ok := nameOverrides[jsonName]; ok {
		return v
	}
	rs := []rune(jsonName)
	var b strings.Builder
	for i, r := range rs {
		if r == '-' || r == '.' || r == '/' {
			b.WriteRune('_')
			continue
		}
		if unicode.IsUpper(r) {
			prevLower := i > 0 && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]))
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			prevUpper := i > 0 && unicode.IsUpper(rs[i-1])
			if i > 0 && (prevLower || (prevUpper && nextLower)) {
				b.WriteRune('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
