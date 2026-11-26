package gemini

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// collectToolCallIDs returns, in order, the ids of every assistant tool_call and
// the tool_call_id of every role:tool message in the converted OpenAI request.
func collectToolCallIDs(t *testing.T, out []byte) (callIDs []string, respIDs []string) {
	t.Helper()
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		switch msg.Get("role").String() {
		case "assistant":
			msg.Get("tool_calls").ForEach(func(_, tc ojson.Result) bool {
				callIDs = append(callIDs, tc.Get("id").String())
				return true
			})
		case "tool":
			respIDs = append(respIDs, msg.Get("tool_call_id").String())
		}
		return true
	})
	return callIDs, respIDs
}

// TestGeminiFunctionCallIDRoundTripsWhenClientSendsID verifies that when a Gemini
// client preserves the functionCall.id / functionResponse.id, those exact ids are
// used as the OpenAI tool_call_id so they round-trip (the bridge sees the id it
// emitted). This is the core of the G1 CRITICAL fix.
func TestGeminiFunctionCallIDRoundTripsWhenClientSendsID(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_abc123", "name": "get_weather", "args": {"city": "SF"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_abc123", "name": "get_weather", "response": {"content": "sunny"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 1 || callIDs[0] != "call_abc123" {
		t.Fatalf("expected tool_call id call_abc123, got %v", callIDs)
	}
	if len(respIDs) != 1 || respIDs[0] != "call_abc123" {
		t.Fatalf("expected response tool_call_id call_abc123 (round-trip), got %v", respIDs)
	}
}

// TestGeminiFunctionCallIDRoundTripsAcrossTurns is the actual composer-continuation
// case that always 500'd: the functionCall and functionResponse live in DIFFERENT
// contents entries (separate turns) yet carry the same client id. The id must still
// round-trip, since the bridge keys continuations by tool_call_id.
func TestGeminiFunctionCallIDRoundTripsAcrossTurns(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [{"text": "what's the weather?"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "toolu_xyz", "name": "get_weather", "args": {}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "toolu_xyz", "name": "get_weather", "response": {"content": "rainy"}}},
				{"text": "thanks, now compare with yesterday"}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 1 || callIDs[0] != "toolu_xyz" {
		t.Fatalf("expected tool_call id toolu_xyz, got %v", callIDs)
	}
	if len(respIDs) != 1 || respIDs[0] != "toolu_xyz" {
		t.Fatalf("expected response tool_call_id toolu_xyz to round-trip across turns, got %v", respIDs)
	}
}

// TestGeminiFunctionCallIDMintedDeterministicallyWhenAbsent verifies that when the
// client sends NO id, a call and its response get the SAME deterministic id so they
// still pair up (the no-id mint path of G1).
func TestGeminiFunctionCallIDMintedDeterministicallyWhenAbsent(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "search", "args": {"q": "go"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "search", "response": {"content": "results"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 1 || len(respIDs) != 1 {
		t.Fatalf("expected exactly one call and one response, got calls=%v resps=%v", callIDs, respIDs)
	}
	if callIDs[0] == "" {
		t.Fatalf("expected a minted (non-empty) tool_call id, got empty")
	}
	if callIDs[0] != respIDs[0] {
		t.Fatalf("call and response must share the same deterministic id; call=%q resp=%q", callIDs[0], respIDs[0])
	}
	// Deterministic shape: derived from the function name + ordinal, never random.
	if callIDs[0] != "call_search_0" {
		t.Fatalf("expected deterministic id call_search_0, got %q", callIDs[0])
	}
}

// TestGeminiDistinctCallsGetDistinctIDs verifies two distinct id-less calls (same
// function name) get DISTINCT deterministic ids, and each pairs with its own response
// in order — the interleaving that the old toolCallIDs[len-1] heuristic collapsed.
func TestGeminiDistinctCallsGetDistinctIDs(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "read_file", "args": {"path": "a"}}},
				{"functionCall": {"name": "read_file", "args": {"path": "b"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "read_file", "response": {"content": "A"}}},
				{"functionResponse": {"name": "read_file", "response": {"content": "B"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 2 || len(respIDs) != 2 {
		t.Fatalf("expected two calls and two responses, got calls=%v resps=%v", callIDs, respIDs)
	}
	if callIDs[0] == callIDs[1] {
		t.Fatalf("two distinct calls must get distinct ids, both were %q", callIDs[0])
	}
	// FIFO pairing: response[i] matches call[i].
	if respIDs[0] != callIDs[0] || respIDs[1] != callIDs[1] {
		t.Fatalf("responses must pair with their calls in order; calls=%v resps=%v", callIDs, respIDs)
	}
}

// TestGeminiInterleavedCallsDoNotCollapse guards the specific regression: when a
// second call's name differs and responses interleave, no response collapses onto
// the positional last id. Each response resolves to the id of the call with its name.
func TestGeminiInterleavedCallsDoNotCollapse(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "alpha", "args": {}}},
				{"functionCall": {"name": "beta", "args": {}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "alpha", "response": {"content": "A"}}},
				{"functionResponse": {"name": "beta", "response": {"content": "B"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 2 || len(respIDs) != 2 {
		t.Fatalf("expected two calls and two responses, got calls=%v resps=%v", callIDs, respIDs)
	}
	// alpha -> call_alpha_0, beta -> call_beta_0; responses match by name (not last id).
	if callIDs[0] != "call_alpha_0" || callIDs[1] != "call_beta_0" {
		t.Fatalf("unexpected deterministic call ids: %v", callIDs)
	}
	if respIDs[0] != "call_alpha_0" {
		t.Fatalf("alpha response must resolve to call_alpha_0, got %q", respIDs[0])
	}
	if respIDs[1] != "call_beta_0" {
		t.Fatalf("beta response must NOT collapse to the positional last id; got %q", respIDs[1])
	}
}

// TestGeminiClientIDTakesPriorityOverMint verifies that even when ids COULD be
// minted, a client-provided id is used verbatim (priority 1 of the response branch).
func TestGeminiClientIDTakesPriorityOverMint(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "do_thing", "args": {}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "client_supplied", "name": "do_thing", "response": {"content": "ok"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	_, respIDs := collectToolCallIDs(t, out)
	if len(respIDs) != 1 || respIDs[0] != "client_supplied" {
		t.Fatalf("response id must take priority over a minted id, got %v", respIDs)
	}
}

// TestGeminiSanitizesNonAlnumNameInMintedID verifies the minted id is sanitized so a
// function name with separators (e.g. an MCP-namespaced name) yields a stable id.
func TestGeminiSanitizesNonAlnumNameInMintedID(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "mcp.tool/run", "args": {}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "mcp.tool/run", "response": {"content": "ok"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 1 || len(respIDs) != 1 {
		t.Fatalf("expected one call and one response, got calls=%v resps=%v", callIDs, respIDs)
	}
	if callIDs[0] != "call_mcp_tool_run_0" {
		t.Fatalf("expected sanitized deterministic id call_mcp_tool_run_0, got %q", callIDs[0])
	}
	if callIDs[0] != respIDs[0] {
		t.Fatalf("sanitized call/response ids must agree; call=%q resp=%q", callIDs[0], respIDs[0])
	}
}

// lastMessage returns the final entry of the converted OpenAI `messages` array.
func lastMessage(t *testing.T, out []byte) ojson.Result {
	t.Helper()
	msgs := ojson.GetBytes(out, "messages").Array()
	if len(msgs) == 0 {
		t.Fatalf("expected at least one message, got none: %s", out)
	}
	return msgs[len(msgs)-1]
}

// countRole returns how many messages in the converted OpenAI body carry the role.
func countRole(out []byte, role string) int {
	n := 0
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == role {
			n++
		}
		return true
	})
	return n
}

// TestGeminiFunctionResponseOnlyContinuationDoesNotAppendEmptyUser is the H14
// regression: a continuation turn that contains ONLY functionResponse parts (no
// user text, no image, no functionCall) must NOT produce a trailing empty
// role:"user" message. The executor classifies a continuation by the LAST message
// being role:"tool"; an empty trailing user turn would instead look like a fresh
// (empty) user turn and the paused run would never receive the tool output.
func TestGeminiFunctionResponseOnlyContinuationDoesNotAppendEmptyUser(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [{"text": "read both files"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_a", "name": "read_file", "args": {"path": "a"}}},
				{"functionCall": {"id": "call_b", "name": "read_file", "args": {"path": "b"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_a", "name": "read_file", "response": {"content": "A"}}},
				{"functionResponse": {"id": "call_b", "name": "read_file", "response": {"content": "B"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	// The translated history must END on a role:"tool" message so the executor's
	// continuation detector classifies it as a tool_results continuation.
	if last := lastMessage(t, out); last.Get("role").String() != "tool" {
		t.Fatalf("expected last message role=tool (tool_results continuation), got %q: %s", last.Get("role").String(), out)
	}

	// No empty trailing user turn may exist: the only user message is the first one
	// (which has real text). There must be exactly one user message here.
	if got := countRole(out, "user"); got != 1 {
		t.Fatalf("expected exactly one (non-empty) user message, got %d: %s", got, out)
	}

	// Both tool responses must be present and carry their round-tripped ids.
	_, respIDs := collectToolCallIDs(t, out)
	if len(respIDs) != 2 || respIDs[0] != "call_a" || respIDs[1] != "call_b" {
		t.Fatalf("expected two tool responses [call_a call_b], got %v: %s", respIDs, out)
	}
}

// TestGeminiMixedToolResultPlusTextStillEmitsUserMessage guards the opposite of
// H14: a trailing turn that carries functionResponse parts AND user text is a mixed
// turn, not function-response-only. The user text must still be emitted (as a
// role:"user" message), so the H14 suppression does NOT swallow real trailing text.
func TestGeminiMixedToolResultPlusTextStillEmitsUserMessage(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"id": "toolu_x", "name": "get_weather", "args": {}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "toolu_x", "name": "get_weather", "response": {"content": "rainy"}}},
				{"text": "thanks, now compare with yesterday"}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	// The trailing user text must survive as a user message.
	if got := countRole(out, "user"); got != 1 {
		t.Fatalf("expected the trailing user text to be emitted as one user message, got %d: %s", got, out)
	}
	var userText string
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == "user" {
			userText = msg.Get("content").String()
		}
		return true
	})
	if userText != "thanks, now compare with yesterday" {
		t.Fatalf("expected trailing user text preserved, got %q: %s", userText, out)
	}
	// And the id still round-trips.
	_, respIDs := collectToolCallIDs(t, out)
	if len(respIDs) != 1 || respIDs[0] != "toolu_x" {
		t.Fatalf("expected tool response id toolu_x, got %v", respIDs)
	}
}

// TestGeminiEmptyUserTurnIsDropped verifies a content entry with no parts at all
// (a bare empty user turn) does not produce a phantom empty user message — same H14
// suppression path, generalized.
func TestGeminiEmptyUserTurnIsDropped(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [{"text": "hello"}]},
			{"role": "user", "parts": []}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if got := countRole(out, "user"); got != 1 {
		t.Fatalf("expected exactly one non-empty user message (empty turn dropped), got %d: %s", got, out)
	}
	if last := lastMessage(t, out); last.Get("content").String() != "hello" {
		t.Fatalf("expected last user message to be the non-empty 'hello' turn, got %q", last.Get("content").String())
	}
}

// TestGeminiTwoParallelFunctionResponsesRoundTripExactIDs is the C02 read-back
// contract (C-GEMID, reader side): two parallel functionResponse parts carrying the
// exact ids the model emitted must map to two role:"tool" messages with those exact
// ids — no minting, no 1-pending collapse. This is the half this file owns; the
// response translator owns emitting functionCall.id on the wire.
func TestGeminiTwoParallelFunctionResponsesRoundTripExactIDs(t *testing.T) {
	req := `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"id": "fc_1", "name": "search", "args": {"q": "a"}}},
				{"functionCall": {"id": "fc_2", "name": "search", "args": {"q": "b"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "fc_1", "name": "search", "response": {"content": "A"}}},
				{"functionResponse": {"id": "fc_2", "name": "search", "response": {"content": "B"}}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	callIDs, respIDs := collectToolCallIDs(t, out)
	if len(callIDs) != 2 || callIDs[0] != "fc_1" || callIDs[1] != "fc_2" {
		t.Fatalf("expected call ids [fc_1 fc_2] verbatim, got %v", callIDs)
	}
	if len(respIDs) != 2 || respIDs[0] != "fc_1" || respIDs[1] != "fc_2" {
		t.Fatalf("expected parallel response ids [fc_1 fc_2] echoed verbatim (no mint/collapse), got %v", respIDs)
	}
}

// TestGeminiAllowedFunctionNamesAnySingleMapsToSpecific is the H15 regression: mode
// ANY with exactly one allowedFunctionNames entry is the strongest constraint — force
// THAT tool with the standard OpenAI function tool_choice object.
func TestGeminiAllowedFunctionNamesAnySingleMapsToSpecific(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "temp?"}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["get_current_temperature"]}}
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if tc := ojson.GetBytes(out, "tool_choice.function.name").String(); tc != "get_current_temperature" || ojson.GetBytes(out, "tool_choice.type").String() != "function" {
		t.Fatalf("expected function tool_choice for get_current_temperature, got %s", out)
	}
	// A single forced tool does not also need an allowed_tools list.
	if ojson.GetBytes(out, "allowed_tools").Exists() {
		t.Fatalf("did not expect allowed_tools for a single forced tool: %s", out)
	}
}

// TestGeminiAllowedFunctionNamesAnyMultipleMapsToRequiredPlusAllowed verifies mode ANY
// with multiple allowed names keeps "required" (must call SOME tool) and carries the
// restricted set as allowed_tools (the C-TOOLCHOICE field the executor intersects with
// advertised tools). The allowed_tools shape mirrors the Responses allowed_tools form so
// the single shared executor consumer matches.
func TestGeminiAllowedFunctionNamesAnyMultipleMapsToRequiredPlusAllowed(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["Read", "Grep"]}}
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if tc := ojson.GetBytes(out, "tool_choice").String(); tc != "required" {
		t.Fatalf("expected tool_choice=required for ANY with multiple allowed names, got %q: %s", tc, out)
	}
	at := ojson.GetBytes(out, "allowed_tools")
	if !at.Exists() {
		t.Fatalf("expected allowed_tools object for multiple allowed names: %s", out)
	}
	if at.Get("type").String() != "allowed_tools" {
		t.Fatalf("allowed_tools.type = %q, want allowed_tools: %s", at.Get("type").String(), out)
	}
	names := []string{}
	at.Get("tools").ForEach(func(_, tr ojson.Result) bool {
		if tr.Get("type").String() != "function" {
			t.Fatalf("allowed_tools tool ref must be type=function, got %q", tr.Get("type").String())
		}
		names = append(names, tr.Get("name").String())
		return true
	})
	if len(names) != 2 || names[0] != "Read" || names[1] != "Grep" {
		t.Fatalf("expected allowed_tools tools [Read Grep], got %v: %s", names, out)
	}
}

// TestGeminiAllowedFunctionNamesAutoSingleIsAllowNotForce verifies that a single allowed
// name under AUTO is an allow-restriction (the model may still answer in text), NOT a
// forced specific:<name>. So tool_choice stays "auto" and the single name is carried via
// allowed_tools.
func TestGeminiAllowedFunctionNamesAutoSingleIsAllowNotForce(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "AUTO", "allowedFunctionNames": ["Read"]}}
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if tc := ojson.GetBytes(out, "tool_choice").String(); tc != "auto" {
		t.Fatalf("expected tool_choice=auto (AUTO does not force), got %q: %s", tc, out)
	}
	at := ojson.GetBytes(out, "allowed_tools")
	if !at.Exists() || at.Get("tools.0.name").String() != "Read" {
		t.Fatalf("expected allowed_tools restricting to [Read] under AUTO, got: %s", out)
	}
}

// TestGeminiNoneModeIgnoresAllowedNames verifies mode NONE maps to tool_choice=none and
// never carries allowed_tools (the model cannot call any tool regardless of the list).
func TestGeminiNoneModeIgnoresAllowedNames(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "NONE", "allowedFunctionNames": ["Read"]}}
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if tc := ojson.GetBytes(out, "tool_choice").String(); tc != "none" {
		t.Fatalf("expected tool_choice=none, got %q: %s", tc, out)
	}
	if ojson.GetBytes(out, "allowed_tools").Exists() {
		t.Fatalf("NONE must not carry allowed_tools: %s", out)
	}
}

// TestGeminiModeOnlyNoAllowedNamesUnchanged verifies the pre-H15 behavior is preserved
// when no allowedFunctionNames is present: AUTO->auto, ANY->required, NONE->none, and no
// allowed_tools is added.
func TestGeminiModeOnlyNoAllowedNamesUnchanged(t *testing.T) {
	cases := map[string]string{"AUTO": "auto", "ANY": "required", "NONE": "none"}
	for mode, want := range cases {
		req := `{
			"contents": [{"role": "user", "parts": [{"text": "go"}]}],
			"toolConfig": {"functionCallingConfig": {"mode": "` + mode + `"}}
		}`
		out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
		if tc := ojson.GetBytes(out, "tool_choice").String(); tc != want {
			t.Fatalf("mode %s: expected tool_choice=%q, got %q", mode, want, tc)
		}
		if ojson.GetBytes(out, "allowed_tools").Exists() {
			t.Fatalf("mode %s: did not expect allowed_tools without allowedFunctionNames: %s", mode, out)
		}
	}
}

// lastUserContentParts returns the content array of the last role:"user" message in the
// converted OpenAI request. Used by the ADD-54 fileData tests.
func lastUserContentParts(t *testing.T, out []byte) ojson.Result {
	t.Helper()
	var found ojson.Result
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == "user" {
			found = msg.Get("content")
		}
		return true
	})
	return found
}

// TestGeminiFileDataImageBecomesImageURL (ADD-54) verifies a Gemini fileData image part
// (media referenced by URI, camelCase wire form) is translated to an OpenAI image_url
// content part carrying the URI verbatim — not silently dropped.
func TestGeminiFileDataImageBecomesImageURL(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"text": "what is this?"},
				{"fileData": {"fileUri": "https://files.example/img.png", "mimeType": "image/png"}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	content := lastUserContentParts(t, out)
	if !content.IsArray() {
		t.Fatalf("expected structured content array (image present), got: %s", out)
	}
	var gotImageURL string
	content.ForEach(func(_, p ojson.Result) bool {
		if p.Get("type").String() == "image_url" {
			gotImageURL = p.Get("image_url.url").String()
		}
		return true
	})
	if gotImageURL != "https://files.example/img.png" {
		t.Fatalf("expected fileData image URI carried into image_url.url, got %q: %s", gotImageURL, out)
	}
}

// TestGeminiFileDataSnakeCaseImageBecomesImageURL (ADD-54) verifies the snake_case wire
// form some SDKs emit (file_data.file_uri / file_data.mime_type) is also translated.
func TestGeminiFileDataSnakeCaseImageBecomesImageURL(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"file_data": {"file_uri": "gs://bucket/photo.jpg", "mime_type": "image/jpeg"}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	content := lastUserContentParts(t, out)
	if !content.IsArray() || content.Get("0.type").String() != "image_url" {
		t.Fatalf("expected snake_case file_data image -> image_url, got: %s", out)
	}
	if got := content.Get("0.image_url.url").String(); got != "gs://bucket/photo.jpg" {
		t.Fatalf("expected file_uri carried into image_url.url, got %q: %s", got, out)
	}
}

// TestGeminiFileDataNonImageNotSilentlyDropped (ADD-54) verifies that a non-image fileData
// part (e.g. a PDF by URI) is NOT silently dropped: it must surface as a visible text
// marker so the model can see an attachment was referenced. The dominant failure mode is
// false success — never silently omit media.
func TestGeminiFileDataNonImageNotSilentlyDropped(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"text": "summarize"},
				{"fileData": {"fileUri": "https://files.example/doc.pdf", "mimeType": "application/pdf"}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	content := lastUserContentParts(t, out)
	if !content.IsArray() {
		t.Fatalf("expected structured content array, got: %s", out)
	}
	var markerSeen bool
	content.ForEach(func(_, p ojson.Result) bool {
		if p.Get("type").String() == "text" {
			txt := p.Get("text").String()
			if strings.Contains(txt, "doc.pdf") && strings.Contains(txt, "application/pdf") {
				markerSeen = true
			}
		}
		// The non-image attachment must NOT become a bogus image_url.
		if p.Get("type").String() == "image_url" {
			t.Fatalf("non-image fileData must not become image_url: %s", out)
		}
		return true
	})
	if !markerSeen {
		t.Fatalf("expected a visible unsupported-attachment marker naming the PDF, got: %s", out)
	}
}

// TestGeminiFileDataImageOnlyTurnNotEmptied (ADD-54) verifies an image-only turn whose
// ONLY part is a non-image fileData (no text part) does not collapse to an empty string
// content. Before the fix the part was dropped and the turn could become an empty user
// turn; the marker must be preserved via the structured content array.
func TestGeminiFileDataImageOnlyTurnNotEmptied(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"fileData": {"fileUri": "https://files.example/data.bin", "mimeType": "application/octet-stream"}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	content := lastUserContentParts(t, out)
	// Must be a non-empty structured array carrying the marker, not "" and not absent.
	if !content.IsArray() || len(content.Array()) == 0 {
		t.Fatalf("expected non-empty structured content for a fileData-only turn, got: %s", out)
	}
	if txt := content.Get("0.text").String(); !strings.Contains(txt, "data.bin") {
		t.Fatalf("expected the fileData marker to survive for a fileData-only turn, got: %s", out)
	}
}

// TestGeminiFileDataMissingURIMarker (ADD-54) verifies a fileData part with no usable URI
// still surfaces a visible marker (never a silent drop, never an empty image_url).
func TestGeminiFileDataMissingURIMarker(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"text": "look"},
				{"fileData": {"mimeType": "image/png"}}
			]}
		]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	content := lastUserContentParts(t, out)
	content.ForEach(func(_, p ojson.Result) bool {
		if p.Get("type").String() == "image_url" {
			if p.Get("image_url.url").String() == "" {
				t.Fatalf("missing-URI fileData must not produce an empty image_url: %s", out)
			}
		}
		return true
	})
	var markerSeen bool
	content.ForEach(func(_, p ojson.Result) bool {
		if p.Get("type").String() == "text" && strings.Contains(p.Get("text").String(), "missing file URI") {
			markerSeen = true
		}
		return true
	})
	if !markerSeen {
		t.Fatalf("expected a missing-URI marker, got: %s", out)
	}
}

// TestGeminiFileDataInSystemInstruction (ADD-54) verifies fileData parts in the
// systemInstruction are also handled (image -> image_url), not dropped.
func TestGeminiFileDataInSystemInstruction(t *testing.T) {
	req := `{
		"systemInstruction": {"parts": [
			{"text": "you are a vision model"},
			{"fileData": {"fileUri": "https://files.example/ref.webp", "mimeType": "image/webp"}}
		]},
		"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	sys := ojson.GetBytes(out, "messages.0")
	if sys.Get("role").String() != "system" {
		t.Fatalf("expected first message to be system, got: %s", out)
	}
	var gotURL string
	sys.Get("content").ForEach(func(_, p ojson.Result) bool {
		if p.Get("type").String() == "image_url" {
			gotURL = p.Get("image_url.url").String()
		}
		return true
	})
	if gotURL != "https://files.example/ref.webp" {
		t.Fatalf("expected systemInstruction fileData image carried to image_url, got %q: %s", gotURL, out)
	}
}

// TestGeminiSamplingFieldsStillMapped (ADD-72 dependency) guards the contract the composer
// executor relies on: this request translator must keep emitting temperature/top_p/n from
// generationConfig onto the OpenAI body. The ADD-72 fix (detecting present-but-unsupported
// sampling and recording unsupportedHardGuarantees) lives in the executor's
// composerConstraints and reads these fields; if this mapping were removed the executor
// could no longer detect them. This test ensures the mapping is not regressed here.
func TestGeminiSamplingFieldsStillMapped(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"generationConfig": {"temperature": 0.3, "topP": 0.9, "candidateCount": 2}
	}`

	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)

	if got := ojson.GetBytes(out, "temperature").Float(); got != 0.3 {
		t.Fatalf("expected temperature=0.3 mapped, got %v: %s", got, out)
	}
	if got := ojson.GetBytes(out, "top_p").Float(); got != 0.9 {
		t.Fatalf("expected top_p=0.9 mapped, got %v: %s", got, out)
	}
	if got := ojson.GetBytes(out, "n").Int(); got != 2 {
		t.Fatalf("expected candidateCount->n=2 mapped, got %v: %s", got, out)
	}
}

// lastToolContent returns the raw `content` field (as a ojson.Result against the
// converted body) of the final role:"tool" message. Used by the ADD-85 tests so they
// can distinguish a string content ("hello") from an embedded JSON value.
func lastToolContent(t *testing.T, out []byte) ojson.Result {
	t.Helper()
	var found ojson.Result
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == "tool" {
			found = msg.Get("content")
		}
		return true
	})
	return found
}

// TestGeminiFunctionResponseContentTypes is the ADD-85 table test. A Gemini
// functionResponse.response.content can be a string, object, array, number, or bool. The
// OpenAI role:"tool" `content` field is always a STRING (that is the OpenAI shape). The
// fix's correctness property is about HOW that string is built:
//   - a STRING input must yield the bare unquoted text "hello" (NOT the double-encoded
//     JSON string "\"hello\"" the old code produced) — content.Raw == `"hello"`.
//   - object/array/number/bool inputs keep their raw JSON verbatim AS the content string
//     (the content string's value equals the raw JSON text, e.g. `{"k":"v"}`), never a
//     re-encoding of a quoted JSON-string-of-a-JSON-string.
func TestGeminiFunctionResponseContentTypes(t *testing.T) {
	cases := []struct {
		name        string
		contentJSON string
		// isString marks the string case (its content.Raw must be exactly `"hello"`).
		isString bool
		// wantContentValue is the decoded string value the content field must carry.
		wantContentValue string
	}{
		{name: "string", contentJSON: `"hello"`, isString: true, wantContentValue: "hello"},
		{name: "object", contentJSON: `{"k":"v"}`, wantContentValue: `{"k":"v"}`},
		{name: "array", contentJSON: `[1,2,3]`, wantContentValue: `[1,2,3]`},
		{name: "number", contentJSON: `42`, wantContentValue: `42`},
		{name: "bool", contentJSON: `true`, wantContentValue: `true`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := `{
				"contents": [
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call_x", "name": "fn", "response": {"content": ` + tc.contentJSON + `}}}
					]}
				]
			}`
			out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
			content := lastToolContent(t, out)
			// The OpenAI tool content field is always a JSON string.
			if content.Type != ojson.String {
				t.Fatalf("content type = %v, want String (OpenAI tool content is a string): raw=%s: %s", content.Type, content.Raw, out)
			}
			if content.String() != tc.wantContentValue {
				t.Fatalf("content value = %q, want %q: %s", content.String(), tc.wantContentValue, out)
			}
			if tc.isString {
				// Guard the specific regression: a string input must NOT be double-encoded.
				// The serialized field is `"hello"`, never `"\"hello\""`.
				if content.Raw != `"hello"` {
					t.Fatalf("string content raw = %s, want \"hello\" (no double-encoding): %s", content.Raw, out)
				}
			}
		})
	}
}

// TestGeminiFunctionResponseStringResponseNoContentField (ADD-85, else branch) verifies
// that when response has no `content` field and the whole `response` is itself a STRING,
// the tool content is emitted unquoted too (not double-encoded). Note: Gemini's
// functionResponse.response is normally an object, but a defensive string is handled.
func TestGeminiFunctionResponseStringResponseNoContentField(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_y", "name": "fn", "response": "plain"}}
			]}
		]
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	content := lastToolContent(t, out)
	if content.Type != ojson.String || content.String() != "plain" {
		t.Fatalf("expected unquoted string response content \"plain\", got type=%v value=%q: %s", content.Type, content.String(), out)
	}
}

// TestGeminiFunctionResponseObjectResponseNoContentField (ADD-85, else branch) verifies
// an object `response` with no `content` field keeps its raw JSON verbatim as the tool
// content string (the OpenAI content field is a string carrying the raw JSON text).
func TestGeminiFunctionResponseObjectResponseNoContentField(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_z", "name": "fn", "response": {"ok": true, "n": 5}}}
			]}
		]
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	content := lastToolContent(t, out)
	if content.Type != ojson.String {
		t.Fatalf("expected tool content to be a string, got type=%v raw=%s: %s", content.Type, content.Raw, out)
	}
	// The string value is the raw JSON object; re-parse it and confirm the fields survive.
	inner := ojson.Parse(content.String())
	if inner.Get("ok").Bool() != true || inner.Get("n").Int() != 5 {
		t.Fatalf("expected object fields preserved in raw-JSON content string, got %q: %s", content.String(), out)
	}
}

// TestGeminiMultipleTextPartsJoinedWithNewline is the ADD-86 (gemini half) regression:
// two flattened text parts [{text:"a"},{text:"b"}] must become the string content "a\nb"
// — preserving the semantic boundary — not the delimiter-less "ab".
func TestGeminiMultipleTextPartsJoinedWithNewline(t *testing.T) {
	req := `{
		"contents": [
			{"role": "user", "parts": [{"text": "a"}, {"text": "b"}]}
		]
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	last := lastMessage(t, out)
	if got := last.Get("content").String(); got != "a\nb" {
		t.Fatalf("expected flattened text content %q, got %q: %s", "a\nb", got, out)
	}
}

// TestGeminiSingleTextPartUnchanged (ADD-86 guard) verifies the delimiter is only
// inserted BETWEEN parts: a single text part must not gain a leading "\n".
func TestGeminiSingleTextPartUnchanged(t *testing.T) {
	req := `{"contents": [{"role": "user", "parts": [{"text": "solo"}]}]}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	last := lastMessage(t, out)
	if got := last.Get("content").String(); got != "solo" {
		t.Fatalf("expected single text part %q unchanged, got %q: %s", "solo", got, out)
	}
}

// TestGeminiThinkingBudgetMapsToReasoningEffort is the ADD-87 (gemini half) test: a
// generationConfig.thinkingConfig.thinkingBudget must map to reasoning_effort (the
// executor's ADD-87 fix then carries reasoning_effort to the bridge). A budget of 8192
// falls in the "medium" band (1025..8192) per thinking.ConvertBudgetToLevel.
func TestGeminiThinkingBudgetMapsToReasoningEffort(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"generationConfig": {"thinkingConfig": {"thinkingBudget": 8192}}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	if got := ojson.GetBytes(out, "reasoning_effort").String(); got != "medium" {
		t.Fatalf("expected thinkingBudget=8192 -> reasoning_effort=medium, got %q: %s", got, out)
	}
}

// TestGeminiThinkingBudgetSnakeCaseMapsToReasoningEffort (ADD-87 guard) verifies the
// snake_case thinking_budget alias (Google's official Python SDK shape) is also mapped.
func TestGeminiThinkingBudgetSnakeCaseMapsToReasoningEffort(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"generationConfig": {"thinkingConfig": {"thinking_budget": 0}}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	// budget 0 -> "none" per ConvertBudgetToLevel.
	if got := ojson.GetBytes(out, "reasoning_effort").String(); got != "none" {
		t.Fatalf("expected thinking_budget=0 -> reasoning_effort=none, got %q: %s", got, out)
	}
}

// TestGeminiOmittedRoleDefaultsToUser is the ADD-91 [RBT-028] regression: a content
// with no role at all (a valid Gemini shape) must produce an OpenAI message with
// role:"user" carrying the real text, so Composer finds the user turn and does NOT send
// an empty prompt.
func TestGeminiOmittedRoleDefaultsToUser(t *testing.T) {
	req := `{"contents": [{"parts": [{"text": "hi"}]}]}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	last := lastMessage(t, out)
	if last.Get("role").String() != "user" {
		t.Fatalf("expected omitted role to default to user, got %q: %s", last.Get("role").String(), out)
	}
	if got := last.Get("content").String(); got != "hi" {
		t.Fatalf("expected user content 'hi' (not empty), got %q: %s", got, out)
	}
}

// TestGeminiEmptyRoleStringDefaultsToUser (ADD-91 guard) verifies an explicit empty/
// whitespace role string is also defaulted to user.
func TestGeminiEmptyRoleStringDefaultsToUser(t *testing.T) {
	req := `{"contents": [{"role": "  ", "parts": [{"text": "hey"}]}]}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	last := lastMessage(t, out)
	if last.Get("role").String() != "user" {
		t.Fatalf("expected whitespace role to default to user, got %q: %s", last.Get("role").String(), out)
	}
}

// TestGeminiOmittedRoleWithFunctionCallDefaultsToAssistant (ADD-91 edge) verifies a
// role-less content whose parts are a model-side functionCall is emitted as an assistant
// tool_calls message — OpenAI requires role:"assistant" to carry tool_calls, so the
// empty-role default must be "assistant" (not "user") in that case.
func TestGeminiOmittedRoleWithFunctionCallDefaultsToAssistant(t *testing.T) {
	req := `{
		"contents": [
			{"parts": [{"functionCall": {"id": "c1", "name": "search", "args": {"q": "x"}}}]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "c1", "name": "search", "response": {"content": "ok"}}}
			]}
		]
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	// The assistant tool_call message must carry role:"assistant" and the tool_call.
	var assistantWithToolCall bool
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == "assistant" && msg.Get("tool_calls.0.id").String() == "c1" {
			assistantWithToolCall = true
		}
		return true
	})
	if !assistantWithToolCall {
		t.Fatalf("expected role-less functionCall content to become an assistant tool_call message: %s", out)
	}
	// And it must NOT have been emitted as a user message.
	ojson.GetBytes(out, "messages").ForEach(func(_, msg ojson.Result) bool {
		if msg.Get("role").String() == "user" && msg.Get("tool_calls").Exists() {
			t.Fatalf("functionCall content must not be a user tool_call message: %s", out)
		}
		return true
	})
}

// TestGeminiResponseMimeTypeOnlyMapsToJSONObject is the ADD-93 [Comment 3] test: a
// generationConfig.responseMimeType of application/json with NO schema maps to
// response_format {type:"json_object"} so the executor's composerConstraints sees it.
func TestGeminiResponseMimeTypeOnlyMapsToJSONObject(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "json please"}]}],
		"generationConfig": {"responseMimeType": "application/json"}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	rf := ojson.GetBytes(out, "response_format")
	if !rf.Exists() {
		t.Fatalf("expected response_format to be emitted: %s", out)
	}
	if rf.Get("type").String() != "json_object" {
		t.Fatalf("expected response_format.type=json_object, got %q: %s", rf.Get("type").String(), out)
	}
	if rf.Get("json_schema").Exists() {
		t.Fatalf("json_object must not carry a json_schema: %s", out)
	}
}

// TestGeminiResponseMimeTypeWithSchemaMapsToJSONSchema (ADD-93) verifies that a
// responseMimeType + responseSchema maps to response_format {type:"json_schema",
// json_schema:{schema:<schema>}} with the schema embedded verbatim.
func TestGeminiResponseMimeTypeWithSchemaMapsToJSONSchema(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "recipes"}]}],
		"generationConfig": {
			"responseMimeType": "application/json",
			"responseSchema": {"type": "array", "items": {"type": "object", "properties": {"recipeName": {"type": "string"}}, "required": ["recipeName"]}}
		}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	rf := ojson.GetBytes(out, "response_format")
	if rf.Get("type").String() != "json_schema" {
		t.Fatalf("expected response_format.type=json_schema, got %q: %s", rf.Get("type").String(), out)
	}
	schema := rf.Get("json_schema.schema")
	if !schema.Exists() {
		t.Fatalf("expected the schema embedded under json_schema.schema: %s", out)
	}
	if schema.Get("type").String() != "array" {
		t.Fatalf("expected embedded schema.type=array, got %q: %s", schema.Get("type").String(), out)
	}
	if schema.Get("items.properties.recipeName.type").String() != "string" {
		t.Fatalf("expected embedded schema preserved verbatim, got %s: %s", schema.Raw, out)
	}
}

// TestGeminiResponseMimeTypeSnakeCaseAliases (ADD-93) verifies the snake_case SDK
// aliases response_mime_type / response_schema are honored.
func TestGeminiResponseMimeTypeSnakeCaseAliases(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "json"}]}],
		"generationConfig": {
			"response_mime_type": "application/json",
			"response_schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}}
		}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	rf := ojson.GetBytes(out, "response_format")
	if rf.Get("type").String() != "json_schema" {
		t.Fatalf("expected snake_case aliases -> json_schema, got %q: %s", rf.Get("type").String(), out)
	}
	if rf.Get("json_schema.schema.properties.ok.type").String() != "boolean" {
		t.Fatalf("expected snake_case response_schema embedded, got %s: %s", rf.Raw, out)
	}
}

// TestGeminiNonJSONResponseMimeTypeNoResponseFormat (ADD-93 guard) verifies a non-JSON
// responseMimeType (e.g. text/plain) does NOT emit a response_format.
func TestGeminiNonJSONResponseMimeTypeNoResponseFormat(t *testing.T) {
	req := `{
		"contents": [{"role": "user", "parts": [{"text": "go"}]}],
		"generationConfig": {"responseMimeType": "text/plain"}
	}`
	out, _ := ConvertGeminiRequestToOpenAI("m", []byte(req), false)
	if ojson.GetBytes(out, "response_format").Exists() {
		t.Fatalf("text/plain responseMimeType must not emit response_format: %s", out)
	}
}

func TestConvertGeminiRequestToOpenAI_FunctionResponsesConsumeToolCallIDsFIFO(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "read_file", "args": {"path": "a.txt"}}},
					{"functionCall": {"name": "grep", "args": {"pattern": "needle"}}},
					{"functionCall": {"name": "list_dir", "args": {"path": "."}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "read_file", "response": {"result": "a"}}},
					{"functionResponse": {"name": "grep", "response": {"result": "b"}}},
					{"functionResponse": {"name": "list_dir", "response": {"result": "c"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	firstID := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String()
	secondID := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.1.id").String()
	thirdID := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.2.id").String()

	if firstID == "" || secondID == "" || thirdID == "" {
		t.Fatalf("expected all assistant tool call IDs to be set. Output: %s", string(out))
	}
	if firstID == secondID || secondID == thirdID || firstID == thirdID {
		t.Fatalf("expected distinct assistant tool call IDs, got %q, %q, %q", firstID, secondID, thirdID)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != firstID {
		t.Fatalf("messages.1.tool_call_id = %q, want %q. Output: %s", got, firstID, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String(); got != secondID {
		t.Fatalf("messages.2.tool_call_id = %q, want %q. Output: %s", got, secondID, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.3.tool_call_id").String(); got != thirdID {
		t.Fatalf("messages.3.tool_call_id = %q, want %q. Output: %s", got, thirdID, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_FunctionResponseWithoutPriorCallGetsFallbackID(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "read_file", "response": {"result": "ok"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	toolCallID := ojson.GetBytesNoCopy(out, "messages.0.tool_call_id").String()
	if !strings.HasPrefix(toolCallID, "call_") {
		t.Fatalf("fallback tool_call_id = %q, want call_ prefix. Output: %s", toolCallID, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_ExtraFunctionResponsesUseFallbackID(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "read_file", "args": {"path": "a.txt"}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "read_file", "response": {"result": "a"}}},
					{"functionResponse": {"name": "read_file", "response": {"result": "extra"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	callID := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String()
	firstResponseID := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String()
	extraResponseID := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String()

	if firstResponseID != callID {
		t.Fatalf("messages.1.tool_call_id = %q, want %q. Output: %s", firstResponseID, callID, string(out))
	}
	if !strings.HasPrefix(extraResponseID, "call_") {
		t.Fatalf("extra response fallback tool_call_id = %q, want call_ prefix. Output: %s", extraResponseID, string(out))
	}
	if extraResponseID == callID {
		t.Fatalf("extra response reused consumed tool_call_id %q. Output: %s", extraResponseID, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_PreservesExplicitFunctionCallIDs(t *testing.T) {
	tests := []struct {
		name          string
		callField     string
		responseField string
		want          string
	}{
		{
			name:          "id",
			callField:     `"id":"call_gateway_id"`,
			responseField: `"id":"call_gateway_id"`,
			want:          "call_gateway_id",
		},
		{
			name:          "call_id",
			callField:     `"call_id":"call_gateway_call_id"`,
			responseField: `"call_id":"call_gateway_call_id"`,
			want:          "call_gateway_call_id",
		},
		{
			name:          "callId",
			callField:     `"callId":"call_gateway_camel_id"`,
			responseField: `"callId":"call_gateway_camel_id"`,
			want:          "call_gateway_camel_id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"name": "lookup", ` + tt.callField + `, "args": {"q": "x"}}}]},
					{"role": "function", "parts": [{"functionResponse": {"name": "lookup", ` + tt.responseField + `, "response": {"result": "ok"}}}]}
				]
			}`)

			out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
			if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != tt.want {
				t.Fatalf("tool call id = %q, want %q. Output: %s", got, tt.want, string(out))
			}
			if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != tt.want {
				t.Fatalf("tool response id = %q, want %q. Output: %s", got, tt.want, string(out))
			}
		})
	}
}

func TestConvertGeminiRequestToOpenAI_AcceptsSnakeInlineData(t *testing.T) {
	out, _ := ConvertGeminiRequestToOpenAI("gpt-test", []byte(`{"contents":[{"role":"user","parts":[{"inline_data":{"mime_type":"image/png","data":"aGVsbG8="}}]}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.image_url.url").String(); got != "data:image/png;base64,aGVsbG8=" {
		t.Fatalf("image url = %q, want data:image/png;base64,aGVsbG8=. Output: %s", got, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_SplitsNonImageInlineDataByMIME(t *testing.T) {
	out, _ := ConvertGeminiRequestToOpenAI("gpt-test", []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"UklGRg=="}},{"inlineData":{"mimeType":"video/mp4","data":"AAAAIGZ0eXA="}},{"inlineData":{"mimeType":"application/pdf","data":"JVBERi0="}}]}]}`), false)

	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "input_audio" {
		t.Fatalf("audio content type = %q, want input_audio. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.1.type").String(); got != "video_url" {
		t.Fatalf("video content type = %q, want video_url. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.2.type").String(); got != "file" {
		t.Fatalf("document content type = %q, want file. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "messages.0.content.#(type==\"image_url\")").Exists() {
		t.Fatalf("non-image inlineData must not be converted to image_url. Output: %s", string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_DropsHiddenThoughtParts(t *testing.T) {
	t.Run("thought-only turn", func(t *testing.T) {
		out, _ := ConvertGeminiRequestToOpenAI("openai-test", []byte(`{
			"contents":[
				{"role":"model","parts":[{"thought":true,"text":"internal reasoning","thoughtSignature":"opaque-provider-state"}]},
				{"role":"user","parts":[{"text":"continue"}]}
			]
		}`), false)

		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 1 || messages[0].Get("role").String() != "user" || messages[0].Get("content").String() != "continue" {
			t.Fatalf("hidden thought turn was not dropped. Output: %s", string(out))
		}
	})

	t.Run("mixed turn", func(t *testing.T) {
		out, _ := ConvertGeminiRequestToOpenAI("openai-test", []byte(`{
			"contents":[{"role":"model","parts":[
				{"thought":true,"text":"internal reasoning","thoughtSignature":"opaque-provider-state"},
				{"text":"visible answer"}
			]}]
		}`), false)

		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 1 || messages[0].Get("role").String() != "assistant" || messages[0].Get("content").String() != "visible answer" {
			t.Fatalf("hidden thought was not dropped independently of visible text. Output: %s", string(out))
		}
	})
}

func TestConvertGeminiRequestToOpenAI_DeterministicToolCallIDs(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "read_file", "args": {"path": "main.go"}}},
					{"functionCall": {"name": "grep", "args": {"pattern": "TODO"}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "read_file", "response": {"result": "code"}}},
					{"functionResponse": {"name": "grep", "response": {"result": "matches"}}}
				]
			}
		]
	}`)

	firstOut, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	firstCall0 := ojson.GetBytesNoCopy(firstOut, "messages.0.tool_calls.0.id").String()
	firstCall1 := ojson.GetBytesNoCopy(firstOut, "messages.0.tool_calls.1.id").String()
	firstResp0 := ojson.GetBytesNoCopy(firstOut, "messages.1.tool_call_id").String()
	firstResp1 := ojson.GetBytesNoCopy(firstOut, "messages.2.tool_call_id").String()

	if !strings.HasPrefix(firstCall0, "call_") || !strings.HasPrefix(firstCall1, "call_") {
		t.Fatalf("expected tool call IDs to have call_ prefix, got %q, %q", firstCall0, firstCall1)
	}
	if firstResp0 != firstCall0 {
		t.Fatalf("expected first response ID %q to match first call ID %q", firstResp0, firstCall0)
	}
	if firstResp1 != firstCall1 {
		t.Fatalf("expected second response ID %q to match second call ID %q", firstResp1, firstCall1)
	}

	for i := 0; i < 100; i++ {
		out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
		if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != firstCall0 {
			t.Fatalf("iteration %d: tool_calls.0.id = %q, want %q", i, got, firstCall0)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.1.id").String(); got != firstCall1 {
			t.Fatalf("iteration %d: tool_calls.1.id = %q, want %q", i, got, firstCall1)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != firstResp0 {
			t.Fatalf("iteration %d: messages.1.tool_call_id = %q, want %q", i, got, firstResp0)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String(); got != firstResp1 {
			t.Fatalf("iteration %d: messages.2.tool_call_id = %q, want %q", i, got, firstResp1)
		}
	}
}

func TestConvertGeminiRequestToOpenAI_SameNameCallsInSameMessageDistinct(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "read_file", "args": {"path": "a.txt"}}},
					{"functionCall": {"name": "read_file", "args": {"path": "a.txt"}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "read_file", "response": {"result": "first"}}},
					{"functionResponse": {"name": "read_file", "response": {"result": "second"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	id0 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String()
	id1 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.1.id").String()

	if id0 == id1 {
		t.Fatalf("expected distinct IDs for same-name calls in same message, got both %q", id0)
	}

	resp0 := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String()
	resp1 := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String()

	if resp0 != id0 {
		t.Fatalf("expected first response to match first call ID %q, got %q", id0, resp0)
	}
	if resp1 != id1 {
		t.Fatalf("expected second response to match second call ID %q, got %q", id1, resp1)
	}
}

func TestConvertGeminiRequestToOpenAI_InterleavedPerNameFIFOMatching(t *testing.T) {
	// Interleaved calls: toolA, toolB, toolA, toolB
	// Responses returned grouped by tool: toolB, toolA, toolB, toolA
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "tool_a", "args": {"step": 1}}},
					{"functionCall": {"name": "tool_b", "args": {"step": 1}}},
					{"functionCall": {"name": "tool_a", "args": {"step": 2}}},
					{"functionCall": {"name": "tool_b", "args": {"step": 2}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "tool_b", "response": {"step": 1}}},
					{"functionResponse": {"name": "tool_a", "response": {"step": 1}}},
					{"functionResponse": {"name": "tool_b", "response": {"step": 2}}},
					{"functionResponse": {"name": "tool_a", "response": {"step": 2}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	callA1 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String()
	callB1 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.1.id").String()
	callA2 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.2.id").String()
	callB2 := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.3.id").String()

	// Responses:
	// messages[1] = tool_b (step 1) -> should match callB1
	// messages[2] = tool_a (step 1) -> should match callA1
	// messages[3] = tool_b (step 2) -> should match callB2
	// messages[4] = tool_a (step 2) -> should match callA2
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != callB1 {
		t.Fatalf("first response (tool_b) = %q, want callB1 %q", got, callB1)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String(); got != callA1 {
		t.Fatalf("second response (tool_a) = %q, want callA1 %q", got, callA1)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.3.tool_call_id").String(); got != callB2 {
		t.Fatalf("third response (tool_b) = %q, want callB2 %q", got, callB2)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.4.tool_call_id").String(); got != callA2 {
		t.Fatalf("fourth response (tool_a) = %q, want callA2 %q", got, callA2)
	}
}

func TestConvertGeminiRequestToOpenAI_DeterministicFallbackOrphanResponse(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "orphan_tool", "response": {"result": "standalone"}}}
				]
			}
		]
	}`)

	firstOut, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	firstID := ojson.GetBytesNoCopy(firstOut, "messages.0.tool_call_id").String()
	if !strings.HasPrefix(firstID, "call_") {
		t.Fatalf("expected fallback tool_call_id with call_ prefix, got %q", firstID)
	}

	for i := 0; i < 100; i++ {
		out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
		if got := ojson.GetBytesNoCopy(out, "messages.0.tool_call_id").String(); got != firstID {
			t.Fatalf("iteration %d: orphan fallback tool_call_id = %q, want %q", i, got, firstID)
		}
	}
}

func TestConvertGeminiRequestToOpenAI_ExplicitCallInheritedByImplicitResponse(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "lookup", "id": "explicit_call_1", "args": {"q": "foo"}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "lookup", "response": {"result": "bar"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != "explicit_call_1" {
		t.Fatalf("tool call ID = %q, want explicit_call_1", got)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != "explicit_call_1" {
		t.Fatalf("tool response ID = %q, want explicit_call_1", got)
	}
}

func TestConvertGeminiRequestToOpenAI_OutOrderExplicitResponseDoesNotDuplicateID(t *testing.T) {
	// Calls: foo (id=call_1), foo (id=call_2), foo (id=call_3)
	// Responses: 1st response has explicit id=call_2, 2nd and 3rd are implicit.
	// Expected responses order: call_2, call_1, call_3.
	inputJSON := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "foo", "id": "call_1", "args": {"n": 1}}},
					{"functionCall": {"name": "foo", "id": "call_2", "args": {"n": 2}}},
					{"functionCall": {"name": "foo", "id": "call_3", "args": {"n": 3}}}
				]
			},
			{
				"role": "function",
				"parts": [
					{"functionResponse": {"name": "foo", "id": "call_2", "response": {"r": 2}}},
					{"functionResponse": {"name": "foo", "response": {"r": 1}}},
					{"functionResponse": {"name": "foo", "response": {"r": 3}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	resp1 := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String()
	resp2 := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String()
	resp3 := ojson.GetBytesNoCopy(out, "messages.3.tool_call_id").String()

	if resp1 != "call_2" {
		t.Fatalf("first response = %q, want call_2", resp1)
	}
	if resp2 != "call_1" {
		t.Fatalf("second response = %q, want call_1", resp2)
	}
	if resp3 != "call_3" {
		t.Fatalf("third response = %q, want call_3", resp3)
	}
}

func TestConvertGeminiRequestToOpenAI_PreservesFunctionCallThoughtSignature(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "weather in Paris and London?"}]},
			{
				"role": "model",
				"parts": [
					{
						"functionCall": {"name": "get_weather", "args": {"city": "Paris"}},
						"thoughtSignature": "SIG_PARIS"
					},
					{
						"functionCall": {"name": "get_weather", "args": {"city": "London"}}
					}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "get_weather", "response": {"t": 20}}},
					{"functionResponse": {"name": "get_weather", "response": {"t": 15}}}
				]
			}
		]
	}`)

	out, err := ConvertGeminiRequestToOpenAI("google/gemini-3-pro", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_calls.0.extra_content.google.thought_signature").String(); got != "SIG_PARIS" {
		t.Fatalf("messages.1.tool_calls.0.extra_content.google.thought_signature = %q, want SIG_PARIS; out=%s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "messages.1.tool_calls.1.extra_content").Exists() {
		t.Fatalf("expected unsigned sibling tool call not to have extra_content; out=%s", string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_FunctionResponseDoesNotAppendTrailingEmptyFunctionMessage(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"parts": [{"text": "What is the weather?"}]},
			{"parts": [{"functionCall": {"name": "get_weather", "args": {"city": "Tokyo"}}}]},
			{"role": "function", "parts": [{"functionResponse": {"name": "get_weather", "response": {"result": "Sunny"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
	}
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("len(messages) = %d, want 3 (user, assistant, tool); out=%s", len(messages), string(out))
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user; out=%s", got, string(out))
	}
	if got := messages[1].Get("role").String(); got != "assistant" {
		t.Fatalf("messages[1].role = %q, want assistant; out=%s", got, string(out))
	}
	if got := messages[2].Get("role").String(); got != "tool" {
		t.Fatalf("messages[2].role = %q, want tool; out=%s", got, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_DefaultsOmittedContentRoleToUser(t *testing.T) {
	inputJSON := []byte(`{"contents":[{"parts":[{"text":"Reply with exactly: OK"}]},{"role":"invalid","parts":[{"text":"OK"}]},{"parts":[{"function_call":{"name":"ping","args":{"x":1}}}]},{"parts":[{"function_response":{"name":"ping","response":{"result":"pong"}}}]}]}`)

	out, err := ConvertGeminiRequestToOpenAI("test-model", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
	}
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 4 {
		t.Fatalf("len(messages) = %d, want 4; out=%s", len(messages), string(out))
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user; out=%s", got, string(out))
	}
	if got := messages[1].Get("role").String(); got != "assistant" {
		t.Fatalf("messages[1].role = %q, want assistant (alternated after user); out=%s", got, string(out))
	}
	if got := messages[2].Get("role").String(); got != "assistant" || messages[2].Get("tool_calls.0.function.name").String() != "ping" {
		t.Fatalf("messages[2] = %s, want assistant tool_call ping", messages[2].Raw)
	}
	if got := messages[3].Get("role").String(); got != "tool" {
		t.Fatalf("messages[3].role = %q, want tool; out=%s", got, string(out))
	}
}

func TestConvertGeminiRequestToOpenAI_FunctionResponsePartsMedia(t *testing.T) {
	t.Run("inlineData image and PDF alongside response relayed in user message", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "user", "parts": [{"text": "Read red.png and doc.pdf"}]},
				{"role": "model", "parts": [{"functionCall": {"name": "read_files", "args": {}}}]},
				{"role": "user", "parts": [{
					"functionResponse": {
						"name": "read_files",
						"response": {"result": "Loaded files"},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}},
							{"inlineData": {"mimeType": "application/pdf", "data": "JVBERi0xLjQK"}}
						]
					}
				}]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4 (user, assistant, tool, user relay); out=%s", len(messages), string(out))
		}
		if messages[2].Get("role").String() != "tool" {
			t.Fatalf("messages[2].role = %q, want tool; out=%s", messages[2].Get("role").String(), string(out))
		}
		relay := messages[3]
		if relay.Get("role").String() != "user" {
			t.Fatalf("messages[3].role = %q, want user; out=%s", relay.Get("role").String(), string(out))
		}
		parts := relay.Get("content").Array()
		if len(parts) != 3 {
			t.Fatalf("expected 3 relay parts (notice + image_url + file), got %d: %s", len(parts), relay.Get("content").Raw)
		}
		if parts[0].Get("type").String() != "text" || parts[0].Get("text").String() == "" {
			t.Fatalf("parts[0] = %s, want non-empty relay notice text", parts[0].Raw)
		}
		if parts[1].Get("type").String() != "image_url" || parts[1].Get("image_url.url").String() != "data:image/png;base64,iVBORw0KGgo=" {
			t.Fatalf("parts[1] = %s, want image_url data URL", parts[1].Raw)
		}
		if parts[2].Get("type").String() != "file" || parts[2].Get("file.file_data").String() != "data:application/pdf;base64,JVBERi0xLjQK" || parts[2].Get("file.filename").String() != "document.pdf" {
			t.Fatalf("parts[2] = %s, want file part with PDF data URL", parts[2].Raw)
		}
	})

	t.Run("media-only functionResponse sets placeholder on tool message and merges with trailing user text", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [{"functionCall": {"name": "read_image", "args": {}}}]},
				{"role": "user", "parts": [
					{"functionResponse": {
						"name": "read_image",
						"response": {},
						"parts": [
							{"fileData": {"mimeType": "image/jpeg", "fileUri": "https://example.com/a.jpg"}}
						]
					}},
					{"text": "What color is it?"}
				]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 3 {
			t.Fatalf("len(messages) = %d, want 3 (assistant, tool, user); out=%s", len(messages), string(out))
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("content").String() == "" || messages[1].Get("content").String() == "{}" {
			t.Fatalf("messages[1] = %s, want non-empty placeholder tool content", messages[1].Raw)
		}
		parts := messages[2].Get("content").Array()
		if len(parts) != 3 {
			t.Fatalf("expected 3 parts in merged user message, got %d: %s", len(parts), messages[2].Get("content").Raw)
		}
		if parts[1].Get("type").String() != "image_url" || parts[1].Get("image_url.url").String() != "https://example.com/a.jpg" {
			t.Fatalf("parts[1] = %s, want image_url", parts[1].Raw)
		}
		if parts[2].Get("type").String() != "text" || parts[2].Get("text").String() != "What color is it?" {
			t.Fatalf("parts[2] = %s, want user text", parts[2].Raw)
		}
	})

	t.Run("parallel tool calls across adjacent contents turns do not split tool messages with relay", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [
					{"functionCall": {"name": "read_a", "id": "call_a", "args": {}}},
					{"functionCall": {"name": "read_b", "id": "call_b", "args": {}}}
				]},
				{"role": "user", "parts": [{
					"functionResponse": {
						"name": "read_a",
						"id": "call_a",
						"response": {"result": "a"},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "QUFB"}}
						]
					}
				}]},
				{"role": "user", "parts": [{
					"functionResponse": {
						"name": "read_b",
						"id": "call_b",
						"response": {"result": "b"}
					}
				}]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4 (assistant, tool, tool, user relay); out=%s", len(messages), string(out))
		}
		if messages[0].Get("role").String() != "assistant" {
			t.Fatalf("messages[0].role = %q, want assistant", messages[0].Get("role").String())
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("tool_call_id").String() != "call_a" {
			t.Fatalf("messages[1] = %s, want tool call_a", messages[1].Raw)
		}
		if messages[2].Get("role").String() != "tool" || messages[2].Get("tool_call_id").String() != "call_b" {
			t.Fatalf("messages[2] = %s, want tool call_b before user relay; out=%s", messages[2].Raw, string(out))
		}
		if messages[3].Get("role").String() != "user" || messages[3].Get("content.1.image_url.url").String() != "data:image/png;base64,QUFB" {
			t.Fatalf("messages[3] = %s, want user relay after all tool messages", messages[3].Raw)
		}
	})

	t.Run("parallel tool calls with sibling text in first response turn keep all tool messages contiguous", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [
					{"functionCall": {"name": "read_a", "id": "call_a", "args": {}}},
					{"functionCall": {"name": "read_b", "id": "call_b", "args": {}}}
				]},
				{"role": "user", "parts": [
					{"functionResponse": {
						"name": "read_a",
						"id": "call_a",
						"response": {"result": "a"},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "QUFB"}}
						]
					}},
					{"text": "check"}
				]},
				{"role": "user", "parts": [{
					"functionResponse": {
						"name": "read_b",
						"id": "call_b",
						"response": {"result": "b"}
					}
				}]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4 (assistant, tool, tool, user); out=%s", len(messages), string(out))
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("tool_call_id").String() != "call_a" {
			t.Fatalf("messages[1] = %s, want tool call_a", messages[1].Raw)
		}
		if messages[2].Get("role").String() != "tool" || messages[2].Get("tool_call_id").String() != "call_b" {
			t.Fatalf("messages[2] = %s, want tool call_b before user message; out=%s", messages[2].Raw, string(out))
		}
		if messages[3].Get("role").String() != "user" {
			t.Fatalf("messages[3] = %s, want user message after all tool messages", messages[3].Raw)
		}
		userParts := messages[3].Get("content").Array()
		if len(userParts) != 3 || userParts[1].Get("type").String() != "image_url" || userParts[2].Get("text").String() != "check" {
			t.Fatalf("messages[3].content = %s, want [notice, image_url, text 'check']", messages[3].Get("content").Raw)
		}
	})

	t.Run("parallel tool responses tagged with model role keep tool messages contiguous before user relay", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [
					{"functionCall": {"name": "read_a", "id": "call_a", "args": {}}},
					{"functionCall": {"name": "read_b", "id": "call_b", "args": {}}}
				]},
				{"role": "model", "parts": [{
					"functionResponse": {
						"name": "read_a",
						"id": "call_a",
						"response": {"result": "a"},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "QUFB"}}
						]
					}
				}]},
				{"role": "model", "parts": [{
					"functionResponse": {
						"name": "read_b",
						"id": "call_b",
						"response": {"result": "b"}
					}
				}]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4 (assistant, tool, tool, user relay); out=%s", len(messages), string(out))
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("tool_call_id").String() != "call_a" {
			t.Fatalf("messages[1] = %s, want tool call_a", messages[1].Raw)
		}
		if messages[2].Get("role").String() != "tool" || messages[2].Get("tool_call_id").String() != "call_b" {
			t.Fatalf("messages[2] = %s, want tool call_b before user relay; out=%s", messages[2].Raw, string(out))
		}
		if messages[3].Get("role").String() != "user" || messages[3].Get("content.1.image_url.url").String() != "data:image/png;base64,QUFB" {
			t.Fatalf("messages[3] = %s, want user relay after all tool messages", messages[3].Raw)
		}
		noticeText := messages[3].Get("content.0.text").String()
		if !strings.Contains(noticeText, "read_a") || !strings.Contains(noticeText, "call_a") {
			t.Fatalf("messages[3].content[0].text = %q, want attribution to read_a and call_a", noticeText)
		}
	})

	t.Run("parallel tool calls with identical text and only one media attachment still preserve tool attribution", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [
					{"functionCall": {"name": "inspect_a", "id": "call_1", "args": {}}},
					{"functionCall": {"name": "inspect_b", "id": "call_2", "args": {}}}
				]},
				{"role": "user", "parts": [
					{"functionResponse": {
						"name": "inspect_a",
						"id": "call_1",
						"response": {"result": "ok"},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "QUFB"}}
						]
					}},
					{"functionResponse": {
						"name": "inspect_b",
						"id": "call_2",
						"response": {"result": "ok"}
					}}
				]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4; out=%s", len(messages), string(out))
		}
		noticeText := messages[3].Get("content.0.text").String()
		if !strings.Contains(noticeText, "inspect_a") || !strings.Contains(noticeText, "call_1") {
			t.Fatalf("relay notice = %q, want attribution to inspect_a and call_1", noticeText)
		}
		if strings.Contains(noticeText, "inspect_b") || strings.Contains(noticeText, "call_2") {
			t.Fatalf("relay notice = %q, must not misattribute inspect_b/call_2", noticeText)
		}
	})

	t.Run("parallel tool media relay preserves per-tool attribution labels when multiple tools return media", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [
				{"role": "model", "parts": [
					{"functionCall": {"name": "read_a", "id": "call_a", "args": {}}},
					{"functionCall": {"name": "read_b", "id": "call_b", "args": {}}}
				]},
				{"role": "user", "parts": [
					{"functionResponse": {
						"name": "read_a",
						"id": "call_a",
						"response": {},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "QUFB"}},
							{"inlineData": {"mimeType": "image/png", "data": "QkJC"}}
						]
					}},
					{"functionResponse": {
						"name": "read_b",
						"id": "call_b",
						"response": {},
						"parts": [
							{"inlineData": {"mimeType": "image/png", "data": "Q0ND"}}
						]
					}}
				]}
			]
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI() error = %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("len(messages) = %d, want 4; out=%s", len(messages), string(out))
		}
		relayParts := messages[3].Get("content").Array()
		// Expected: [notice, "Tool read_a (call_a):", img1, img2, "Tool read_b (call_b):", img3]
		if len(relayParts) != 6 {
			t.Fatalf("len(relayParts) = %d, want 6 with per-tool attribution labels; content=%s", len(relayParts), messages[3].Get("content").Raw)
		}
		if relayParts[1].Get("type").String() != "text" || !strings.Contains(relayParts[1].Get("text").String(), "call_a") || !strings.Contains(relayParts[1].Get("text").String(), "read_a") {
			t.Fatalf("relayParts[1] = %s, want label identifying read_a / call_a", relayParts[1].Raw)
		}
		if relayParts[2].Get("image_url.url").String() != "data:image/png;base64,QUFB" || relayParts[3].Get("image_url.url").String() != "data:image/png;base64,QkJC" {
			t.Fatalf("relayParts[2..3] = %s, %s, want QUFB and QkJC under call_a", relayParts[2].Raw, relayParts[3].Raw)
		}
		if relayParts[4].Get("type").String() != "text" || !strings.Contains(relayParts[4].Get("text").String(), "call_b") || !strings.Contains(relayParts[4].Get("text").String(), "read_b") {
			t.Fatalf("relayParts[4] = %s, want label identifying read_b / call_b", relayParts[4].Raw)
		}
		if relayParts[5].Get("image_url.url").String() != "data:image/png;base64,Q0ND" {
			t.Fatalf("relayParts[5] = %s, want Q0ND under call_b", relayParts[5].Raw)
		}
	})
}

func TestConvertGeminiRequestToOpenAI_NormalizesNumericProtoSchemaTypes_Issue8032(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "search",
				"parameters": {
					"type": 6,
					"properties": {
						"query": {"type": 1},
						"tags": {"type": 5, "items": {"type": 1}}
					}
				}
			}]
		}]
	}`)

	out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
	}

	schema := ojson.GetBytesNoCopy(out, "tools.0.function.parameters")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.query.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := schema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("tools.0.function.parameters.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}
}

func TestConvertGeminiRequestToOpenAI_SkipsNullAndInvalidGenerationConfigNumbers(t *testing.T) {
	t.Run("null numeric fields are omitted", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"temperature": null,
				"maxOutputTokens": null,
				"topP": null,
				"topK": null,
				"candidateCount": null,
				"thinkingConfig": {
					"thinkingLevel": null,
					"thinkingBudget": null
				}
			}
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
		}

		for _, field := range []string{"temperature", "max_tokens", "top_p", "top_k", "n", "reasoning_effort"} {
			if got := ojson.GetBytesNoCopy(out, field); got.Exists() {
				t.Errorf("%s = %s, want omitted for null input; out=%s", field, got.Raw, string(out))
			}
		}
	})

	t.Run("non-positive maxOutputTokens and candidateCount are omitted while zero temperature and topP are kept", func(t *testing.T) {
		inputJSON := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"temperature": 0,
				"maxOutputTokens": 0,
				"topP": 0,
				"topK": "bad",
				"candidateCount": 0,
				"thinkingConfig": {
					"thinkingLevel": null,
					"thinkingBudget": 4096
				}
			}
		}`)

		out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
		}

		if got := ojson.GetBytesNoCopy(out, "temperature"); !got.Exists() || got.Float() != 0 {
			t.Errorf("temperature = %s, want 0", got.Raw)
		}
		if got := ojson.GetBytesNoCopy(out, "top_p"); !got.Exists() || got.Float() != 0 {
			t.Errorf("top_p = %s, want 0", got.Raw)
		}
		for _, field := range []string{"max_tokens", "top_k", "n"} {
			if got := ojson.GetBytesNoCopy(out, field); got.Exists() {
				t.Errorf("%s = %s, want omitted; out=%s", field, got.Raw, string(out))
			}
		}
		if got := ojson.GetBytesNoCopy(out, "reasoning_effort").String(); got != "medium" {
			t.Errorf("reasoning_effort = %q, want %q when thinkingLevel is null and thinkingBudget is 4096; out=%s", got, "medium", string(out))
		}
	})

	t.Run("null thinkingBudget is omitted while numeric zero maps to none", func(t *testing.T) {
		nullBudgetOut, err := ConvertGeminiRequestToOpenAI("gpt-5", []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"maxOutputTokens": -1,
				"candidateCount": -2,
				"thinkingConfig": {"thinkingBudget": null}
			}
		}`), false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
		}
		for _, field := range []string{"max_tokens", "n", "reasoning_effort"} {
			if got := ojson.GetBytesNoCopy(nullBudgetOut, field); got.Exists() {
				t.Errorf("%s = %s, want omitted; out=%s", field, got.Raw, string(nullBudgetOut))
			}
		}

		zeroBudgetOut, errZero := ConvertGeminiRequestToOpenAI("gpt-5", []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generation_config": {
				"thinking_config": {"thinking_budget": 0}
			}
		}`), false)
		if errZero != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", errZero)
		}
		if got := ojson.GetBytesNoCopy(zeroBudgetOut, "reasoning_effort").String(); got != "none" {
			t.Errorf("reasoning_effort = %q, want none for numeric thinking_budget 0; out=%s", got, string(zeroBudgetOut))
		}
	})
}

func TestConvertGeminiRequestToOpenAI_DefaultsNonObjectFunctionCallArgsToEmptyObject(t *testing.T) {
	tests := []struct {
		name     string
		partJSON string
		wantArgs string
	}{
		{name: "null args", partJSON: `{"functionCall":{"name":"lookup","args":null}}`, wantArgs: "{}"},
		{name: "array args", partJSON: `{"functionCall":{"name":"lookup","args":[1,2]}}`, wantArgs: "{}"},
		{name: "string args", partJSON: `{"functionCall":{"name":"lookup","args":"raw"}}`, wantArgs: "{}"},
		{name: "number args", partJSON: `{"functionCall":{"name":"lookup","args":42}}`, wantArgs: "{}"},
		{name: "omitted args", partJSON: `{"functionCall":{"name":"lookup"}}`, wantArgs: "{}"},
		{name: "snake_case function_call null args", partJSON: `{"function_call":{"name":"lookup","args":null}}`, wantArgs: "{}"},
		{name: "object args preserved", partJSON: `{"functionCall":{"name":"lookup","args":{"city":"Paris"}}}`, wantArgs: `{"city":"Paris"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{"contents":[{"role":"model","parts":[` + tt.partJSON + `]}]}`)
			out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
			}
			if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.function.arguments").String(); got != tt.wantArgs {
				t.Fatalf("function.arguments = %q, want %q; out=%s", got, tt.wantArgs, string(out))
			}
		})
	}
}

func TestConvertGeminiRequestToOpenAI_SupportsSnakeCaseGeminiSDKFields(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "check weather"}]}],
		"generation_config": {
			"temperature": 0.4,
			"max_output_tokens": 256,
			"top_p": 0.85,
			"top_k": 32,
			"stop_sequences": ["END", "STOP"],
			"candidate_count": 2,
			"response_modalities": ["TEXT", "IMAGE"],
			"thinking_config": {
				"thinking_level": "HIGH"
			}
		},
		"tools": [{
			"function_declarations": [{
				"name": "lookup_weather",
				"description": "Look up weather",
				"parameters": null,
				"parameters_json_schema": {
					"type": "object",
					"properties": {
						"city": {"type": "string"}
					}
				}
			}]
		}],
		"tool_config": {
			"function_calling_config": {
				"mode": "ANY",
				"allowed_function_names": ["lookup_weather"]
			}
		}
	}`)

	out, err := ConvertGeminiRequestToOpenAI("gpt-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", err)
	}

	if got := ojson.GetBytesNoCopy(out, "temperature").Float(); got != 0.4 {
		t.Errorf("temperature = %v, want 0.4", got)
	}
	if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 256 {
		t.Errorf("max_tokens = %d, want 256", got)
	}
	if got := ojson.GetBytesNoCopy(out, "top_p").Float(); got != 0.85 {
		t.Errorf("top_p = %v, want 0.85", got)
	}
	if got := ojson.GetBytesNoCopy(out, "top_k").Int(); got != 32 {
		t.Errorf("top_k = %d, want 32", got)
	}
	if got := ojson.GetBytesNoCopy(out, "stop.0").String(); got != "END" {
		t.Errorf("stop.0 = %q, want END", got)
	}
	if got := ojson.GetBytesNoCopy(out, "stop.1").String(); got != "STOP" {
		t.Errorf("stop.1 = %q, want STOP", got)
	}
	if got := ojson.GetBytesNoCopy(out, "n").Int(); got != 2 {
		t.Errorf("n = %d, want 2", got)
	}
	if got := ojson.GetBytesNoCopy(out, "modalities.0").String(); got != "text" {
		t.Errorf("modalities.0 = %q, want text", got)
	}
	if got := ojson.GetBytesNoCopy(out, "modalities.1").String(); got != "image" {
		t.Errorf("modalities.1 = %q, want image", got)
	}
	if got := ojson.GetBytesNoCopy(out, "reasoning_effort").String(); got != "high" {
		t.Errorf("reasoning_effort = %q, want high", got)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.name").String(); got != "lookup_weather" {
		t.Errorf("tools.0.function.name = %q, want lookup_weather", got)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.properties.city.type").String(); got != "string" {
		t.Errorf("tools.0.function.parameters.properties.city.type = %q, want string", got)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Errorf("tool_choice.type = %q, want function", got)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.function.name").String(); got != "lookup_weather" {
		t.Errorf("tool_choice.function.name = %q, want lookup_weather", got)
	}

	t.Run("snake_case tool_config modes and mixed spellings", func(t *testing.T) {
		cases := []struct {
			name     string
			input    string
			wantPath string
			wantVal  string
		}{
			{
				name:     "snake NONE",
				input:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"function_calling_config":{"mode":"NONE"}}}`,
				wantPath: "tool_choice",
				wantVal:  "none",
			},
			{
				name:     "snake AUTO",
				input:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}`,
				wantPath: "tool_choice",
				wantVal:  "auto",
			},
			{
				name:     "snake ANY multiple allowed_function_names",
				input:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["a","b"]}}}`,
				wantPath: "tool_choice",
				wantVal:  "required",
			},
			{
				name:     "mixed camel toolConfig with snake function_calling_config",
				input:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"function_calling_config":{"mode":"ANY","allowed_function_names":["only_tool"]}}}`,
				wantPath: "tool_choice.function.name",
				wantVal:  "only_tool",
			},
			{
				name:     "snake ANY with non-string allowed_function_names falls back to required",
				input:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":[null,""]}}}`,
				wantPath: "tool_choice",
				wantVal:  "required",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotOut, errConv := ConvertGeminiRequestToOpenAI("gpt-5", []byte(tc.input), false)
				if errConv != nil {
					t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", errConv)
				}
				if got := ojson.GetBytesNoCopy(gotOut, tc.wantPath).String(); got != tc.wantVal {
					t.Fatalf("%s = %q, want %q; out=%s", tc.wantPath, got, tc.wantVal, string(gotOut))
				}
			})
		}
	})

	t.Run("multi-name allowed_function_names filters declared tools", func(t *testing.T) {
		multiInput := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [{
				"function_declarations": [
					{"name": "a", "description": "Tool A"},
					{"name": "b", "description": "Tool B"},
					{"name": "c", "description": "Tool C"}
				]
			}],
			"tool_config": {
				"function_calling_config": {
					"mode": "ANY",
					"allowed_function_names": ["a", "b"]
				}
			}
		}`)

		gotOut, errConv := ConvertGeminiRequestToOpenAI("gpt-5", multiInput, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", errConv)
		}
		if got := ojson.GetBytesNoCopy(gotOut, "tool_choice").String(); got != "required" {
			t.Fatalf("tool_choice = %q, want required; out=%s", got, string(gotOut))
		}
		gotTools := ojson.GetBytesNoCopy(gotOut, "tools").Array()
		if len(gotTools) != 2 {
			t.Fatalf("len(tools) = %d, want 2; out=%s", len(gotTools), string(gotOut))
		}
		if gotTools[0].Get("function.name").String() != "a" || gotTools[1].Get("function.name").String() != "b" {
			t.Fatalf("filtered tool names = [%q, %q], want [a, b]; out=%s",
				gotTools[0].Get("function.name").String(), gotTools[1].Get("function.name").String(), string(gotOut))
		}
	})

	t.Run("multi-name allowed_function_names with no matching declared tools omits tools and tool_choice", func(t *testing.T) {
		noMatchInput := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [{
				"function_declarations": [
					{"name": "c", "description": "Tool C"}
				]
			}],
			"tool_config": {
				"function_calling_config": {
					"mode": "ANY",
					"allowed_function_names": ["a", "b"]
				}
			}
		}`)

		gotOut, errConv := ConvertGeminiRequestToOpenAI("gpt-5", noMatchInput, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", errConv)
		}
		if ojson.GetBytesNoCopy(gotOut, "tools").Exists() {
			t.Fatalf("tools should be omitted when no declared tools match allowlist; out=%s", string(gotOut))
		}
		if ojson.GetBytesNoCopy(gotOut, "tool_choice").Exists() {
			t.Fatalf("tool_choice should be omitted when allowlist excludes all declared tools; out=%s", string(gotOut))
		}
	})

	t.Run("camelCase functionDeclarations takes precedence without duplicating snake_case alias", func(t *testing.T) {
		dualInput := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [{
				"functionDeclarations": [{"name": "lookup", "description": "camel"}],
				"function_declarations": [{"name": "lookup", "description": "snake"}]
			}]
		}`)

		gotOut, errConv := ConvertGeminiRequestToOpenAI("gpt-5", dualInput, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToOpenAI returned error: %v", errConv)
		}
		gotTools := ojson.GetBytesNoCopy(gotOut, "tools").Array()
		if len(gotTools) != 1 {
			t.Fatalf("len(tools) = %d, want 1; out=%s", len(gotTools), string(gotOut))
		}
		if got := gotTools[0].Get("function.description").String(); got != "camel" {
			t.Fatalf("tools.0.function.description = %q, want camel; out=%s", got, string(gotOut))
		}
	})
}
