package conversationaudit

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const fullPayloadRequestLimit = 8 << 20

// Large requests retain current input and bounded conversation context without
// attachments. Independent cursors leave the relay body intact.
func captureLargeRequest(storage common.BodyStorage, protocol conversationProtocol, maxContentBytes int) requestCapture {
	capture := requestCapture{requestBytes: int(storage.Size()), summaryOnly: true}
	reader, err := storage.NewReader()
	if err != nil {
		capture.captureError = "request_body_unavailable"
		return capture
	}
	defer reader.Close()
	stream := common.NewJSONStream(reader)
	var text string
	var truncated bool
	err = stream.Object(func(field string) error {
		if field == "previous_response_id" && protocol == protocolOpenAIResponses {
			kind, err := stream.Kind()
			if err != nil {
				return err
			}
			if kind != '"' {
				return stream.Skip()
			}
			parent, tooLong, err := stream.String(256)
			if !tooLong {
				capture.continuationParentResponseID = strings.TrimSpace(parent)
			}
			return err
		}
		matches := field == "input" && protocol == protocolOpenAIResponses ||
			field == "messages" && (protocol == protocolOpenAIChat || protocol == protocolClaude) ||
			field == "contents" && protocol == protocolGemini
		if !matches {
			return stream.Skip()
		}
		text, truncated = "", false
		kind, err := stream.Kind()
		if err != nil {
			return err
		}
		if kind == '"' && protocol == protocolOpenAIResponses {
			text, truncated, err = stream.String(maxContentBytes)
			return err
		}
		if kind != '[' {
			return stream.Skip()
		}
		return stream.Array(func() error {
			value, cut, err := readAuditUserMessage(stream, protocol, maxContentBytes)
			if isAuditableText(value) {
				text, truncated = value, cut
			}
			return err
		})
	})
	if err != nil || stream.End() != nil {
		capture.captureError = "request_parse_failed"
		return capture
	}
	// Put current input first so final truncation cannot replace it with history.
	context, contextTruncated, contextErr := captureLargeRequestContext(storage, protocol, maxContentBytes/2)
	if contextErr != nil {
		capture.captureError = "request_parse_failed"
		return capture
	}
	if !isAuditableText(text) && context == "" {
		capture.captureError = "no_new_user_text"
		return capture
	}
	if context != "" {
		if text != "" {
			text += "\n\n"
		}
		text += context
	}
	capture.continuationParentResponseID = ""
	capture.body, capture.truncated, err = marshalCapturePayload(capturePayload{
		SchemaVersion: 2, CaptureMode: "conversation_context", UserInput: text,
	}, maxContentBytes)
	capture.truncated = capture.truncated || truncated || contextTruncated
	if err != nil {
		capture.captureError = "request_encode_failed"
	}
	return capture
}

// Keep recent messages in order, including assistant/tool messages and their
// call identifiers. Instructions and the parent response link remain separate.
func captureLargeRequestContext(storage common.BodyStorage, protocol conversationProtocol, limit int) (string, bool, error) {
	reader, err := storage.NewReader()
	if err != nil {
		return "", false, err
	}
	defer reader.Close()
	stream := common.NewJSONStream(reader)
	context := make(map[string]json.RawMessage)
	truncated := false
	err = stream.Object(func(field string) error {
		messages := field == "input" && protocol == protocolOpenAIResponses ||
			field == "messages" && (protocol == protocolOpenAIChat || protocol == protocolClaude) ||
			field == "contents" && protocol == protocolGemini
		instructions := field == "instructions" && protocol == protocolOpenAIResponses ||
			field == "system" && protocol == protocolClaude ||
			(field == "systemInstruction" || field == "system_instruction") && protocol == protocolGemini ||
			field == "previous_response_id" && protocol == protocolOpenAIResponses
		if !messages && !instructions {
			return stream.Skip()
		}
		kind, err := stream.Kind()
		if err != nil {
			return err
		}
		if messages && kind == '[' {
			var items []json.RawMessage
			var instructionMessages []bool
			size := 2
			err = stream.Array(func() error {
				value, cut, err := readAuditContextValue(stream, max(2, limit/4), 0, true)
				truncated = truncated || cut
				if err != nil || value == nil {
					return err
				}
				var message struct {
					Role string `json:"role"`
				}
				if value[0] == '{' {
					if err := common.Unmarshal(value, &message); err != nil {
						return err
					}
				}
				items = append(items, value)
				instructionMessages = append(instructionMessages, message.Role == "system" || message.Role == "developer")
				size += len(value) + 1
				for size > limit && len(items) > 1 {
					drop := 0
					for i := range len(items) - 1 {
						if !instructionMessages[i] {
							drop = i
							break
						}
					}
					size -= len(items[drop]) + 1
					items = slices.Delete(items, drop, drop+1)
					instructionMessages = slices.Delete(instructionMessages, drop, drop+1)
					truncated = true
				}
				return nil
			})
			if err != nil {
				return err
			}
			if len(items) > 0 {
				context[field], err = common.Marshal(items)
			}
			return err
		}
		value, cut, err := readAuditContextValue(stream, max(2, limit/4), 0, true)
		truncated = truncated || cut
		if value != nil {
			context[field] = value
		}
		return err
	})
	if err != nil {
		return "", false, err
	}
	if err := stream.End(); err != nil {
		return "", false, err
	}
	if len(context) == 0 {
		return "", truncated, nil
	}
	body, err := common.Marshal(context)
	return string(body), truncated, err
}

// Project JSON incrementally so media data is never retained, including when
// the media discriminator follows its content. Tool arguments/results keep
// their JSON types; text is shortened only when the audit budget is exhausted.
// Attachment rules apply only to protocol messages and content blocks, including
// multipart tool results. Tool input/arguments and JSON response data stay opaque.
func readAuditContextValue(stream *common.JSONStream, limit, depth int, filterAttachments bool) (json.RawMessage, bool, error) {
	if limit < 2 || depth >= 64 {
		return nil, true, stream.Skip()
	}
	kind, err := stream.Kind()
	if err != nil {
		return nil, false, err
	}
	switch kind {
	case '"':
		text, truncated, err := stream.String(limit - 2)
		if err != nil {
			return nil, false, err
		}
		for {
			encoded, err := common.Marshal(text)
			if err != nil || len(encoded) <= limit {
				return encoded, truncated, err
			}
			text = truncateUTF8(text, max(0, len(text)-(len(encoded)-limit)))
			truncated = true
		}
	case '{':
		value := make(map[string]json.RawMessage)
		var blockType string
		size, truncated := 2, false
		hadFields := false
		err := stream.Object(func(field string) error {
			hadFields = true
			if filterAttachments {
				switch field {
				case "image_url", "image", "source", "input_audio", "audio", "video", "file", "file_data", "file_url", "file_id", "filename", "inlineData", "inline_data", "fileData":
					return stream.Skip()
				}
			}
			if filterAttachments && (field == "type" || field == "role" || field == "id" || field == "call_id" || field == "tool_call_id" || field == "tool_use_id" || field == "name") {
				kind, err := stream.Kind()
				if err != nil {
					return err
				}
				if kind == '"' {
					text, cut, err := stream.String(256)
					truncated = truncated || cut
					if field == "type" && !cut {
						blockType = text
					}
					if err == nil && !cut {
						value[field], err = common.Marshal(text)
						size += len(value[field]) + len(field) + 4
					}
					return err
				}
			}
			key, err := common.Marshal(field)
			if err != nil {
				return err
			}
			childContent := filterAttachments && (field == "content" || field == "parts" || field == "output" || field == "functionResponse")
			item, cut, err := readAuditContextValue(stream, limit-size-len(key)-2, depth+1, childContent)
			truncated = truncated || cut
			if item != nil {
				value[field] = item
				size += len(key) + len(item) + 2
			}
			return err
		})
		switch blockType {
		case "image", "input_image", "image_url", "document", "file", "input_file", "input_audio", "audio", "output_audio", "video", "video_url", "input_video":
			return nil, false, err
		}
		if err != nil || hadFields && len(value) == 0 {
			return nil, truncated, err
		}
		encoded, err := common.Marshal(value)
		return encoded, truncated, err
	case '[':
		value := make([]json.RawMessage, 0)
		size, truncated := 2, false
		hadItems := false
		err := stream.Array(func() error {
			hadItems = true
			item, cut, err := readAuditContextValue(stream, limit-size-1, depth+1, filterAttachments)
			truncated = truncated || cut
			if item != nil {
				value = append(value, item)
				size += len(item) + 1
			}
			return err
		})
		if err != nil || hadItems && len(value) == 0 {
			return nil, truncated, err
		}
		encoded, err := common.Marshal(value)
		return encoded, truncated, err
	case 't', 'f', 'n':
		err := stream.Skip()
		literal := "null"
		if kind == 't' {
			literal = "true"
		} else if kind == 'f' {
			literal = "false"
		}
		if len(literal) > limit {
			return nil, true, err
		}
		return json.RawMessage(literal), false, err
	default:
		number, truncated, err := stream.Number(min(limit, 256))
		if truncated {
			return nil, true, err
		}
		return json.RawMessage(number), false, err
	}
}

func readAuditUserMessage(stream *common.JSONStream, protocol conversationProtocol, limit int) (string, bool, error) {
	kind, err := stream.Kind()
	if err != nil {
		return "", false, err
	}
	if kind == '"' && protocol == protocolOpenAIResponses {
		return stream.String(limit)
	}
	if kind != '{' {
		return "", false, stream.Skip()
	}
	var role, messageType, text, directText string
	var truncated, directTruncated, toolResult bool
	err = stream.Object(func(field string) error {
		switch field {
		case "role", "type", "text":
			kind, err := stream.Kind()
			if err != nil {
				return err
			}
			if kind != '"' {
				return stream.Skip()
			}
			if field == "text" {
				directText, directTruncated, err = stream.String(limit)
			} else {
				value, cut, readErr := stream.String(64)
				err = readErr
				if cut {
					value = "invalid"
				}
				if field == "role" {
					role = value
				} else {
					messageType = value
				}
			}
			return err
		case "content", "parts":
			text, truncated, toolResult, err = readAuditTextContent(stream, limit)
			return err
		default:
			return stream.Skip()
		}
	})
	if err != nil {
		return "", false, err
	}
	if role != "user" && (role != "" || protocol == protocolOpenAIChat || protocol == protocolClaude) {
		return "", false, nil
	}
	if protocol == protocolClaude && toolResult {
		return "", false, nil
	}
	if messageType != "" && messageType != "message" && messageType != "input_text" {
		return "", false, nil
	}
	if !isAuditableText(text) {
		text, truncated = directText, directTruncated
	}
	return text, truncated, nil
}

func readAuditTextContent(stream *common.JSONStream, limit int) (string, bool, bool, error) {
	kind, err := stream.Kind()
	if err != nil {
		return "", false, false, err
	}
	if kind == '"' {
		text, truncated, err := stream.String(limit)
		return text, truncated, false, err
	}
	if kind != '[' {
		return "", false, false, stream.Skip()
	}
	var text strings.Builder
	var truncated, toolResult bool
	err = stream.Array(func() error {
		kind, err := stream.Kind()
		if err != nil {
			return err
		}
		if kind != '{' {
			return stream.Skip()
		}
		var blockType, value string
		var cut bool
		err = stream.Object(func(field string) error {
			if field != "type" && field != "text" {
				return stream.Skip()
			}
			kind, err := stream.Kind()
			if err != nil {
				return err
			}
			if kind != '"' {
				return stream.Skip()
			}
			if field == "type" {
				blockType, _, err = stream.String(64)
			} else {
				value, cut, err = stream.String(max(0, limit-text.Len()))
			}
			return err
		})
		toolResult = toolResult || blockType == "tool_result"
		if (blockType == "" || blockType == "text" || blockType == "input_text") && isAuditableText(value) {
			if text.Len() > 0 && text.Len() < limit {
				text.WriteByte('\n')
			}
			part := truncateUTF8(value, max(0, limit-text.Len()))
			text.WriteString(part)
			truncated = truncated || cut || len(part) < len(value)
		} else if cut && (blockType == "" || blockType == "text" || blockType == "input_text") {
			truncated = true
		}
		return err
	})
	return text.String(), truncated, toolResult, err
}
