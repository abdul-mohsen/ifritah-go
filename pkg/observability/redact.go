package observability

import (
	"regexp"
	"strings"
)

// RedactedPlaceholder replaces sensitive values when redaction in place is needed.
const RedactedPlaceholder = "[REDACTED]"

var (
	// sensitiveKeySubstrings matches normalized (lowercase) keys that must never be
	// logged, attached to spans, or persisted in audit_logs JSON.
	sensitiveKeySubstrings = []string{
		"password",
		"passwd",
		"secret",
		"secert", // preserves intentional JWT_SECERT_KEY spelling
		"token",
		"private_key",
		"privatekey",
		"signing_key",
		"authorization",
		"cookie",
		"csid",
		"binary_security_token",
		"x-api-key",
		"api_key",
		"apikey",
	}

	sensitiveExactKeys = map[string]struct{}{
		"otp":               {},
		"zatca_otp":         {},
		"branch_otp":        {},
		"auth":              {},
		"credential":        {},
		"credentials":       {},
		"pwd":               {},
		"pass":              {},
		"key":               {},
		"jwt":               {},
		"bearer":            {},
		"nats_password":     {},
		"metrics_token":     {},
		"jwt_secert_key":    {},
		"zatca_private_key": {},
	}

	pemPrivateKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerValuePattern   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
)

// IsSensitiveKey reports whether key names a secret, credential, OTP, token,
// private key, or auth header that must be stripped or redacted.
func IsSensitiveKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	if norm == "" {
		return false
	}
	if _, exact := sensitiveExactKeys[norm]; exact {
		return true
	}
	underscored := strings.ReplaceAll(norm, "-", "_")
	if _, exact := sensitiveExactKeys[underscored]; exact {
		return true
	}
	for _, seg := range strings.Split(underscored, "_") {
		if seg == "otp" {
			return true
		}
	}
	for _, sub := range sensitiveKeySubstrings {
		if strings.Contains(norm, sub) || strings.Contains(underscored, sub) {
			return true
		}
	}
	return false
}

// RedactString scrubs embedded PEM private keys and Bearer tokens from free-form text.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	out := pemPrivateKeyPattern.ReplaceAllString(s, RedactedPlaceholder)
	out = bearerValuePattern.ReplaceAllString(out, "Bearer "+RedactedPlaceholder)
	return out
}

// StripSensitive recursively removes sensitive keys from maps/slices and scrubs
// embedded secrets from string values. It returns a sanitized copy safe for JSON
// persistence and logging.
func StripSensitive(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			if IsSensitiveKey(k) {
				continue
			}
			out[k] = StripSensitive(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = StripSensitive(item)
		}
		return out
	case string:
		return RedactString(val)
	default:
		return v
	}
}
