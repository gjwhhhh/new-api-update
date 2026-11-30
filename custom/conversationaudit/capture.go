package conversationaudit

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	maxSSEFrameBytes                      = 1024 * 1024
	captureErrorRequestParseLimitExceeded = "request_parse_limit_exceeded"
	auditConfigContextKey                 = "conversation_audit_config"
	cyberFullPayloadContextKey            = "conversation_audit_cyber_full_payload"
)

type conversationProtocol int

const (
	protocolUnknown conversationProtocol = iota
	protocolOpenAIChat
	protocolOpenAIResponses
	protocolClaude
	protocolGemini
	protocolLegacyCompletion
)

type requestCapture struct {
	body                         string
	truncated                    bool
	captureError                 string
	continuationParentResponseID string
	requestBytes                 int
	fullPayload                  bool
	summaryOnly                  bool
}

func (capture requestCapture) hasPersistableRequest() bool {
	return capture.body != ""
}

func (capture requestCapture) isResponsesContinuation() bool {
	return capture.continuationParentResponseID != ""
}

type responseCapture struct {
	body               string
	truncated          bool
	errorCode          string
	captureError       string
	providerResponseID string
	status             string
}

type capturePayload struct {
	SchemaVersion int    `json:"schema_version"`
	CaptureMode   string `json:"capture_mode"`
	UserInput     string `json:"user_input,omitempty"`
	AssistantText string `json:"assistant_text,omitempty"`
}

// CaptureMiddleware is mounted after relay authentication. It reuses the
// upstream BodyStorage, so reading an audit payload never consumes the body
// needed by distributor retries or provider adaptors.
func CaptureMiddleware() gin.HandlerFunc {
	return captureMiddleware(false)
}

func CaptureResponsesWS() gin.HandlerFunc {
	return captureMiddleware(true)
}

func captureMiddleware(websocket bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		protocol := protocolForRequest(c.Request)
		cfg := currentConfig()
		if !cfg.Enabled {
			c.Next()
			return
		}
		if protocol == protocolUnknown {
			c.Next()
			if _, ok := service.RelayPromptSensitiveMatch(c); ok {
				if failure, failed := service.FinalRelayFailure(c); failed {
					persist(c, "", "", failure.Code, "unsupported_request_protocol", false, false, false, "failed", c.Writer.Status())
				}
			}
			return
		}

		c.Set(auditConfigContextKey, cfg)
		cyberPolicy := service.CurrentCyberPolicy()
		captureCyber := cyberPolicy.CaptureFullPayload == nil || *cyberPolicy.CaptureFullPayload
		websocketFailuresOnly := websocket && !cfg.CaptureWSSuccess
		captureFullPayload := cfg.CaptureFullPayload && !websocket
		parseStarted := time.Now()
		request := captureRequest(c, protocol, cfg.MaxParseBytes, cfg.MaxContentBytes, captureFullPayload)
		observeAuditPhase("request_parse", parseStarted, request.captureError != "")
		captureCyberFull := captureCyber && !request.summaryOnly
		captureFullPayload = captureFullPayload && !request.summaryOnly
		var payload *cyberPayloadCapture
		originalLength := c.Request.ContentLength
		var originalReader io.ReadCloser
		var originalPayload *cyberPayloadReader
		var originalError error
		terminalObserved := false
		if captureCyberFull {
			payload = &cyberPayloadCapture{version: cfg.ActiveKeyVersion, aad: "cyber-audit|" + c.GetString(common.RequestIdKey)}
			defer payload.Close()
			if websocket {
				service.SetRelayAuditPayloadObserver(c, func(frame []byte, terminal bool) {
					payload.Write(frame)
					payload.Write([]byte("\n"))
					terminalObserved = terminalObserved || terminal
				})
			}
		}

		// Hold an independent reader before adaptors can replace the body. Large
		// requests stay lazy until the relay buffers them or a Cyber result occurs.
		if captureCyberFull && !websocket {
			if storage, ok := common.PeekBodyStorage(c); ok {
				originalReader, originalError = storage.NewReader()
				if originalReader != nil {
					defer originalReader.Close()
				}
			} else {
				requestPayload := &cyberPayloadCapture{version: cfg.ActiveKeyVersion, aad: "cyber-audit-request|" + c.GetString(common.RequestIdKey)}
				defer requestPayload.Close()
				originalPayload = &cyberPayloadReader{ReadCloser: c.Request.Body, capture: requestPayload}
				c.Request.Body = originalPayload
				defer originalPayload.Close()
			}
		}

		collector := newResponseCollector(protocol, cfg.MaxContentBytes, cfg.MaxParseBytes, captureFullPayload)
		collector.captureErrorText = request.summaryOnly
		if websocket {
			collector.streaming = !websocketFailuresOnly
			service.SetRelayAuditFrameObserver(c, func(frame []byte) {
				if len(frame) > maxSSEFrameBytes {
					collector.captureError = joinCaptureErrors(collector.captureError, "response_frame_too_large")
					return
				}
				collector.streaming = true
				collector.consumeSSEPayload(frame)
			})
		} else {
			c.Writer = &captureWriter{ResponseWriter: c.Writer, collector: collector, payload: payload}
		}

		c.Next()
		failure, failed := service.FinalRelayFailure(c)
		response := collector.FinalizeCapture()
		// A local sensitive-word rejection is audited as private evidence, never as
		// an upstream Cyber event, even though clients see cyber_policy for both.
		_, localSensitiveRejection := service.RelayPromptSensitiveMatch(c)
		cyberRelated := service.IsCyberFallback(c) || service.IsCyberFallbackError(failure.Code) ||
			failure.Code == relaycommon.CyberPolicyCode || failure.Code == service.CyberSessionBlockedCode ||
			(response.errorCode == relaycommon.CyberPolicyCode && !localSensitiveRejection)
		if c.Request.URL.Path == "/v1/responses/compact" && !(captureCyber && cyberRelated) {
			return
		}
		if captureCyberFull && cyberRelated {
			c.Set(cyberFullPayloadContextKey, true)
			request = requestCapture{fullPayload: true}
			var raw []byte
			if ws, ok := service.RelayAuditWebSocketContext(c.Request); websocket && ok {
				raw = ws.Request
				originalError = nil
				if !terminalObserved && service.GetRelayFinalError(c) != nil && ws.ErrorPayload != nil {
					frame, err := ws.ErrorPayload(service.GetRelayFinalError(c))
					if err == nil {
						payload.Write(frame)
						payload.Write([]byte("\n"))
					} else {
						payload.err = err
					}
				}
			} else if originalPayload != nil {
				if originalPayload.readError == nil {
					maxMB := constant.MaxRequestBodyMB
					if maxMB <= 0 {
						maxMB = 128
					}
					remaining := (int64(maxMB) << 20) + 1 - originalPayload.readBytes
					if remaining > 0 {
						_, originalError = io.Copy(io.Discard, io.LimitReader(originalPayload, remaining))
					}
				}
				if originalError == nil && originalPayload.readError != io.EOF {
					originalError = originalPayload.readError
					if originalError == nil {
						originalError = common.ErrRequestBodyTooLarge
					}
				}
				body, err := originalPayload.capture.Body()
				raw = []byte(body)
				if originalError == nil {
					originalError = err
				}
			} else {
				if originalReader == nil && originalError == nil {
					storage, err := common.GetBodyStorage(c)
					originalError = err
					if err == nil {
						originalReader, originalError = storage.NewReader()
						if originalReader != nil {
							defer originalReader.Close()
						}
					}
				}
				if originalError == nil && originalReader != nil {
					raw, originalError = io.ReadAll(originalReader)
				}
			}
			if !websocket && originalError == nil && originalLength > 0 && int64(len(raw)) != originalLength {
				originalError = io.ErrUnexpectedEOF
			}
			request.body, request.requestBytes = string(raw), len(raw)
			if originalError != nil {
				request.captureError = "request_payload_capture_failed"
				request.truncated = true
			}
			body, err := payload.Body()
			response.body, response.truncated = body, err != nil
			response.captureError = ""
			if err != nil {
				response.captureError = joinCaptureErrors(response.captureError, "response_payload_capture_failed")
			}
		}
		if websocketFailuresOnly && !failed && !(captureCyber && cyberRelated) {
			return
		}
		status := response.status
		if status == "" {
			status = "completed"
		}
		if c.Writer.Status() >= http.StatusBadRequest {
			status = "failed"
		}
		if failed {
			status = "failed"
			if response.errorCode == "" || failure.Code == relaycommon.CyberPolicyCode {
				response.errorCode = failure.Code
			}
		}
		captureError := joinCaptureErrors(request.captureError, response.captureError)
		_, localSensitiveMatch := service.RelayPromptSensitiveMatch(c)
		if request.captureError == "no_new_user_text" && !request.isResponsesContinuation() && !request.summaryOnly {
			if filled, truncated, fillError := captureLatestUserTextAnywhere(c, protocol, cfg.MaxParseBytes, cfg.MaxContentBytes); fillError == "" && filled != "" {
				request.body = filled
				request.truncated = truncated
				captureError = response.captureError
			}
		}
		if (request.truncated || response.truncated) && status == "completed" {
			status = "truncated"
		}
		if request.hasPersistableRequest() || (status == "failed" && (request.summaryOnly && cyberRelated || websocketFailuresOnly || !request.isResponsesContinuation() || localSensitiveMatch)) {
			if request.body == "" && response.body == "" && captureError == "" {
				captureError = "no_visible_text"
			}
			audit := persist(
				c,
				request.body,
				response.body,
				response.errorCode,
				captureError,
				request.truncated,
				response.truncated,
				request.fullPayload,
				status,
				c.Writer.Status(),
				responseIdentity{protocol: protocol, responseID: response.providerResponseID},
			)
			linkStatus := persistedResponseLinkStatus(audit, protocol, response.providerResponseID, "")
			event := "captured_root"
			if audit == nil {
				event = "root_persist_failed"
			}
			logCaptureDiagnostic(c, protocol, event, captureError, string(linkStatus), request.requestBytes, len(request.body), len(response.body))
			return
		}
		if request.isResponsesContinuation() {
			appendStatus := appendResponseContinuation(
				c,
				protocol,
				request.continuationParentResponseID,
				response.body,
				response.errorCode,
				captureError,
				response.providerResponseID,
				response.truncated,
				status,
				c.Writer.Status(),
			)
			if appendStatus != continuationAppended {
				captureError = joinCaptureErrors(captureError, "pending_response_continuation")
				persistOrphanResponse(c, protocol, request, response, captureError, status)
				return
			}
			logCaptureDiagnostic(c, protocol, "continuation", string(appendStatus), "not_applicable", request.requestBytes, 0, len(response.body))
			return
		}

		if response.body == "" && request.captureError != captureErrorRequestParseLimitExceeded {
			logCaptureDiagnostic(c, protocol, "skipped", captureError, "not_applicable", request.requestBytes, 0, 0)
			return
		}
		persistOrphanResponse(c, protocol, request, response, captureError, status)
	}
}

func persistOrphanResponse(c *gin.Context, protocol conversationProtocol, request requestCapture, response responseCapture, captureError, status string) {
	audit := persist(
		c,
		"",
		response.body,
		response.errorCode,
		captureError,
		request.truncated,
		response.truncated,
		request.fullPayload,
		status,
		c.Writer.Status(),
		responseIdentity{protocol: protocol, responseID: response.providerResponseID, parentResponseID: request.continuationParentResponseID},
	)
	linkStatus := persistedResponseLinkStatus(audit, protocol, response.providerResponseID, request.continuationParentResponseID)
	event := "captured_orphan_response"
	if audit == nil {
		event = "orphan_response_persist_failed"
	}
	logCaptureDiagnostic(c, protocol, event, captureError, string(linkStatus), request.requestBytes, 0, len(response.body))
}

func protocolForRequest(request *http.Request) conversationProtocol {
	if request.Method != http.MethodPost || !strings.HasPrefix(request.Header.Get("Content-Type"), "application/json") {
		return protocolUnknown
	}
	path := request.URL.Path
	switch path {
	case "/v1/chat/completions", "/pg/chat/completions":
		return protocolOpenAIChat
	case "/v1/responses", "/v1/responses/compact":
		return protocolOpenAIResponses
	case "/v1/messages":
		return protocolClaude
	case "/v1/completions":
		return protocolLegacyCompletion
	}
	if strings.HasPrefix(path, "/v1beta/models/") && (strings.Contains(path, ":generateContent") || strings.Contains(path, ":streamGenerateContent")) {
		return protocolGemini
	}
	return protocolUnknown
}

func auditParseLimitState(c *gin.Context, maxParseBytes int) (exceeded bool, requestBytes int, known bool) {
	if maxParseBytes <= 0 {
		return false, -1, false
	}
	if storage, ok := common.PeekBodyStorage(c); ok {
		size := storage.Size()
		return size > int64(maxParseBytes), int(size), true
	}
	if c.Request != nil && c.Request.ContentLength > 0 {
		return c.Request.ContentLength > int64(maxParseBytes), int(c.Request.ContentLength), true
	}
	return false, -1, false
}

func captureRequest(c *gin.Context, protocol conversationProtocol, maxParseBytes, maxContentBytes int, captureFullPayload bool) (capture requestCapture) {
	capture.requestBytes = -1
	if protocol == protocolLegacyCompletion && !captureFullPayload {
		capture.captureError = "unsupported_legacy_prompt"
		return capture
	}
	capture.fullPayload = captureFullPayload

	if !captureFullPayload {
		if exceeded, requestBytes, known := auditParseLimitState(c, maxParseBytes); known && exceeded && requestBytes <= fullPayloadRequestLimit {
			capture.requestBytes = requestBytes
			capture.captureError = captureErrorRequestParseLimitExceeded
			return capture
		}
	}

	storage, err := common.GetBodyStorage(c)
	if err != nil {
		capture.captureError = "request_body_unavailable"
		return capture
	}
	capture.requestBytes = int(storage.Size())
	defer func() {
		if _, seekErr := storage.Seek(0, io.SeekStart); seekErr == nil {
			c.Request.Body = io.NopCloser(storage)
		}
	}()
	if storage.Size() > fullPayloadRequestLimit {
		return captureLargeRequest(storage, protocol, maxContentBytes)
	}

	if !captureFullPayload && storage.Size() > int64(maxParseBytes) {
		capture.captureError = captureErrorRequestParseLimitExceeded
		return capture
	}
	if _, err = storage.Seek(0, io.SeekStart); err != nil {
		capture.captureError = "request_body_unavailable"
		return capture
	}
	if captureFullPayload {
		raw, truncated, readErr := readLimited(storage, maxParseBytes)
		if readErr != nil {
			capture.captureError = "request_body_unavailable"
			return capture
		}
		capture.body = string(raw)
		capture.truncated = truncated
		if truncated {
			capture.captureError = "request_content_limit_exceeded"
		}
		return capture
	}
	raw, _, err := readLimited(storage, maxParseBytes)
	if err != nil {
		capture.captureError = "request_body_unavailable"
		return capture
	}

	userText, captureError := extractLatestUserText(protocol, raw)
	if captureError != "" {
		if protocol == protocolOpenAIResponses && captureError == "no_new_user_text" {
			if parentResponseID := extractPreviousResponseID(raw); parentResponseID != "" {
				capture.continuationParentResponseID = parentResponseID
				return capture
			}
		}
		capture.captureError = captureError
		return capture
	}
	body, truncated, err := marshalCapturePayload(capturePayload{
		SchemaVersion: 2,
		CaptureMode:   "latest_user_text",
		UserInput:     userText,
	}, maxContentBytes)
	if err != nil {
		capture.captureError = "request_encode_failed"
		return capture
	}
	capture.body = body
	capture.truncated = truncated
	return capture
}

func extractPreviousResponseID(raw []byte) string {
	var envelope struct {
		PreviousResponseID string `json:"previous_response_id"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	return strings.TrimSpace(envelope.PreviousResponseID)
}

// captureLatestUserTextAnywhere finds user text before trailing tool or assistant items.
func captureLatestUserTextAnywhere(c *gin.Context, protocol conversationProtocol, maxParseBytes, maxContentBytes int) (string, bool, string) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return "", false, "request_body_unavailable"
	}
	defer func() {
		if _, seekErr := storage.Seek(0, io.SeekStart); seekErr == nil {
			c.Request.Body = io.NopCloser(storage)
		}
	}()
	if storage.Size() > int64(maxParseBytes) {
		return "", false, captureErrorRequestParseLimitExceeded
	}
	if _, err = storage.Seek(0, io.SeekStart); err != nil {
		return "", false, "request_body_unavailable"
	}
	raw, _, err := readLimited(storage, maxParseBytes)
	if err != nil {
		return "", false, "request_body_unavailable"
	}
	userText, captureError := extractLastUserTextAnywhere(protocol, raw)
	if captureError != "" || userText == "" {
		return "", false, captureError
	}
	body, truncated, err := marshalCapturePayload(capturePayload{
		SchemaVersion: 2,
		CaptureMode:   "latest_user_text",
		UserInput:     userText,
	}, maxContentBytes)
	if err != nil {
		return "", false, "request_encode_failed"
	}
	return body, truncated, ""
}

func extractLastUserTextAnywhere(protocol conversationProtocol, raw []byte) (string, string) {
	switch protocol {
	case protocolOpenAIChat, protocolClaude:
		return extractLastUserMessageTextAnywhere(raw)
	case protocolOpenAIResponses:
		return extractResponsesLastUserTextAnywhere(raw)
	case protocolGemini:
		return extractGeminiLastUserTextAnywhere(raw)
	default:
		return "", "unsupported_request_protocol"
	}
}

func extractLastUserMessageTextAnywhere(raw []byte) (string, string) {
	var envelope struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return "", "request_parse_failed"
	}
	for i := len(envelope.Messages) - 1; i >= 0; i-- {
		var message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if common.Unmarshal(envelope.Messages[i], &message) != nil {
			return "", "request_parse_failed"
		}
		if message.Role != "user" {
			continue
		}
		if common.GetJsonType(message.Content) == "array" {
			var blocks []struct {
				Type string `json:"type"`
			}
			if common.Unmarshal(message.Content, &blocks) == nil {
				hasToolResult := false
				for _, block := range blocks {
					if block.Type == "tool_result" {
						hasToolResult = true
						break
					}
				}
				if hasToolResult {
					continue
				}
			}
		}
		text := extractTextContent(message.Content, "text", "input_text")
		if strings.TrimSpace(text) == "" {
			continue
		}
		return text, ""
	}
	return "", "no_new_user_text"
}

func extractResponsesLastUserTextAnywhere(raw []byte) (string, string) {
	var envelope struct {
		Input json.RawMessage `json:"input"`
	}
	if common.Unmarshal(raw, &envelope) != nil || len(envelope.Input) == 0 {
		return "", "request_parse_failed"
	}
	switch common.GetJsonType(envelope.Input) {
	case "string":
		var input string
		if common.Unmarshal(envelope.Input, &input) != nil || !isAuditableText(input) {
			return "", "no_new_user_text"
		}
		return input, ""
	case "array":
		var items []json.RawMessage
		if common.Unmarshal(envelope.Input, &items) != nil {
			return "", "request_parse_failed"
		}
		for i := len(items) - 1; i >= 0; i-- {
			last := items[i]
			if common.GetJsonType(last) == "string" {
				var input string
				if common.Unmarshal(last, &input) == nil && isAuditableText(input) {
					return input, ""
				}
				continue
			}
			var item struct {
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				Text    string          `json:"text"`
				Content json.RawMessage `json:"content"`
			}
			if common.Unmarshal(last, &item) != nil {
				return "", "request_parse_failed"
			}
			switch item.Type {
			case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output", "local_shell_call_output":
				continue
			case "input_text":
				if isAuditableText(item.Text) {
					return item.Text, ""
				}
				continue
			}
			if item.Role != "" && item.Role != "user" {
				continue
			}
			if item.Role == "user" || item.Type == "message" || item.Type == "" {
				if item.Type == "input_text" && isAuditableText(item.Text) {
					return item.Text, ""
				}
				text := extractTextContent(item.Content, "input_text", "text")
				if strings.TrimSpace(text) != "" {
					return text, ""
				}
				if isAuditableText(item.Text) {
					return item.Text, ""
				}
			}
		}
		return "", "no_new_user_text"
	default:
		return "", "no_new_user_text"
	}
}

func extractGeminiLastUserTextAnywhere(raw []byte) (string, string) {
	var envelope struct {
		Contents []json.RawMessage `json:"contents"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return "", "request_parse_failed"
	}
	for i := len(envelope.Contents) - 1; i >= 0; i-- {
		var content struct {
			Role  string `json:"role"`
			Parts []struct {
				Text             string          `json:"text"`
				InlineData       json.RawMessage `json:"inlineData"`
				InlineDataSnake  json.RawMessage `json:"inline_data"`
				FileData         json.RawMessage `json:"fileData"`
				FunctionResponse json.RawMessage `json:"functionResponse"`
			} `json:"parts"`
		}
		if common.Unmarshal(envelope.Contents[i], &content) != nil {
			return "", "request_parse_failed"
		}
		if content.Role != "" && content.Role != "user" {
			continue
		}
		var texts []string
		for _, part := range content.Parts {
			if isAuditableText(part.Text) {
				texts = append(texts, part.Text)
			}
		}
		if len(texts) == 0 {
			continue
		}
		return strings.Join(texts, "\n"), ""
	}
	return "", "no_new_user_text"
}

func readLimited(reader io.Reader, maxBytes int) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(reader, int64(maxBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

func extractLatestUserText(protocol conversationProtocol, raw []byte) (string, string) {
	switch protocol {
	case protocolOpenAIChat, protocolClaude:
		return extractLastMessageText(raw)
	case protocolOpenAIResponses:
		return extractResponsesInputText(raw)
	case protocolGemini:
		return extractGeminiInputText(raw)
	default:
		return "", "unsupported_request_protocol"
	}
}

func extractLastMessageText(raw []byte) (string, string) {
	var envelope struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return "", "request_parse_failed"
	}
	if len(envelope.Messages) == 0 {
		return "", "no_new_user_text"
	}
	var message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if common.Unmarshal(envelope.Messages[len(envelope.Messages)-1], &message) != nil {
		return "", "request_parse_failed"
	}
	if message.Role != "user" {
		return "", "no_new_user_text"
	}
	text := extractTextContent(message.Content, "text", "input_text")
	if strings.TrimSpace(text) == "" {
		return "", "no_new_user_text"
	}
	return text, ""
}

func extractResponsesInputText(raw []byte) (string, string) {
	var envelope struct {
		Input json.RawMessage `json:"input"`
	}
	if common.Unmarshal(raw, &envelope) != nil || len(envelope.Input) == 0 {
		return "", "request_parse_failed"
	}
	switch common.GetJsonType(envelope.Input) {
	case "string":
		var input string
		if common.Unmarshal(envelope.Input, &input) != nil || !isAuditableText(input) {
			return "", "no_new_user_text"
		}
		return input, ""
	case "array":
		var items []json.RawMessage
		if common.Unmarshal(envelope.Input, &items) != nil {
			return "", "request_parse_failed"
		}
		if len(items) == 0 {
			return "", "no_new_user_text"
		}
		last := items[len(items)-1]
		if common.GetJsonType(last) == "string" {
			var input string
			if common.Unmarshal(last, &input) == nil && isAuditableText(input) {
				return input, ""
			}
			return "", "no_new_user_text"
		}
		var item struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Text    string          `json:"text"`
			Content json.RawMessage `json:"content"`
		}
		if common.Unmarshal(last, &item) != nil {
			return "", "request_parse_failed"
		}
		if item.Type == "input_text" && isAuditableText(item.Text) {
			return item.Text, ""
		}
		if item.Role != "user" {
			return "", "no_new_user_text"
		}
		text := extractTextContent(item.Content, "input_text", "text")
		if strings.TrimSpace(text) == "" {
			return "", "no_new_user_text"
		}
		return text, ""
	default:
		return "", "no_new_user_text"
	}
}

func extractGeminiInputText(raw []byte) (string, string) {
	var envelope struct {
		Contents []json.RawMessage `json:"contents"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return "", "request_parse_failed"
	}
	if len(envelope.Contents) == 0 {
		return "", "no_new_user_text"
	}
	var content struct {
		Role  string `json:"role"`
		Parts []struct {
			Text             string          `json:"text"`
			InlineData       json.RawMessage `json:"inlineData"`
			InlineDataSnake  json.RawMessage `json:"inline_data"`
			FileData         json.RawMessage `json:"fileData"`
			FunctionResponse json.RawMessage `json:"functionResponse"`
		} `json:"parts"`
	}
	if common.Unmarshal(envelope.Contents[len(envelope.Contents)-1], &content) != nil {
		return "", "request_parse_failed"
	}
	if content.Role != "" && content.Role != "user" {
		return "", "no_new_user_text"
	}
	var texts []string
	for _, part := range content.Parts {
		if isAuditableText(part.Text) {
			texts = append(texts, part.Text)
		}
	}
	if len(texts) == 0 {
		return "", "no_new_user_text"
	}
	return strings.Join(texts, "\n"), ""
}

func extractTextContent(raw json.RawMessage, allowedTypes ...string) string {
	return extractTypedTextContent(raw, false, allowedTypes...)
}

func extractResponseTextContent(raw json.RawMessage, allowedTypes ...string) string {
	return extractTypedTextContent(raw, true, allowedTypes...)
}

func extractTypedTextContent(raw json.RawMessage, preserveWhitespace bool, allowedTypes ...string) string {
	if len(raw) == 0 {
		return ""
	}
	if common.GetJsonType(raw) == "string" {
		var text string
		if common.Unmarshal(raw, &text) == nil && ((preserveWhitespace && text != "") || isAuditableText(text)) {
			return text
		}
		return ""
	}
	if common.GetJsonType(raw) != "array" {
		return ""
	}
	allowed := make(map[string]struct{}, len(allowedTypes))
	for _, itemType := range allowedTypes {
		allowed[itemType] = struct{}{}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if common.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var texts []string
	for _, block := range blocks {
		if _, ok := allowed[block.Type]; !ok || (!preserveWhitespace && !isAuditableText(block.Text)) || (preserveWhitespace && block.Text == "") {
			continue
		}
		texts = append(texts, block.Text)
	}
	return strings.Join(texts, "\n")
}

func isAuditableText(text string) bool {
	trimmed := strings.TrimSpace(text)
	return trimmed != "" && !strings.HasPrefix(strings.ToLower(trimmed), "data:")
}

type captureWriter struct {
	gin.ResponseWriter
	collector *responseCollector
	payload   *cyberPayloadCapture
}

func (w *captureWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if n > 0 {
		w.payload.Write(data[:n])
		w.collector.Write(data[:n], strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream"))
	}
	return n, err
}

func (w *captureWriter) WriteString(value string) (int, error) {
	n, err := w.ResponseWriter.WriteString(value)
	if n > 0 {
		w.payload.Write([]byte(value[:n]))
		w.collector.Write([]byte(value[:n]), strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream"))
	}
	return n, err
}

type responsePartKey struct {
	output  int
	content int
}

type responseCollector struct {
	protocol           conversationProtocol
	maxContent         int
	raw                *limitedBuffer
	fullPayload        *limitedBuffer
	decoder            *sseDecoder
	streaming          bool
	parts              map[responsePartKey]*strings.Builder
	textBytes          int
	textTruncated      bool
	errorCode          string
	captureErrorText   bool
	errorText          string
	errorTextTruncated bool
	captureError       string
	providerResponseID string
	finalized          bool
	status             string
	parseTime          time.Duration
}

func newResponseCollector(protocol conversationProtocol, maxContentBytes, maxParseBytes int, captureFullPayload bool) *responseCollector {
	collector := &responseCollector{
		protocol:   protocol,
		maxContent: maxContentBytes,
		raw:        newLimitedBuffer(maxParseBytes),
		parts:      make(map[responsePartKey]*strings.Builder),
	}
	if captureFullPayload {
		collector.fullPayload = newLimitedBuffer(maxParseBytes)
	}
	collector.decoder = newSSEDecoder(maxSSEFrameBytes, collector.consumeSSEPayload)
	return collector
}

func (c *responseCollector) Write(data []byte, streaming bool) {
	if c.finalized || len(data) == 0 {
		return
	}
	if c.fullPayload != nil {
		c.fullPayload.Write(data)
	}
	started := time.Now()
	defer func() { c.parseTime += time.Since(started) }()
	if streaming && !c.streaming {
		c.streaming = true
		if c.raw.buffer.Len() > 0 {
			c.decoder.Write(c.raw.Bytes())
			c.raw = newLimitedBuffer(c.raw.maxBytes)
		}
	}
	if c.streaming {
		c.decoder.Write(data)
		return
	}
	c.raw.Write(data)
}

func (c *responseCollector) Finalize() (string, bool, string, string) {
	result := c.FinalizeCapture()
	return result.body, result.truncated, result.errorCode, result.captureError
}

func (c *responseCollector) FinalizeCapture() responseCapture {
	if c.finalized {
		return responseCapture{
			truncated:          c.textTruncated,
			errorCode:          c.errorCode,
			captureError:       c.captureError,
			providerResponseID: c.providerResponseID,
			status:             c.status,
		}
	}
	c.finalized = true
	started := time.Now()
	defer func() { observeAuditDuration("response_parse", c.parseTime+time.Since(started), c.captureError != "") }()
	if c.streaming {
		c.decoder.Flush()
		if c.decoder.Oversized() {
			c.captureError = joinCaptureErrors(c.captureError, "response_frame_too_large")
		}
	} else if c.raw.Truncated() && c.fullPayload == nil {
		c.captureError = joinCaptureErrors(c.captureError, "response_parse_limit_exceeded")
	} else {
		c.consumeNonStreaming(c.raw.Bytes())
	}
	if c.protocol == protocolOpenAIResponses && c.streaming && c.status == "" {
		c.status = "incomplete"
		c.captureError = joinCaptureErrors(c.captureError, "response_terminal_missing")
	}
	if c.fullPayload != nil {
		return responseCapture{
			body:               string(c.fullPayload.Bytes()),
			truncated:          c.fullPayload.Truncated(),
			errorCode:          c.errorCode,
			captureError:       c.captureError,
			providerResponseID: c.providerResponseID,
			status:             c.status,
		}
	}

	text := c.joinParts()
	captureMode := "assistant_text"
	if c.captureErrorText {
		captureMode = "visible_response"
		if c.errorText != "" {
			if text != "" {
				text += "\n\n"
			}
			text += c.errorText
		}
		c.textTruncated = c.textTruncated || c.errorTextTruncated
	}
	if text == "" {
		return responseCapture{
			truncated:          c.textTruncated,
			errorCode:          c.errorCode,
			captureError:       c.captureError,
			providerResponseID: c.providerResponseID,
			status:             c.status,
		}
	}
	body, truncated, err := marshalCapturePayload(capturePayload{
		SchemaVersion: 2,
		CaptureMode:   captureMode,
		AssistantText: text,
	}, c.maxContent)
	if err != nil {
		return responseCapture{
			truncated:          c.textTruncated,
			errorCode:          c.errorCode,
			captureError:       joinCaptureErrors(c.captureError, "response_encode_failed"),
			providerResponseID: c.providerResponseID,
			status:             c.status,
		}
	}
	return responseCapture{
		body:               body,
		truncated:          c.textTruncated || truncated,
		errorCode:          c.errorCode,
		captureError:       c.captureError,
		providerResponseID: c.providerResponseID,
		status:             c.status,
	}
}

func (c *responseCollector) appendText(key responsePartKey, text string) {
	if text == "" || c.textTruncated {
		return
	}
	remaining := c.maxContent - c.textBytes
	if remaining <= 0 {
		c.textTruncated = true
		return
	}
	part := truncateUTF8(text, remaining)
	if part != text {
		c.textTruncated = true
	}
	if part == "" {
		return
	}
	builder := c.parts[key]
	if builder == nil {
		builder = &strings.Builder{}
		c.parts[key] = builder
	}
	builder.WriteString(part)
	c.textBytes += len(part)
}

func (c *responseCollector) completeResponsesTextPart(key responsePartKey, text string) {
	if part := c.parts[key]; part != nil {
		// Only fill missing text; keep conflicting text already observed on the stream.
		suffix, ok := strings.CutPrefix(text, part.String())
		if !ok {
			return
		}
		text = suffix
	}
	c.appendText(key, text)
}

func (c *responseCollector) joinParts() string {
	keys := make([]responsePartKey, 0, len(c.parts))
	for key := range c.parts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].output == keys[j].output {
			return keys[i].content < keys[j].content
		}
		return keys[i].output < keys[j].output
	})
	texts := make([]string, 0, len(keys))
	for _, key := range keys {
		if text := c.parts[key].String(); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

func (c *responseCollector) consumeSSEPayload(payload []byte) {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	c.captureVisibleError(payload)
	if c.protocol != protocolOpenAIResponses {
		if code := extractSafeErrorCode(payload); code != "" {
			c.errorCode = code
		}
	}
	switch c.protocol {
	case protocolOpenAIChat:
		var event struct {
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Content json.RawMessage `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if common.Unmarshal(payload, &event) != nil {
			return
		}
		for _, choice := range event.Choices {
			if choice.Index == 0 {
				c.appendText(responsePartKey{}, extractResponseTextContent(choice.Delta.Content, "text", "output_text"))
			}
		}
	case protocolOpenAIResponses:
		var event struct {
			Type         string               `json:"type"`
			Delta        string               `json:"delta"`
			Text         string               `json:"text"`
			OutputIndex  int                  `json:"output_index"`
			ContentIndex int                  `json:"content_index"`
			Response     responsesAuditResult `json:"response"`
			Error        auditError           `json:"error"`
			Code         json.RawMessage      `json:"code"`
		}
		if common.Unmarshal(payload, &event) == nil {
			c.applyResponsesResult(event.Response, event.Type)
			if code := event.Error.safeCode(); event.Type == "error" || event.Type == "response.error" || code != "" {
				c.status = "failed"
				if code == "" {
					code = (auditError{Code: event.Code}).safeCode()
				}
				if code != "" {
					c.errorCode = code
				}
			}
			if event.Response.ID != "" {
				c.providerResponseID = event.Response.ID
			}
			switch event.Type {
			case "response.output_text.delta":
				c.appendText(responsePartKey{output: event.OutputIndex, content: event.ContentIndex}, event.Delta)
			case "response.output_text.done":
				c.completeResponsesTextPart(responsePartKey{output: event.OutputIndex, content: event.ContentIndex}, event.Text)
			case "response.completed", "response.done", "response.incomplete", "response.failed", "response.error", "response.cancelled", "response.canceled":
				c.captureResponsesOutput(event.Response)
			}
		}
	case protocolClaude:
		var event struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if common.Unmarshal(payload, &event) == nil && event.Type == "content_block_delta" && event.Delta.Type == "text_delta" {
			c.appendText(responsePartKey{output: event.Index}, event.Delta.Text)
		}
	case protocolGemini:
		c.consumeGeminiResponse(payload)
	}
}

func (c *responseCollector) consumeNonStreaming(raw []byte) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	c.captureVisibleError(raw)
	if c.protocol != protocolOpenAIResponses {
		if code := extractSafeErrorCode(raw); code != "" {
			c.errorCode = code
		}
	}
	switch c.protocol {
	case protocolOpenAIChat:
		var response struct {
			Choices []struct {
				Index   int `json:"index"`
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if common.Unmarshal(raw, &response) != nil {
			c.captureError = joinCaptureErrors(c.captureError, "response_parse_failed")
			return
		}
		for _, choice := range response.Choices {
			if choice.Index == 0 {
				c.appendText(responsePartKey{}, extractResponseTextContent(choice.Message.Content, "text", "output_text"))
			}
		}
	case protocolOpenAIResponses:
		var response responsesAuditResult
		if common.Unmarshal(raw, &response) != nil {
			c.captureError = joinCaptureErrors(c.captureError, "response_parse_failed")
			return
		}
		c.applyResponsesResult(response, "")
		c.providerResponseID = response.ID
		c.captureResponsesOutput(response)
	case protocolClaude:
		var response struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if common.Unmarshal(raw, &response) != nil {
			c.captureError = joinCaptureErrors(c.captureError, "response_parse_failed")
			return
		}
		for index, content := range response.Content {
			if content.Type == "text" {
				c.appendText(responsePartKey{output: index}, content.Text)
			}
		}
	case protocolGemini:
		c.consumeGeminiResponse(raw)
	case protocolLegacyCompletion:
		// Legacy completion prompts have no reliable user/system boundary, so
		// neither side is persisted as conversation content.
	}
}

// Large-request summaries retain client-visible failure details as response
// text, alongside any partial reply. Small requests keep their capture policy.
func (c *responseCollector) captureVisibleError(raw []byte) {
	if !c.captureErrorText {
		return
	}
	var envelope struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
		Response struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return
	}
	message := envelope.Error.Message
	if message == "" {
		message = envelope.Response.Error.Message
	}
	if message == "" && (envelope.Type == "error" || envelope.Type == "response.error") {
		message = envelope.Message
	}
	if message != "" {
		c.errorText = truncateUTF8(message, c.maxContent)
		c.errorTextTruncated = len(c.errorText) < len(message)
	}
}

func (c *responseCollector) consumeGeminiResponse(raw []byte) {
	var response struct {
		Candidates []struct {
			Index   int `json:"index"`
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if common.Unmarshal(raw, &response) != nil {
		c.captureError = joinCaptureErrors(c.captureError, "response_parse_failed")
		return
	}
	if len(response.Candidates) == 0 {
		return
	}
	for partIndex, part := range response.Candidates[0].Content.Parts {
		if !part.Thought {
			c.appendText(responsePartKey{content: partIndex}, part.Text)
		}
	}
}

type auditError struct {
	Code json.RawMessage `json:"code"`
	Type string          `json:"type"`
}

func (e auditError) safeCode() string {
	var code string
	if len(e.Code) > 0 && common.GetJsonType(e.Code) == "string" && common.Unmarshal(e.Code, &code) == nil && code != "" {
		return code
	}
	return e.Type
}

type responsesAuditResult struct {
	ID                string     `json:"id"`
	Status            string     `json:"status"`
	Error             auditError `json:"error"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output json.RawMessage `json:"output"`
}

func (c *responseCollector) captureResponsesOutput(result responsesAuditResult) {
	var outputs []json.RawMessage
	if len(result.Output) == 0 || common.Unmarshal(result.Output, &outputs) != nil {
		return
	}
	for outputIndex, rawOutput := range outputs {
		var output struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if common.Unmarshal(rawOutput, &output) != nil || output.Type != "message" || (output.Role != "" && output.Role != "assistant") {
			continue
		}
		for contentIndex, content := range output.Content {
			if content.Type == "output_text" {
				c.completeResponsesTextPart(responsePartKey{output: outputIndex, content: contentIndex}, content.Text)
			}
		}
	}
}

func (c *responseCollector) applyResponsesResult(result responsesAuditResult, eventType string) {
	status := result.Status
	switch eventType {
	case "response.completed":
		status = "completed"
	case "response.failed", "response.error":
		status = "failed"
	case "response.incomplete":
		status = "incomplete"
	case "response.cancelled", "response.canceled":
		status = "cancelled"
	}
	// A later event must not erase a failure already observed in this stream.
	if c.status != "failed" {
		switch status {
		case "completed", "failed", "incomplete":
			c.status = status
		case "cancelled", "canceled":
			c.status = "incomplete"
		case "in_progress", "queued":
			if eventType == "" {
				c.status = "incomplete"
			}
		}
	}
	if code := result.Error.safeCode(); code != "" {
		c.errorCode = code
		c.status = "failed"
	}
	if status == "incomplete" && result.IncompleteDetails.Reason != "" {
		c.captureError = joinCaptureErrors(c.captureError, "response_incomplete_"+safeDiagnosticValue(result.IncompleteDetails.Reason))
	}
}

func extractSafeErrorCode(raw []byte) string {
	var value struct {
		Error auditError `json:"error"`
	}
	if common.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value.Error.safeCode()
}

type limitedBuffer struct {
	buffer    bytes.Buffer
	maxBytes  int
	truncated bool
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	return &limitedBuffer{maxBytes: maxBytes}
}

func (b *limitedBuffer) Write(data []byte) {
	if b.truncated || len(data) == 0 {
		return
	}
	remaining := b.maxBytes - b.buffer.Len()
	if remaining <= 0 {
		b.truncated = true
		return
	}
	if len(data) > remaining {
		_, _ = b.buffer.Write(data[:remaining])
		b.truncated = true
		return
	}
	_, _ = b.buffer.Write(data)
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buffer.Bytes()
}

func (b *limitedBuffer) Truncated() bool {
	return b.truncated
}

type sseDecoder struct {
	maxFrame      int
	line          []byte
	lineOverflow  bool
	frame         []byte
	frameOverflow bool
	oversized     bool
	handle        func([]byte)
}

func newSSEDecoder(maxFrame int, handle func([]byte)) *sseDecoder {
	return &sseDecoder{maxFrame: maxFrame, handle: handle}
}

func (d *sseDecoder) Write(data []byte) {
	for _, value := range data {
		if value == '\n' {
			d.finishLine()
			continue
		}
		if d.lineOverflow {
			continue
		}
		if len(d.line) >= d.maxFrame {
			d.line = d.line[:0]
			d.lineOverflow = true
			d.frameOverflow = true
			d.oversized = true
			continue
		}
		d.line = append(d.line, value)
	}
}

func (d *sseDecoder) Flush() {
	if len(d.line) > 0 || d.lineOverflow {
		d.finishLine()
	}
	d.finishFrame()
}

func (d *sseDecoder) Oversized() bool {
	return d.oversized
}

func (d *sseDecoder) finishLine() {
	if d.lineOverflow {
		d.lineOverflow = false
		d.line = d.line[:0]
		return
	}
	line := bytes.TrimSuffix(d.line, []byte{'\r'})
	if len(line) == 0 {
		d.finishFrame()
		d.line = d.line[:0]
		return
	}
	if bytes.HasPrefix(line, []byte("data:")) && !d.frameOverflow {
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		extra := len(payload)
		if len(d.frame) > 0 {
			extra++
		}
		if len(d.frame)+extra > d.maxFrame {
			d.frame = d.frame[:0]
			d.frameOverflow = true
			d.oversized = true
		} else {
			if len(d.frame) > 0 {
				d.frame = append(d.frame, '\n')
			}
			d.frame = append(d.frame, payload...)
		}
	}
	d.line = d.line[:0]
}

func (d *sseDecoder) finishFrame() {
	if !d.frameOverflow && len(d.frame) > 0 {
		d.handle(d.frame)
	}
	d.frame = d.frame[:0]
	d.frameOverflow = false
}

func marshalCapturePayload(payload capturePayload, maxBytes int) (string, bool, error) {
	encoded, err := common.Marshal(payload)
	if err != nil {
		return "", false, err
	}
	if len(encoded) <= maxBytes {
		return string(encoded), false, nil
	}

	text := payload.UserInput
	if text == "" {
		text = payload.AssistantText
	}
	low, high := 0, len(text)
	var best []byte
	for low <= high {
		mid := low + (high-low)/2
		candidateText := truncateUTF8(text, mid)
		candidate := payload
		if payload.UserInput != "" {
			candidate.UserInput = candidateText
		} else {
			candidate.AssistantText = candidateText
		}
		candidateEncoded, marshalErr := common.Marshal(candidate)
		if marshalErr != nil {
			return "", false, marshalErr
		}
		if len(candidateEncoded) <= maxBytes {
			best = candidateEncoded
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best == nil {
		return "", false, io.ErrShortBuffer
	}
	return string(best), true, nil
}

func truncateUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(text[:end]) {
		end--
	}
	return text[:end]
}

func joinCaptureErrors(errors ...string) string {
	seen := make(map[string]struct{}, len(errors))
	var result []string
	for _, value := range errors {
		for _, code := range strings.Split(value, ",") {
			code = strings.TrimSpace(code)
			if code == "" {
				continue
			}
			if _, exists := seen[code]; exists {
				continue
			}
			seen[code] = struct{}{}
			result = append(result, code)
		}
	}
	return strings.Join(result, ",")
}
