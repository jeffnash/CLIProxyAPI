package gemini

import (
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// streamConvert feeds a sequence of raw OpenAI SSE data payloads through the
// streaming converter with a single shared param (mirroring how the runtime
// drives it) and returns the concatenation of every emitted Gemini frame.
func streamConvert(t *testing.T, chunks []string) [][]byte {
	t.Helper()
	var param any
	var all [][]byte
	for _, c := range chunks {
		out := ConvertOpenAIResponseToGemini(context.Background(), "m", nil, nil, []byte(c), &param)
		all = append(all, out...)
	}
	return all
}

// findFunctionCallParts returns every functionCall object across all frames, in
// emission order, as ojson.Result values.
func findFunctionCallParts(frames [][]byte) []ojson.Result {
	var calls []ojson.Result
	for _, f := range frames {
		ojson.GetBytes(f, "candidates.0.content.parts").ForEach(func(_, part ojson.Result) bool {
			if fc := part.Get("functionCall"); fc.Exists() {
				calls = append(calls, fc)
			}
			return true
		})
	}
	return calls
}

// TestStreamEmitsFunctionCallID verifies the streaming converter writes
// functionCall.id from the accumulated OpenAI tool_call id so the Gemini client
// can echo it back as functionResponse.id (contract C-GEMID / C02).
func TestStreamEmitsFunctionCallID(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"SF\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	frames := streamConvert(t, chunks)
	calls := findFunctionCallParts(frames)
	if len(calls) != 1 {
		t.Fatalf("expected exactly one functionCall part, got %d (frames=%v)", len(calls), frames)
	}
	if id := calls[0].Get("id").String(); id != "call_abc" {
		t.Fatalf("expected functionCall.id=call_abc, got %q", id)
	}
	if name := calls[0].Get("name").String(); name != "get_weather" {
		t.Fatalf("expected functionCall.name=get_weather, got %q", name)
	}
	if city := calls[0].Get("args.city").String(); city != "SF" {
		t.Fatalf("expected functionCall.args.city=SF, got %q", city)
	}
}

// TestStreamParallelCallsEmitIDsInToolIndexOrder verifies that two parallel
// tool calls emit BOTH ids and that part order follows ascending tool-index
// (deterministic, not Go map range). This is the parallel-desync fix in C02.
func TestStreamParallelCallsEmitIDsInToolIndexOrder(t *testing.T) {
	// Deliver the higher tool index first to prove ordering is by index, not by
	// arrival/map iteration order.
	chunks := []string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_second","type":"function","function":{"name":"beta","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_first","type":"function","function":{"name":"alpha","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	frames := streamConvert(t, chunks)
	calls := findFunctionCallParts(frames)
	if len(calls) != 2 {
		t.Fatalf("expected two functionCall parts, got %d (frames=%v)", len(calls), frames)
	}
	// Ascending tool-index order: tool index 0 (alpha/call_first) must come first.
	if name := calls[0].Get("name").String(); name != "alpha" {
		t.Fatalf("expected first emitted part to be tool index 0 (alpha), got %q", name)
	}
	if id := calls[0].Get("id").String(); id != "call_first" {
		t.Fatalf("expected first part id=call_first, got %q", id)
	}
	if name := calls[1].Get("name").String(); name != "beta" {
		t.Fatalf("expected second emitted part to be tool index 1 (beta), got %q", name)
	}
	if id := calls[1].Get("id").String(); id != "call_second" {
		t.Fatalf("expected second part id=call_second, got %q", id)
	}
}

// TestStreamFunctionCallIDDeterministicAcrossRuns runs the same parallel-call
// stream many times and asserts the emitted (name,id) sequence is identical every
// time. This guards against the nondeterministic Go map-range ordering that C02
// replaced with sorted tool-index iteration.
func TestStreamFunctionCallIDDeterministicAcrossRuns(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"id0","type":"function","function":{"name":"t0","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"id1","type":"function","function":{"name":"t1","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"id2","type":"function","function":{"name":"t2","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":3,"id":"id3","type":"function","function":{"name":"t3","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	want := []string{"t0|id0", "t1|id1", "t2|id2", "t3|id3"}
	for run := 0; run < 50; run++ {
		frames := streamConvert(t, chunks)
		calls := findFunctionCallParts(frames)
		if len(calls) != len(want) {
			t.Fatalf("run %d: expected %d parts, got %d", run, len(want), len(calls))
		}
		for i, fc := range calls {
			got := fc.Get("name").String() + "|" + fc.Get("id").String()
			if got != want[i] {
				t.Fatalf("run %d: part %d = %q, want %q (ordering not deterministic)", run, i, got, want[i])
			}
		}
	}
}

func TestStreamIgnoresNullFinishReason(t *testing.T) {
	frames := streamConvert(t, []string{
		`data: {"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
	})
	for _, frame := range frames {
		if reason := ojson.GetBytes(frame, "candidates.0.finishReason"); reason.Exists() {
			t.Fatalf("null finish_reason produced finishReason %q: %s", reason.String(), frame)
		}
	}
}

func TestStreamCombinedFinalChunkKeepsContentToolFinishAndUsage(t *testing.T) {
	frames := streamConvert(t, []string{
		`data: {"choices":[{"index":0,"delta":{"content":"done","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
	})
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want content frame plus final frame: %v", len(frames), frames)
	}
	if got := ojson.GetBytes(frames[0], "candidates.0.content.parts.0.text").String(); got != "done" {
		t.Fatalf("content frame text = %q, want done", got)
	}
	calls := findFunctionCallParts(frames)
	if len(calls) != 1 {
		t.Fatalf("function call count = %d, want 1 (frames=%v)", len(calls), frames)
	}
	if got := calls[0].Get("name").String(); got != "lookup" {
		t.Fatalf("function call name = %q, want lookup", got)
	}
	if got := ojson.GetBytes(frames[1], "candidates.0.finishReason").String(); got != "STOP" {
		t.Fatalf("finishReason = %q, want STOP", got)
	}
	if got := ojson.GetBytes(frames[1], "usageMetadata.totalTokenCount").Int(); got != 5 {
		t.Fatalf("totalTokenCount = %d, want 5", got)
	}
}

// TestStreamOmitsFunctionCallIDWhenAbsent verifies that when the OpenAI stream
// never carries an id, functionCall.id is NOT written (so the request side falls
// back to its deterministic mint instead of seeing an empty id). C-GEMID keeps
// the minted fallback for genuinely id-less calls.
func TestStreamOmitsFunctionCallIDWhenAbsent(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"search","arguments":"{}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	frames := streamConvert(t, chunks)
	calls := findFunctionCallParts(frames)
	if len(calls) != 1 {
		t.Fatalf("expected one functionCall part, got %d", len(calls))
	}
	if calls[0].Get("id").Exists() {
		t.Fatalf("functionCall.id must be omitted when no OpenAI id was provided, got %q", calls[0].Get("id").String())
	}
	if name := calls[0].Get("name").String(); name != "search" {
		t.Fatalf("expected functionCall.name=search, got %q", name)
	}
}

// TestNonStreamEmitsFunctionCallID verifies the non-streaming converter mirrors
// the streaming path: functionCall.id is set from the OpenAI tool_call id.
func TestNonStreamEmitsFunctionCallID(t *testing.T) {
	resp := `{
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{"id": "call_abc", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"SF\"}"}}
				]
			},
			"finish_reason": "tool_calls"
		}]
	}`
	var param any
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "m", nil, nil, []byte(resp), &param)
	calls := findFunctionCallParts([][]byte{out})
	if len(calls) != 1 {
		t.Fatalf("expected one functionCall part, got %d (out=%s)", len(calls), out)
	}
	if id := calls[0].Get("id").String(); id != "call_abc" {
		t.Fatalf("expected functionCall.id=call_abc, got %q", id)
	}
	if name := calls[0].Get("name").String(); name != "get_weather" {
		t.Fatalf("expected functionCall.name=get_weather, got %q", name)
	}
}

// TestNonStreamParallelCallsEmitDistinctIDs verifies two parallel tool calls in a
// non-streaming response each carry their own functionCall.id, in array order.
func TestNonStreamParallelCallsEmitDistinctIDs(t *testing.T) {
	resp := `{
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"tool_calls": [
					{"id": "call_a", "type": "function", "function": {"name": "alpha", "arguments": "{}"}},
					{"id": "call_b", "type": "function", "function": {"name": "beta", "arguments": "{}"}}
				]
			},
			"finish_reason": "tool_calls"
		}]
	}`
	var param any
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "m", nil, nil, []byte(resp), &param)
	calls := findFunctionCallParts([][]byte{out})
	if len(calls) != 2 {
		t.Fatalf("expected two functionCall parts, got %d (out=%s)", len(calls), out)
	}
	if calls[0].Get("id").String() != "call_a" || calls[0].Get("name").String() != "alpha" {
		t.Fatalf("expected first part alpha/call_a, got name=%q id=%q", calls[0].Get("name").String(), calls[0].Get("id").String())
	}
	if calls[1].Get("id").String() != "call_b" || calls[1].Get("name").String() != "beta" {
		t.Fatalf("expected second part beta/call_b, got name=%q id=%q", calls[1].Get("name").String(), calls[1].Get("id").String())
	}
}

// TestNonStreamOmitsFunctionCallIDWhenAbsent verifies the non-streaming converter
// does not write an empty functionCall.id when the OpenAI tool_call carries no id.
func TestNonStreamOmitsFunctionCallIDWhenAbsent(t *testing.T) {
	resp := `{
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"tool_calls": [
					{"type": "function", "function": {"name": "search", "arguments": "{}"}}
				]
			},
			"finish_reason": "tool_calls"
		}]
	}`
	var param any
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "m", nil, nil, []byte(resp), &param)
	calls := findFunctionCallParts([][]byte{out})
	if len(calls) != 1 {
		t.Fatalf("expected one functionCall part, got %d", len(calls))
	}
	if calls[0].Get("id").Exists() {
		t.Fatalf("functionCall.id must be omitted when no OpenAI id present, got %q", calls[0].Get("id").String())
	}
}

// --- ADD-69: deterministic parallel functionCall part order (stream + non-stream) ---
//
// ADD-69's client-visible symptom is that candidates[0].content.parts can present
// parallel function calls in a nondeterministic order, because the streaming flush
// used to range over a Go map (ToolCallsAccumulator). Clients that lack
// functionCall.id pair functionResponse parts BY POSITION, so a flaky part order
// silently mis-pairs tool results. The committed C02/C-GEMID fix sorts by tool
// index before flushing; these tests pin that invariant directly on PART ORDER
// (not just ids) and prove the order is governed by tool index, not by arrival /
// map iteration. The non-stream path iterates the OpenAI tool_calls JSON array in
// order, so it is deterministic by construction — the non-stream test guards that
// no future refactor reorders it.

// partNamesInFrame returns the functionCall names in the order they appear within
// a single Gemini frame's candidates[0].content.parts (the exact slot ordering a
// position-pairing client observes).
func partNamesInFrame(t *testing.T, frame []byte) []string {
	t.Helper()
	var names []string
	ojson.GetBytes(frame, "candidates.0.content.parts").ForEach(func(_, part ojson.Result) bool {
		if fc := part.Get("functionCall"); fc.Exists() {
			names = append(names, fc.Get("name").String())
		}
		return true
	})
	return names
}

// TestStreamParallelPartOrderDeterministicReverseArrival is the core ADD-69
// regression: many parallel tool calls are DELIVERED in reverse tool-index order
// (and ids/names are otherwise indistinguishable from their slot), yet the flushed
// frame must present them in ascending tool-index order every single run. With 8
// keys arriving reversed, a buggy Go map-range would almost never reproduce the
// sorted order, so this catches a regression even without the across-runs loop.
func TestStreamParallelPartOrderDeterministicReverseArrival(t *testing.T) {
	const nCalls = 8
	// Build deltas that deliver the HIGHEST tool index first.
	var chunks []string
	for idx := nCalls - 1; idx >= 0; idx-- {
		chunks = append(chunks, fmt.Sprintf(
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":"id%d","type":"function","function":{"name":"t%d","arguments":"{}"}}]}}]}`,
			idx, idx, idx))
	}
	chunks = append(chunks, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)

	want := make([]string, nCalls)
	for i := range want {
		want[i] = fmt.Sprintf("t%d", i)
	}

	for run := 0; run < 50; run++ {
		frames := streamConvert(t, chunks)
		// The flush emits a single terminal frame carrying all parts; assert the
		// PART ORDER within that frame, which is what a position-pairing client sees.
		var combined []string
		for _, f := range frames {
			combined = append(combined, partNamesInFrame(t, f)...)
		}
		if len(combined) != nCalls {
			t.Fatalf("run %d: expected %d functionCall parts, got %d (frames=%v)", run, nCalls, len(combined), frames)
		}
		for i := range want {
			if combined[i] != want[i] {
				t.Fatalf("run %d: part %d = %q, want %q (parallel part order must be ascending tool index, not arrival/map order)", run, i, combined[i], want[i])
			}
		}
	}
}

// TestNonStreamParallelPartOrderFollowsArray verifies the non-stream path emits
// functionCall parts in the SAME order as the OpenAI tool_calls array, regardless
// of the ids' lexical order. Here the array is [zeta, alpha] with descending ids
// (call_9 before call_1): the output must stay [zeta, alpha] — proving array order,
// not id sorting, governs. This is the non-stream half of "verify both" for ADD-69.
func TestNonStreamParallelPartOrderFollowsArray(t *testing.T) {
	resp := `{
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"tool_calls": [
					{"id": "call_9", "type": "function", "function": {"name": "zeta", "arguments": "{}"}},
					{"id": "call_1", "type": "function", "function": {"name": "alpha", "arguments": "{}"}}
				]
			},
			"finish_reason": "tool_calls"
		}]
	}`
	var param any
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "m", nil, nil, []byte(resp), &param)
	names := partNamesInFrame(t, out)
	want := []string{"zeta", "alpha"}
	if len(names) != len(want) {
		t.Fatalf("expected %d functionCall parts, got %d (out=%s)", len(want), len(names), out)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("part %d = %q, want %q (non-stream part order must follow the tool_calls array)", i, names[i], want[i])
		}
	}
}

// --- M24 / C-KEEPALIVE no-op confirmation ---
//
// Per contract C-KEEPALIVE, the executor emits the keepalive as a raw SSE comment
// (": keepalive\n\n") DIRECTLY, bypassing this translator. The translator's only
// obligation is that a stray empty-delta chunk (if one still reaches it) renders to
// ZERO wire bytes / no malformed Gemini event. These tests pin that invariant so a
// future change cannot start emitting a malformed `data:` frame for an empty delta.

// TestStreamEmptyDeltaRendersZeroBytes verifies a content-less, tool-call-less,
// finish-reason-less delta produces no Gemini frame at all.
func TestStreamEmptyDeltaRendersZeroBytes(t *testing.T) {
	var param any
	out := ConvertOpenAIResponseToGemini(context.Background(), "m", nil, nil,
		[]byte(`data: {"choices":[{"index":0,"delta":{}}]}`), &param)
	if len(out) != 0 {
		t.Fatalf("empty delta must render to zero frames (no keepalive bytes from translator), got %d: %v", len(out), out)
	}
}

// TestStreamEmptyContentDeltaRendersZeroBytes verifies an explicitly-empty content
// string is also dropped (content == "" guard), not emitted as an empty text part.
func TestStreamEmptyContentDeltaRendersZeroBytes(t *testing.T) {
	var param any
	out := ConvertOpenAIResponseToGemini(context.Background(), "m", nil, nil,
		[]byte(`data: {"choices":[{"index":0,"delta":{"content":""}}]}`), &param)
	if len(out) != 0 {
		t.Fatalf("empty-content delta must render to zero frames, got %d: %v", len(out), out)
	}
}

// TestStreamDoneMarkerRendersZeroBytes confirms the [DONE] sentinel produces no
// frame (the executor handles end-of-stream itself).
func TestStreamDoneMarkerRendersZeroBytes(t *testing.T) {
	var param any
	out := ConvertOpenAIResponseToGemini(context.Background(), "m", nil, nil, []byte("data: [DONE]"), &param)
	if len(out) != 0 {
		t.Fatalf("[DONE] must render to zero frames, got %d: %v", len(out), out)
	}
}
func TestConvertOpenAIResponseToGeminiNonStreamPreservesToolCallID(t *testing.T) {
	raw := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_chat_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]}}]}`)
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.id").String(); got != "call_chat_1" {
		t.Fatalf("functionCall.id = %q, want call_chat_1", got)
	}
	if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.args.q").String(); got != "x" {
		t.Fatalf("functionCall.args.q = %q, want x", got)
	}
}

func TestConvertOpenAIResponseToGeminiStreamPreservesToolCallID(t *testing.T) {
	var param any
	ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_stream_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]}}]}`), &param)
	out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`), &param)
	if len(out) == 0 {
		t.Fatalf("stream output is empty")
	}
	if got := ojson.GetBytesNoCopy(out[len(out)-1], "candidates.0.content.parts.0.functionCall.id").String(); got != "call_stream_1" {
		t.Fatalf("functionCall.id = %q, want call_stream_1", got)
	}
	if got := ojson.GetBytesNoCopy(out[len(out)-1], "candidates.0.content.parts.0.functionCall.args.q").String(); got != "x" {
		t.Fatalf("functionCall.args.q = %q, want x", got)
	}
}

func TestConvertOpenAIResponseToGeminiNonStream_MultiChoiceCandidatesIsolated(t *testing.T) {
	// Issue #8041 minimal reproduction: choice 0 has reasoning + visible text, choice 1 has visible text only.
	raw := []byte(`{
		"id": "chatcmpl-1",
		"object": "chat.completion",
		"model": "deepseek-r1",
		"choices": [
			{
				"index": 0,
				"message": {
					"role": "assistant",
					"reasoning_content": "secret thought 0",
					"content": "visible answer 0"
				},
				"finish_reason": "stop"
			},
			{
				"index": 1,
				"message": {
					"role": "assistant",
					"content": "visible answer 1"
				},
				"finish_reason": "stop"
			}
		],
		"usage": {
			"prompt_tokens": 10,
			"completion_tokens": 20,
			"total_tokens": 30
		}
	}`)
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "deepseek-r1", nil, nil, raw, nil)
	candidates := ojson.GetBytesNoCopy(out, "candidates").Array()
	if len(candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d; output=%s", len(candidates), out)
	}

	// Candidate 0 preserves its thought part and visible text part.
	if got := candidates[0].Get("index").Int(); got != 0 {
		t.Fatalf("candidates[0].index = %d, want 0", got)
	}
	if got := candidates[0].Get("content.role").String(); got != "model" {
		t.Fatalf("candidates[0].content.role = %q, want model", got)
	}
	if got := candidates[0].Get("finishReason").String(); got != "STOP" {
		t.Fatalf("candidates[0].finishReason = %q, want STOP", got)
	}
	c0Parts := candidates[0].Get("content.parts").Array()
	if len(c0Parts) != 2 {
		t.Fatalf("candidates[0] expected 2 parts, got %d; output=%s", len(c0Parts), out)
	}
	if !c0Parts[0].Get("thought").Bool() || c0Parts[0].Get("text").String() != "secret thought 0" {
		t.Fatalf("unexpected candidates[0].parts[0]: %s", c0Parts[0].Raw)
	}
	if c0Parts[1].Get("thought").Exists() || c0Parts[1].Get("text").String() != "visible answer 0" {
		t.Fatalf("unexpected candidates[0].parts[1]: %s", c0Parts[1].Raw)
	}

	// Candidate 1 is isolated with visible text only and no leaked thought flag.
	if got := candidates[1].Get("index").Int(); got != 1 {
		t.Fatalf("candidates[1].index = %d, want 1", got)
	}
	if got := candidates[1].Get("content.role").String(); got != "model" {
		t.Fatalf("candidates[1].content.role = %q, want model", got)
	}
	if got := candidates[1].Get("finishReason").String(); got != "STOP" {
		t.Fatalf("candidates[1].finishReason = %q, want STOP", got)
	}
	c1Parts := candidates[1].Get("content.parts").Array()
	if len(c1Parts) != 1 {
		t.Fatalf("candidates[1] expected 1 part, got %d; output=%s", len(c1Parts), out)
	}
	if c1Parts[0].Get("thought").Exists() || c1Parts[0].Get("text").String() != "visible answer 1" {
		t.Fatalf("unexpected candidates[1].parts[0]: %s", c1Parts[0].Raw)
	}

	// Usage metadata and model are preserved at root.
	if got := ojson.GetBytesNoCopy(out, "model").String(); got != "deepseek-r1" {
		t.Fatalf("model = %q, want deepseek-r1", got)
	}
	if got := ojson.GetBytesNoCopy(out, "usageMetadata.totalTokenCount").Int(); got != 30 {
		t.Fatalf("usageMetadata.totalTokenCount = %d, want 30", got)
	}

	// Tool call in choice 0 and text in choice 1 must stay in separate candidates without merging into one Part.
	rawToolAndText := []byte(`{"choices":[
		{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"a\"}"}}]},"finish_reason":"tool_calls"},
		{"index":1,"message":{"role":"assistant","content":"choice 1 text"},"finish_reason":"length"}
	]}`)
	outToolAndText := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gpt-test", nil, nil, rawToolAndText, nil)
	ttCands := ojson.GetBytesNoCopy(outToolAndText, "candidates").Array()
	if len(ttCands) != 2 {
		t.Fatalf("expected 2 candidates for tool+text response, got %d; output=%s", len(ttCands), outToolAndText)
	}
	ttParts0 := ttCands[0].Get("content.parts").Array()
	if len(ttParts0) != 1 || ttParts0[0].Get("functionCall.id").String() != "call_1" || ttParts0[0].Get("text").Exists() {
		t.Fatalf("unexpected candidates[0] parts: %s", ttCands[0].Raw)
	}
	if got := ttCands[0].Get("finishReason").String(); got != "STOP" {
		t.Fatalf("candidates[0].finishReason = %q, want STOP", got)
	}
	ttParts1 := ttCands[1].Get("content.parts").Array()
	if len(ttParts1) != 1 || ttParts1[0].Get("text").String() != "choice 1 text" || ttParts1[0].Get("functionCall").Exists() {
		t.Fatalf("unexpected candidates[1] parts: %s", ttCands[1].Raw)
	}
	if got := ttCands[1].Get("finishReason").String(); got != "MAX_TOKENS" {
		t.Fatalf("candidates[1].finishReason = %q, want MAX_TOKENS", got)
	}

	// Null finish_reason on choice 1 must not inherit choice 0's finishReason, and reasoning/array content stays isolated per choice.
	rawMixed := []byte(`{"choices":[
		{"index":0,"message":{"role":"assistant","reasoning":"plan 0","content":[{"type":"text","text":"ans 0"}]},"finish_reason":"stop"},
		{"index":1,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"plan 1"},{"type":"text","text":"ans 1"}]},"finish_reason":null}
	]}`)
	outMixed := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawMixed, nil)
	mixedCands := ojson.GetBytesNoCopy(outMixed, "candidates").Array()
	if len(mixedCands) != 2 {
		t.Fatalf("expected 2 candidates for mixed response, got %d; output=%s", len(mixedCands), outMixed)
	}
	if got := mixedCands[0].Get("finishReason").String(); got != "STOP" {
		t.Fatalf("mixedCands[0].finishReason = %q, want STOP", got)
	}
	if mixedCands[1].Get("finishReason").Exists() {
		t.Fatalf("mixedCands[1] unexpectedly inherited finishReason: %s", mixedCands[1].Raw)
	}
	m0Parts := mixedCands[0].Get("content.parts").Array()
	if len(m0Parts) != 2 || !m0Parts[0].Get("thought").Bool() || m0Parts[0].Get("text").String() != "plan 0" || m0Parts[1].Get("thought").Exists() || m0Parts[1].Get("text").String() != "ans 0" {
		t.Fatalf("unexpected mixedCands[0].parts: %s", mixedCands[0].Raw)
	}
	m1Parts := mixedCands[1].Get("content.parts").Array()
	if len(m1Parts) != 2 || !m1Parts[0].Get("thought").Bool() || m1Parts[0].Get("text").String() != "plan 1" || m1Parts[1].Get("thought").Exists() || m1Parts[1].Get("text").String() != "ans 1" {
		t.Fatalf("unexpected mixedCands[1].parts: %s", mixedCands[1].Raw)
	}

	// Non-assistant role from an OpenAI-compatible upstream must still preserve Gemini candidate role "model".
	rawRole := []byte(`{"choices":[{"index":0,"message":{"role":"tool","content":"ok"},"finish_reason":"stop"}]}`)
	outRole := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gpt-test", nil, nil, rawRole, nil)
	if got := ojson.GetBytesNoCopy(outRole, "candidates.0.content.role").String(); got != "model" {
		t.Fatalf("candidates.0.content.role = %q, want model", got)
	}
}

func TestConvertOpenAIResponseToGeminiStream_NullFinishReasonIgnored(t *testing.T) {
	var param any

	// Chunk 1: Contentless delta with explicit finish_reason: null (e.g. role declaration or pre-reasoning delta)
	chunk1 := []byte(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`)
	out1 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk1, &param)
	for i, chunk := range out1 {
		if fr := ojson.GetBytesNoCopy(chunk, "candidates.0.finishReason"); fr.Exists() && fr.String() != "" {
			t.Fatalf("chunk1[%d] unexpectedly set finishReason = %q on non-final chunk; payload=%s", i, fr.String(), chunk)
		}
	}

	// Chunk 2: Reasoning delta with finish_reason: null
	chunk2 := []byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking..."},"finish_reason":null}]}`)
	out2 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk2, &param)
	if len(out2) == 0 {
		t.Fatalf("expected output for reasoning chunk, got 0 chunks")
	}
	if gotThought := ojson.GetBytesNoCopy(out2[0], "candidates.0.content.parts.0.thought").Bool(); !gotThought {
		t.Fatalf("expected thought: true on reasoning chunk, got false")
	}
	if gotText := ojson.GetBytesNoCopy(out2[0], "candidates.0.content.parts.0.text").String(); gotText != "thinking..." {
		t.Fatalf("expected reasoning text %q, got %q", "thinking...", gotText)
	}
	for i, chunk := range out2 {
		if fr := ojson.GetBytesNoCopy(chunk, "candidates.0.finishReason"); fr.Exists() && fr.String() != "" {
			t.Fatalf("chunk2[%d] unexpectedly set finishReason = %q on reasoning chunk; payload=%s", i, fr.String(), chunk)
		}
	}

	// Chunk 3: Contentless delta with finish_reason: "" (empty string should not be treated as stop)
	chunk3 := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":""}]}`)
	out3 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk3, &param)
	for i, chunk := range out3 {
		if fr := ojson.GetBytesNoCopy(chunk, "candidates.0.finishReason"); fr.Exists() && fr.String() != "" {
			t.Fatalf("chunk3[%d] unexpectedly set finishReason = %q on contentless chunk with empty finish_reason; payload=%s", i, fr.String(), chunk)
		}
	}

	// Chunk 4: Content delta with finish_reason: null
	chunk4 := []byte(`{"choices":[{"index":0,"delta":{"content":"hello world"},"finish_reason":null}]}`)
	out4 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk4, &param)
	if len(out4) == 0 {
		t.Fatalf("expected output for content chunk, got 0 chunks")
	}
	if gotText := ojson.GetBytesNoCopy(out4[0], "candidates.0.content.parts.0.text").String(); gotText != "hello world" {
		t.Fatalf("expected content text %q, got %q", "hello world", gotText)
	}
	for i, chunk := range out4 {
		if fr := ojson.GetBytesNoCopy(chunk, "candidates.0.finishReason"); fr.Exists() && fr.String() != "" {
			t.Fatalf("chunk4[%d] unexpectedly set finishReason = %q on non-final content chunk; payload=%s", i, fr.String(), chunk)
		}
	}

	// Chunk 5: Final chunk with finish_reason: "stop"
	chunk5 := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	out5 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk5, &param)
	if len(out5) == 0 {
		t.Fatalf("expected output for final chunk, got 0 chunks")
	}
	if got := ojson.GetBytesNoCopy(out5[len(out5)-1], "candidates.0.finishReason").String(); got != "STOP" {
		t.Fatalf("expected finishReason STOP on final chunk, got %q", got)
	}
}

func TestConvertOpenAIResponseToGeminiNonStream_NullFinishReasonIgnored(t *testing.T) {
	testCases := []struct {
		name    string
		payload []byte
	}{
		{
			name:    "null finish_reason",
			payload: []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":null}]}`),
		},
		{
			name:    "empty finish_reason",
			payload: []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":""}]}`),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gpt-test", nil, nil, tc.payload, nil)
			if fr := ojson.GetBytesNoCopy(out, "candidates.0.finishReason"); fr.Exists() && fr.String() != "" {
				t.Fatalf("unexpected finishReason = %q on non-stream response; output=%s", fr.String(), out)
			}
		})
	}
}

func TestConvertOpenAIResponseToGeminiNonStream_PreservesToolCallThoughtSignature(t *testing.T) {
	up := []byte(`{"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"},"extra_content":{"google":{"thought_signature":"SIG"}}},
		{"id":"c2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"London\"}"}}
	]}}]}`)
	res := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "", nil, nil, up, nil)
	if got := ojson.GetBytesNoCopy(res, "candidates.0.content.parts.0.thoughtSignature").String(); got != "SIG" {
		t.Fatalf("candidates.0.content.parts.0.thoughtSignature = %q, want SIG; res=%s", got, string(res))
	}
	if ojson.GetBytesNoCopy(res, "candidates.0.content.parts.1.thoughtSignature").Exists() {
		t.Fatalf("expected unsigned second tool call not to have thoughtSignature; res=%s", string(res))
	}
}

func TestConvertOpenAIResponseToGeminiStream_PreservesToolCallThoughtSignature(t *testing.T) {
	var param any
	ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[
		{"index":1,"id":"c2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}},
		{"index":0,"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"},"extra_content":{"google":{"thought_signature":"SIG"}}}
	]}}]}`), &param)
	ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[
		{"index":1,"function":{"arguments":"\"London\"}"}},
		{"index":0,"function":{"arguments":"\"Paris\"}"}}
	]}}]}`), &param)
	out := ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`), &param)
	if len(out) == 0 {
		t.Fatalf("stream output is empty")
	}
	last := out[len(out)-1]
	if got := ojson.GetBytesNoCopy(last, "candidates.0.content.parts.0.functionCall.id").String(); got != "c1" {
		t.Fatalf("candidates.0.content.parts.0.functionCall.id = %q, want c1; payload=%s", got, string(last))
	}
	if got := ojson.GetBytesNoCopy(last, "candidates.0.content.parts.0.thoughtSignature").String(); got != "SIG" {
		t.Fatalf("candidates.0.content.parts.0.thoughtSignature = %q, want SIG; payload=%s", got, string(last))
	}
	if got := ojson.GetBytesNoCopy(last, "candidates.0.content.parts.1.functionCall.id").String(); got != "c2" {
		t.Fatalf("candidates.0.content.parts.1.functionCall.id = %q, want c2; payload=%s", got, string(last))
	}
	if ojson.GetBytesNoCopy(last, "candidates.0.content.parts.1.thoughtSignature").Exists() {
		t.Fatalf("expected unsigned second tool call not to have thoughtSignature; payload=%s", string(last))
	}

	// Single-chunk tool call with finish_reason in the same SSE delta
	var singleChunkParam any
	singleOut := ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_single","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Rome\"}"},"extra_content":{"google":{"thought_signature":"SIG_SINGLE"}}}]},"finish_reason":"tool_calls"}]}`), &singleChunkParam)
	if len(singleOut) == 0 {
		t.Fatalf("expected output for single-chunk tool_calls + finish_reason")
	}
	if got := ojson.GetBytesNoCopy(singleOut[len(singleOut)-1], "candidates.0.content.parts.0.thoughtSignature").String(); got != "SIG_SINGLE" {
		t.Fatalf("single-chunk thoughtSignature = %q, want SIG_SINGLE; payload=%s", got, string(singleOut[len(singleOut)-1]))
	}

	// Reasoning/content in the same delta as tool_calls, plus signature arriving in a later delta without function
	var mixedParam any
	mixedChunk1 := ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"checking weather","tool_calls":[{"index":0,"id":"c_mixed","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Berlin\"}"}}]}}]}`), &mixedParam)
	if len(mixedChunk1) != 1 || !ojson.GetBytesNoCopy(mixedChunk1[0], "candidates.0.content.parts.0.thought").Bool() {
		t.Fatalf("expected reasoning chunk output on mixed delta, got %v", mixedChunk1)
	}
	ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"extra_content":{"google":{"thought_signature":"SIG_LATE"}}}]}}]}`), &mixedParam)
	mixedOut := ConvertOpenAIResponseToGemini(context.Background(), "google/gemini-3-pro", nil, nil, []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`), &mixedParam)
	if len(mixedOut) == 0 {
		t.Fatalf("expected output when flushing mixed tool call")
	}
	if got := ojson.GetBytesNoCopy(mixedOut[len(mixedOut)-1], "candidates.0.content.parts.0.thoughtSignature").String(); got != "SIG_LATE" {
		t.Fatalf("mixed/late-signature thoughtSignature = %q, want SIG_LATE; payload=%s", got, string(mixedOut[len(mixedOut)-1]))
	}
}

func TestConvertOpenAIResponseToGeminiStream_ContentWithFinishReason(t *testing.T) {
	var param any
	ConvertOpenAIResponseToGemini(context.Background(), "glm-test", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`), &param)
	out := ConvertOpenAIResponseToGemini(context.Background(), "glm-test", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`), &param)
	var text, reason string
	for _, c := range out {
		if s := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String(); s != "" {
			text = s
		}
		if s := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); s != "" {
			reason = s
		}
	}
	if text != "ok" || reason != "STOP" {
		t.Fatalf("want text ok and finishReason STOP, got text=%q reason=%q chunks=%q", text, reason, out)
	}

	var reasoningParam any
	reasoningOut := ConvertOpenAIResponseToGemini(context.Background(), "glm-test", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking"},"finish_reason":"length"}]}`), &reasoningParam)
	var thoughtText, reasoningFinish string
	for _, c := range reasoningOut {
		if ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.thought").Bool() {
			thoughtText = ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String()
		}
		if s := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); s != "" {
			reasoningFinish = s
		}
	}
	if thoughtText != "thinking" || reasoningFinish != "MAX_TOKENS" {
		t.Fatalf("want thoughtText thinking and finishReason MAX_TOKENS, got thought=%q reason=%q chunks=%q", thoughtText, reasoningFinish, reasoningOut)
	}
}

func TestConvertOpenAIResponseToGeminiNonStream_ReasoningAndReasoningDetails(t *testing.T) {
	// Reasoning field only with null content (issue #8034 minimal repro 1)
	rawReasoning := []byte(`{"id":"chatcmpl-1","model":"gemini-4-neon","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"Thinking trace"},"finish_reason":"stop"}]}`)
	outReasoning := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawReasoning, nil)
	parts := ojson.GetBytesNoCopy(outReasoning, "candidates.0.content.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("expected 1 part for reasoning-only response, got %d; output=%s", len(parts), outReasoning)
	}
	if !parts[0].Get("thought").Bool() || parts[0].Get("text").String() != "Thinking trace" {
		t.Fatalf("unexpected thought part: %s", parts[0].Raw)
	}
	if got := ojson.GetBytesNoCopy(outReasoning, "candidates.0.finishReason").String(); got != "STOP" {
		t.Fatalf("finishReason = %q, want STOP", got)
	}

	// reasoning_details array only (ignores encrypted entries without text)
	rawDetails := []byte(`{"id":"chatcmpl-2","model":"gemini-4-neon","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_details":[{"type":"reasoning.text","text":"Step 1: analyze"},{"type":"reasoning.encrypted","data":"opaque"}]},"finish_reason":"stop"}]}`)
	outDetails := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawDetails, nil)
	detailsParts := ojson.GetBytesNoCopy(outDetails, "candidates.0.content.parts").Array()
	if len(detailsParts) != 1 || !detailsParts[0].Get("thought").Bool() || detailsParts[0].Get("text").String() != "Step 1: analyze" {
		t.Fatalf("unexpected reasoning_details parts: %s", outDetails)
	}

	// Priority and deduplication when multiple reasoning fields are present
	rawDup := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"Done","reasoning":"Deduped thought","reasoning_details":[{"type":"reasoning.text","text":"Deduped thought"}]},"finish_reason":"stop"}]}`)
	outDup := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawDup, nil)
	dupParts := ojson.GetBytesNoCopy(outDup, "candidates.0.content.parts").Array()
	if len(dupParts) != 2 {
		t.Fatalf("expected 2 parts (1 thought + 1 text), got %d; output=%s", len(dupParts), outDup)
	}
	if !dupParts[0].Get("thought").Bool() || dupParts[0].Get("text").String() != "Deduped thought" {
		t.Fatalf("unexpected first part: %s", dupParts[0].Raw)
	}
	if dupParts[1].Get("thought").Bool() || dupParts[1].Get("text").String() != "Done" {
		t.Fatalf("unexpected second part: %s", dupParts[1].Raw)
	}

	// Empty/null reasoning_content falls back to reasoning
	rawFallback := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"","reasoning":"Fallback thought","content":"Answer"},"finish_reason":"stop"}]}`)
	outFallback := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawFallback, nil)
	fallbackParts := ojson.GetBytesNoCopy(outFallback, "candidates.0.content.parts").Array()
	if len(fallbackParts) != 2 || !fallbackParts[0].Get("thought").Bool() || fallbackParts[0].Get("text").String() != "Fallback thought" {
		t.Fatalf("expected fallback thought part, got output=%s", outFallback)
	}

	// reasoning_details with reasoning.summary only (ignores encrypted entries)
	rawSummary := []byte(`{"id":"chatcmpl-summary","model":"gemini-4-neon","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_details":[{"type":"reasoning.summary","summary":"Summary trace"},{"type":"reasoning.encrypted","data":"opaque"}]},"finish_reason":"stop"}]}`)
	outSummary := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawSummary, nil)
	summaryParts := ojson.GetBytesNoCopy(outSummary, "candidates.0.content.parts").Array()
	if len(summaryParts) != 1 || !summaryParts[0].Get("thought").Bool() || summaryParts[0].Get("text").String() != "Summary trace" {
		t.Fatalf("unexpected reasoning.summary parts: %s", outSummary)
	}
}

func TestConvertOpenAIResponseToGeminiStream_ReasoningAndReasoningDetails(t *testing.T) {
	var param any
	// Delta with both reasoning and reasoning_details must not duplicate thought chunks
	out1 := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning":"Step 1","reasoning_details":[{"type":"reasoning.text","text":"Step 1"}]},"finish_reason":null}]}`), &param)
	if len(out1) != 1 {
		t.Fatalf("expected 1 thought chunk, got %d; chunks=%q", len(out1), out1)
	}
	if !ojson.GetBytesNoCopy(out1[0], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(out1[0], "candidates.0.content.parts.0.text").String() != "Step 1" {
		t.Fatalf("unexpected chunk1: %s", out1[0])
	}

	// Delta with reasoning_details only
	out2 := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"Step 2"},{"type":"reasoning.encrypted","data":"opaque"}]},"finish_reason":null}]}`), &param)
	if len(out2) != 1 || !ojson.GetBytesNoCopy(out2[0], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(out2[0], "candidates.0.content.parts.0.text").String() != "Step 2" {
		t.Fatalf("unexpected chunk2: %q", out2)
	}

	// Delta with empty reasoning_content falls back to reasoning alongside finish_reason
	out3 := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"","reasoning":"Step 3"},"finish_reason":"stop"}]}`), &param)
	var gotThought, gotFinish string
	for _, c := range out3 {
		if ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.thought").Bool() {
			gotThought = ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String()
		}
		if fr := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); fr != "" {
			gotFinish = fr
		}
	}
	if gotThought != "Step 3" || gotFinish != "STOP" {
		t.Fatalf("want thought 'Step 3' and finishReason STOP, got thought=%q finish=%q chunks=%q", gotThought, gotFinish, out3)
	}

	// Delta with reasoning.summary only (ignores encrypted entries)
	var summaryParam any
	outSummary := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.summary","summary":"Stream summary"},{"type":"reasoning.encrypted","data":"opaque"}]},"finish_reason":null}]}`), &summaryParam)
	if len(outSummary) != 1 || !ojson.GetBytesNoCopy(outSummary[0], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(outSummary[0], "candidates.0.content.parts.0.text").String() != "Stream summary" {
		t.Fatalf("unexpected reasoning.summary stream output: %q", outSummary)
	}
}

func TestConvertOpenAIResponseToGeminiNonStream_ArrayContent(t *testing.T) {
	// Issue #8034 minimal repro 2
	raw := []byte(`{"id":"chatcmpl-2","model":"gemini-4-neon","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"Hello"}]},"finish_reason":"stop"}]}`)
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
	parts := ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d; output=%s", len(parts), out)
	}
	if !parts[0].Get("thought").Bool() || parts[0].Get("text").String() != "plan" {
		t.Fatalf("unexpected part[0]: %s", parts[0].Raw)
	}
	if parts[1].Get("thought").Bool() || parts[1].Get("text").String() != "Hello" {
		t.Fatalf("unexpected part[1]: %s", parts[1].Raw)
	}

	// Extended reasoning/text/refusal types and string item
	rawExt := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"reasoning","reasoning":"r1"},{"type":"thought","text":"r2"},{"type":"reasoning.text","text":"r3"},{"type":"reasoning_text","text":"r4"},{"type":"output_text","text":"out"},{"type":"refusal","refusal":"cannot do"},{"type":"refusal","text":"fallback refusal"},"raw string",{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]},"finish_reason":"stop"}]}`)
	outExt := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawExt, nil)
	extParts := ojson.GetBytesNoCopy(outExt, "candidates.0.content.parts").Array()
	want := []struct {
		thought bool
		text    string
	}{
		{true, "r1"},
		{true, "r2"},
		{true, "r3"},
		{true, "r4"},
		{false, "out"},
		{false, "cannot do"},
		{false, "fallback refusal"},
		{false, "raw string"},
	}
	if len(extParts) != len(want) {
		t.Fatalf("expected %d parts, got %d; output=%s", len(want), len(extParts), outExt)
	}
	for i, w := range want {
		if extParts[i].Get("thought").Bool() != w.thought || extParts[i].Get("text").String() != w.text {
			t.Fatalf("part[%d] = (thought=%v, text=%q), want (thought=%v, text=%q)", i, extParts[i].Get("thought").Bool(), extParts[i].Get("text").String(), w.thought, w.text)
		}
	}

	// Empty content array must not emit literal "[]"
	rawEmpty := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":[]},"finish_reason":"stop"}]}`)
	outEmpty := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gemini-4-neon", nil, nil, rawEmpty, nil)
	if got := len(ojson.GetBytesNoCopy(outEmpty, "candidates.0.content.parts").Array()); got != 0 {
		t.Fatalf("expected 0 parts for empty content array, got %d; output=%s", got, outEmpty)
	}
}

func TestConvertOpenAIResponseToGeminiStream_ArrayContent(t *testing.T) {
	var param any
	chunk := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"Hello"},{"type":"output_text","text":" world"},{"type":"refusal","refusal":"nope"}]},"finish_reason":"stop"}]}`)
	out := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, chunk, &param)

	type seg struct {
		thought bool
		text    string
	}
	var gotSegs []seg
	var gotFinish string
	for _, c := range out {
		if fr := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); fr != "" {
			gotFinish = fr
		}
		part := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0")
		if part.Exists() {
			gotSegs = append(gotSegs, seg{
				thought: part.Get("thought").Bool(),
				text:    part.Get("text").String(),
			})
		}
	}
	wantSegs := []seg{
		{true, "plan"},
		{false, "Hello"},
		{false, " world"},
		{false, "nope"},
	}
	if len(gotSegs) != len(wantSegs) {
		t.Fatalf("got %d segments %+v, want %+v; chunks=%q", len(gotSegs), gotSegs, wantSegs, out)
	}
	for i := range wantSegs {
		if gotSegs[i] != wantSegs[i] {
			t.Fatalf("seg[%d] = %+v, want %+v", i, gotSegs[i], wantSegs[i])
		}
	}
	if gotFinish != "STOP" {
		t.Fatalf("finishReason = %q, want STOP", gotFinish)
	}

	// Empty array delta must not emit literal "[]"
	var emptyParam any
	outEmpty := ConvertOpenAIResponseToGemini(context.Background(), "gemini-4-neon", nil, nil, []byte(`{"choices":[{"index":0,"delta":{"content":[]},"finish_reason":null}]}`), &emptyParam)
	if len(outEmpty) != 0 {
		t.Fatalf("expected 0 chunks for empty array delta, got %d: %q", len(outEmpty), outEmpty)
	}
}

func TestConvertOpenAIResponseToGeminiStream_FirstChunkWithRolePreservesPayload(t *testing.T) {
	newParam := func() any {
		return nil
	}

	t.Run("role_with_content", func(t *testing.T) {
		param := newParam()
		chunk := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}]}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.role").String(); got != "model" {
			t.Fatalf("role = %q, want model", got)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.text").String(); got != "Hello" {
			t.Fatalf("text = %q, want Hello; payload=%s", got, out[0])
		}
	})

	t.Run("role_with_reasoning_and_content", func(t *testing.T) {
		param := newParam()
		chunk := []byte(`{"model":"deepseek-r1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Plan","content":"Answer"},"finish_reason":null}]}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "deepseek-r1", nil, nil, chunk, &param)
		if len(out) != 2 {
			t.Fatalf("expected 2 chunks (thought + text), got %d: %q", len(out), out)
		}
		if !ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.text").String() != "Plan" {
			t.Fatalf("unexpected thought chunk: %s", out[0])
		}
		if ojson.GetBytesNoCopy(out[1], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(out[1], "candidates.0.content.parts.0.text").String() != "Answer" {
			t.Fatalf("unexpected text chunk: %s", out[1])
		}
	})

	t.Run("role_with_tool_calls", func(t *testing.T) {
		param := newParam()
		chunk1 := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_first_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]},"finish_reason":null}]}`)
		chunk2 := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"go\"}"}}]},"finish_reason":null}]}`)
		chunk3 := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)

		ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk1, &param)
		ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk2, &param)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk3, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 final tool call chunk, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.id").String(); got != "call_first_1" {
			t.Fatalf("functionCall.id = %q, want call_first_1; payload=%s", got, out[0])
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.name").String(); got != "lookup" {
			t.Fatalf("functionCall.name = %q, want lookup; payload=%s", got, out[0])
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.args.q").String(); got != "go" {
			t.Fatalf("functionCall.args.q = %q, want go; payload=%s", got, out[0])
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; payload=%s", got, out[0])
		}
	})

	t.Run("role_with_content_and_finish_reason", func(t *testing.T) {
		param := newParam()
		chunk := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Done"},"finish_reason":"stop"}]}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		var gotText, gotFinish string
		for _, c := range out {
			if s := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String(); s != "" {
				gotText = s
			}
			if fr := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); fr != "" {
				gotFinish = fr
			}
		}
		if gotText != "Done" || gotFinish != "STOP" {
			t.Fatalf("got text=%q finish=%q, want text=Done finish=STOP; chunks=%q", gotText, gotFinish, out)
		}
	})

	t.Run("role_with_content_and_usage", func(t *testing.T) {
		param := newParam()
		chunk := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		var gotText string
		var gotTotal int64
		for _, c := range out {
			if s := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String(); s != "" {
				gotText = s
			}
			if total := ojson.GetBytesNoCopy(c, "usageMetadata.totalTokenCount").Int(); total > 0 {
				gotTotal = total
			}
		}
		if gotText != "Hello" || gotTotal != 15 {
			t.Fatalf("got text=%q totalTokenCount=%d, want text=Hello totalTokenCount=15; chunks=%q", gotText, gotTotal, out)
		}
	})

	t.Run("role_only_emits_init_frame_once", func(t *testing.T) {
		param := newParam()
		chunk := []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}],"usage":null}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 initialization chunk for role-only first delta, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.role").String(); got != "model" {
			t.Fatalf("role = %q, want model; payload=%s", got, out[0])
		}
		parts := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts")
		if !parts.Exists() || !parts.IsArray() || len(parts.Array()) != 0 {
			t.Fatalf("expected empty parts array, got %s; payload=%s", parts.Raw, out[0])
		}

		// A subsequent role-only chunk must not emit a duplicate initialization frame.
		out2 := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		if len(out2) != 0 {
			t.Fatalf("expected 0 chunks for repeated role-only delta, got %d: %q", len(out2), out2)
		}
	})
}

func TestConvertOpenAIResponseToGeminiStream_UsageMetadataAndNullUsage(t *testing.T) {
	assertUsage := func(t *testing.T, payload []byte, wantPrompt, wantCandidates, wantTotal int64) {
		t.Helper()
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.promptTokenCount").Int(); got != wantPrompt {
			t.Fatalf("usageMetadata.promptTokenCount = %d, want %d; payload=%s", got, wantPrompt, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.candidatesTokenCount").Int(); got != wantCandidates {
			t.Fatalf("usageMetadata.candidatesTokenCount = %d, want %d; payload=%s", got, wantCandidates, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.totalTokenCount").Int(); got != wantTotal {
			t.Fatalf("usageMetadata.totalTokenCount = %d, want %d; payload=%s", got, wantTotal, payload)
		}
	}

	t.Run("empty_choices_with_null_usage_ignored", func(t *testing.T) {
		var param any
		chunk := []byte(`{"model":"gpt-test","choices":[],"usage":null}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		if len(out) != 0 {
			t.Fatalf("expected 0 chunks for empty choices with null usage, got %d: %q", len(out), out)
		}
	})

	t.Run("empty_choices_with_usage_object", func(t *testing.T) {
		var param any
		chunk := []byte(`{"model":"gpt-test","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 usage chunk for empty choices with usage object, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "model").String(); got != "gpt-test" {
			t.Fatalf("model = %q, want gpt-test; payload=%s", got, out[0])
		}
		assertUsage(t, out[0], 10, 5, 15)
	})

	t.Run("intermediate_chunks_with_null_usage_ignored", func(t *testing.T) {
		var param any
		ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}],"usage":null}`), &param)

		outEmpty := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":null}`), &param)
		if len(outEmpty) != 0 {
			t.Fatalf("expected 0 chunks for empty delta with null usage, got %d: %q", len(outEmpty), outEmpty)
		}

		outContent := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}],"usage":null}`), &param)
		if len(outContent) != 1 {
			t.Fatalf("expected 1 content chunk with null usage, got %d: %q", len(outContent), outContent)
		}
		if got := ojson.GetBytesNoCopy(outContent[0], "candidates.0.content.parts.0.text").String(); got != "hello" {
			t.Fatalf("text = %q, want hello; payload=%s", got, outContent[0])
		}
		if ojson.GetBytesNoCopy(outContent[0], "usageMetadata").Exists() {
			t.Fatalf("unexpected usageMetadata on null usage content chunk: %s", outContent[0])
		}
	})

	t.Run("finish_reason_with_cooccurring_usage", func(t *testing.T) {
		var param any
		ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}],"usage":null}`), &param)

		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk for finish_reason + usage, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; payload=%s", got, out[0])
		}
		assertUsage(t, out[0], 12, 8, 20)
	})

	t.Run("content_and_finish_reason_with_cooccurring_usage", func(t *testing.T) {
		var param any
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`), &param)
		var gotText, gotFinish string
		var usagePayload []byte
		for _, c := range out {
			if s := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String(); s != "" {
				gotText = s
			}
			if fr := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); fr != "" {
				gotFinish = fr
			}
			if ojson.GetBytesNoCopy(c, "usageMetadata").Exists() {
				usagePayload = c
			}
		}
		if gotText != "done" || gotFinish != "STOP" || len(usagePayload) == 0 {
			t.Fatalf("got text=%q finish=%q hasUsage=%v; chunks=%q", gotText, gotFinish, len(usagePayload) > 0, out)
		}
		assertUsage(t, usagePayload, 12, 8, 20)
	})

	t.Run("reasoning_and_finish_reason_with_cooccurring_usage", func(t *testing.T) {
		var param any
		out := ConvertOpenAIResponseToGemini(context.Background(), "deepseek-r1", nil, nil, []byte(`{"model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning_content":"final thought"},"finish_reason":"length"}],"usage":{"prompt_tokens":15,"completion_tokens":25,"total_tokens":40}}`), &param)
		var gotThought, gotFinish string
		var usagePayload []byte
		for _, c := range out {
			if ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.thought").Bool() {
				gotThought = ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String()
			}
			if fr := ojson.GetBytesNoCopy(c, "candidates.0.finishReason").String(); fr != "" {
				gotFinish = fr
			}
			if ojson.GetBytesNoCopy(c, "usageMetadata").Exists() {
				usagePayload = c
			}
		}
		if gotThought != "final thought" || gotFinish != "MAX_TOKENS" || len(usagePayload) == 0 {
			t.Fatalf("got thought=%q finish=%q hasUsage=%v; chunks=%q", gotThought, gotFinish, len(usagePayload) > 0, out)
		}
		assertUsage(t, usagePayload, 15, 25, 40)
	})

	t.Run("content_with_cooccurring_usage_without_finish_reason", func(t *testing.T) {
		var param any
		ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`), &param)

		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"content":"chunk"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`), &param)
		var gotText string
		var usagePayload []byte
		for _, c := range out {
			if s := ojson.GetBytesNoCopy(c, "candidates.0.content.parts.0.text").String(); s != "" {
				gotText = s
			}
			if ojson.GetBytesNoCopy(c, "usageMetadata").Exists() {
				usagePayload = c
			}
		}
		if gotText != "chunk" || len(usagePayload) == 0 {
			t.Fatalf("got text=%q hasUsage=%v; chunks=%q", gotText, len(usagePayload) > 0, out)
		}
		assertUsage(t, usagePayload, 10, 4, 14)
	})

	t.Run("tool_calls_and_finish_reason_with_cooccurring_usage", func(t *testing.T) {
		var param any
		out := ConvertOpenAIResponseToGemini(context.Background(), "gpt-test", nil, nil, []byte(`{"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_u1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":6,"total_tokens":15}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk for tool_calls + finish_reason + usage, got %d: %q", len(out), out)
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.functionCall.name").String(); got != "lookup" {
			t.Fatalf("functionCall.name = %q, want lookup; payload=%s", got, out[0])
		}
		if got := ojson.GetBytesNoCopy(out[0], "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; payload=%s", got, out[0])
		}
		assertUsage(t, out[0], 9, 6, 15)
	})
}

func TestConvertOpenAIResponseToGeminiNonStream_NullUsageIgnored(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":null}`)
	out := ConvertOpenAIResponseToGeminiNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if ojson.GetBytesNoCopy(out, "usageMetadata").Exists() {
		t.Fatalf("unexpected usageMetadata on non-stream null usage: %s", out)
	}
	if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.text").String(); got != "hello" {
		t.Fatalf("text = %q, want hello; payload=%s", got, out)
	}
}
