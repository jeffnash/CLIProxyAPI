// Package gemini provides request translation functionality for Gemini to OpenAI API.
// It handles parsing and transforming Gemini API requests into OpenAI Chat Completions API format,
// extracting model information, generation config, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Gemini API format and OpenAI API's expected format.
package gemini

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// ConvertGeminiRequestToOpenAI parses and transforms a Gemini API request into OpenAI Chat Completions API format.
// It extracts the model name, generation config, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the OpenAI API.
func ConvertGeminiRequestToOpenAI(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	rawJSON := inputRawJSON
	// Base OpenAI Chat Completions API template
	outDoc := ojson.NewDocString(`{"model":"","messages":[]}`)

	root := util.ParseGJSONBytesNoCopy(rawJSON)

	// Model mapping
	_ = outDoc.Set("model", modelName)

	// Generation config mapping (supports both camelCase and snake_case Gemini SDK spellings)
	if genConfig := firstGeminiObject(root, "generationConfig", "generation_config"); genConfig.Exists() {
		// Temperature
		if temp, ok := firstGeminiNumber(genConfig, "temperature"); ok {
			_ = outDoc.Set("temperature", temp.Float())
		}

		// Max tokens
		if maxTokens, ok := firstGeminiNumber(genConfig, "maxOutputTokens", "max_output_tokens"); ok && maxTokens.Int() > 0 {
			_ = outDoc.Set("max_tokens", maxTokens.Int())
		}

		// Top P
		if topP, ok := firstGeminiNumber(genConfig, "topP", "top_p"); ok {
			_ = outDoc.Set("top_p", topP.Float())
		}

		// Top K (OpenAI doesn't have direct equivalent, but we can map it)
		if topK, ok := firstGeminiNumber(genConfig, "topK", "top_k"); ok {
			// Store as custom parameter for potential use
			_ = outDoc.Set("top_k", topK.Int())
		}

		// Stop sequences
		if stopSequences := firstGeminiArray(genConfig, "stopSequences", "stop_sequences"); stopSequences.Exists() {
			var stops []string
			stopSequences.ForEach(func(_, value ojson.Result) bool {
				if value.Type == ojson.String {
					stops = append(stops, value.String())
				}
				return true
			})
			if len(stops) > 0 {
				_ = outDoc.Set("stop", stops)
			}
		}

		// Candidate count (OpenAI 'n' parameter)
		if candidateCount, ok := firstGeminiNumber(genConfig, "candidateCount", "candidate_count"); ok && candidateCount.Int() > 0 {
			_ = outDoc.Set("n", candidateCount.Int())
		}

		if responseModalities := firstGeminiArray(genConfig, "responseModalities", "response_modalities"); responseModalities.Exists() {
			var modalities []string
			responseModalities.ForEach(func(_, value ojson.Result) bool {
				if value.Type != ojson.String {
					return true
				}
				switch strings.ToLower(strings.TrimSpace(value.String())) {
				case "text":
					modalities = append(modalities, "text")
				case "image":
					modalities = append(modalities, "image")
				case "audio":
					modalities = append(modalities, "audio")
				}
				return true
			})
			if len(modalities) > 0 {
				_ = outDoc.Set("modalities", modalities)
			}
		}

		// Map Gemini thinkingConfig to OpenAI reasoning_effort.
		// Always perform conversion to support allowCompat models that may not be in registry.
		// Note: Google official Python SDK sends snake_case fields (thinking_config/thinking_level/thinking_budget).
		if thinkingConfig := firstGeminiObject(genConfig, "thinkingConfig", "thinking_config"); thinkingConfig.Exists() {
			if effort := strings.ToLower(firstGeminiNonEmptyString(thinkingConfig, "thinkingLevel", "thinking_level")); effort != "" {
				_ = outDoc.Set("reasoning_effort", effort)
			} else if thinkingBudget, ok := firstGeminiNumber(thinkingConfig, "thinkingBudget", "thinking_budget"); ok {
				if effort, okConvert := thinking.ConvertBudgetToLevel(int(thinkingBudget.Int())); okConvert {
					_ = outDoc.Set("reasoning_effort", effort)
				}
			}
		}

		// ADD-93 [Comment 3]: map Gemini structured-output config to OpenAI
		// response_format so the composer executor's composerConstraints() can see it
		// (and carry it to the bridge as a best-effort instruction / unsupported-hard-
		// guarantee advisory). Gemini constrains output with responseSchema only when
		// responseMimeType is "application/json". Without a schema it is a bare JSON-mode
		// request -> {type:"json_object"}; with a schema -> {type:"json_schema", json_schema:
		// {schema:<schema>}} carrying the schema verbatim. Snake_case SDK aliases
		// (response_mime_type / response_schema) are also accepted, plus the
		// _responseJsonSchema form some SDKs emit.
		responseMimeType := genConfig.Get("responseMimeType")
		if !responseMimeType.Exists() {
			responseMimeType = genConfig.Get("response_mime_type")
		}
		if responseMimeType.Exists() && strings.EqualFold(strings.TrimSpace(responseMimeType.String()), "application/json") {
			responseSchema := genConfig.Get("responseSchema")
			if !responseSchema.Exists() {
				responseSchema = genConfig.Get("response_schema")
			}
			if !responseSchema.Exists() {
				responseSchema = genConfig.Get("_responseJsonSchema")
			}
			if responseSchema.Exists() {
				rf := []byte(`{"type":"json_schema","json_schema":{}}`)
				rf, _ = ojson.SetRawBytes(rf, "json_schema.schema", []byte(responseSchema.Raw))
				_ = outDoc.SetRawBytes("response_format", rf)
			} else {
				_ = outDoc.SetRawBytes("response_format", []byte(`{"type":"json_object"}`))
			}
		}
	}

	// Stream parameter
	_ = outDoc.Set("stream", stream)
	if serviceTier := root.Get("service_tier"); serviceTier.Exists() && serviceTier.Type == ojson.String {
		_ = outDoc.Set("service_tier", serviceTier.String())
	}

	// Process contents (Gemini messages) -> OpenAI messages
	messageCapacity := root.Get("contents.#").Int()
	if root.Get("systemInstruction").Exists() || root.Get("system_instruction").Exists() {
		messageCapacity++
	}
	messageItems := translatorcommon.NewRawArrayItems(messageCapacity)
	toolCallIDsByName := make(map[string][]string) // Track tool call IDs per function name for matching
	// Deterministic tool-call id minter from a function name + call ordinal,
	// used only when the client truly sends NO id. Because a call and its
	// matching response derive the SAME id from the same (name, index) pair
	// (responses consume the minted FIFO first), continuations round-trip even
	// when ids are not preserved upstream.
	mintedCountByName := make(map[string]int)
	sanitizeMintedToolName := func(name string) string {
		var b strings.Builder
		for _, r := range name {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
				b.WriteRune(r)
			default:
				b.WriteByte('_')
			}
		}
		return b.String()
	}
	mintDeterministicToolCallID := func(name string, index int) string {
		return fmt.Sprintf("call_%s_%d", sanitizeMintedToolName(name), index)
	}

	// System instruction -> OpenAI system message
	// Gemini may provide `systemInstruction` or `system_instruction`; support both keys.
	systemInstruction := root.Get("systemInstruction")
	if !systemInstruction.Exists() {
		systemInstruction = root.Get("system_instruction")
	}
	if systemInstruction.Exists() {
		parts := systemInstruction.Get("parts")
		contentItems := make([][]byte, 0, 2)

		if parts.Exists() && parts.IsArray() {
			parts.ForEach(func(_, part ojson.Result) bool {
				if translatorcommon.IsGeminiThoughtPart(part) {
					return true
				}

				// Handle text parts
				if text := part.Get("text"); text.Exists() {
					contentPart := []byte(`{"type":"text","text":""}`)
					contentPart, _ = ojson.SetBytes(contentPart, "text", text.String())
					contentItems = append(contentItems, contentPart)
				}

				// Handle inline data (e.g., images)
				if contentPart, ok := openAIContentPartFromGeminiInlineData(part); ok {
					contentItems = append(contentItems, contentPart)
				}
				if contentPart, ok := openAIContentPartFromGeminiFileData(part); ok {
					contentItems = append(contentItems, contentPart)
				}
				return true
			})
		}

		if len(contentItems) > 0 {
			msg := []byte(`{"role":"system","content":[]}`)
			msg, _ = ojson.SetRawBytes(msg, "content", translatorcommon.JoinRawArray(contentItems))
			messageItems = append(messageItems, msg)
		}
	}

	if contents := root.Get("contents"); contents.Exists() && contents.IsArray() {
		msgIdx := 0
		previousRole := ""
		pendingTurnCallCount := 0
		var pendingToolRelayMedia []openAIGeminiToolRelayGroup
		var pendingUserContentItems [][]byte
		var pendingUserTextBuilder strings.Builder
		pendingUserOnlyText := true
		flushPendingUserAndRelay := func() {
			if len(pendingToolRelayMedia) == 0 && len(pendingUserContentItems) == 0 {
				return
			}
			relayMsgDoc := ojson.NewDocString(`{"role":"user","content":""}`)
			if len(pendingToolRelayMedia) > 0 {
				relayItems := buildOpenAIGeminiToolRelayItems(pendingToolRelayMedia)
				relayItems = append(relayItems, pendingUserContentItems...)
				_ = relayMsgDoc.SetRawBytes("content", translatorcommon.JoinRawArray(relayItems))
			} else if pendingUserOnlyText {
				_ = relayMsgDoc.Set("content", pendingUserTextBuilder.String())
			} else {
				_ = relayMsgDoc.SetRawBytes("content", translatorcommon.JoinRawArray(pendingUserContentItems))
			}
			messageItems = append(messageItems, relayMsgDoc.Bytes())
			pendingToolRelayMedia = nil
			pendingUserContentItems = nil
			pendingUserTextBuilder.Reset()
			pendingUserOnlyText = true
		}

		contents.ForEach(func(_, content ojson.Result) bool {
			parts := content.Get("parts")
			role := translatorcommon.NormalizeGeminiTurnRole(content.Get("role").String(), parts, previousRole)
			previousRole = role
			hasTurnFR := translatorcommon.GeminiPartsHaveFunctionResponse(parts)
			if !hasTurnFR && (len(pendingToolRelayMedia) > 0 || len(pendingUserContentItems) > 0) {
				pendingTurnCallCount = 0
				if role != "user" {
					flushPendingUserAndRelay()
				}
			}
			if role == "assistant" && !hasTurnFR {
				pendingTurnCallCount = 0
			}

			msgDoc := ojson.NewDocString(`{"role":"","content":""}`)
			_ = msgDoc.Set("role", role)

			var textBuilder strings.Builder
			contentItems := make([][]byte, 0, 4)
			onlyTextContent := true
			toolCallItems := make([][]byte, 0, 2)
			droppedThought := false
			hasFunctionResponse := false

			if parts.Exists() && parts.IsArray() {
				parts.ForEach(func(_, part ojson.Result) bool {

					if translatorcommon.IsGeminiThoughtPart(part) {
						droppedThought = true
						return true
					}

					// Handle text parts
					if text := part.Get("text"); text.Exists() {
						formattedText := text.String()
						if textBuilder.Len() > 0 {
							textBuilder.WriteString("\n")
						}
						textBuilder.WriteString(formattedText)
						contentPart := []byte(`{"type":"text","text":""}`)
						contentPart, _ = ojson.SetBytes(contentPart, "text", formattedText)
						contentItems = append(contentItems, contentPart)
					}

					// Handle inline data (e.g., images)
					if contentPart, ok := openAIContentPartFromGeminiInlineData(part); ok {
						onlyTextContent = false
						contentItems = append(contentItems, contentPart)
					}
					if contentPart, ok := openAIContentPartFromGeminiFileData(part); ok {
						onlyTextContent = false
						contentItems = append(contentItems, contentPart)
					}

					// Handle function calls (Gemini) -> tool calls (OpenAI)
					if functionCall := translatorcommon.GeminiPartFunctionCall(part); functionCall.Exists() {
						funcName := functionCall.Get("name").String()
						argsRaw := ""
						if args := functionCall.Get("args"); args.IsObject() {
							argsRaw = args.Raw
						}
						toolCallID := explicitGeminiToolID(functionCall)
						if toolCallID == "" {
							toolCallID = mintDeterministicToolCallID(funcName, mintedCountByName[funcName])
							mintedCountByName[funcName]++
						}
						toolCallIDsByName[funcName] = append(toolCallIDsByName[funcName], toolCallID)

						toolCallDoc := ojson.NewDocString(`{"id":"","type":"function","function":{"name":"","arguments":""}}`)
						_ = toolCallDoc.Set("id", toolCallID)
						_ = toolCallDoc.Set("function.name", funcName)

						// Convert args to arguments JSON string
						if argsRaw != "" {
							_ = toolCallDoc.Set("function.arguments", argsRaw)
						} else {
							_ = toolCallDoc.Set("function.arguments", "{}")
						}
						if thoughtSig := geminiFunctionCallThoughtSignature(part); thoughtSig != "" {
							_ = toolCallDoc.Set("extra_content.google.thought_signature", thoughtSig)
						}

						toolCallItems = append(toolCallItems, toolCallDoc.Bytes())
						pendingTurnCallCount++
					}

					// Handle function responses (Gemini) -> tool role messages (OpenAI)
					if functionResponse := translatorcommon.GeminiPartFunctionResponse(part); functionResponse.Exists() {
						if pendingTurnCallCount > 0 {
							pendingTurnCallCount--
						}
						funcName := functionResponse.Get("name").String()
						// Create tool message for function response
						toolMsgDoc := ojson.NewDocString(`{"role":"tool","tool_call_id":"","content":""}`)

						responseRaw := ""
						responseNonEmpty := false
						// Convert response.content to JSON string; a string value is
						// forwarded as its plain text, not as a quoted JSON literal.
						if response := functionResponse.Get("response"); response.Exists() {
							if contentField := response.Get("content"); contentField.Exists() {
								responseRaw = geminiOpenAIToolResponseText(contentField)
								responseNonEmpty = !isEmptyGeminiOpenAIResponseValue(contentField)
							} else {
								responseRaw = geminiOpenAIToolResponseText(response)
								responseNonEmpty = !isEmptyGeminiOpenAIResponseValue(response)
							}
						}

						var frTextParts []string
						var thisResponseMedia [][]byte
						if frParts := functionResponse.Get("parts"); frParts.Exists() && frParts.IsArray() {
							frParts.ForEach(func(_, nested ojson.Result) bool {
								if text := nested.Get("text"); text.Exists() {
									if strings.TrimSpace(text.String()) != "" {
										frTextParts = append(frTextParts, text.String())
									}
									return true
								}
								if contentPart, ok := openAIContentPartFromGeminiInlineData(nested); ok {
									thisResponseMedia = append(thisResponseMedia, contentPart)
									return true
								}
								if contentPart, ok := openAIContentPartFromGeminiFileData(nested); ok {
									thisResponseMedia = append(thisResponseMedia, contentPart)
									return true
								}
								return true
							})
						}
						toolContent := responseRaw
						if len(thisResponseMedia) > 0 || len(frTextParts) > 0 {
							var textSegments []string
							if responseNonEmpty {
								textSegments = append(textSegments, responseRaw)
							}
							textSegments = append(textSegments, frTextParts...)
							joined := strings.Join(textSegments, "\n\n")
							if strings.TrimSpace(joined) != "" {
								toolContent = joined
							} else if len(thisResponseMedia) > 0 {
								toolContent = geminiToolResultRelayPlaceholder(thisResponseMedia)
							}
						}
						if toolContent != "" || functionResponse.Get("response").Exists() {
							_ = toolMsgDoc.Set("content", toolContent)
						}

						var resolvedToolCallID string
						if toolCallID := explicitGeminiToolID(functionResponse); toolCallID != "" {
							resolvedToolCallID = toolCallID
							_ = toolMsgDoc.Set("tool_call_id", toolCallID)
							if queue := toolCallIDsByName[funcName]; len(queue) > 0 {
								for i, id := range queue {
									if id == toolCallID {
										toolCallIDsByName[funcName] = append(queue[:i], queue[i+1:]...)
										break
									}
								}
							}
						} else if queue := toolCallIDsByName[funcName]; len(queue) > 0 {
							toolCallID := queue[0]
							resolvedToolCallID = toolCallID
							toolCallIDsByName[funcName] = queue[1:]
							_ = toolMsgDoc.Set("tool_call_id", toolCallID)
						} else {
							// Orphan response: deterministic id from the response
							// name + position, so it stays stable (never the
							// positional last-id heuristic).
							fallbackID := mintDeterministicToolCallID(funcName, mintedCountByName[funcName])
							mintedCountByName[funcName]++
							resolvedToolCallID = fallbackID
							_ = toolMsgDoc.Set("tool_call_id", fallbackID)
						}

						if len(thisResponseMedia) > 0 {
							pendingToolRelayMedia = append(pendingToolRelayMedia, openAIGeminiToolRelayGroup{
								toolName: funcName,
								callID:   resolvedToolCallID,
								items:    thisResponseMedia,
							})
						}

						messageItems = append(messageItems, toolMsgDoc.Bytes())
						hasFunctionResponse = true
					}

					return true
				})
			}

			// OpenAI tool messages cannot carry image/file parts, and parallel tool
			// messages must remain contiguous. Hold user content and relayed media
			// until all pending tool results in the batch have been emitted.
			if hasTurnFR && pendingTurnCallCount > 0 {
				if role == "user" && len(contentItems) > 0 {
					pendingUserContentItems = append(pendingUserContentItems, contentItems...)
					pendingUserTextBuilder.WriteString(textBuilder.String())
					pendingUserOnlyText = pendingUserOnlyText && onlyTextContent
					contentItems = nil
					textBuilder.Reset()
				}
			} else if len(pendingToolRelayMedia) > 0 || len(pendingUserContentItems) > 0 {
				if role == "user" && len(contentItems) > 0 {
					var prefixItems [][]byte
					if len(pendingToolRelayMedia) > 0 {
						prefixItems = buildOpenAIGeminiToolRelayItems(pendingToolRelayMedia)
						onlyTextContent = false
					}
					if len(pendingUserContentItems) > 0 {
						prefixItems = append(prefixItems, pendingUserContentItems...)
						if len(pendingToolRelayMedia) == 0 && pendingUserOnlyText && onlyTextContent {
							combined := pendingUserTextBuilder.String() + textBuilder.String()
							textBuilder.Reset()
							textBuilder.WriteString(combined)
						} else {
							onlyTextContent = false
						}
					}
					contentItems = append(prefixItems, contentItems...)
					pendingToolRelayMedia = nil
					pendingUserContentItems = nil
					pendingUserTextBuilder.Reset()
					pendingUserOnlyText = true
				} else {
					flushPendingUserAndRelay()
				}
			}

			// Set content
			if len(contentItems) > 0 {
				if onlyTextContent {
					_ = msgDoc.Set("content", textBuilder.String())
				} else {
					_ = msgDoc.SetRawBytes("content", translatorcommon.JoinRawArray(contentItems))
				}
			}

			// Set tool calls if any.
			if len(toolCallItems) > 0 {
				_ = msgDoc.SetRawBytes("tool_calls", translatorcommon.JoinRawArray(toolCallItems))
			}

			if (droppedThought || hasFunctionResponse) && len(contentItems) == 0 && len(toolCallItems) == 0 {
				msgIdx++
				return true
			}

			// A function-response-only continuation carries no outer content, so skip
			// the empty outer message instead of ending history on an empty turn.
			if len(contentItems) == 0 && len(toolCallItems) == 0 {
				msgIdx++
				return true
			}

			messageItems = append(messageItems, msgDoc.Bytes())
			msgIdx++
			return true
		})
		flushPendingUserAndRelay()
	}
	translatorcommon.SetRawArrayItemsDoc(outDoc, "messages", messageItems)

	// Tools mapping: Gemini tools -> OpenAI tools
	type openAIToolEntry struct {
		name string
		raw  []byte
	}
	var toolEntries []openAIToolEntry
	if tools := root.Get("tools"); tools.Exists() && tools.IsArray() {
		tools.ForEach(func(_, tool ojson.Result) bool {
			if functionDeclarations := firstGeminiArray(tool, "functionDeclarations", "function_declarations"); functionDeclarations.Exists() {
				functionDeclarations.ForEach(func(_, funcDecl ojson.Result) bool {
					funcName := funcDecl.Get("name").String()
					openAIToolDoc := ojson.NewDocString(`{"type":"function","function":{"name":"","description":""}}`)
					_ = openAIToolDoc.Set("function.name", funcName)
					_ = openAIToolDoc.Set("function.description", funcDecl.Get("description").String())

					// Convert parameters schema
					if parameters := firstGeminiObject(funcDecl, "parameters", "parametersJsonSchema", "parameters_json_schema"); parameters.Exists() {
						normalizedParams := util.NormalizeJSONSchemaNumericConstraints(parameters.Raw)
						_ = openAIToolDoc.SetRaw("function.parameters", normalizedParams)
					}

					toolEntries = append(toolEntries, openAIToolEntry{
						name: funcName,
						raw:  openAIToolDoc.Bytes(),
					})
					return true
				})
			}
			return true
		})
	}

	// Resolve tool choice and apply multi-tool allowlist filtering before serializing tools.
	// Gemini's functionCallingConfig.mode maps to OpenAI tool_choice; allowedFunctionNames
	// (H15) further restricts WHICH tools may be called. Gemini and OpenAI default to AUTO
	// when the mode is unset, so an allowedFunctionNames restriction is honored even
	// without an explicit mode.
	hadDeclaredTools := len(toolEntries) > 0
	toolChoiceMode := ""
	hasFunctionCallingConfig := false
	var allowedValidNames []string
	allowedNameSet := make(map[string]struct{})
	if functionCallingConfig := geminiFunctionCallingConfig(root); functionCallingConfig.Exists() {
		hasFunctionCallingConfig = true
		if modeResult := functionCallingConfig.Get("mode"); modeResult.Type == ojson.String {
			toolChoiceMode = strings.ToUpper(strings.TrimSpace(modeResult.String()))
		}
		// Collect allowedFunctionNames (H15): the explicit subset of tool names the
		// model may call. Empty/absent means "no restriction".
		if allowedNames := firstGeminiArray(functionCallingConfig, "allowedFunctionNames", "allowed_function_names"); allowedNames.IsArray() {
			for _, item := range allowedNames.Array() {
				if item.Type != ojson.String {
					continue
				}
				name := strings.TrimSpace(item.String())
				if name == "" {
					continue
				}
				if _, exists := allowedNameSet[name]; exists {
					continue
				}
				allowedNameSet[name] = struct{}{}
				allowedValidNames = append(allowedValidNames, name)
			}
		}
		if toolChoiceMode == "ANY" && len(allowedValidNames) > 1 && len(toolEntries) > 0 {
			filtered := make([]openAIToolEntry, 0, len(toolEntries))
			for _, entry := range toolEntries {
				if _, okAllowed := allowedNameSet[entry.name]; okAllowed {
					filtered = append(filtered, entry)
				}
			}
			toolEntries = filtered
		}
	}

	if len(toolEntries) > 0 {
		toolItems := make([][]byte, 0, len(toolEntries))
		for _, entry := range toolEntries {
			toolItems = append(toolItems, entry.raw)
		}
		_ = outDoc.SetRawBytes("tools", translatorcommon.JoinRawArray(toolItems))
	}

	if hasFunctionCallingConfig {
		switch toolChoiceMode {
		case "NONE":
			// The model may not call any tool; allowedFunctionNames is irrelevant.
			_ = outDoc.Set("tool_choice", "none")
		case "ANY":
			// ANY forces the model to call a tool. With exactly one allowed name, force
			// THAT tool with the standard OpenAI function tool_choice object. With several
			// allowed names we keep "required" (must call SOME tool) and additionally
			// restrict the callable set via allowed_tools (C-TOOLCHOICE contract).
			if len(allowedValidNames) == 1 {
				choiceDoc := ojson.NewDocString(`{"type":"function","function":{"name":""}}`)
				_ = choiceDoc.Set("function.name", allowedValidNames[0])
				_ = outDoc.SetRawBytes("tool_choice", choiceDoc.Bytes())
			} else if !(len(allowedValidNames) > 1 && hadDeclaredTools && len(toolEntries) == 0) {
				_ = outDoc.Set("tool_choice", "required")
				setOpenAIAllowedToolsDoc(outDoc, allowedValidNames)
			}
		default:
			// AUTO (explicit or default): the model MAY call a tool. A single allowed
			// name is NOT a forced call here (the model can still answer in text), so it
			// is an allow-restriction, not specific:<name>. Only emit tool_choice when
			// there is a real signal: an explicit AUTO mode, or an allowedFunctionNames
			// restriction (which needs "auto" as its base choice).
			if toolChoiceMode == "AUTO" || len(allowedValidNames) > 0 {
				_ = outDoc.Set("tool_choice", "auto")
				setOpenAIAllowedToolsDoc(outDoc, allowedValidNames)
			}
		}
	}

	return outDoc.Bytes(), nil
}

// geminiFileDataPart translates a Gemini `fileData` part (media referenced by URI
// instead of inline base64) into an OpenAI content part (ADD-54). Without this the
// part is silently dropped and a URI-attached image/file never reaches the model.
//
// Behavior:
//   - Image MIME type with a non-empty URI -> OpenAI {"type":"image_url",...} carrying
//     the URI verbatim (a fetchable reference the downstream consumer can resolve).
//   - Any other MIME type, or a present-but-empty URI -> a visible OpenAI text part that
//     names the attachment and its type. This degrades to a model-visible marker rather
//     than silently discarding the part. (This translator returns []byte with no error
//     channel; a visible marker is the "explicit unsupported-media" surface, mirroring the
//     claude->gemini translator's file_data handling.)
//
// Both the camelCase wire form (`fileData.fileUri`/`fileData.mimeType`) and the snake_case
// form some SDKs emit (`file_data.file_uri`/`file_data.mime_type`) are accepted.
//
// onlyText is set to false whenever a part is produced, because the produced part is
// emitted through the structured content array (not the plain-string fast path), so the
// caller must not collapse the message to bare text and lose it.
//
// Returns the content-part JSON and true when a `fileData` part exists; (nil, false) when
// the part has neither a fileData nor file_data field (nothing to translate).
func geminiFileDataPart(part ojson.Result, onlyText *bool) ([]byte, bool) {
	fileData := part.Get("fileData")
	if !fileData.Exists() {
		fileData = part.Get("file_data")
	}
	if !fileData.Exists() {
		return nil, false
	}

	fileURI := fileData.Get("fileUri").String()
	if fileURI == "" {
		fileURI = fileData.Get("file_uri").String()
	}
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}

	if onlyText != nil {
		*onlyText = false
	}

	// Supported case: an image referenced by a usable URI -> OpenAI image_url.
	if fileURI != "" && strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		contentPart := []byte(`{"type":"image_url","image_url":{"url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "image_url.url", fileURI)
		return contentPart, true
	}

	// Unsupported / non-image / missing-URI: surface a visible marker. Never drop.
	mimeLabel := mimeType
	if mimeLabel == "" {
		mimeLabel = "unknown type"
	}
	var marker string
	if fileURI != "" {
		marker = fmt.Sprintf("[unsupported file attachment: %s (%s) — this media type cannot be forwarded and was omitted]", fileURI, mimeLabel)
	} else {
		marker = fmt.Sprintf("[unsupported file attachment (%s) — missing file URI; the attachment was omitted]", mimeLabel)
	}
	contentPart := []byte(`{"type":"text","text":""}`)
	contentPart, _ = ojson.SetBytes(contentPart, "text", marker)
	return contentPart, true
}

// setOpenAIAllowedTools writes a first-class `allowed_tools` object onto the OpenAI body
// when a restricted set of callable tool names is provided (H15 / C-TOOLCHOICE). Chat
// Completions has no native allowed_tools field, so — exactly like the Responses request
// translator — we carry the restriction through verbatim in the OpenAI Responses
// allowed_tools shape: {"type":"allowed_tools","mode":"auto","tools":[{"type":"function",
// "name":"<n>"},...]}. The composer executor consumes `allowed_tools.tools[].name` and
// intersects it with the advertised tools to a restricted advertise set (best-effort
// gating via the bridge advertise set — Cursor's native built-in tools cannot be
// structurally un-advertised, so this is not a hard server-side guarantee). The actual
// force-vs-auto decision is carried separately in tool_choice; the object's own "mode" is
// kept "auto" so it expresses only the allow-list, not a force. No restriction is written
// for an empty/nil set so an unrestricted turn still advertises all tools.
// setOpenAIAllowedToolsDoc is the ojson.Doc counterpart of setOpenAIAllowedTools.
func setOpenAIAllowedToolsDoc(outDoc *ojson.Doc, names []string) {
	if len(names) == 0 {
		return
	}
	allowed := []byte(`{"type":"allowed_tools","mode":"auto","tools":[]}`)
	for _, name := range names {
		toolRef := []byte(`{"type":"function","name":""}`)
		toolRef, _ = ojson.SetBytes(toolRef, "name", name)
		allowed, _ = ojson.SetRawBytes(allowed, "tools.-1", toolRef)
	}
	_ = outDoc.SetRawBytes("allowed_tools", allowed)
}

func setOpenAIAllowedTools(out []byte, names []string) []byte {
	if len(names) == 0 {
		return out
	}
	allowed := []byte(`{"type":"allowed_tools","mode":"auto","tools":[]}`)
	for _, name := range names {
		toolRef := []byte(`{"type":"function","name":""}`)
		toolRef, _ = ojson.SetBytes(toolRef, "name", name)
		allowed, _ = ojson.SetRawBytes(allowed, "tools.-1", toolRef)
	}
	out, _ = ojson.SetRawBytes(out, "allowed_tools", allowed)
	return out
}

func firstGeminiObject(obj ojson.Result, keys ...string) ojson.Result {
	for _, key := range keys {
		if v := obj.Get(key); v.IsObject() {
			return v
		}
	}
	return ojson.Result{}
}

func firstGeminiArray(obj ojson.Result, keys ...string) ojson.Result {
	for _, key := range keys {
		if v := obj.Get(key); v.IsArray() {
			return v
		}
	}
	return ojson.Result{}
}

func firstGeminiNumber(obj ojson.Result, keys ...string) (ojson.Result, bool) {
	for _, key := range keys {
		if v := obj.Get(key); v.Type == ojson.Number {
			return v, true
		}
	}
	return ojson.Result{}, false
}

func firstGeminiNonEmptyString(obj ojson.Result, keys ...string) string {
	for _, key := range keys {
		if v := obj.Get(key); v.Type == ojson.String {
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

// geminiOpenAIToolResponseText renders a Gemini functionResponse value as OpenAI
// tool content: strings pass through as plain text, anything else as raw JSON.
func geminiOpenAIToolResponseText(value ojson.Result) string {
	if value.Type == ojson.String {
		return value.String()
	}
	return value.Raw
}

func geminiFunctionCallingConfig(root ojson.Result) ojson.Result {
	for _, path := range []string{
		"toolConfig.functionCallingConfig",
		"toolConfig.function_calling_config",
		"tool_config.function_calling_config",
		"tool_config.functionCallingConfig",
	} {
		if cfg := root.Get(path); cfg.IsObject() {
			return cfg
		}
	}
	return ojson.Result{}
}

func geminiFunctionCallThoughtSignature(part ojson.Result) string {
	for _, path := range []string{
		"thoughtSignature",
		"thought_signature",
		"functionCall.thoughtSignature",
		"functionCall.thought_signature",
		"function_call.thoughtSignature",
		"function_call.thought_signature",
		"extra_content.google.thought_signature",
	} {
		if sig := part.Get(path); sig.Exists() && sig.String() != "" {
			return sig.String()
		}
	}
	return ""
}

func explicitGeminiToolID(node ojson.Result) string {
	if id := strings.TrimSpace(node.Get("id").String()); id != "" {
		return id
	}
	if callID := strings.TrimSpace(node.Get("call_id").String()); callID != "" {
		return callID
	}
	return strings.TrimSpace(node.Get("callId").String())
}

func openAIContentPartFromGeminiInlineData(part ojson.Result) ([]byte, bool) {
	inlineData := part.Get("inlineData")
	if !inlineData.Exists() {
		inlineData = part.Get("inline_data")
	}
	if !inlineData.Exists() {
		return nil, false
	}
	mimeType := inlineData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inlineData.Get("mime_type").String()
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	data := inlineData.Get("data").String()
	if data == "" {
		return nil, false
	}
	dataURL := "data:" + mimeType + ";base64," + data
	lowerMimeType := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(lowerMimeType, "image/"):
		contentPart := []byte(`{"type":"image_url","image_url":{"url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "image_url.url", dataURL)
		return contentPart, true
	case strings.HasPrefix(lowerMimeType, "audio/"):
		contentPartDoc := ojson.NewDocString(`{"type":"input_audio","input_audio":{"data":"","format":""}}`)
		_ = contentPartDoc.Set("input_audio.data", data)
		_ = contentPartDoc.Set("input_audio.format", openAIInputAudioFormatFromMIME(mimeType))
		return contentPartDoc.Bytes(), true
	case strings.HasPrefix(lowerMimeType, "video/"):
		contentPart := []byte(`{"type":"video_url","video_url":{"url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "video_url.url", dataURL)
		return contentPart, true
	default:
		fileData := dataURL
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(data)), "data:") {
			fileData = data
		}
		contentPartDoc := ojson.NewDocString(`{"type":"file","file":{"filename":"","file_data":""}}`)
		_ = contentPartDoc.Set("file.filename", openAIFileNameFromMIME(mimeType))
		_ = contentPartDoc.Set("file.file_data", fileData)
		return contentPartDoc.Bytes(), true
	}
}

func openAIContentPartFromGeminiFileData(part ojson.Result) ([]byte, bool) {
	fileData := part.Get("fileData")
	if !fileData.Exists() {
		fileData = part.Get("file_data")
	}
	if !fileData.Exists() {
		return nil, false
	}
	fileURI := fileData.Get("fileUri").String()
	if fileURI == "" {
		fileURI = fileData.Get("file_uri").String()
	}
	// A missing URI still yields a marker below (never a silent drop); only a
	// wholly absent fileData/file_data object means "not a file part".
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	lowerMimeType := strings.ToLower(mimeType)
	// Only a present URI can back a URL part: without one the branches below
	// would emit an empty url, so fall through to the visible marker instead.
	if fileURI != "" && strings.HasPrefix(lowerMimeType, "image/") {
		contentPart := []byte(`{"type":"image_url","image_url":{"url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "image_url.url", fileURI)
		return contentPart, true
	}
	if fileURI != "" && strings.HasPrefix(lowerMimeType, "video/") {
		contentPart := []byte(`{"type":"video_url","video_url":{"url":""}}`)
		contentPart, _ = ojson.SetBytes(contentPart, "video_url.url", fileURI)
		return contentPart, true
	}
	// Any other URI attachment (documents, audio, missing URI) degrades to a
	// model-visible text marker rather than a `file` part the downstream
	// consumer cannot resolve: never silently drop the attachment.
	mimeLabel := mimeType
	if mimeLabel == "" {
		mimeLabel = "unknown type"
	}
	var marker string
	if fileURI != "" {
		marker = fmt.Sprintf("[unsupported file attachment: %s (%s) — this media type cannot be forwarded and was omitted]", fileURI, mimeLabel)
	} else {
		marker = fmt.Sprintf("[unsupported file attachment (%s) — missing file URI; the attachment was omitted]", mimeLabel)
	}
	contentPart := []byte(`{"type":"text","text":""}`)
	contentPart, _ = ojson.SetBytes(contentPart, "text", marker)
	return contentPart, true
}

func openAIInputAudioFormatFromMIME(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/wav", "audio/wave", "audio/x-wav":
		return "wav"
	case "audio/flac":
		return "flac"
	case "audio/opus", "audio/ogg":
		return "opus"
	case "audio/pcm", "audio/l16":
		return "pcm16"
	default:
		return "mp3"
	}
}

func openAIFileNameFromMIME(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "application/pdf":
		return "document.pdf"
	case "text/plain":
		return "document.txt"
	case "text/csv":
		return "document.csv"
	case "application/json":
		return "document.json"
	case "application/xml", "text/xml":
		return "document.xml"
	default:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "video/") {
			return "video"
		}
		return "document"
	}
}

func classifyGeminiRelayedToolMedia(items [][]byte) (hasImage, hasFile bool) {
	for _, item := range items {
		switch ojson.GetBytesNoCopy(item, "type").String() {
		case "image_url":
			hasImage = true
		case "file", "input_audio", "video_url":
			hasFile = true
		}
	}
	return hasImage, hasFile
}

func geminiToolResultRelayPlaceholder(items [][]byte) string {
	hasImage, hasFile := classifyGeminiRelayedToolMedia(items)
	switch {
	case hasFile && !hasImage:
		return "[Tool returned document content; the documents follow in the next user message.]"
	case hasFile && hasImage:
		return "[Tool returned media content; the attachments follow in the next user message.]"
	default:
		return "[Tool returned image content; the images follow in the next user message.]"
	}
}

func isEmptyGeminiOpenAIResponseValue(v ojson.Result) bool {
	if !v.Exists() {
		return true
	}
	if v.IsObject() {
		empty := true
		v.ForEach(func(_, _ ojson.Result) bool {
			empty = false
			return false
		})
		return empty
	}
	return strings.TrimSpace(v.Raw) == ""
}

type openAIGeminiToolRelayGroup struct {
	toolName string
	callID   string
	items    [][]byte
}

func formatGeminiToolRelayGroupLabel(toolName, callID string) string {
	switch {
	case toolName != "" && callID != "":
		return fmt.Sprintf("Tool %s (%s):", toolName, callID)
	case toolName != "":
		return fmt.Sprintf("Tool %s:", toolName)
	case callID != "":
		return fmt.Sprintf("Tool call %s:", callID)
	default:
		return "Tool:"
	}
}

func buildOpenAIGeminiToolRelayItems(groups []openAIGeminiToolRelayGroup) [][]byte {
	var allItems [][]byte
	for _, group := range groups {
		allItems = append(allItems, group.items...)
	}
	noticeDoc := ojson.NewDocString(`{"type":"text","text":""}`)
	if len(groups) == 1 {
		_ = noticeDoc.Set("text", geminiToolResultRelaySingleNoticeText(groups[0]))
		relayItems := make([][]byte, 0, len(groups[0].items)+1)
		relayItems = append(relayItems, noticeDoc.Bytes())
		relayItems = append(relayItems, groups[0].items...)
		return relayItems
	}
	_ = noticeDoc.Set("text", geminiToolResultRelayNoticeText(allItems))
	relayItems := make([][]byte, 0, len(allItems)+len(groups)+1)
	relayItems = append(relayItems, noticeDoc.Bytes())
	for _, group := range groups {
		labelDoc := ojson.NewDocString(`{"type":"text","text":""}`)
		_ = labelDoc.Set("text", formatGeminiToolRelayGroupLabel(group.toolName, group.callID))
		relayItems = append(relayItems, labelDoc.Bytes())
		relayItems = append(relayItems, group.items...)
	}
	return relayItems
}

func geminiToolResultRelayMediaKind(items [][]byte) string {
	hasImage, hasFile := classifyGeminiRelayedToolMedia(items)
	switch {
	case hasFile && !hasImage:
		return "Documents"
	case hasFile && hasImage:
		return "Media"
	default:
		return "Images"
	}
}

func geminiToolResultRelaySingleNoticeText(group openAIGeminiToolRelayGroup) string {
	kind := geminiToolResultRelayMediaKind(group.items)
	switch {
	case group.toolName != "" && group.callID != "":
		return fmt.Sprintf("%s returned by tool %s (%s):", kind, group.toolName, group.callID)
	case group.toolName != "":
		return fmt.Sprintf("%s returned by tool %s:", kind, group.toolName)
	case group.callID != "":
		return fmt.Sprintf("%s returned by tool call %s:", kind, group.callID)
	default:
		return kind + " returned by the preceding tool call(s):"
	}
}

func geminiToolResultRelayNoticeText(items [][]byte) string {
	return geminiToolResultRelayMediaKind(items) + " returned by the preceding tool call(s):"
}
