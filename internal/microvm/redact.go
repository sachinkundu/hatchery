package microvm

import (
	"bytes"
	"sort"
	"strings"
)

const (
	// RedactedPlaceholder replaces any injected secret value in logs or errors.
	RedactedPlaceholder = "[REDACTED]"
	minRedactLength     = 4
)

// RedactValues extracts deduplicated secret values suitable for log redaction,
// sorted longest-first so longer tokens are masked before shorter substrings.
func RedactValues(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	values := make([]string, 0, len(secrets))
	for _, value := range secrets {
		if len(value) < minRedactLength {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	return values
}

// RedactString replaces every occurrence of any secret in s with RedactedPlaceholder.
func RedactString(s string, secrets []string) string {
	for _, secret := range secrets {
		if len(secret) < minRedactLength {
			continue
		}
		s = strings.ReplaceAll(s, secret, RedactedPlaceholder)
	}
	return s
}

// RedactBytes replaces every occurrence of any secret in data with RedactedPlaceholder.
func RedactBytes(data []byte, secrets []string) []byte {
	if len(data) == 0 || len(secrets) == 0 {
		return data
	}
	placeholder := []byte(RedactedPlaceholder)
	out := data
	for _, secret := range secrets {
		if len(secret) < minRedactLength {
			continue
		}
		out = bytes.ReplaceAll(out, []byte(secret), placeholder)
	}
	return out
}
