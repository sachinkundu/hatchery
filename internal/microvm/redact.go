package microvm

import (
	"bytes"
	"encoding/json"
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
// If a value is a JSON object (such as an OAuth token bundle), nested string
// fields named access_token, refresh_token, or id_token are also extracted.
func RedactValues(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets))
	values := make([]string, 0, len(secrets))
	add := func(v string) {
		if len(v) < minRedactLength {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		values = append(values, v)
	}
	for _, value := range secrets {
		add(value)
		extractJSONSecrets(value, add)
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	return values
}

func extractJSONSecrets(raw string, add func(string)) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return
	}
	var doc any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return
	}
	walkJSONSecrets(doc, add)
}

func walkJSONSecrets(node any, add func(string)) {
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	for k, v := range obj {
		switch typed := v.(type) {
		case string:
			if k == "access_token" || k == "refresh_token" || k == "id_token" {
				add(typed)
			}
		case map[string]any:
			walkJSONSecrets(typed, add)
		}
	}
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
