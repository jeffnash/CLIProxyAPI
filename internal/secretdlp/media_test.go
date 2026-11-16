package secretdlp

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// testImageBase64 returns a deterministic base64 payload long enough to be
// treated as media, plus a substring of it for use as a fake scanner finding.
func testImageBase64() (data string, inner string) {
	raw := make([]byte, 0, 900)
	for i := 0; i < 900; i++ {
		raw = append(raw, byte(i*37%251))
	}
	data = base64.StdEncoding.EncodeToString(raw)
	return data, data[200:224]
}

func TestIsMediaPayloadValue(t *testing.T) {
	data, _ := testImageBase64()
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"data uri", "data:image/png;base64," + data, true},
		{"raw long base64", data, true},
		{"plain prose", "the quick brown fox jumps over the lazy dog", false},
		{"short base64", base64.StdEncoding.EncodeToString([]byte("hello world")), false},
		{"long non base64 text", strings.Repeat("hello world! ", 100), false},
	}
	for _, tc := range cases {
		if got := isMediaPayloadValue(tc.value); got != tc.want {
			t.Errorf("%s: isMediaPayloadValue() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsMediaPayloadPath(t *testing.T) {
	cases := []struct {
		path []string
		want bool
	}{
		{[]string{"messages", "0", "content", "1", "source", "data"}, true},
		{[]string{"input", "3", "output", "0", "image_url"}, true},
		{[]string{"messages", "0", "content", "0", "image_url", "url"}, true},
		{[]string{"contents", "0", "parts", "0", "inline_data", "data"}, true},
		{[]string{"messages", "0", "content", "0", "text"}, false},
		{[]string{"messages", "0", "content", "0", "source", "media_type"}, false},
		{[]string{"data"}, false},
	}
	for _, tc := range cases {
		if got := isMediaPayloadPath(tc.path); got != tc.want {
			t.Errorf("isMediaPayloadPath(%v) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestExtractSegmentsSkipsImageData(t *testing.T) {
	data, _ := testImageBase64()
	body := []byte(`{"model":"claude-test","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"screenshot attached"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}]}`)
	doc, err := tokenizeJSON(body)
	if err != nil {
		t.Fatalf("tokenizeJSON(): %v", err)
	}
	segs := extractSegments(doc, packForRoute("/v1/messages"))
	for _, seg := range segs {
		if strings.Contains(seg.Value, data[:64]) {
			t.Fatalf("image data leaked into segment at %s", seg.Path)
		}
	}
	foundText := false
	for _, seg := range segs {
		if strings.Contains(seg.Value, "screenshot attached") {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("text segment missing, segments = %+v", segs)
	}
}

func TestServiceDoesNotRedactInsideImageData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	data, inner := testImageBase64()
	svc := newSegmentPolicyTestService(t)
	svc.scanner = staticScanner{{Secret: inner, RuleID: "test-media", Source: "test", Confidence: 0.99}}

	body := []byte(`{"model":"claude-test","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}]}`)
	c := newSecretDLPTestGinContext("/v1/messages")

	redacted, session, err := svc.RedactGinPayload(c, body)
	if err != nil {
		t.Fatalf("RedactGinPayload(): %v", err)
	}
	if session != nil {
		t.Fatalf("session = %+v, want nil because the only finding is inside image data", session)
	}
	if string(redacted) != string(body) {
		t.Fatalf("body mutated:\n got %s\nwant %s", redacted, body)
	}
}

func TestServiceRedactsTextButNotImageData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	data, inner := testImageBase64()
	svc := newSegmentPolicyTestService(t)
	svc.scanner = staticScanner{{Secret: inner, RuleID: "test-media", Source: "test", Confidence: 0.99}}

	body := []byte(`{"model":"claude-test","messages":[{"role":"user","content":[{"type":"text","text":"the token is ` + inner + ` ok"},{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}]}`)
	c := newSecretDLPTestGinContext("/v1/messages")

	redacted, _, err := svc.RedactGinPayload(c, body)
	if err != nil {
		t.Fatalf("RedactGinPayload(): %v", err)
	}
	if !bytes.Contains(redacted, []byte(data)) {
		t.Fatalf("image data was corrupted by redaction:\n%s", redacted)
	}
	if bytes.Contains(redacted, []byte(`"text":"the token is `+inner+` ok"`)) {
		t.Fatalf("text occurrence was not redacted:\n%s", redacted)
	}
	if !bytes.Contains(redacted, []byte("__CPA_DLP_v1_")) {
		t.Fatalf("expected a placeholder in the text segment:\n%s", redacted)
	}
}

func TestServiceDoesNotRedactInsideEmbeddedDataURI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	data, inner := testImageBase64()
	svc := newSegmentPolicyTestService(t)
	svc.scanner = staticScanner{{Secret: inner, RuleID: "test-media", Source: "test", Confidence: 0.99}}

	toolResult := `{"type":"input_image","image_url":"data:image/png;base64,` + data + `"}`
	body := []byte(`{"model":"claude-test","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":` + quoteJSONString(toolResult) + `}]}]}`)
	c := newSecretDLPTestGinContext("/v1/messages")

	redacted, session, err := svc.RedactGinPayload(c, body)
	if err != nil {
		t.Fatalf("RedactGinPayload(): %v", err)
	}
	if session != nil {
		t.Fatalf("session = %+v, want nil because the only finding is inside a data URI payload", session)
	}
	if string(redacted) != string(body) {
		t.Fatalf("body mutated:\n got %s\nwant %s", redacted, body)
	}
}

func TestReplaceSecretOutsideDataURIs(t *testing.T) {
	data, inner := testImageBase64()
	value := "before " + inner + " middle data:image/png;base64," + data + " after"
	got, count := replaceSecretOutsideDataURIs(value, inner, "PLACEHOLDER")
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	if !strings.Contains(got, "data:image/png;base64,"+data) {
		t.Fatalf("data URI payload changed: %s", got)
	}
	if !strings.HasPrefix(got, "before PLACEHOLDER middle ") {
		t.Fatalf("outside occurrence not replaced: %s", got)
	}
	if secretOccursOutsideDataURIs("data:image/png;base64,"+data, inner) {
		t.Fatalf("secretOccursOutsideDataURIs() = true for payload-only occurrence")
	}
}

func TestRawHelpersSkipDataURIPayloads(t *testing.T) {
	data, inner := testImageBase64()
	// The secret sits inside the payload flanked by base64 characters on the
	// left and the closing quote on the right; raw boundary rules alone
	// would treat an edge occurrence as redactable, so the span guard is
	// what must protect it.
	body := []byte(`{"image_url":"data:image/png;base64,` + data + `"}`)
	if hasSecretValueOccurrenceOutsideDataURIs(body, []byte(inner)) {
		t.Fatalf("occurrence inside data URI payload reported as redactable")
	}
	out, count := replaceAllSecretValueCountOutsideDataURIs(body, []byte(inner), []byte("PLACEHOLDER"))
	if count != 0 || !bytes.Equal(out, body) {
		t.Fatalf("raw replacement touched payload: count=%d out=%s", count, out)
	}
}

func quoteJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}
