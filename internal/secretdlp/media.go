package secretdlp

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"
)

// Media payloads (images, audio, files) travel through chat payloads as
// base64: either embedded in data URIs or as raw base64 fields (for example
// an Anthropic image source's "data" member). Base64 noise can trip secret
// detectors, and splicing a text placeholder into it irreversibly corrupts
// the payload — strict providers then reject the whole request for invalid
// base64. The DLP therefore never scans or rewrites media payload bytes.

// minRawBase64MediaLen is the smallest string length treated as a raw
// base64 media payload. Real secrets are far shorter; the smallest real
// screenshots and images are far longer.
const minRawBase64MediaLen = 512

var dataURIHeaderPattern = regexp.MustCompile(`(?i)data:[^,\s"']*;base64,`)

// isMediaPayloadPath reports whether a JSON string span sits at a known
// media payload location (image data fields across the supported API
// shapes), independent of its value.
func isMediaPayloadPath(path []string) bool {
	if len(path) == 0 {
		return false
	}
	last := normalizeJSONPathKey(path[len(path)-1])
	if last == "image_url" {
		return true
	}
	if len(path) >= 2 {
		parent := normalizeJSONPathKey(path[len(path)-2])
		switch {
		case last == "data" && (parent == "source" || parent == "inline_data" || parent == "inlinedata"):
			return true
		case last == "url" && parent == "image_url":
			return true
		}
	}
	return false
}

// isMediaPayloadValue reports whether a string value is itself a media
// payload: a base64 data URI, or a long raw base64 blob.
func isMediaPayloadValue(value string) bool {
	v := strings.TrimSpace(value)
	if isBase64DataURI(v) {
		return true
	}
	return isLongBase64Payload(v)
}

func isBase64DataURI(v string) bool {
	if len(v) < 5 || !strings.EqualFold(v[:5], "data:") {
		return false
	}
	comma := strings.Index(v, ",")
	if comma < 0 {
		return false
	}
	return strings.Contains(strings.ToLower(v[:comma]), ";base64")
}

func isBase64PayloadByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
		c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
}

func isLongBase64Payload(v string) bool {
	if len(v) < minRawBase64MediaLen {
		return false
	}
	compact := make([]byte, 0, len(v))
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		if !isBase64PayloadByte(c) {
			return false
		}
		compact = append(compact, c)
	}
	if len(compact) < minRawBase64MediaLen {
		return false
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if _, err := enc.DecodeString(string(compact)); err == nil {
			return true
		}
	}
	return false
}

// dataURIPayloadSpans returns the byte ranges of base64 payloads belonging
// to data URIs embedded in value. The payload runs over base64 alphabet
// characters starting right after the "data:...;base64," header.
func dataURIPayloadSpans(value string) [][2]int {
	locs := dataURIHeaderPattern.FindAllStringIndex(value, -1)
	if len(locs) == 0 {
		return nil
	}
	spans := make([][2]int, 0, len(locs))
	for _, loc := range locs {
		start := loc[1]
		end := start
		for end < len(value) && isBase64PayloadByte(value[end]) {
			end++
		}
		if end > start {
			spans = append(spans, [2]int{start, end})
		}
	}
	return spans
}

func spanIntersects(spans [][2]int, start, end int) bool {
	for _, sp := range spans {
		if start < sp[1] && end > sp[0] {
			return true
		}
	}
	return false
}

// secretOccursOutsideDataURIs reports whether secret occurs in value at
// least once outside any embedded data URI base64 payload.
func secretOccursOutsideDataURIs(value, secret string) bool {
	if secret == "" {
		return false
	}
	spans := dataURIPayloadSpans(value)
	if len(spans) == 0 {
		return strings.Contains(value, secret)
	}
	for cursor := 0; cursor+len(secret) <= len(value); {
		idx := strings.Index(value[cursor:], secret)
		if idx < 0 {
			return false
		}
		start := cursor + idx
		if !spanIntersects(spans, start, start+len(secret)) {
			return true
		}
		cursor = start + 1
	}
	return false
}

// replaceSecretOutsideDataURIs replaces occurrences of secret that lie
// outside embedded data URI base64 payloads, leaving payload bytes intact.
func replaceSecretOutsideDataURIs(value, secret, placeholder string) (string, int) {
	if secret == "" || !strings.Contains(value, secret) {
		return value, 0
	}
	spans := dataURIPayloadSpans(value)
	if len(spans) == 0 {
		return strings.ReplaceAll(value, secret, placeholder), strings.Count(value, secret)
	}
	var starts []int
	for cursor := 0; cursor+len(secret) <= len(value); {
		idx := strings.Index(value[cursor:], secret)
		if idx < 0 {
			break
		}
		start := cursor + idx
		if !spanIntersects(spans, start, start+len(secret)) {
			starts = append(starts, start)
		}
		cursor = start + 1
	}
	if len(starts) == 0 {
		return value, 0
	}
	var b strings.Builder
	b.Grow(len(value))
	cursor := 0
	replaced := 0
	for _, start := range starts {
		if start < cursor {
			continue // overlapped by a previous replacement
		}
		b.WriteString(value[cursor:start])
		b.WriteString(placeholder)
		cursor = start + len(secret)
		replaced++
	}
	b.WriteString(value[cursor:])
	return b.String(), replaced
}

// hasSecretValueOccurrenceOutsideDataURIs is the raw-body counterpart of
// secretOccursOutsideDataURIs, keeping the secret-value boundary rule.
func hasSecretValueOccurrenceOutsideDataURIs(body, secret []byte) bool {
	if len(body) == 0 || len(secret) == 0 {
		return false
	}
	spans := dataURIPayloadSpans(string(body))
	cursor := 0
	for {
		idx := bytes.Index(body[cursor:], secret)
		if idx < 0 {
			return false
		}
		start := cursor + idx
		end := start + len(secret)
		if isSecretValueBoundary(body, start-1) && isSecretValueBoundary(body, end) &&
			!spanIntersects(spans, start, end) {
			return true
		}
		cursor = end
	}
}

// replaceAllSecretValueCountOutsideDataURIs mirrors
// replaceAllSecretValueCount but never rewrites bytes inside an embedded
// data URI base64 payload.
func replaceAllSecretValueCountOutsideDataURIs(body, secret, replacement []byte) ([]byte, int) {
	if len(body) == 0 || len(secret) == 0 {
		return body, 0
	}
	spans := dataURIPayloadSpans(string(body))
	if len(spans) == 0 {
		return replaceAllSecretValueCount(body, secret, replacement)
	}
	out := make([]byte, 0, len(body))
	cursor := 0
	replaced := 0
	for {
		idx := bytes.Index(body[cursor:], secret)
		if idx < 0 {
			break
		}
		start := cursor + idx
		end := start + len(secret)
		if isSecretValueBoundary(body, start-1) && isSecretValueBoundary(body, end) &&
			!spanIntersects(spans, start, end) {
			out = append(out, body[cursor:start]...)
			out = append(out, replacement...)
			cursor = end
			replaced++
			continue
		}
		out = append(out, body[cursor:end]...)
		cursor = end
	}
	if replaced == 0 {
		return body, 0
	}
	out = append(out, body[cursor:]...)
	return out, replaced
}
