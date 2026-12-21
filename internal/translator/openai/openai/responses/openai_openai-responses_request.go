package responses

import (
	"net/url"
	"strings"

	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertOpenAIResponsesRequestToOpenAIChatCompletions converts OpenAI responses format to OpenAI chat completions format.
// It transforms the OpenAI responses API format (with instructions and input array) into the standard
// OpenAI chat completions format (with messages array and system content).
//
// The conversion handles:
// 1. Model name and streaming configuration
// 2. Instructions to system message conversion
// 3. Input array to messages array transformation
// 4. Tool definitions and tool choice conversion
// 5. Function calls and function results handling
// 6. Generation parameters mapping (max_tokens, reasoning, etc.)
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data in OpenAI responses format
//   - stream: A boolean indicating if the request is for a streaming response
//
// Returns:
//   - []byte: The transformed request data in OpenAI chat completions format
func ConvertOpenAIResponsesRequestToOpenAIChatCompletions(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToOpenAIChatCompletions(modelName, inputRawJSON, stream)

}

// convertOpenAIResponsesRequestToOpenAIChatCompletions also reports a file or
// audio part Chat Completions cannot receive when it leaves a user turn with
// nothing to send.
func convertOpenAIResponsesRequestToOpenAIChatCompletions(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	rawJSON := inputRawJSON
	var drops translatorcommon.UserTurnDrops
	var toolOutputErr error
	// Base OpenAI chat completions template with default values
	out := []byte(`{"model":"","messages":[],"stream":false}`)

	root := gjson.ParseBytes(rawJSON)
	toolIndex := newResponsesToolIndex(root)

	messages := make([][]byte, 0)
	appendMessage := func(message []byte) {
		messages = append(messages, message)
	}

	// Set model name
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Set stream configuration
	out, _ = sjson.SetBytes(out, "stream", stream)

	// Map Responses text format to Chat Completions response format.
	if textFormat := root.Get("text.format"); textFormat.Exists() {
		if responseFormat := convertResponsesTextFormatToChatResponseFormat(textFormat); len(responseFormat) > 0 {
			out, _ = sjson.SetRawBytes(out, "response_format", responseFormat)
		}
	}

	// Map generation parameters from responses format to chat completions format
	if maxTokens := root.Get("max_output_tokens"); maxTokens.Exists() {
		if maxTokens.Raw != "" {
			out, _ = sjson.SetRawBytes(out, "max_tokens", []byte(maxTokens.Raw))
		} else {
			out, _ = sjson.SetBytes(out, "max_tokens", maxTokens.Value())
		}
	}

	// Convert instructions to system message
	if instructions := root.Get("instructions"); instructions.Exists() {
		systemMessage := []byte(`{"role":"system","content":""}`)
		systemMessage, _ = sjson.SetBytes(systemMessage, "content", instructions.String())
		appendMessage(systemMessage)
	}

	duplicateOutputIDs := make(map[string]struct{})

	// Convert input array to messages
	if input := root.Get("input"); input.Exists() && input.IsArray() {
		rawInputArray := toolIndex.toolSearchHistory(toolIndex.shellHistory(input.Array()))
		explicitOutputCounts := make(map[string]int)
		missingIDOutputsCount := 0
		for _, item := range rawInputArray {
			itemType := item.Get("type").String()
			if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
				id := translatorcommon.ExtractResponsesCallID(item)
				if id != "" {
					explicitOutputCounts[id]++
				} else {
					missingIDOutputsCount++
				}
			}
		}

		unclaimedCalls := make(map[string]bool)
		for _, item := range rawInputArray {
			itemType := item.Get("type").String()
			if itemType == "function_call" || itemType == "custom_tool_call" {
				id := translatorcommon.ExtractResponsesCallID(item)
				if id != "" && explicitOutputCounts[id] == 0 {
					unclaimedCalls[id] = true
				}
			}
		}

		inputItems := translatorcommon.NormalizeResponsesToolCallOutputs(rawInputArray)
		if missingIDOutputsCount > 1 || (missingIDOutputsCount > 0 && len(unclaimedCalls) > 1) {
			for idx, item := range inputItems {
				itemType := item.Get("type").String()
				if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
					if idx < len(rawInputArray) && translatorcommon.ExtractResponsesCallID(rawInputArray[idx]) == "" {
						raw := []byte(item.Raw)
						raw, _ = sjson.DeleteBytes(raw, "call_id")
						raw, _ = sjson.DeleteBytes(raw, "tool_call_id")
						raw, _ = sjson.DeleteBytes(raw, "callId")
						inputItems[idx] = gjson.ParseBytes(raw)
					}
				}
			}
		}

		hasReasoningInSession := false
		if effortRes := root.Get("reasoning.effort"); effortRes.Exists() {
			effort := strings.ToLower(strings.TrimSpace(effortRes.String()))
			if effort != "" && effort != "none" && effort != "0" && effort != "false" {
				hasReasoningInSession = true
			}
		} else if effortRes := root.Get("reasoning_effort"); effortRes.Exists() {
			effort := strings.ToLower(strings.TrimSpace(effortRes.String()))
			if effort != "" && effort != "none" && effort != "0" && effort != "false" {
				hasReasoningInSession = true
			}
		} else if reasoningObj := root.Get("reasoning"); reasoningObj.Exists() {
			reasoningRaw := strings.ToLower(strings.TrimSpace(reasoningObj.String()))
			if reasoningRaw != "" && reasoningRaw != "none" && reasoningRaw != "false" && reasoningRaw != "{}" {
				hasReasoningInSession = true
			}
		}
		if !hasReasoningInSession {
			for _, item := range rawInputArray {
				itemType := item.Get("type").String()
				if itemType == "reasoning" || item.Get("reasoning_content").Exists() {
					hasReasoningInSession = true
					break
				}
			}
		}

		pendingToolCalls := make([]interface{}, 0)
		pendingToolCallIDs := make([]string, 0)
		pendingReasoningContent := ""
		latestReasoningContent := ""
		awaitingToolOutputs := make(map[string]struct{})
		outputCounts := make(map[string]int)
		mergeableAssistantIndex := -1
		var pendingToolFileParts [][]byte

		fallbackToolReasoning := func() string {
			if latestReasoningContent != "" {
				return latestReasoningContent
			}
			if hasReasoningInSession {
				return "[reasoning unavailable]"
			}
			return ""
		}

		takePendingReasoningContent := func() string {
			reasoningContent := pendingReasoningContent
			pendingReasoningContent = ""
			return reasoningContent
		}
		flushPendingToolCalls := func() {
			if len(pendingToolCalls) == 0 {
				return
			}

			reasoningContent := takePendingReasoningContent()
			mergedIntoAssistant := false
			if mergeableAssistantIndex >= 0 && mergeableAssistantIndex == len(messages)-1 {
				assistantMessage := gjson.ParseBytes(messages[mergeableAssistantIndex])
				if assistantMessage.Get("role").String() == "assistant" && !assistantMessage.Get("tool_calls").Exists() {
					updatedMessage, _ := sjson.SetBytes(messages[mergeableAssistantIndex], "tool_calls", pendingToolCalls)
					combinedReasoning := combineOpenAIResponsesReasoning(assistantMessage.Get("reasoning_content").String(), reasoningContent)
					if combinedReasoning != "" {
						updatedMessage, _ = sjson.SetBytes(updatedMessage, "reasoning_content", combinedReasoning)
						if isUsableResponsesReasoning(combinedReasoning) {
							latestReasoningContent = combinedReasoning
						}
					} else if fallback := fallbackToolReasoning(); fallback != "" {
						updatedMessage, _ = sjson.SetBytes(updatedMessage, "reasoning_content", fallback)
					}
					messages[mergeableAssistantIndex] = updatedMessage
					mergedIntoAssistant = true
				}
			}
			if !mergedIntoAssistant {
				assistantMessage := []byte(`{"role":"assistant","tool_calls":[]}`)
				assistantMessage, _ = sjson.SetBytes(assistantMessage, "tool_calls", pendingToolCalls)
				if reasoningContent != "" {
					assistantMessage, _ = sjson.SetBytes(assistantMessage, "reasoning_content", reasoningContent)
					if isUsableResponsesReasoning(reasoningContent) {
						latestReasoningContent = reasoningContent
					}
				} else if fallback := fallbackToolReasoning(); fallback != "" {
					assistantMessage, _ = sjson.SetBytes(assistantMessage, "reasoning_content", fallback)
				}
				appendMessage(assistantMessage)
			}
			for _, id := range pendingToolCallIDs {
				trimmed := strings.TrimSpace(id)
				if trimmed == "" {
					continue
				}
				awaitingToolOutputs[trimmed] = struct{}{}
			}
			pendingToolCalls = pendingToolCalls[:0]
			pendingToolCallIDs = pendingToolCallIDs[:0]
			mergeableAssistantIndex = -1
		}
		appendRegularMessage := func(message []byte) int {
			appendMessage(message)
			return len(messages) - 1
		}
		flushPendingToolFileParts := func() {
			if len(pendingToolFileParts) == 0 {
				return
			}
			notice := []byte(`{"type":"text","text":""}`)
			notice, _ = sjson.SetBytes(notice, "text", responsesToolResultRelayNotice(pendingToolFileParts))
			parts := make([][]byte, 0, len(pendingToolFileParts)+1)
			parts = append(parts, notice)
			parts = append(parts, pendingToolFileParts...)
			user := translatorcommon.SetRawArrayItems([]byte(`{"role":"user","content":[]}`), "content", parts)
			appendRegularMessage(user)
			pendingToolFileParts = nil
		}
		appendPendingReasoningMessage := func() {
			reasoningContent := takePendingReasoningContent()
			if reasoningContent == "" {
				return
			}
			if isUsableResponsesReasoning(reasoningContent) {
				latestReasoningContent = reasoningContent
			}
			message := []byte(`{"role":"assistant","content":"","reasoning_content":""}`)
			message, _ = sjson.SetBytes(message, "reasoning_content", reasoningContent)
			appendRegularMessage(message)
		}

		for _, item := range inputItems {
			itemType := item.Get("type").String()
			if itemType == "" && item.Get("role").String() != "" {
				itemType = "message"
			}
			if itemType != "function_call" && itemType != "custom_tool_call" {
				flushPendingToolCalls()
			}
			if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
				flushPendingToolFileParts()
			}

			switch itemType {
			case "message", "":
				// Handle regular message conversion
				role := item.Get("role").String()
				// Chat Completions supports developer messages. Preserve their role and
				// position so mid-session instructions retain their original authority.
				// Only real user turns participate in unsupported-content refusal.
				isUserTurn := role == "user"
				mergeableAssistantIndex = -1
				if role != "assistant" {
					appendPendingReasoningMessage()
					latestReasoningContent = ""
				}
				message := []byte(`{"role":"","content":[]}`)
				message, _ = sjson.SetBytes(message, "role", role)

				if content := item.Get("content"); content.Exists() && content.IsArray() {
					var contentItems [][]byte
					// Counts the parts this turn really sends; an empty text part does not.
					turnSendable := 0
					content.ForEach(func(_, contentItem gjson.Result) bool {
						contentType := contentItem.Get("type").String()
						if contentType == "" {
							contentType = "input_text"
						}

						switch contentType {
						case "input_text", "output_text":
							text := contentItem.Get("text").String()
							contentPart := []byte(`{"type":"text","text":""}`)
							contentPart, _ = sjson.SetBytes(contentPart, "text", text)
							contentItems = append(contentItems, contentPart)
							if text != "" {
								turnSendable++
							}
						case "input_video", "video_url":
							contentPart := []byte(`{"type":"video_url","video_url":{}}`)
							videoURL := contentItem.Get("video_url")
							if videoURL.IsObject() {
								contentPart, _ = sjson.SetRawBytes(contentPart, "video_url", []byte(videoURL.Raw))
							} else if videoURL.Exists() {
								contentPart, _ = sjson.SetRawBytes(contentPart, "video_url.url", []byte(videoURL.Raw))
							}
							if processing := contentItem.Get("processing"); processing.Exists() {
								contentPart, _ = sjson.SetRawBytes(contentPart, "video_url.processing", []byte(processing.Raw))
							}
							// Preserve malformed video parts for upstream validation instead of
							// silently turning a video request into a text-only request.
							contentItems = append(contentItems, contentPart)
							turnSendable++
						case "input_image":
							imageURL := contentItem.Get("image_url").String()
							contentPart := []byte(`{"type":"image_url","image_url":{"url":""}}`)
							contentPart, _ = sjson.SetBytes(contentPart, "image_url.url", imageURL)
							if detail, ok := normalizeChatImageDetail(contentItem.Get("detail")); ok && detail != "" {
								contentPart, _ = sjson.SetBytes(contentPart, "image_url.detail", detail)
							}
							contentItems = append(contentItems, contentPart)
							turnSendable++
						case "input_file":
							if contentPart, ok := responsesInputFileToChatPart(contentItem); ok {
								contentItems = append(contentItems, contentPart)
								turnSendable++
							} else if isUserTurn {
								// Chat Completions takes a file id or inline bytes only.
								drops.Drop(contentType)
							}
						case "input_audio":
							if contentPart, ok := responsesInputAudioToChatPart(contentItem); ok {
								contentItems = append(contentItems, contentPart)
								turnSendable++
							} else if isUserTurn {
								drops.Drop(contentType)
							}
						}
						return true
					})
					if isUserTurn {
						drops.EndTurn(turnSendable)
					}
					message = translatorcommon.SetRawArrayItems(message, "content", contentItems)
				} else if content.Type == gjson.String {
					message, _ = sjson.SetBytes(message, "content", content.String())
				}

				if role == "assistant" {
					reasoningContent := combineOpenAIResponsesReasoning(takePendingReasoningContent(), item.Get("reasoning_content").String())
					if reasoningContent != "" {
						message, _ = sjson.SetBytes(message, "reasoning_content", reasoningContent)
						if isUsableResponsesReasoning(reasoningContent) {
							latestReasoningContent = reasoningContent
						}
					}
				}

				messageIndex := appendRegularMessage(message)
				if role == "assistant" {
					mergeableAssistantIndex = messageIndex
				}

			case "reasoning":
				reasoningContent := collectOpenAIResponsesReasoningContent(item)
				pendingReasoningContent = combineOpenAIResponsesReasoning(pendingReasoningContent, reasoningContent)
				if isUsableResponsesReasoning(reasoningContent) {
					latestReasoningContent = reasoningContent
				}

			case "function_call":
				rc := item.Get("reasoning_content").String()
				pendingReasoningContent = combineOpenAIResponsesReasoning(pendingReasoningContent, rc)
				if isUsableResponsesReasoning(rc) {
					latestReasoningContent = rc
				}
				// Buffer consecutive function calls and emit them as one assistant message.
				toolCall := []byte(`{"id":"","type":"function","function":{"name":"","arguments":"{}"}}`)

				if callId := translatorcommon.ExtractResponsesCallID(item); callId != "" {
					toolCall, _ = sjson.SetBytes(toolCall, "id", callId)
				}

				if name := item.Get("name"); name.Exists() {
					functionName := name.String()
					if namespace := strings.TrimSpace(item.Get("namespace").String()); namespace != "" {
						functionName = toolIndex.namespaceName(namespace, functionName)
					} else {
						functionName = toolIndex.canonicalName(functionName)
					}
					toolCall, _ = sjson.SetBytes(toolCall, "function.name", functionName)
				}

				if arguments := item.Get("arguments"); arguments.Exists() && strings.TrimSpace(arguments.String()) != "" {
					toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", arguments.String())
				}
				pendingToolCalls = append(pendingToolCalls, gjson.ParseBytes(toolCall).Value())
				if callID := translatorcommon.ExtractResponsesCallID(item); callID != "" {
					pendingToolCallIDs = append(pendingToolCallIDs, callID)
				}

			case "function_call_output":
				mergeableAssistantIndex = -1
				callID := translatorcommon.ExtractResponsesCallID(item)
				if callID != "" {
					outputCounts[callID]++
					if outputCounts[callID] > 1 {
						duplicateOutputIDs[callID] = struct{}{}
					}
				}
				if _, awaiting := awaitingToolOutputs[callID]; !awaiting {
					// Orphan outputs (empty call_id or no matching assistant
					// tool_calls, e.g. Codex send_message_to_thread cards) must
					// not become tool messages. Emit as user text instead.
					if errStandalone := appendStandaloneResponsesToolOutputAsUser(item.Get("output"), setFunctionCallOutputContent, appendRegularMessage); errStandalone != nil && toolOutputErr == nil {
						toolOutputErr = errStandalone
					}
				} else {
					toolMessage := []byte(`{"role":"tool","tool_call_id":"","content":""}`)
					toolMessage, _ = sjson.SetBytes(toolMessage, "tool_call_id", callID)
					delete(awaitingToolOutputs, callID)
					if output := item.Get("output"); output.Exists() {
						var fileParts [][]byte
						var errToolOut error
						toolMessage, fileParts, errToolOut = setFunctionCallOutputContent(toolMessage, output, true)
						if errToolOut != nil && toolOutputErr == nil {
							toolOutputErr = errToolOut
						}
						if len(fileParts) > 0 {
							pendingToolFileParts = append(pendingToolFileParts, fileParts...)
						}
					}
					appendMessage(toolMessage)
					if len(awaitingToolOutputs) == 0 {
						flushPendingToolFileParts()
					}
				}

			case "custom_tool_call":
				rc := item.Get("reasoning_content").String()
				pendingReasoningContent = combineOpenAIResponsesReasoning(pendingReasoningContent, rc)
				if isUsableResponsesReasoning(rc) {
					latestReasoningContent = rc
				}
				// Codex freeform tool call replay: wrap the raw input so it
				// matches the {"input": string} function shape used when
				// converting custom tool definitions.
				toolCall := []byte(`{"id":"","type":"function","function":{"name":"","arguments":""}}`)
				toolCall, _ = sjson.SetBytes(toolCall, "id", translatorcommon.ExtractResponsesCallID(item))
				functionName := item.Get("name").String()
				if namespace := item.Get("namespace").String(); namespace != "" {
					functionName = toolIndex.namespaceName(namespace, functionName)
				} else {
					functionName = toolIndex.canonicalName(functionName)
				}
				toolCall, _ = sjson.SetBytes(toolCall, "function.name", functionName)
				wrappedArgs, _ := sjson.SetBytes([]byte(`{"input":""}`), "input", item.Get("input").String())
				toolCall, _ = sjson.SetBytes(toolCall, "function.arguments", string(wrappedArgs))
				pendingToolCalls = append(pendingToolCalls, gjson.ParseBytes(toolCall).Value())
				if callID := translatorcommon.ExtractResponsesCallID(item); callID != "" {
					pendingToolCallIDs = append(pendingToolCallIDs, callID)
				}

			case "custom_tool_call_output":
				mergeableAssistantIndex = -1
				callID := translatorcommon.ExtractResponsesCallID(item)
				if callID != "" {
					outputCounts[callID]++
					if outputCounts[callID] > 1 {
						duplicateOutputIDs[callID] = struct{}{}
					}
				}
				if _, awaiting := awaitingToolOutputs[callID]; !awaiting {
					if errStandalone := appendStandaloneResponsesToolOutputAsUser(item.Get("output"), setCustomToolCallOutputContent, appendRegularMessage); errStandalone != nil && toolOutputErr == nil {
						toolOutputErr = errStandalone
					}
				} else {
					toolMessage := []byte(`{"role":"tool","tool_call_id":"","content":""}`)
					toolMessage, _ = sjson.SetBytes(toolMessage, "tool_call_id", callID)
					delete(awaitingToolOutputs, callID)
					if output := item.Get("output"); output.Exists() {
						var fileParts [][]byte
						var errToolOut error
						toolMessage, fileParts, errToolOut = setCustomToolCallOutputContent(toolMessage, output, true)
						if errToolOut != nil && toolOutputErr == nil {
							toolOutputErr = errToolOut
						}
						if len(fileParts) > 0 {
							pendingToolFileParts = append(pendingToolFileParts, fileParts...)
						}
					}
					appendMessage(toolMessage)
					if len(awaitingToolOutputs) == 0 {
						flushPendingToolFileParts()
					}
				}

			default:
				mergeableAssistantIndex = -1
			}

		}
		flushPendingToolCalls()
		flushPendingToolFileParts()
		appendPendingReasoningMessage()
	} else if input.Type == gjson.String {
		msg := []byte(`{}`)
		msg, _ = sjson.SetBytes(msg, "role", "user")
		msg, _ = sjson.SetBytes(msg, "content", input.String())
		appendMessage(msg)
	}

	if len(messages) > 0 {
		var extraAmbiguous []string
		for id := range duplicateOutputIDs {
			extraAmbiguous = append(extraAmbiguous, id)
		}
		messages = translatorcommon.AlignOpenAIToolCallMessages(messages, extraAmbiguous...)
		out, _ = sjson.SetRawBytes(out, "messages", translatorcommon.JoinRawArray(messages))
	}

	// Convert tools from responses format to chat completions format.
	// Codex Desktop (Responses Lite) delivers tool definitions through an
	// "additional_tools" input item instead of the top-level "tools" field,
	// so merge both sources.
	var chatCompletionsTools []interface{}
	for _, chatTool := range toolIndex.chatTools() {
		chatCompletionsTools = append(chatCompletionsTools, gjson.ParseBytes(chatTool).Value())
	}
	if len(chatCompletionsTools) > 0 {
		out, _ = sjson.SetBytes(out, "tools", chatCompletionsTools)
		if parallelToolCalls := root.Get("parallel_tool_calls"); parallelToolCalls.Exists() {
			out, _ = sjson.SetBytes(out, "parallel_tool_calls", parallelToolCalls.Bool())
		}
		if toolChoice := root.Get("tool_choice"); toolChoice.Exists() {
			out, _ = sjson.SetRawBytes(out, "tool_choice", convertResponsesToolChoiceWithIndex(toolChoice, toolIndex))
		}
	}

	if reasoningEffort := root.Get("reasoning.effort"); reasoningEffort.Exists() {
		effort := strings.ToLower(strings.TrimSpace(reasoningEffort.String()))
		if effort != "" {
			out, _ = sjson.SetBytes(out, "reasoning_effort", effort)
		}
	}

	if errDrops := drops.Err(); errDrops != nil {
		return out, errDrops
	}
	return out, toolOutputErr
}

// responsesInputFileToChatPart maps a Responses input_file part onto a Chat
// Completions file part. It reports false when the part carries neither a file
// id nor inline bytes, because Chat Completions has no field for a bare url.
func responsesInputFileToChatPart(contentItem gjson.Result) ([]byte, bool) {
	fileID := contentItem.Get("file_id").String()
	fileData := contentItem.Get("file_data").String()
	if fileID == "" && fileData == "" {
		return nil, false
	}
	part := []byte(`{"type":"file","file":{}}`)
	if fileID != "" {
		part, _ = sjson.SetBytes(part, "file.file_id", fileID)
	}
	if fileData != "" {
		part, _ = sjson.SetBytes(part, "file.file_data", fileData)
	}
	if filename := contentItem.Get("filename").String(); filename != "" {
		part, _ = sjson.SetBytes(part, "file.filename", filename)
	}
	return part, true
}

// responsesInputAudioToChatPart maps a Responses input_audio part onto a Chat
// Completions input_audio part. It reports false when the part has no bytes.
func responsesInputAudioToChatPart(contentItem gjson.Result) ([]byte, bool) {
	audio := contentItem.Get("input_audio")
	data := audio.Get("data").String()
	if data == "" {
		data = contentItem.Get("data").String()
	}
	if data == "" {
		return nil, false
	}
	format := audio.Get("format").String()
	if format == "" {
		format = contentItem.Get("format").String()
	}
	part := []byte(`{"type":"input_audio","input_audio":{"data":""}}`)
	part, _ = sjson.SetBytes(part, "input_audio.data", data)
	if format != "" {
		part, _ = sjson.SetBytes(part, "input_audio.format", format)
	}
	return part, true
}

func convertResponsesToolChoiceWithIndex(toolChoice gjson.Result, toolIndex *responsesToolIndex) []byte {
	if !toolChoice.IsObject() {
		return []byte(toolChoice.Raw)
	}

	choiceType := toolChoice.Get("type").String()
	if choiceType == "shell" {
		if name := toolIndex.shellName(); name != "" {
			converted, _ := sjson.SetBytes([]byte(`{"type":"function","function":{}}`), "function.name", name)
			return converted
		}
	}
	if choiceType == util.ResponsesToolSearchType {
		if name := toolIndex.toolSearchName(); name != "" {
			converted, _ := sjson.SetBytes([]byte(`{"type":"function","function":{}}`), "function.name", name)
			return converted
		}
	}
	if choiceType != "function" && choiceType != "custom" {
		return []byte(toolChoice.Raw)
	}

	name := toolChoice.Get("function.name").String()
	if name == "" {
		name = toolChoice.Get("custom.name").String()
	}
	if name == "" {
		name = toolChoice.Get("name").String()
	}
	if name == "" {
		return []byte(toolChoice.Raw)
	}

	namespace := strings.TrimSpace(toolChoice.Get("namespace").String())
	if namespace == "" {
		namespace = strings.TrimSpace(toolChoice.Get("function.namespace").String())
	}
	if namespace == "" {
		namespace = strings.TrimSpace(toolChoice.Get("custom.namespace").String())
	}
	if namespace != "" {
		name = toolIndex.namespaceName(namespace, name)
	} else {
		name = toolIndex.canonicalName(name)
	}

	converted := []byte(`{"type":"function","function":{"name":""}}`)
	converted, _ = sjson.SetBytes(converted, "function.name", name)
	return converted
}

func convertResponsesTextFormatToChatResponseFormat(textFormat gjson.Result) []byte {
	formatType := textFormat.Get("type").String()
	switch formatType {
	case "text", "json_object":
		responseFormat := []byte(`{"type":""}`)
		responseFormat, _ = sjson.SetBytes(responseFormat, "type", formatType)
		return responseFormat
	case "json_schema":
		responseFormat := []byte(`{"type":"json_schema","json_schema":{}}`)
		for _, field := range []string{"name", "description", "strict"} {
			if value := textFormat.Get(field); value.Exists() {
				responseFormat, _ = sjson.SetBytes(responseFormat, "json_schema."+field, value.Value())
			}
		}
		if schema := textFormat.Get("schema"); schema.Exists() {
			responseFormat, _ = sjson.SetRawBytes(responseFormat, "json_schema.schema", []byte(schema.Raw))
		}
		return responseFormat
	default:
		return nil
	}
}

func appendStandaloneResponsesToolOutputAsUser(output gjson.Result, setContent func([]byte, gjson.Result, bool) ([]byte, [][]byte, error), appendMessage func([]byte) int) error {
	userMessage := []byte(`{"role":"user","content":""}`)
	if output.Exists() {
		var errSet error
		userMessage, _, errSet = setContent(userMessage, output, false)
		if errSet != nil {
			return errSet
		}
	}
	content := gjson.GetBytes(userMessage, "content")
	if !content.Exists() {
		return nil
	}
	if content.Type == gjson.String && strings.TrimSpace(content.String()) == "" {
		return nil
	}
	if content.IsArray() && !content.Get("0").Exists() {
		return nil
	}
	appendMessage(userMessage)
	return nil
}

func setFunctionCallOutputContent(toolMessage []byte, output gjson.Result, separateFiles bool) ([]byte, [][]byte, error) {
	if output.Type == gjson.String {
		// A JSON string is the tool's own data (for example a directory
		// listing or a file entry). Only a stringified array of valid text and
		// image parts is converted; everything else reaches the model verbatim.
		if items, ok := parseStringifiedChatToolImageParts(output.String()); ok {
			if separateFiles {
				return relayChatToolOutputImages(toolMessage, items)
			}
			contentItems := make([][]byte, 0, len(items))
			for _, item := range items {
				contentItems = append(contentItems, chatToolOutputContentPart(item))
			}
			return translatorcommon.SetRawArrayItems(toolMessage, "content", contentItems), nil, nil
		}
		toolMessage, _ = sjson.SetBytes(toolMessage, "content", output.String())
		return toolMessage, nil, nil
	}

	items, hasImage, hasFile, invalidTextOrImage, badImageType, unsupportedType := inspectChatToolOutputParts(output)
	if unsupportedType != "" {
		return toolMessage, nil, &translatorcommon.UnsupportedPartError{Type: unsupportedType}
	}
	if hasFile || (output.IsObject() && hasImage) {
		if badImageType != "" {
			return toolMessage, nil, &translatorcommon.UnsupportedPartError{Type: badImageType}
		}
		var toolItems [][]byte
		var userMediaItems [][]byte
		var textParts []string
		for _, item := range items {
			switch item.Get("type").String() {
			case "input_file", "file":
				if filePart, ok := chatToolOutputFilePart(item); ok {
					if separateFiles {
						userMediaItems = append(userMediaItems, filePart)
					} else {
						toolItems = append(toolItems, filePart)
					}
				}
			case "image_url", "input_image":
				if _, _, ok := chatToolOutputImageFields(item); ok {
					imgPart := chatToolOutputContentPart(item)
					if separateFiles {
						userMediaItems = append(userMediaItems, imgPart)
					} else {
						toolItems = append(toolItems, imgPart)
					}
				}
			case "text", "input_text", "output_text":
				if item.Get("text").Type == gjson.String {
					txt := item.Get("text").String()
					textParts = append(textParts, txt)
					toolItems = append(toolItems, chatToolOutputContentPart(item))
				} else {
					fallback := chatToolOutputFallbackPart(item)
					textParts = append(textParts, gjson.GetBytes(fallback, "text").String())
					toolItems = append(toolItems, fallback)
				}
			default:
				fallback := chatToolOutputFallbackPart(item)
				textParts = append(textParts, gjson.GetBytes(fallback, "text").String())
				toolItems = append(toolItems, fallback)
			}
		}
		if separateFiles {
			if strings.TrimSpace(strings.Join(textParts, "")) == "" {
				toolMessage, _ = sjson.SetBytes(toolMessage, "content", responsesToolResultRelayPlaceholder(userMediaItems))
			} else {
				toolMessage, _ = sjson.SetBytes(toolMessage, "content", strings.Join(textParts, "\n"))
			}
			return toolMessage, userMediaItems, nil
		}
		return translatorcommon.SetRawArrayItems(toolMessage, "content", toolItems), nil, nil
	}
	if output.IsObject() && badImageType != "" {
		return toolMessage, nil, &translatorcommon.UnsupportedPartError{Type: badImageType}
	}
	if hasImage && !invalidTextOrImage {
		if separateFiles {
			return relayChatToolOutputImages(toolMessage, items)
		}
		contentItems := make([][]byte, 0, len(items))
		for _, item := range items {
			contentItems = append(contentItems, chatToolOutputContentPart(item))
		}
		return translatorcommon.SetRawArrayItems(toolMessage, "content", contentItems), nil, nil
	}

	toolMessage, _ = sjson.SetBytes(toolMessage, "content", output.String())
	return toolMessage, nil, nil
}

// Chat Completions tool messages carry text only, so tool-output media is
// relayed to a follow-up user message that starts with one of these notices.
// The text-only compatibility normalizer recognizes the same strings.
const (
	responsesToolResultImagePlaceholder    = "[Tool returned image content; the images follow in the next user message.]"
	responsesToolResultImageRelayNotice    = "Images returned by the preceding tool call(s):"
	responsesToolResultDocumentPlaceholder = "[Tool returned document content; the documents follow in the next user message.]"
	responsesToolResultDocumentRelayNotice = "Documents returned by the preceding tool call(s):"
	responsesToolResultMediaPlaceholder    = "[Tool returned media content; the attachments follow in the next user message.]"
	responsesToolResultMediaRelayNotice    = "Media returned by the preceding tool call(s):"
)

func classifyResponsesRelayedToolMedia(items [][]byte) (hasImage, hasFile bool) {
	for _, item := range items {
		switch gjson.GetBytes(item, "type").String() {
		case "file":
			hasFile = true
		case "image_url":
			hasImage = true
		}
	}
	return hasImage, hasFile
}

func responsesToolResultRelayPlaceholder(items [][]byte) string {
	hasImage, hasFile := classifyResponsesRelayedToolMedia(items)
	switch {
	case hasFile && !hasImage:
		return responsesToolResultDocumentPlaceholder
	case hasFile && hasImage:
		return responsesToolResultMediaPlaceholder
	default:
		return responsesToolResultImagePlaceholder
	}
}

func responsesToolResultRelayNotice(items [][]byte) string {
	hasImage, hasFile := classifyResponsesRelayedToolMedia(items)
	switch {
	case hasFile && !hasImage:
		return responsesToolResultDocumentRelayNotice
	case hasFile && hasImage:
		return responsesToolResultMediaRelayNotice
	default:
		return responsesToolResultImageRelayNotice
	}
}

// relayChatToolOutputImages keeps the tool message string-only: text parts stay
// on the tool message and image parts are returned for the follow-up user message.
func relayChatToolOutputImages(toolMessage []byte, items []gjson.Result) ([]byte, [][]byte, error) {
	var textParts []string
	var mediaItems [][]byte
	for _, item := range items {
		switch item.Get("type").String() {
		case "image_url", "input_image":
			mediaItems = append(mediaItems, chatToolOutputContentPart(item))
		default:
			part := chatToolOutputContentPart(item)
			textParts = append(textParts, gjson.GetBytes(part, "text").String())
		}
	}
	text := strings.Join(textParts, "\n")
	if strings.TrimSpace(text) == "" {
		text = responsesToolResultRelayPlaceholder(mediaItems)
	}
	toolMessage, _ = sjson.SetBytes(toolMessage, "content", text)
	return toolMessage, mediaItems, nil
}

func setCustomToolCallOutputContent(toolMessage []byte, output gjson.Result, separateFiles bool) ([]byte, [][]byte, error) {
	if output.Type == gjson.String {
		return setFunctionCallOutputContent(toolMessage, output, separateFiles)
	}
	_, hasImage, hasFile, invalidTextOrImage, badImageType, unsupportedType := inspectChatToolOutputParts(output)
	if unsupportedType != "" {
		return toolMessage, nil, &translatorcommon.UnsupportedPartError{Type: unsupportedType}
	}
	if hasFile || (output.IsObject() && (hasImage || badImageType != "")) || (hasImage && !invalidTextOrImage) {
		return setFunctionCallOutputContent(toolMessage, output, separateFiles)
	}

	toolMessage, _ = sjson.SetBytes(toolMessage, "content", responsesToolOutputText(output))
	return toolMessage, nil, nil
}

// parseStringifiedChatToolImageParts unwraps a JSON-encoded string only when it
// is a non-empty array whose elements are all valid text or image content parts
// with at least one usable image. Any other JSON string (such as directory
// listings, file/audio/video records, or mixed arrays) stays plain text.
func parseStringifiedChatToolImageParts(raw string) ([]gjson.Result, bool) {
	trimmed := strings.Trim(raw, " \t\r\n")
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' || !gjson.Valid(raw) {
		return nil, false
	}
	parsed := gjson.Parse(raw)
	if !parsed.IsArray() {
		return nil, false
	}
	items := parsed.Array()
	if len(items) == 0 {
		return nil, false
	}
	hasImage := false
	for _, item := range items {
		if !item.IsObject() {
			return nil, false
		}
		itemType := item.Get("type")
		if itemType.Type != gjson.String {
			return nil, false
		}
		switch itemType.String() {
		case "text", "input_text", "output_text":
			if item.Get("text").Type != gjson.String {
				return nil, false
			}
		case "image_url", "input_image":
			if !isStrictStringifiedChatToolImagePart(item) {
				return nil, false
			}
			hasImage = true
		default:
			return nil, false
		}
	}
	return items, hasImage
}

func isStrictStringifiedChatToolImagePart(item gjson.Result) bool {
	imageURL, detail, ok := chatToolOutputImageFields(item)
	if !ok || !isUsableStringifiedChatImageURL(imageURL) {
		return false
	}
	var detailValue gjson.Result
	switch item.Get("type").String() {
	case "image_url":
		detailValue = item.Get("image_url.detail")
	case "input_image":
		detailValue = item.Get("detail")
	default:
		return false
	}
	if detailValue.Exists() && detail == "" {
		return false
	}
	return true
}

func isUsableStringifiedChatImageURL(rawURL string) bool {
	if rawURL == "" || strings.ContainsAny(rawURL, " \t\r\n") {
		return false
	}
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "data:") {
		header, payload, ok := strings.Cut(rawURL[len("data:"):], ",")
		if !ok || strings.TrimSpace(payload) == "" {
			return false
		}
		mediaType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(header)), ";")
		return strings.HasPrefix(mediaType, "image/") && len(mediaType) > len("image/")
	}
	parsed, errParse := url.Parse(rawURL)
	if errParse != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	return (scheme == "http" || scheme == "https") && parsed.Hostname() != ""
}

func chatToolOutputContentPart(item gjson.Result) []byte {
	itemType := item.Get("type").String()
	switch itemType {
	case "text", "input_text", "output_text":
		part := []byte(`{"type":"text","text":""}`)
		part, _ = sjson.SetBytes(part, "text", item.Get("text").String())
		return part
	case "image_url", "input_image":
		imageURL, detail, ok := chatToolOutputImageFields(item)
		if !ok {
			return chatToolOutputFallbackPart(item)
		}
		part := []byte(`{"type":"image_url","image_url":{"url":""}}`)
		part, _ = sjson.SetBytes(part, "image_url.url", imageURL)
		if detail != "" {
			part, _ = sjson.SetBytes(part, "image_url.detail", detail)
		}
		return part
	case "input_file", "file":
		if filePart, ok := chatToolOutputFilePart(item); ok {
			return filePart
		}
		return chatToolOutputFallbackPart(item)
	default:
		return chatToolOutputFallbackPart(item)
	}
}

func chatToolOutputFilePart(item gjson.Result) ([]byte, bool) {
	if item.Get("type").String() == "file" && item.Get("file").IsObject() {
		return responsesInputFileToChatPart(item.Get("file"))
	}
	return responsesInputFileToChatPart(item)
}

func isChatToolOutputPartObject(content gjson.Result) bool {
	if !content.IsObject() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(content.Get("type").String())) {
	case "input_text", "output_text", "image_url", "input_image", "input_file", "file", "input_audio", "audio", "input_video", "video":
		return true
	case "text":
		return content.Get("text").Type == gjson.String
	default:
		return false
	}
}

func inspectChatToolOutputParts(content gjson.Result) (items []gjson.Result, hasImage bool, hasFile bool, invalidTextOrImage bool, badImageType string, unsupportedType string) {
	switch {
	case content.IsArray():
		items = content.Array()
	case isChatToolOutputPartObject(content):
		items = []gjson.Result{content}
	default:
		return nil, false, false, false, "", ""
	}

	for _, item := range items {
		itemType := item.Get("type")
		if itemType.Type != gjson.String {
			continue
		}
		typeName := itemType.String()
		switch typeName {
		case "text", "input_text", "output_text":
			if item.Get("text").Type != gjson.String {
				invalidTextOrImage = true
			}
		case "image_url", "input_image":
			if _, _, ok := chatToolOutputImageFields(item); !ok {
				invalidTextOrImage = true
				if badImageType == "" {
					badImageType = typeName
				}
			} else {
				hasImage = true
			}
		case "input_file", "file":
			if _, ok := chatToolOutputFilePart(item); ok {
				hasFile = true
			} else if unsupportedType == "" {
				unsupportedType = typeName
			}
		case "input_audio", "audio", "input_video", "video":
			if unsupportedType == "" {
				unsupportedType = typeName
			}
		}
	}
	return items, hasImage, hasFile, invalidTextOrImage, badImageType, unsupportedType
}

func chatToolOutputImageFields(item gjson.Result) (imageURL, detail string, ok bool) {
	var imageURLValue gjson.Result
	var detailValue gjson.Result
	switch item.Get("type").String() {
	case "image_url":
		imageURLValue = item.Get("image_url.url")
		detailValue = item.Get("image_url.detail")
	case "input_image":
		imageURLValue = item.Get("image_url")
		detailValue = item.Get("detail")
	default:
		return "", "", false
	}

	if imageURLValue.Type != gjson.String {
		return "", "", false
	}
	imageURL = strings.TrimSpace(imageURLValue.String())
	if imageURL == "" {
		return "", "", false
	}

	detail, ok = normalizeChatImageDetail(detailValue)
	if !ok {
		return "", "", false
	}
	return imageURL, detail, true
}

func normalizeChatImageDetail(detailValue gjson.Result) (string, bool) {
	if !detailValue.Exists() {
		return "", true
	}
	if detailValue.Type != gjson.String {
		return "", false
	}

	normalizedDetail := strings.ToLower(strings.TrimSpace(detailValue.String()))
	switch normalizedDetail {
	case "auto", "low", "high":
		return normalizedDetail, true
	case "original":
		// Chat Completions does not support Codex's original detail value.
		return "high", true
	default:
		return "", true
	}
}

func chatToolOutputFallbackPart(item gjson.Result) []byte {
	text := item.Raw
	if item.Type == gjson.String || text == "" {
		text = item.String()
	}
	part := []byte(`{"type":"text","text":""}`)
	part, _ = sjson.SetBytes(part, "text", text)
	return part
}

func collectOpenAIResponsesReasoningContent(item gjson.Result) string {
	var reasoningText strings.Builder
	if summary := item.Get("summary"); summary.Exists() && summary.IsArray() {
		summary.ForEach(func(_, summaryItem gjson.Result) bool {
			if summaryItem.Get("type").String() != "summary_text" {
				return true
			}
			reasoningText.WriteString(summaryItem.Get("text").String())
			return true
		})
	}
	if reasoningText.Len() == 0 {
		return "[reasoning unavailable]"
	}
	return reasoningText.String()
}

func combineOpenAIResponsesReasoning(existing, incoming string) string {
	existingTrimmed := strings.TrimSpace(existing)
	incomingTrimmed := strings.TrimSpace(incoming)

	switch {
	case existingTrimmed == "":
		return incoming
	case incomingTrimmed == "":
		return existing
	case existingTrimmed == "[reasoning unavailable]":
		return incoming
	case incomingTrimmed == "[reasoning unavailable]", existingTrimmed == incomingTrimmed:
		return existing
	default:
		return existing + "\n\n" + incoming
	}
}

func isUsableResponsesReasoning(reasoning string) bool {
	trimmed := strings.TrimSpace(reasoning)
	return trimmed != "" && trimmed != "[reasoning unavailable]"
}
