package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/promptsim"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

type promptSimilarityPart struct {
	source, path, role, text string
}

// Each text call is a field boundary. Only the winning field is retained;
// neither history length nor audit attribution limits truncate detection.
type promptSimilarityScanner struct {
	matcher *promptsim.Matcher
	best    promptsim.Match
	part    promptSimilarityPart
	found   bool
}

func (s *promptSimilarityScanner) text(text, source, path, role string) {
	hit, ok := s.matcher.BestMatch(text)
	if !ok {
		return
	}
	if s.found && (hit.Score < s.best.Score || hit.Score == s.best.Score && hit.TemplateIndex >= s.best.TemplateIndex) {
		return
	}
	s.best, s.found = hit, true
	s.part = promptSimilarityPart{source: source, path: path, role: role, text: text}
}

// Structured fields are scanned as individual string values, never as a
// serialized object joining unrelated descriptions, arguments or settings.
func (s *promptSimilarityScanner) value(value any, source, path, role string) {
	switch value := value.(type) {
	case nil:
	case string:
		s.text(value, source, path, role)
	case json.RawMessage:
		s.raw(value, source, path, role)
	case []any:
		for i, item := range value {
			s.value(item, source, fmt.Sprintf("%s[%d]", path, i), role)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(value)) {
			fieldPath := fmt.Sprintf("%s[%q]", path, key)
			// Schema property names are also text read by upstream models.
			s.text(key, source, fieldPath+"#key", role)
			s.value(value[key], source, fieldPath, role)
		}
	case bool, float64, json.Number:
		// JSON scalars contain no prompt text.
	default:
		if raw, err := common.Marshal(value); err == nil {
			s.raw(raw, source, path, role)
		}
	}
}

func (s *promptSimilarityScanner) raw(raw json.RawMessage, source, path, role string) {
	if len(raw) == 0 {
		return
	}
	switch common.GetJsonType(raw) {
	case "object":
		var fields map[string]json.RawMessage
		if common.Unmarshal(raw, &fields) == nil {
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				fieldPath := fmt.Sprintf("%s[%q]", path, key)
				s.text(key, source, fieldPath+"#key", role)
				s.raw(fields[key], source, fieldPath, role)
			}
			return
		}
	case "array":
		var items []json.RawMessage
		if common.Unmarshal(raw, &items) == nil {
			for i, item := range items {
				s.raw(item, source, fmt.Sprintf("%s[%d]", path, i), role)
			}
			return
		}
	case "string":
		var text string
		if common.Unmarshal(raw, &text) == nil {
			s.text(text, source, path, role)
			return
		}
	}
	// Preserve opaque text at its own boundary, without falling back to
	// the request-wide CombineText or imposing new protocol validation.
	s.text(string(raw), source, path, role)
}

func (s *promptSimilarityScanner) responsesInput(input json.RawMessage) {
	if common.GetJsonType(input) == "string" {
		s.raw(input, "current_user_text", "input", "user")
		return
	}
	var items []json.RawMessage
	if common.Unmarshal(input, &items) != nil {
		return
	}
	for i, raw := range items {
		var item dto.Input
		if common.Unmarshal(raw, &item) != nil {
			continue
		}
		path := fmt.Sprintf("input[%d]", i)
		source := "input_context"
		content, contentPath := item.Content, path+".content"
		switch item.Type {
		case "function_call":
			source, content, contentPath = "tool_context", item.Arguments, path+".arguments"
		case "custom_tool_call":
			source, content, contentPath = "tool_context", item.ToolInput, path+".input"
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			source, content, contentPath = "tool_context", item.Output, path+".output"
		case "message", "":
			if item.Role == "user" && item.Name == "" && i == len(items)-1 {
				source = "current_user_text"
			}
		}
		s.text(item.Name, source, path+".name", item.Role)
		if item.Type == "function_call" || item.Type == "custom_tool_call" {
			// Function arguments are a JSON-encoded string in Responses;
			// unwrap that envelope before separating structured arguments.
			if item.Type == "function_call" && common.GetJsonType(content) == "string" {
				var arguments string
				if common.Unmarshal(content, &arguments) == nil {
					content = json.RawMessage(arguments)
				}
			}
			s.raw(content, source, contentPath, item.Role)
			continue
		}
		if source == "tool_context" && common.GetJsonType(content) == "object" {
			s.raw(content, source, contentPath, item.Role)
			continue
		}
		if common.GetJsonType(content) == "string" {
			s.raw(content, source, contentPath, item.Role)
			continue
		}
		var blocks []json.RawMessage
		if common.Unmarshal(content, &blocks) != nil {
			continue
		}
		for j, raw := range blocks {
			// Decode only text fields: image_url may legally be an object,
			// which must not prevent adjacent text blocks from being scanned.
			var block struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if common.Unmarshal(raw, &block) != nil {
				continue
			}
			if block.Type == "input_text" || block.Type == "output_text" {
				s.text(block.Text, source, fmt.Sprintf("%s[%d].text", contentPath, j), item.Role)
			}
		}
	}
}

func (s *promptSimilarityScanner) openAITool(tool dto.ToolCallRequest, path, source, role string) {
	if len(tool.Custom) > 0 {
		s.raw(tool.Custom, source, path+".custom", role)
		return
	}
	s.text(tool.Function.Name, source, path+".function.name", role)
	if source == "tool_definitions" {
		s.text(tool.Function.Description, source, path+".function.description", role)
		s.value(tool.Function.Parameters, source, path+".function.parameters", role)
	} else {
		s.raw(json.RawMessage(tool.Function.Arguments), source, path+".function.arguments", role)
	}
}

func (s *promptSimilarityScanner) claudeContent(content any, source, path, role string) {
	if text, ok := content.(string); ok {
		s.text(text, source, path, role)
		return
	}
	blocks, err := (&dto.ClaudeMessage{Content: content}).ParseContent()
	if err != nil {
		return
	}
	for i, block := range blocks {
		blockPath := fmt.Sprintf("%s[%d]", path, i)
		switch block.Type {
		case "text":
			s.text(block.GetText(), source, blockPath+".text", role)
		case "tool_use":
			s.text(block.Name, "tool_context", blockPath+".name", role)
			s.value(block.Input, "tool_context", blockPath+".input", role)
		case "tool_result":
			s.claudeContent(block.Content, "tool_context", blockPath+".content", role)
		}
	}
}

func (s *promptSimilarityScanner) geminiContent(content dto.GeminiChatContent, source, path string, includeTools bool) {
	for i, part := range content.Parts {
		partPath := fmt.Sprintf("%s.parts[%d]", path, i)
		s.text(part.Text, source, partPath+".text", content.Role)
		if !includeTools {
			continue
		}
		if call := part.FunctionCall; call != nil {
			s.text(call.FunctionName, "tool_context", partPath+".functionCall.name", content.Role)
			s.value(call.Arguments, "tool_context", partPath+".functionCall.args", content.Role)
		}
		if response := part.FunctionResponse; response != nil {
			s.text(response.Name, "tool_context", partPath+".functionResponse.name", content.Role)
			s.value(response.Response, "tool_context", partPath+".functionResponse.response", content.Role)
		}
	}
}

func matchPromptSimilarity(request dto.Request, templates []promptsim.Template, threshold float64) (promptsim.Match, promptSimilarityPart, bool) {
	s := promptSimilarityScanner{matcher: promptsim.NewMatcher(templates, threshold, promptsim.DefaultNGram)}
	s.request(request)
	return s.best, s.part, s.found
}

func (s *promptSimilarityScanner) request(request dto.Request) {
	switch r := request.(type) {
	case *dto.OpenAIResponsesRequest:
		s.responsesInput(r.Input)
		s.raw(r.Instructions, "instructions", "instructions", "")
		s.raw(r.Metadata, "metadata", "metadata", "")
		s.raw(r.Text, "text_settings", "text", "")
		s.raw(r.ToolChoice, "tool_choice", "tool_choice", "")
		s.raw(r.Prompt, "prompt_settings", "prompt", "")
		s.raw(r.Tools, "tool_definitions", "tools", "")
	case *dto.OpenAIResponsesCompactionRequest:
		s.responsesInput(r.Input)
		s.raw(r.Instructions, "instructions", "instructions", "")
	case *dto.GeneralOpenAIRequest:
		s.value(r.Prompt, "input_context", "prompt", "")
		s.value(r.Input, "input_context", "input", "")
		for i, message := range r.Messages {
			path, source := fmt.Sprintf("messages[%d]", i), "input_context"
			if message.Role == "tool" || message.Role == "function" {
				source = "tool_context"
			} else if message.Role == "user" && message.Name == nil && i == len(r.Messages)-1 {
				source = "current_user_text"
			}
			if message.Name != nil {
				s.text(*message.Name, source, path+".name", message.Role)
			}
			switch content := message.Content.(type) {
			case string:
				s.text(content, source, path+".content", message.Role)
			case []dto.MediaContent:
				for j, block := range content {
					if block.Type == dto.ContentTypeText {
						s.text(block.Text, source, fmt.Sprintf("%s.content[%d].text", path, j), message.Role)
					}
				}
			case []any:
				for j, block := range content {
					// Parse one original block so skipped or unknown block types
					// cannot shift the field path recorded for subsequent text.
					for _, part := range (&dto.Message{Content: []any{block}}).ParseContent() {
						if part.Type == dto.ContentTypeText {
							s.text(part.Text, source, fmt.Sprintf("%s.content[%d].text", path, j), message.Role)
						}
					}
				}
			}
			for j, tool := range message.ParseToolCalls() {
				s.openAITool(tool, fmt.Sprintf("%s.tool_calls[%d]", path, j), "tool_context", message.Role)
			}
			var tools []dto.ToolCallRequest
			if common.Unmarshal(message.Tools, &tools) == nil {
				for j, tool := range tools {
					s.openAITool(tool, fmt.Sprintf("%s.tools[%d]", path, j), "tool_definitions", message.Role)
				}
			}
		}
		for i, tool := range r.Tools {
			s.openAITool(tool, fmt.Sprintf("tools[%d]", i), "tool_definitions", "")
		}
	case *dto.ClaudeRequest:
		s.claudeContent(r.System, "input_context", "system", "system")
		for i, message := range r.Messages {
			source := "input_context"
			if message.Role == "user" && i == len(r.Messages)-1 {
				source = "current_user_text"
			}
			s.claudeContent(message.Content, source, fmt.Sprintf("messages[%d].content", i), message.Role)
		}
		for i, rawTool := range r.GetTools() {
			path := fmt.Sprintf("tools[%d]", i)
			normalTools, webTools := dto.ProcessTools([]any{rawTool})
			for _, tool := range normalTools {
				s.text(tool.Name, "tool_definitions", path+".name", "")
				s.text(tool.Description, "tool_definitions", path+".description", "")
				s.value(tool.InputSchema, "tool_definitions", path+".input_schema", "")
			}
			for _, tool := range webTools {
				s.text(tool.Name, "tool_definitions", path+".name", "")
				s.value(tool.UserLocation, "tool_definitions", path+".user_location", "")
			}
		}
	case *dto.GeminiChatRequest:
		if r.SystemInstructions != nil {
			s.geminiContent(*r.SystemInstructions, "input_context", "systemInstruction", false)
		}
		for i, content := range r.Contents {
			s.geminiContent(content, "input_context", fmt.Sprintf("contents[%d]", i), true)
		}
		s.raw(r.Tools, "tool_definitions", "tools", "")
	case *dto.GeminiEmbeddingRequest:
		s.geminiContent(r.Content, "input_context", "content", false)
	case *dto.GeminiBatchEmbeddingRequest:
		for i, request := range r.Requests {
			if request != nil {
				s.geminiContent(request.Content, "input_context", fmt.Sprintf("requests[%d].content", i), false)
			}
		}
	case *dto.EmbeddingRequest:
		s.value(r.Input, "input_context", "input", "")
	case *dto.RerankRequest:
		s.value(r.Documents, "input_context", "documents", "")
		s.text(r.Query, "current_user_text", "query", "")
	case *dto.ImageRequest:
		s.text(r.Prompt, "current_user_text", "prompt", "")
	case *dto.AudioRequest:
		s.text(r.Input, "current_user_text", "input", "")
	case *dto.AlphaSearchRequest:
		s.raw(r.RawBody, "input_context", "request", "")
	}
}
