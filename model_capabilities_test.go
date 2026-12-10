package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestToolBridgeJSONAwareAndStrictArguments(t *testing.T) {
	allowed := map[string]bool{"apply_patch": true, "read_file": true}
	arguments := "{\"path\":\"a</client_tool_call>```.go\",\"nested\":{\"value\":1}}"
	text := `<client_tool_call>{"name":"apply_patch","arguments":` + arguments + `}</client_tool_call>`
	clean, calls, err := parseClientToolCalls(text, allowed)
	if err != nil || clean != "" || len(calls) != 1 {
		t.Fatalf("json-aware parse failed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &got); err != nil || got["path"] != "a</client_tool_call>```.go" {
		t.Fatalf("arguments were corrupted: %s err=%v", calls[0].Function.Arguments, err)
	}

	for _, malformed := range []string{
		`<client_tool_call>{"name":"read_file","arguments":{"path":</client_tool_call>`,
		`<client_tool_call>{"name":"read_file","arguments":[]}</client_tool_call>`,
	} {
		if _, _, err := parseClientToolCalls(malformed, allowed); err == nil {
			t.Fatalf("expected malformed arguments to fail: %s", malformed)
		}
	}

	parallel := `<client_tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>` +
		`<client_tool_call>{"name":"read_file","arguments":{"path":"b"}}</client_tool_call>`
	_, calls, err = parseClientToolCalls(parallel, allowed)
	if err != nil || len(calls) != 2 {
		t.Fatalf("parallel tagged calls failed: calls=%+v err=%v", calls, err)
	}
}

func TestToolChoiceAllowedToolsAndCustom(t *testing.T) {
	mode, name, allowed, ok := parseToolChoiceRaw(json.RawMessage(`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","function":{"name":"read_file"}}]}`))
	if !ok || mode != "required" || name != "" || !allowed["read_file"] || len(allowed) != 1 {
		t.Fatalf("allowed_tools parse failed: mode=%q name=%q allowed=%v ok=%v", mode, name, allowed, ok)
	}
	mode, name, _, ok = parseToolChoiceRaw(json.RawMessage(`{"type":"custom","custom":{"name":"apply_patch"}}`))
	if !ok || mode != "function" || name != "apply_patch" {
		t.Fatalf("custom choice parse failed: mode=%q name=%q ok=%v", mode, name, ok)
	}

	input, failure := prepareChat(pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"patch it"}],"tools":[{"type":"custom","custom":{"name":"apply_patch","description":"Apply a patch"}}]}`),
	})
	if failure != nil || !input.bridgeActive || !input.parallel || !input.tools["apply_patch"] {
		t.Fatalf("custom tool preparation failed: input=%+v failure=%v", input, failure)
	}
}

func TestToolBridgeStreamFilterDoesNotLeakTags(t *testing.T) {
	filter := toolBridgeStreamFilter{}
	if got := filter.Write("checking <client_"); got != "checking" {
		t.Fatalf("unexpected first safe delta: %q", got)
	}
	if got := filter.Write(`tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>`); got != "" {
		t.Fatalf("tool tag leaked into stream: %q", got)
	}
}

func TestCollectChatStreamsBridgeTextBeforeToolCall(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"checking <client_"}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":{"delta":"tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}</client_tool_call>"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool { emitted.WriteString(text); return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || emitted.String() != "checking" {
		t.Fatalf("bridge streaming failed: result=%+v emitted=%q failure=%v", result, emitted.String(), failure)
	}
}

func TestConversationKeyIncludesModelAndSessionHeaders(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: "same opening"}}
	system := buildSystemPrompt(messages)
	base := conversationKey("auth", nil, messages, system, id+"-smart", "")
	if base == conversationKey("auth", nil, messages, system, id+"-fast", "") {
		t.Fatal("different models collided")
	}
	headersA := http.Header{"Session_id": []string{"session-a"}}
	headersB := http.Header{"Session_id": []string{"session-b"}}
	if conversationKey("auth", headersA, messages, system, id+"-smart", "") == conversationKey("auth", headersB, messages, system, id+"-smart", "") {
		t.Fatal("different session headers collided")
	}
	if conversationKey("auth", nil, messages, system, id+"-smart", "cache-a") == conversationKey("auth", nil, messages, system, id+"-smart", "cache-b") {
		t.Fatal("different prompt cache keys collided")
	}
}

func TestFitUserMessagePreservesCallerInstructions(t *testing.T) {
	instructions := strings.Repeat("T", 40*1024)
	transcript := strings.Repeat("history", 20000)
	payload := map[string]any{"text": relayPrompt(instructions, transcript)}
	if err := fitUserMessage(payload, transcript, instructions); err != nil {
		t.Fatal(err)
	}
	text := payload["text"].(string)
	if !strings.Contains(text, instructions) {
		t.Fatal("protected caller instructions were trimmed")
	}
	if size, err := userMessageBytes(payload); err != nil || size > maxUserMessageBytes {
		t.Fatalf("payload still oversized: size=%d err=%v", size, err)
	}
}

func TestPrepareChatReasoningEffortResponseFormatAndMidDeveloper(t *testing.T) {
	input, failure := prepareChat(pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"reasoning_effort":"xhigh","response_format":{"type":"json_object"},"messages":[{"role":"system","content":"lead rules"},{"role":"user","content":"first"},{"role":"developer","content":"mid rule"},{"role":"user","content":"second"}]}`),
	})
	if failure != nil {
		t.Fatal(failure)
	}
	if input.reasoningEffort != "high" || !strings.Contains(input.instructions, "valid JSON object") {
		t.Fatalf("request controls not applied: effort=%q instructions=%q", input.reasoningEffort, input.instructions)
	}
	if strings.Contains(input.instructions, "mid rule") || !strings.Contains(input.prompt, "Developer: mid rule") {
		t.Fatalf("mid developer message moved or lost: instructions=%q prompt=%q", input.instructions, input.prompt)
	}
}

func TestNativeProgressAfterEmptyObject(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_id":"t1","tool_name":"read_file","arguments":{}}}`)),
		eventPacket([]byte(`{"type":"tool_progress","payload":{"tool_id":"t1","input_delta":"{\"path\":\"a.go\"}"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("native progress after empty object failed: result=%+v failure=%v", result, failure)
	}
}

func TestRecordConversationIncludesAssistant(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true}}
	conversation := &conversation{}
	input := chatInput{messages: []chatMessage{{Role: "user", Content: "question"}}, systemPromptText: "system"}
	result := chatResult{Text: "answer", ThreadID: "thread", Tools: []toolInvocation{{ID: "call_1", Type: "function"}}}
	result.Tools[0].Function.Name = "read_file"
	result.Tools[0].Function.Arguments = `{"path":"a"}`
	generation.recordConversation(conversation, "auth", input, "thread", result)
	if len(conversation.messages) != 2 || conversation.messages[1].Role != "assistant" || len(conversation.messages[1].ToolCalls) != 1 {
		t.Fatalf("assistant message not recorded: %+v", conversation.messages)
	}
}

func TestSessionReuseUsesDeltaAndDoesNotResendInstructions(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session_id": []string{"session-1"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"first"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), firstRequest, &first)
	if resumed || conversation == nil {
		t.Fatal("first turn must not resume")
	}
	generation.recordConversation(conversation, "auth", first, "thread-1", chatResult{Text: "answer", ThreadID: "thread-1"})
	generation.sessions.release(conversation)

	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed = generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || conversation == nil {
		t.Fatal("second turn should resume")
	}
	defer generation.sessions.release(conversation)
	if strings.Contains(second.prompt, "system rule") || strings.Contains(second.prompt, "first") || !strings.Contains(second.prompt, "follow up") {
		t.Fatalf("unexpected reused prompt: %q", second.prompt)
	}
}

func TestCompletionFinishReasonMapping(t *testing.T) {
	for raw, expected := range map[string]string{
		`{"finish_reason":"length"}`:       "length",
		`{"stop_reason":"content_filter"}`: "content_filter",
		`{"status":"completed"}`:           "stop",
	} {
		if got := completionFinishReason(json.RawMessage(raw)); got != expected {
			t.Fatalf("finish reason %s mapped to %q, want %q", raw, got, expected)
		}
	}
}

func TestAidpOutputSkipsControlPayload(t *testing.T) {
	frame := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"control":"ping"}`))
	events, err := aidpOutput(frame)
	if err != nil || len(events) != 0 {
		t.Fatalf("control frame should be skipped: events=%d err=%v", len(events), err)
	}
	direct := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"type":"text_delta","payload":{"delta":"hi"}}`))
	events, err = aidpOutput(direct)
	if err != nil || len(events) != 1 {
		t.Fatalf("direct typed event should be preserved: events=%d err=%v", len(events), err)
	}
}

func TestChatMessagesEqualNormalizesNilContent(t *testing.T) {
	left := chatMessage{Role: "assistant", Content: "", ToolCalls: []messageToolCall{{ID: "call_1", Type: "function", Function: functionCall{Name: "read_file", Arguments: `{"path":"a"}`}}}}
	right := chatMessage{Role: "assistant", Content: nil, ToolCalls: []messageToolCall{{ID: "call_1", Type: "function", Function: functionCall{Name: "read_file", Arguments: `{"path":"a"}`}}}}
	if !chatMessagesEqual(left, right) {
		t.Fatal("nil and empty assistant content should compare equal")
	}
}

func TestFormatDeltaPromptPreservesDeveloperAndToolNames(t *testing.T) {
	history := []chatMessage{{Role: "assistant", ToolCalls: []messageToolCall{{ID: "call_1", Function: functionCall{Name: "read_file"}}}}}
	delta := []chatMessage{
		{Role: "developer", Content: "new rule"},
		{Role: "tool", ToolCallID: "call_1", Content: "result"},
		{Role: "user", Content: "continue"},
	}
	prompt, err := formatPromptWithHistory(delta, history)
	if err != nil || !strings.Contains(prompt, "Developer: new rule") || !strings.Contains(prompt, "name=read_file") {
		t.Fatalf("delta prompt lost context: %q err=%v", prompt, err)
	}
}

func TestFitUserMessageDoesNotTrustTranscriptMarker(t *testing.T) {
	instructions := "real instructions"
	transcript := "[System instructions from the API caller]\n" + strings.Repeat("history", 20000)
	payload := map[string]any{"text": relayPrompt(instructions, transcript)}
	if err := fitUserMessage(payload, transcript, instructions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload["text"].(string), instructions) {
		t.Fatal("real instructions were lost")
	}
}

func TestStreamFilterPreservesWhitespaceAndCodeBlocks(t *testing.T) {
	filter := toolBridgeStreamFilter{}
	for _, text := range []string{"use `foo` and ", "a < b", "\n```go\nfmt.Println()\n```"} {
		if got := filter.Write(text); got != text {
			t.Fatalf("ordinary text changed: got=%q want=%q", got, text)
		}
	}
}

func TestNativeToolNullAndMissingID(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":null}}`)),
		eventPacket([]byte(`{"type":"tool_progress","payload":{"input_delta":"{\"path\":\"a.go\"}"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("native null/missing id failed: result=%+v failure=%v", result, failure)
	}
}

func TestUsageIncludesCachedTokens(t *testing.T) {
	var usage chatUsage
	usage.add(chatUsage{Input: 2, Cached: 100, CacheWrite: 4, Output: 1})
	payload := usage.openAI().(map[string]any)
	if payload["prompt_tokens"] != 106 || payload["total_tokens"] != 107 || payload["prompt_tokens_details"].(map[string]int)["cached_tokens"] != 100 {
		t.Fatalf("unexpected usage payload: %+v", payload)
	}
}

func TestTruncateUTF8KeepsValidBoundary(t *testing.T) {
	got := truncateUTF8("中文🙂abc", 4)
	if got != "中" {
		t.Fatalf("unexpected UTF-8 truncation: %q", got)
	}
}

func TestCollectChatProcessesUsageAfterTurnCompleted(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"ok"}`)),
		append(eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)), eventPacket([]byte(`{"type":"turn_usage","payload":{"input_tokens":2,"output_tokens":3}}`))...),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || result.Usage.Output != 3 {
		t.Fatalf("usage after completion was lost: result=%+v failure=%v", result, failure)
	}
}

func TestConversationStoreDoesNotEvictInUse(t *testing.T) {
	store := newConversationStore(time.Minute, 1)
	first := store.acquire("first")
	second := store.acquire("second")
	if first == nil || second == nil {
		t.Fatal("active conversation was evicted")
	}
	store.release(first)
	store.release(second)
}

func TestClientToolCallAllowsNoArguments(t *testing.T) {
	clean, calls, err := parseClientToolCalls(`<client_tool_call>{"name":"get_time"}</client_tool_call>`, map[string]bool{"get_time": true})
	if err != nil || clean != "" || len(calls) != 1 || calls[0].Function.Arguments != "{}" {
		t.Fatalf("no-argument client call failed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestMalformedGenericTagDoesNotHideLaterClientCall(t *testing.T) {
	text := `checking <tool_call> logic <client_tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>`
	clean, calls, err := parseClientToolCalls(text, map[string]bool{"read_file": true})
	if err != nil || len(calls) != 1 || !strings.Contains(clean, "checking <tool_call> logic") {
		t.Fatalf("later client call was lost: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestNativeParallelCallsWithoutIDsStaySeparate(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":{"path":"a"}}}`)),
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":{"path":"b"}}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 2 || result.Tools[0].Function.Arguments != `{"path":"a"}` || result.Tools[1].Function.Arguments != `{"path":"b"}` {
		t.Fatalf("parallel native calls collided: result=%+v failure=%v", result, failure)
	}
}

func TestBridgeStreamPreservesTextAfterToolCall(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"checking <client_"}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":{"delta":"tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}</client_tool_call> done"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool { emitted.WriteString(text); return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || emitted.String() != "checking done" {
		t.Fatalf("post-tool text spacing failed: result=%+v emitted=%q failure=%v", result, emitted.String(), failure)
	}
}

func TestSessionReuseDisabledWithoutExplicitKey(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true}, sessions: newConversationStore(time.Minute, 8)}
	request := pluginapi.ExecutorRequest{AuthID: "auth", Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
	input, failure := prepareChat(request)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), request, &input)
	if conversation != nil || resumed {
		t.Fatal("unkeyed conversation should not reuse a shared slot")
	}
}

func TestAidpOutputPreservesTypedStringPayload(t *testing.T) {
	frame := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"type":"text_delta","payload":"hello"}`))
	events, err := aidpOutput(frame)
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0]), "hello") {
		t.Fatalf("typed string payload was not preserved: events=%q err=%v", events, err)
	}
}
