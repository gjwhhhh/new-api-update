package conversationaudit

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func TestLocalSensitiveRejectionAuditKeepsPrivateEvidence(t *testing.T) {
	db := setupResponseTurnTest(t)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.Log{}, &model.AuditLog{}))
	oldLogDB, oldLogging := model.LOG_DB, constant.ErrorLogEnabled
	oldRedis := common.RedisEnabled
	oldLogType := common.LogDatabaseType()
	model.LOG_DB, constant.ErrorLogEnabled = db, false
	common.RedisEnabled = false
	const word = "fixture-trigger"
	t.Cleanup(func() {
		model.LOG_DB, constant.ErrorLogEnabled = oldLogDB, oldLogging
		common.RedisEnabled = oldRedis
		common.SetLogDatabaseType(oldLogType)
	})
	if dsn := os.Getenv("TEST_SENSITIVE_LOG_DSN"); dsn != "" {
		t.Setenv("LOG_SQL_DSN", dsn)
		oldMaster := common.IsMasterNode
		common.IsMasterNode = true
		t.Cleanup(func() { common.IsMasterNode = oldMaster })
		require.NoError(t, model.InitLogDB())
		logConn, err := model.LOG_DB.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, logConn.Close()) })
	}
	user := model.User{Username: "fixture-user", AffCode: "fix1", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1}
	admin := model.User{Username: "fixture-admin", AffCode: "fix2", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&admin).Error)
	userSession, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "fixture")
	require.NoError(t, err)
	adminSession, err := service.CreateLoginSession(admin.Id, "password", "127.0.0.1", "fixture")
	require.NoError(t, err)
	engine := gin.New()
	engine.POST("/v1/responses", func(c *gin.Context) {
		c.Set("id", user.Id)
		c.Set(common.RequestIdKey, c.GetHeader("X-Test-Request-ID"))
	}, service.RelayFailureLog(""), CaptureMiddleware(), func(c *gin.Context) {
		var request dto.OpenAIResponsesRequest
		require.NoError(t, c.ShouldBindJSON(&request))
		policy := &model.PromptTextFilterPolicy{
			Enabled:    true,
			Keywords:   []string{word},
			RejectMode: model.PromptRejectModeSensitive,
			Target:     model.PromptTextFilterTarget{Scope: "all"},
		}
		apiErr := service.CheckRelayPromptSensitive(c, &request, request.GetTokenCountMeta().CombineText, policy, 0)
		require.NotNil(t, apiErr)
		service.SetRelayFinalError(c, apiErr)
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
	})
	registerRoutes(engine.Group("/api"))
	for _, tc := range []struct {
		id, contentType, input, source, captureError, userText, matchContent string
	}{
		{"tool", "application/json", `{"previous_response_id":"resp_parent","input":[{"type":"function_call_output","output":"fixture-trigger private tool result"}]}`, "tool_context", "no_visible_text", "", "fixture-trigger private tool result"},
		{"tool-definition", "application/json", `{"input":[{"type":"function_call_output","output":"private tool result"}],"tools":[{"description":"fixture-trigger private definition"}]}`, "tool_definitions", "no_new_user_text", "", `[{"description":"fixture-trigger private definition"}]`},
		{"user-before-tool", "application/json", `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"please continue this turn"}]},{"type":"function_call_output","output":"fixture-trigger private tool result"}]}`, "tool_context", "", "please continue this turn", "fixture-trigger private tool result"},
		{"current-user", "application/json", `{"input":"fixture-trigger current request"}`, "current_user_text", "", word + " current request", word + " current request"},
		{"unsupported-content-type", "application/octet-stream", `{"input":"fixture-trigger current request"}`, "current_user_text", "unsupported_request_protocol", "", word + " current request"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.input))
			request.Header.Set("Content-Type", tc.contentType)
			request.Header.Set("X-Test-Request-ID", tc.id)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.Contains(t, response.Body.String(), "cyber_policy")
			assert.NotContains(t, response.Body.String(), word)

			var log model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ?", tc.id).Take(&log).Error)
			assert.Equal(t, "sensitive_words_detected", log.ErrorCode)
			assert.Contains(t, log.Other, `"error_source":"local"`)
			assert.Contains(t, log.Other, `"prompt_text_filter_scope":"all"`)
			assert.NotContains(t, log.Content+log.Other, word)

			var audit ConversationAudit
			require.NoError(t, db.Where("request_id = ?", tc.id).First(&audit).Error)
			assert.Equal(t, "failed", audit.Status)
			assert.Equal(t, tc.captureError, audit.CaptureError)
			assert.NotEmpty(t, audit.RequestCiphertext)
			assert.NotContains(t, audit.RequestCiphertext, word)

			endpoint := "/api/custom/conversation-audits/" + tc.id
			for _, denied := range []struct {
				token  string
				status int
			}{{"", http.StatusUnauthorized}, {userSession.AccessToken, http.StatusForbidden}} {
				deniedRequest := httptest.NewRequest(http.MethodGet, endpoint, nil)
				if denied.token != "" {
					deniedRequest.Header.Set("Authorization", "Bearer "+denied.token)
				}
				result := httptest.NewRecorder()
				engine.ServeHTTP(result, deniedRequest)
				assert.Equal(t, denied.status, result.Code)
				assert.NotContains(t, result.Body.String(), word)
			}

			detail := httptest.NewRecorder()
			detailRequest := httptest.NewRequest(http.MethodGet, endpoint, nil)
			detailRequest.Header.Set("Authorization", "Bearer "+adminSession.AccessToken)
			engine.ServeHTTP(detail, detailRequest)
			require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
			assert.Contains(t, detail.Header().Get("Cache-Control"), "no-store")
			var payload struct {
				Data struct {
					Request string                      `json:"request"`
					Match   service.RelaySensitiveMatch `json:"local_sensitive_match"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(detail.Body.Bytes(), &payload))
			assert.Equal(t, "local_prompt_sensitive_words", payload.Data.Match.Rule)
			assert.Equal(t, word, payload.Data.Match.Word)
			assert.Equal(t, tc.source, payload.Data.Match.Source)
			assert.Equal(t, tc.matchContent, payload.Data.Match.Content)
			assert.False(t, payload.Data.Match.ContentTruncated)
			if tc.userText != "" {
				assert.Equal(t, tc.userText, decodedPayloadField(t, payload.Data.Request, "user_input"))
			} else {
				assert.Empty(t, payload.Data.Request)
			}
		})
	}
}

func TestCaptureCyberRejectionWithoutVisibleText(t *testing.T) {
	db := setupResponseTurnTest(t)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", 1)
		c.Set(common.RequestIdKey, "cyber-without-text")
	})
	engine.POST("/v1/responses", CaptureMiddleware(), func(c *gin.Context) {
		service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
		c.Status(http.StatusForbidden)
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":[{"type":"function_call_output","call_id":"test","output":"not user text"}]}`))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(httptest.NewRecorder(), request)
	var audit ConversationAudit
	require.NoError(t, db.Where("request_id = ?", "cyber-without-text").First(&audit).Error)
	assert.Equal(t, "failed", audit.Status)
	assert.Equal(t, "cyber_policy", audit.ErrorCode)
	assert.Empty(t, audit.CaptureError)
	assert.True(t, audit.FullPayload)
	assert.Equal(t, `{"input":[{"type":"function_call_output","call_id":"test","output":"not user text"}]}`, mustDecryptAuditContent(t, &audit, "request"))
	assert.Empty(t, audit.ResponseCiphertext)
}

func TestCaptureCyberRejectionBackfillsUserTextBeforeToolOutput(t *testing.T) {
	db := setupResponseTurnTest(t)
	setCyberCapturePolicy(t, common.GetPointer(false))
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", 1)
		c.Set(common.RequestIdKey, "cyber-with-user-text")
	})
	engine.POST("/v1/responses", CaptureMiddleware(), func(c *gin.Context) {
		service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
		c.Status(http.StatusForbidden)
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"keep this user input"}]},{"type":"function_call_output","call_id":"test","output":"tool result"}]}`))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(httptest.NewRecorder(), request)

	var audit ConversationAudit
	require.NoError(t, db.Where("request_id = ?", "cyber-with-user-text").First(&audit).Error)
	assert.Equal(t, "failed", audit.Status)
	assert.Equal(t, "cyber_policy", audit.ErrorCode)
	assert.Empty(t, audit.CaptureError)
	assert.Equal(t, "keep this user input", decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "request"), "user_input"))
	assert.Empty(t, audit.ResponseCiphertext)
}

func TestCaptureSuccessfulResponsesBackfillsUserTextBeforeToolOutput(t *testing.T) {
	db := setupResponseTurnTest(t)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", 1)
		c.Set(common.RequestIdKey, "successful-user-before-tool")
	})
	engine.POST("/v1/responses", CaptureMiddleware(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"id":     "resp-successful-tool-turn",
			"status": "completed",
			"output": []gin.H{{"type": "function_call", "name": "lookup"}},
		})
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"successful user input"}]},{"type":"function_call_output","call_id":"test","output":"tool result"}]}`))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(httptest.NewRecorder(), request)

	var audit ConversationAudit
	require.NoError(t, db.Where("request_id = ?", "successful-user-before-tool").First(&audit).Error)
	assert.Equal(t, "completed", audit.Status)
	assert.Equal(t, "successful user input", decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "request"), "user_input"))
	assert.Empty(t, audit.ResponseCiphertext)
}

func TestCaptureCyberContinuationKeepsParentUserText(t *testing.T) {
	db := setupResponseTurnTest(t)
	setCyberCapturePolicy(t, common.GetPointer(false))
	root := persist(
		newResponseTurnContext("cyber-parent", 1),
		capturePayloadJSON(t, capturePayload{SchemaVersion: 2, CaptureMode: "latest_user_text", UserInput: "parent user input"}),
		"",
		"",
		"",
		false,
		false,
		false,
		"completed",
		http.StatusOK,
		responseIdentity{protocol: protocolOpenAIResponses, responseID: "resp-cyber-parent"},
	)
	require.NotNil(t, root)

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", 1)
		c.Set(common.RequestIdKey, "cyber-continuation")
	})
	engine.POST("/v1/responses", CaptureMiddleware(), func(c *gin.Context) {
		service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
		c.Status(http.StatusForbidden)
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"previous_response_id":"resp-cyber-parent","input":[{"type":"function_call_output","call_id":"test","output":"tool result"}]}`))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(httptest.NewRecorder(), request)

	var segment ConversationAuditResponseSegment
	require.NoError(t, db.Where("request_id = ?", "cyber-continuation").First(&segment).Error)
	assert.Equal(t, root.ID, segment.AuditID)
	assert.Zero(t, segment.ResponseLength)

	var audit ConversationAudit
	require.NoError(t, db.First(&audit, root.ID).Error)
	assert.Equal(t, "failed", audit.Status)
	assert.Equal(t, "cyber_policy", audit.ErrorCode)
	assert.Equal(t, "parent user input", decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "request"), "user_input"))
}

func TestCaptureResponsesWS(t *testing.T) {
	db := setupResponseTurnTest(t)
	setCyberCapturePolicy(t, common.GetPointer(false))
	engine := gin.New()
	engine.POST("/v1/responses", func(c *gin.Context) {
		c.Set("id", 1)
		c.Set(common.RequestIdKey, c.GetHeader("X-Test-Request-ID"))
	}, CaptureResponsesWS(), func(c *gin.Context) {
		switch c.GetString(common.RequestIdKey) {
		case "failed":
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.output_text.delta","delta":"partial reply"}`))
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.failed","response":{"id":"failed-turn","error":{"code":"cyber_policy","message":"not visible"}}}`))
			service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
		case "disconnected":
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.output_text.done","text":"finished text before disconnect"}`))
		case "continuation":
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.completed","response":{"id":"ws-child","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"child reply"}]}]}}`))
		default:
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.output_text.delta","delta":"first part"}`))
			service.ObserveRelayAuditFrame(c, []byte(`{"type":"response.done","response":{"id":"ws-parent","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first part"},{"type":"output_text","text":"terminal-only part"}]},{"type":"custom_tool_call_output","output":"private tool result"}]}}`))
		}
	})
	for _, tc := range []struct {
		id, input, status, reply string
		enabled                  bool
	}{
		{id: "failed", status: "failed", reply: "partial reply"},
		{id: "disabled"},
		{id: "enabled", enabled: true, status: "completed", reply: "first part\nterminal-only part"},
		{id: "continuation", input: `{"previous_response_id":"ws-parent","input":[{"type":"function_call_output","output":"private tool result"}]}`, enabled: true, status: "completed", reply: "child reply"},
		{id: "disconnected", enabled: true, status: "incomplete", reply: "finished text before disconnect"},
	} {
		runtimeState.Lock()
		runtimeState.config.CaptureWSSuccess = tc.enabled
		runtimeState.config.CaptureFullPayload = true // WebSockets must still use summary mode.
		runtimeState.Unlock()
		input := tc.input
		if input == "" {
			input = `{"input":"turn input","instructions":"private instructions"}`
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(input))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Test-Request-ID", tc.id)
		engine.ServeHTTP(httptest.NewRecorder(), request)
		var audit ConversationAudit
		err := db.Where("request_id = ?", tc.id).Take(&audit).Error
		if tc.id == "continuation" {
			require.ErrorIs(t, err, gorm.ErrRecordNotFound)
			var root ConversationAudit
			require.NoError(t, db.Where("request_id = ?", "enabled").Take(&root).Error)
			segments, match, err := decryptAuditResponseSegments(db, &root, tc.id, root.CreatedAt)
			require.NoError(t, err)
			require.NotNil(t, match)
			require.Len(t, segments, 1)
			assert.Equal(t, tc.reply, decodedPayloadField(t, segments[match.ResponseIndex], "assistant_text"))
			continue
		}
		if tc.status == "" {
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			continue
		}
		require.NoError(t, err)
		assert.False(t, audit.FullPayload)
		assert.Equal(t, tc.status, audit.Status)
		assert.Equal(t, "turn input", decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "request"), "user_input"))
		assert.Equal(t, tc.reply, decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "response"), "assistant_text"))
		if tc.id == "failed" {
			assert.Equal(t, "cyber_policy", audit.ErrorCode)
		}
	}
}

func TestExtractLastMessageTextStoresOnlyCurrentUserInput(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"system","content":"private system"},{"role":"user","content":"old question"},{"role":"assistant","content":"old answer"},{"role":"user","content":[{"type":"text","text":"current question"},{"type":"image_url","image_url":{"url":"data:image/png;base64,secret"}}]}]}`)

	text, captureError := extractLatestUserText(protocolOpenAIChat, raw)
	require.Empty(t, captureError)
	assert.Equal(t, "current question", text)
	assert.NotContains(t, text, "private system")
	assert.NotContains(t, text, "old question")
	assert.NotContains(t, text, "secret")
}

func TestExtractLastMessageTextDoesNotRepeatHistoryForToolContinuation(t *testing.T) {
	testCases := []struct {
		name     string
		protocol conversationProtocol
		raw      string
	}{
		{
			name:     "openai chat tool message",
			protocol: protocolOpenAIChat,
			raw:      `{"messages":[{"role":"user","content":"do not repeat"},{"role":"tool","content":"tool output"}]}`,
		},
		{
			name:     "claude tool result",
			protocol: protocolClaude,
			raw:      `{"messages":[{"role":"user","content":"do not repeat"},{"role":"assistant","content":[{"type":"tool_use","id":"tool-1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"result"}]}]}`,
		},
		{
			name:     "responses function output",
			protocol: protocolOpenAIResponses,
			raw:      `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"do not repeat"}]},{"type":"function_call_output","call_id":"call-1","output":"result"}]}`,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			text, captureError := extractLatestUserText(testCase.protocol, []byte(testCase.raw))
			assert.Empty(t, text)
			assert.Equal(t, "no_new_user_text", captureError)
		})
	}
}

func TestExtractResponsesInputAfterLargeContext(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","instructions":"` + strings.Repeat("s", 300*1024) + `","tools":[{"description":"` + strings.Repeat("t", 300*1024) + `"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"latest input"}]}]}`)
	require.Greater(t, len(raw), defaultMaxContentBytes)
	require.Less(t, len(raw), defaultMaxParseBytes)

	text, captureError := extractLatestUserText(protocolOpenAIResponses, raw)
	require.Empty(t, captureError)
	assert.Equal(t, "latest input", text)
}

func TestExtractGeminiInputStoresOnlyFinalUserTextParts(t *testing.T) {
	raw := []byte(`{"systemInstruction":{"parts":[{"text":"private system"}]},"contents":[{"role":"user","parts":[{"text":"old input"}]},{"role":"model","parts":[{"text":"old response"}]},{"role":"user","parts":[{"text":"first block"},{"inlineData":{"mimeType":"image/png","data":"secret"}},{"functionResponse":{"name":"lookup","response":{"value":"secret"}}},{"text":"second block"}]}]}`)

	text, captureError := extractLatestUserText(protocolGemini, raw)
	require.Empty(t, captureError)
	assert.Equal(t, "first block\nsecond block", text)
	assert.NotContains(t, text, "private system")
	assert.NotContains(t, text, "secret")
}

func TestCaptureRequestRestoresBodyStorageAndDoesNotPersistRawJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw := []byte(`{"messages":[{"role":"system","content":"private"},{"role":"user","content":"current"}]}`)
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(raw)))
	request.Header.Set("Content-Type", "application/json")
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = request
	storage, err := common.CreateBodyStorage(raw)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	context.Set(common.KeyBodyStorage, storage)

	captured := captureRequest(context, protocolOpenAIChat, defaultMaxParseBytes, defaultMaxContentBytes, false)
	require.Empty(t, captured.captureError)
	assert.NotContains(t, captured.body, "private")
	forwarded, err := io.ReadAll(context.Request.Body)
	require.NoError(t, err)
	assert.Equal(t, raw, forwarded)
}

func TestCaptureRequestOverParseLimitStoresOnlyErrorCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("x", 2048) + `"}]}`)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(raw)))
	context.Request.Header.Set("Content-Type", "application/json")
	storage, err := common.CreateBodyStorage(raw)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	context.Set(common.KeyBodyStorage, storage)

	captured := captureRequest(context, protocolOpenAIChat, 1024, defaultMaxContentBytes, false)
	assert.Empty(t, captured.body)
	assert.Equal(t, captureErrorRequestParseLimitExceeded, captured.captureError)
}

func TestCaptureRequestSkipsOversizedContentLengthWithoutReadingBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
	request.Body = io.NopCloser(errorReader{err: io.ErrUnexpectedEOF})
	request.ContentLength = 8 << 20
	request.Header.Set("Content-Type", "application/json")
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = request

	captured := captureRequest(context, protocolOpenAIChat, 1024, defaultMaxContentBytes, false)
	assert.Empty(t, captured.body)
	assert.Equal(t, captureErrorRequestParseLimitExceeded, captured.captureError)
	assert.Equal(t, 8<<20, captured.requestBytes)
	_, exists := context.Get(common.KeyBodyStorage)
	assert.False(t, exists)
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestCaptureRequestFullPayloadPreservesRawJSONBeyondSummaryLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw := []byte(`{"messages":[{"role":"system","content":"private system"},{"role":"user","content":"current"}],"metadata":{"trace":"full request"}}`)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(raw)))
	context.Request.Header.Set("Content-Type", "application/json")
	storage, err := common.CreateBodyStorage(raw)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	context.Set(common.KeyBodyStorage, storage)

	captured := captureRequest(context, protocolOpenAIChat, len(raw), 32, true)
	require.Empty(t, captured.captureError)
	assert.True(t, captured.fullPayload)
	assert.False(t, captured.truncated)
	assert.Equal(t, string(raw), captured.body)
	forwarded, err := io.ReadAll(context.Request.Body)
	require.NoError(t, err)
	assert.Equal(t, raw, forwarded)
}

func TestOpenAIChatSSECombinesCharacterDeltasAndKeepsWhitespace(t *testing.T) {
	collector := newResponseCollector(protocolOpenAIChat, defaultMaxContentBytes, defaultMaxParseBytes, false)
	stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":1,\"delta\":{\"content\":\"ignored\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\" \"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"}}]}\n\n" +
		"data: [DONE]\n\n"
	for _, fragment := range []string{stream[:17], stream[17:53], stream[53:121], stream[121:]} {
		collector.Write([]byte(fragment), true)
	}

	body, truncated, _, captureError := collector.Finalize()
	require.Empty(t, captureError)
	assert.False(t, truncated)
	assert.Equal(t, "Hello world", decodedPayloadField(t, body, "assistant_text"))
}

func TestFullPayloadResponseCollectorPreservesRawSSE(t *testing.T) {
	stream := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"private\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"visible\"}}\n\n"
	collector := newResponseCollector(protocolClaude, len(stream), defaultMaxParseBytes, true)
	collector.Write([]byte(stream[:41]), true)
	collector.Write([]byte(stream[41:]), true)

	captured := collector.FinalizeCapture()
	assert.Equal(t, stream, captured.body)
	assert.False(t, captured.truncated)
	assert.Contains(t, captured.body, "thinking_delta")
}

func TestFullPayloadResponseCollectorMarksContentLimit(t *testing.T) {
	collector := newResponseCollector(protocolClaude, defaultMaxContentBytes, 8, true)
	collector.Write([]byte(`{"content":[{"type":"text","text":"response"}]}`), false)

	captured := collector.FinalizeCapture()
	assert.Equal(t, `{"conten`, captured.body)
	assert.True(t, captured.truncated)
}

func TestResponsesSSEOrdersOutputTextByIndexes(t *testing.T) {
	collector := newResponseCollector(protocolOpenAIResponses, defaultMaxContentBytes, defaultMaxParseBytes, false)
	collector.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":1,\"content_index\":0,\"delta\":\"second\"}\n\n"), true)
	collector.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"first\"}\n\n"), true)

	collector.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"), true)
	body, _, _, captureError := collector.Finalize()
	require.Empty(t, captureError)
	assert.Equal(t, "first\nsecond", decodedPayloadField(t, body, "assistant_text"))
}

func TestResponsesSSECompletesVisibleTextWithoutReplacingDeltas(t *testing.T) {
	const parentPrefix = `{"type":"response.output_text.delta","delta":"第一段"}`
	const textDone = `{"type":"response.output_text.done","text":"第一段结束"}`
	const completed = `{"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"第一段结束"}]}]}}`
	for _, tc := range []struct {
		name, text, status string
		events             []string
	}{
		{name: "text done without deltas", events: []string{textDone}, text: "第一段结束", status: "incomplete"},
		{name: "text done fills a partial delta", events: []string{parentPrefix, textDone}, text: "第一段结束", status: "incomplete"},
		{name: "terminal fills a partial delta", events: []string{parentPrefix, completed}, text: "第一段结束", status: "completed"},
		{name: "terminal does not duplicate text done", events: []string{parentPrefix, textDone, completed}, text: "第一段结束", status: "completed"},
		{name: "conflicting final text preserves delta", events: []string{`{"type":"response.output_text.delta","delta":"already sent"}`, textDone, completed}, text: "already sent", status: "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := newResponseCollector(protocolOpenAIResponses, defaultMaxContentBytes, defaultMaxParseBytes, false)
			for _, event := range tc.events {
				collector.Write([]byte("data: "+event+"\n\n"), true)
			}
			captured := collector.FinalizeCapture()
			assert.Equal(t, tc.status, captured.status)
			assert.Equal(t, tc.text, decodedPayloadField(t, captured.body, "assistant_text"))
			if tc.status == "incomplete" {
				assert.Equal(t, "response_terminal_missing", captured.captureError)
			} else {
				assert.Empty(t, captured.captureError)
			}
		})
	}
}

func TestClaudeAndGeminiStreamingStoreVisibleTextOnly(t *testing.T) {
	testCases := []struct {
		name     string
		protocol conversationProtocol
		stream   string
		want     string
	}{
		{
			name:     "claude",
			protocol: protocolClaude,
			stream:   "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"private\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"visible text\"}}\n\n",
			want:     "visible text",
		},
		{
			name:     "gemini",
			protocol: protocolGemini,
			stream:   "data: {\"candidates\":[{\"index\":0,\"content\":{\"parts\":[{\"thought\":true,\"text\":\"private\"},{\"text\":\"visible text\"}]}},{\"index\":1,\"content\":{\"parts\":[{\"text\":\"ignored\"}]}}]}\n\n",
			want:     "visible text",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			collector := newResponseCollector(testCase.protocol, defaultMaxContentBytes, defaultMaxParseBytes, false)
			collector.Write([]byte(testCase.stream), true)
			body, _, _, captureError := collector.Finalize()
			require.Empty(t, captureError)
			assert.Equal(t, testCase.want, decodedPayloadField(t, body, "assistant_text"))
		})
	}
}

func TestNonStreamingResponsesStoreOnlyAssistantText(t *testing.T) {
	collector := newResponseCollector(protocolOpenAIResponses, defaultMaxContentBytes, defaultMaxParseBytes, false)
	collector.Write([]byte(`{"output":[{"type":"reasoning","content":[{"type":"summary_text","text":"private reasoning"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first paragraph"},{"type":"output_text","text":"second paragraph"}]},{"type":"function_call","arguments":"secret"}]}`), false)

	body, truncated, _, captureError := collector.Finalize()
	require.Empty(t, captureError)
	assert.False(t, truncated)
	assert.Equal(t, "first paragraph\nsecond paragraph", decodedPayloadField(t, body, "assistant_text"))
	assert.NotContains(t, body, "private reasoning")
	assert.NotContains(t, body, "secret")
}

func TestSSEDecoderBoundsOversizedFrameWithoutBlockingLaterFrames(t *testing.T) {
	var payloads []string
	decoder := newSSEDecoder(32, func(payload []byte) {
		payloads = append(payloads, string(payload))
	})
	decoder.Write([]byte("data: " + strings.Repeat("x", 64) + "\n\ndata: {\"ok\":true}\n\n"))
	decoder.Flush()

	assert.True(t, decoder.Oversized())
	assert.Equal(t, []string{`{"ok":true}`}, payloads)
}

func TestMarshalCapturePayloadTruncatesOnUTF8Boundary(t *testing.T) {
	body, truncated, err := marshalCapturePayload(capturePayload{
		SchemaVersion: 2,
		CaptureMode:   "latest_user_text",
		UserInput:     strings.Repeat("会", 200),
	}, 180)
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.LessOrEqual(t, len(body), 180)
	assert.True(t, utf8.ValidString(body))
	assert.True(t, utf8.ValidString(decodedPayloadField(t, body, "user_input")))
}

func TestExtractSafeErrorCodeDoesNotKeepErrorMessage(t *testing.T) {
	code := extractSafeErrorCode([]byte(`{"error":{"message":"do not store this","type":"upstream_error","code":"channel_unavailable"}}`))
	assert.Equal(t, "channel_unavailable", code)
}

func TestProtocolForRequestRecognizesCompactAndSkipsBinaryEndpoints(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request.Header.Set("Content-Type", "application/json")
	assert.Equal(t, protocolOpenAIChat, protocolForRequest(request))

	request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
	request.Header.Set("Content-Type", "application/json")
	assert.Equal(t, protocolOpenAIResponses, protocolForRequest(request))
	for _, path := range []string{"/v1/images/generations", "/v1/audio/speech"} {
		request = httptest.NewRequest(http.MethodPost, path, nil)
		request.Header.Set("Content-Type", "application/json")
		assert.Equal(t, protocolUnknown, protocolForRequest(request), path)
	}
}

func decodedPayloadField(t *testing.T, body, field string) string {
	t.Helper()
	var payload map[string]any
	require.NoError(t, common.Unmarshal([]byte(body), &payload))
	value, ok := payload[field].(string)
	require.True(t, ok, "missing %s in %s", field, body)
	return value
}

func setCyberCapturePolicy(t *testing.T, enabled *bool) {
	t.Helper()
	policy := operation_setting.CyberPolicy{Mode: "off", Scope: "all", TTLSeconds: 600, CaptureFullPayload: enabled}
	data, err := common.Marshal(policy)
	require.NoError(t, err)
	common.OptionMapRWMutex.Lock()
	old, had := common.OptionMap[operation_setting.CyberPolicyOptionKey]
	wasNil := common.OptionMap == nil
	if wasNil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMap[operation_setting.CyberPolicyOptionKey] = string(data)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if wasNil {
			common.OptionMap = nil
		} else if had {
			common.OptionMap[operation_setting.CyberPolicyOptionKey] = old
		} else {
			delete(common.OptionMap, operation_setting.CyberPolicyOptionKey)
		}
	})
}

func TestCaptureCyberFullPayload(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		path                                               string
		stream, large, changePolicy, failCapture, ordinary bool
	}{
		{name: "json"},
		{name: "compact", path: "/v1/responses/compact"},
		{name: "ordinary-compact-skipped", path: "/v1/responses/compact", ordinary: true},
		{name: "sse", stream: true},
		{name: "beyond-summary-parse-limit", large: true},
		{name: "in-flight-policy-snapshot", changePolicy: true},
		{name: "disk-capture-failure", large: true, failCapture: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupResponseTurnTest(t)
			path := tc.path
			if path == "" {
				path = "/v1/responses"
			}
			setCyberCapturePolicy(t, nil)
			if tc.failCapture {
				t.Setenv("TMPDIR", t.TempDir()+"/unavailable")
			}
			input := "private tool result"
			if tc.large {
				input = strings.Repeat("private-large-payload-", defaultMaxParseBytes/20+1)
			}
			requestBody := `{"previous_response_id":"resp_parent","input":[{"type":"function_call_output","call_id":"call_private","output":"` + input + `"}],"tools":[{"type":"function","name":"private_tool"}]}`
			responseBody := `{"error":{"code":"cyber_policy","message":"` + input + `"}}`
			contentType := "application/json"
			if tc.ordinary {
				responseBody = `{"id":"compact-success","output":[]}`
			}
			if tc.stream {
				contentType = "text/event-stream"
				responseBody = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"private partial\"}\n\n" + "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"failed\",\"error\":{\"code\":\"cyber_policy\"}}}\n\n"
			}
			engine := gin.New()
			engine.Use(func(c *gin.Context) { c.Set(common.RequestIdKey, tc.name); c.Set("id", 1) })
			engine.POST(path, CaptureMiddleware(), func(c *gin.Context) {
				// Normal relay buffering must remain available even beyond the audit parse limit.
				storage, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				raw, err := storage.Bytes()
				require.NoError(t, err)
				assert.Equal(t, requestBody, string(raw))
				if tc.large && !tc.failCapture {
					patched, err := common.CreateBodyStorage([]byte(`{"input":"normalized provider request"}`))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, patched.Close()) })
					require.NoError(t, storage.Close())
					c.Set(common.KeyBodyStorage, patched)
					c.Request.Body = io.NopCloser(patched)
					c.Request.ContentLength = patched.Size()
				}
				if tc.changePolicy {
					setCyberCapturePolicy(t, common.GetPointer(false))
					runtimeState.Lock()
					runtimeState.config.Enabled = false
					runtimeState.Unlock()
				}
				status := http.StatusOK
				if !tc.ordinary {
					status = http.StatusForbidden
					service.SetRelayFinalError(c, service.CyberPolicyError(status))
				}
				c.Data(status, contentType, []byte(responseBody))
			})
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(requestBody))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			assert.Equal(t, responseBody, recorder.Body.String())
			var audit ConversationAudit
			err := db.Where("request_id = ?", tc.name).Take(&audit).Error
			if tc.ordinary {
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
				return
			}
			require.NoError(t, err)
			assert.True(t, audit.FullPayload)
			if tc.failCapture {
				assert.True(t, audit.RequestTruncated)
				assert.True(t, audit.ResponseTruncated)
				assert.Equal(t, "request_payload_capture_failed,response_payload_capture_failed", audit.CaptureError)
			} else {
				assert.False(t, audit.RequestTruncated)
				assert.Equal(t, requestBody, mustDecryptAuditContent(t, &audit, "request"))
				assert.False(t, audit.ResponseTruncated)
				assert.Empty(t, audit.CaptureError)
				assert.Equal(t, responseBody, mustDecryptAuditContent(t, &audit, "response"))
			}
		})
	}
}

func TestLargeRequestAuditRetainsContextAndVisibleResponse(t *testing.T) {
	previousCache := common.GetDiskCacheConfig()
	common.SetDiskCacheConfig(common.DiskCacheConfig{ThresholdMB: 1, MaxSizeMB: 64, Path: t.TempDir()})
	t.Cleanup(func() { common.SetDiskCacheConfig(previousCache) })
	history := strings.Repeat("private-history-", (9<<20)/16+1)
	for _, tc := range []struct {
		name, path, fields, response, reply string
		cyber, streaming, noUser            bool
	}{
		{
			name: "responses", path: "/v1/responses", cyber: true, streaming: true,
			fields:   `"input":[{"role":"assistant","content":[{"type":"output_text","text":"%s"}]},{"role":"user","content":[{"type":"input_text","text":"current question"}]},{"type":"function_call_output","output":"private-tool-result"}]`,
			response: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible answer\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"cyber_policy\",\"message\":\"policy rejection details\"}}}\n\n",
			reply:    "visible answer\n\npolicy rejection details",
		},
		{
			name: "error-only", path: "/v1/responses", cyber: true,
			fields:   `"input":[{"role":"assistant","content":[{"type":"output_text","text":"%s"}]},{"role":"user","content":"current question"}]`,
			response: `{"error":{"code":"cyber_policy","message":"policy rejection details"}}`,
			reply:    "policy rejection details",
		},
		{
			name: "continuation-only", path: "/v1/responses", cyber: true, streaming: true, noUser: true,
			fields:   `"previous_response_id":"resp_parent","input":[{"type":"function_call_output","output":"%s"}]`,
			response: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible answer\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"cyber_policy\"}}}\n\n",
		},
		{
			name: "chat", path: "/v1/chat/completions",
			fields:   `"messages":[{"role":"assistant","content":"%s"},{"role":"user","content":[{"type":"text","text":"current question"},{"type":"image_url","image_url":{"url":"private-attachment"}}]}]`,
			response: `{"choices":[{"index":0,"message":{"content":"visible answer"}}]}`,
		},
		{
			name: "claude", path: "/v1/messages",
			fields:   `"messages":[{"role":"assistant","content":"%s"},{"role":"user","content":"current question"},{"role":"user","content":[{"type":"tool_result","content":"private-tool-result"}]}]`,
			response: `{"content":[{"type":"text","text":"visible answer"}]}`,
		},
		{
			name: "gemini", path: "/v1beta/models/example:generateContent",
			fields:   `"contents":[{"role":"model","parts":[{"text":"%s"}]},{"role":"user","parts":[{"text":"current question"},{"inlineData":{"data":"private-attachment","mimeType":"image/png"}}]}]`,
			response: `{"candidates":[{"content":{"parts":[{"text":"visible answer"}]}}]}`,
		},
	} {
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unknown_length=%t", tc.name, unknown), func(t *testing.T) {
				db := setupResponseTurnTest(t)
				setCyberCapturePolicy(t, nil)
				// The large-body limit also takes precedence over global full capture.
				runtimeState.Lock()
				runtimeState.config.CaptureFullPayload = true
				runtimeState.Unlock()
				body := `{"model":"example",` + fmt.Sprintf(tc.fields, history) + `}`
				engine := gin.New()
				engine.POST(tc.path, func(c *gin.Context) {
					c.Set(common.RequestIdKey, "large-request")
					c.Set("id", 1)
					c.Set("token_id", 82)
					c.Set("original_model", "example")
					defer common.CleanupBodyStorage(c)
					c.Next()
				}, CaptureMiddleware(), func(c *gin.Context) {
					storage, exists := common.PeekBodyStorage(c)
					require.True(t, exists)
					assert.True(t, storage.IsDisk())
					raw, err := io.ReadAll(c.Request.Body)
					require.NoError(t, err)
					assert.Equal(t, body, string(raw), "auditing must leave the relay body intact")
					status, contentType := http.StatusOK, "application/json"
					if tc.cyber {
						service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
					}
					if tc.streaming {
						contentType = "text/event-stream"
					}
					c.Data(status, contentType, []byte(tc.response))
				})
				request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				if unknown {
					request.ContentLength = -1
				}
				out := httptest.NewRecorder()
				engine.ServeHTTP(out, request)
				assert.Equal(t, tc.response, out.Body.String())
				var audit ConversationAudit
				require.NoError(t, db.Where("request_id = ?", "large-request").Take(&audit).Error)
				assert.False(t, audit.FullPayload)
				assert.True(t, audit.RequestTruncated, "oversized historical text must be marked truncated")
				assert.False(t, audit.ResponseTruncated)
				assert.Empty(t, audit.CaptureError)
				input := decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "request"), "user_input")
				if tc.noUser {
					assert.Contains(t, input, "resp_parent")
					assert.Contains(t, input, "function_call_output")
				} else {
					assert.True(t, strings.HasPrefix(input, "current question"))
				}
				assert.Contains(t, input, "private-history-")
				assert.NotContains(t, input, "private-attachment")
				if tc.cyber {
					assert.Equal(t, "cyber_policy", audit.ErrorCode)
					assert.Equal(t, "failed", audit.Status)
				} else {
					assert.Equal(t, "truncated", audit.Status)
				}
				assert.Equal(t, "example", audit.ModelName)
				assert.Equal(t, 82, audit.TokenID)
				reply := tc.reply
				if reply == "" {
					reply = "visible answer"
				}
				assert.Equal(t, reply, decodedPayloadField(t, mustDecryptAuditContent(t, &audit, "response"), "assistant_text"))
				assert.LessOrEqual(t, audit.RequestLength, defaultMaxContentBytes)
			})
		}
	}
}

func TestLargeUserInputAuditTruncatesTextWithoutSplittingUTF8(t *testing.T) {
	text := strings.Repeat("会", 3<<20)
	storage, err := common.CreateBodyStorage([]byte(`{"input":"` + text + `"}`))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	captured := captureLargeRequest(storage, protocolOpenAIResponses, 512)
	require.Empty(t, captured.captureError)
	assert.True(t, captured.truncated)
	assert.LessOrEqual(t, len(captured.body), 512)
	userInput := decodedPayloadField(t, captured.body, "user_input")
	assert.True(t, utf8.ValidString(userInput))
	assert.True(t, strings.HasPrefix(text, userInput))
	assert.NotEmpty(t, userInput)
}

func TestLargeRequestContextKeepsDialogueAndToolLinksWithoutAttachments(t *testing.T) {
	attachment := strings.Repeat("attachment-private-", (9<<20)/19+1)
	for _, tc := range []struct {
		name     string
		protocol conversationProtocol
		body     string
		want     []string
	}{
		{
			name: "responses", protocol: protocolOpenAIResponses,
			body: `{"instructions":"system instruction","previous_response_id":"resp_parent","input":[{"role":"user","content":"earlier question"},{"role":"assistant","content":[{"type":"output_text","text":"earlier answer"}]},{"type":"function_call","call_id":"call_context","name":"lookup","arguments":"{\"page\":2}"},{"type":"function_call_output","call_id":"call_context","output":"tool result"},{"role":"user","content":[{"type":"input_image","image_url":"%s"},{"type":"input_file","file_data":"private-file-content","filename":"private-file-name"},{"type":"input_text","text":"current question"}]}],"tools":[{"description":"private-tool-definition"}]}`,
			want: []string{"resp_parent", "call_context", "function_call_output", "tool result"},
		},
		{
			name: "chat", protocol: protocolOpenAIChat,
			body: `{"messages":[{"role":"system","content":"system instruction"},{"role":"user","content":"earlier question"},{"role":"assistant","content":"earlier answer","tool_calls":[{"id":"call_context","type":"function","function":{"name":"lookup","arguments":"{\"page\":2}"}}]},{"role":"tool","tool_call_id":"call_context","content":"tool result"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"%s"}},{"type":"input_audio","input_audio":{"data":"private-audio-content","format":"wav"}},{"type":"text","text":"current question"}]}]}`,
			want: []string{"call_context", "tool_call_id", "tool result"},
		},
		{
			name: "claude", protocol: protocolClaude,
			body: `{"system":[{"type":"text","text":"system instruction"}],"messages":[{"role":"user","content":"earlier question"},{"role":"assistant","content":[{"type":"text","text":"earlier answer"},{"type":"tool_use","name":"lookup","id":"call_context","input":{"page":2,"ok":false}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_context","content":[{"type":"text","text":"tool result"}]}]},{"role":"user","content":[{"source":{"type":"base64","data":"%s"},"type":"image"},{"type":"text","text":"current question"}]}]}`,
			want: []string{"call_context", "tool_use_id", `"page":2`, `"ok":false`, "tool result"},
		},
		{
			name: "gemini", protocol: protocolGemini,
			body: `{"systemInstruction":{"parts":[{"text":"system instruction"}]},"contents":[{"role":"user","parts":[{"text":"earlier question"}]},{"role":"model","parts":[{"text":"earlier answer"},{"functionCall":{"name":"lookup","args":{"page":2,"ok":false,"count":0,"scale":-1.5e-2,"missing":null,"filters":{},"values":[]}}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"text":"tool result"}}}]},{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}},{"fileData":{"fileUri":"private-file-uri","mimeType":"application/pdf"}},{"text":"current question"}]}]}`,
			want: []string{"functionCall", "functionResponse", `"page":2`, `"ok":false`, `"count":0`, `"scale":-1.5e-2`, `"missing":null`, `"filters":{}`, `"values":[]`, "tool result"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(tc.body, attachment)
			storage, err := common.CreateBodyStorage([]byte(body))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			captured := captureLargeRequest(storage, tc.protocol, defaultMaxContentBytes)
			require.Empty(t, captured.captureError)
			assert.False(t, captured.truncated, "omitting attachments is intentional, not lost text")
			input := decodedPayloadField(t, captured.body, "user_input")
			current, context, found := strings.Cut(input, "\n\n")
			require.True(t, found)
			assert.Equal(t, "current question", current)
			var envelope map[string]any
			require.NoError(t, common.Unmarshal([]byte(context), &envelope))
			assert.Contains(t, context, "earlier question")
			assert.Contains(t, context, "earlier answer")
			assert.Contains(t, context, "system instruction")
			assert.Less(t, strings.Index(context, "earlier question"), strings.Index(context, "earlier answer"))
			for _, want := range tc.want {
				assert.Contains(t, context, want)
			}
			for _, omitted := range []string{"attachment-private", "private-file", "private-audio", "private-tool-definition", "image_url", "input_image", "inlineData", "fileData"} {
				assert.NotContains(t, input, omitted)
			}
		})
	}
}

func TestLargeRequestContextKeepsRecentMessagesWhenHistoryExceedsBudget(t *testing.T) {
	items := []string{`{"role":"system","content":"message instruction"}`}
	for i := range 40 {
		items = append(items, fmt.Sprintf(`{"role":"assistant","content":"history-%02d %s"}`, i, strings.Repeat("context ", 20)))
	}
	items = append(items, `{"role":"assistant","content":"recent answer"}`, `{"role":"user","content":"current question"}`)
	body := `{"instructions":"system instruction","input":[` + strings.Join(items, ",") + `]}`
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	captured := captureLargeRequest(storage, protocolOpenAIResponses, 2048)
	require.Empty(t, captured.captureError)
	assert.True(t, captured.truncated)
	assert.LessOrEqual(t, len(captured.body), 2048)
	input := decodedPayloadField(t, captured.body, "user_input")
	assert.True(t, strings.HasPrefix(input, "current question"))
	assert.Contains(t, input, "system instruction")
	assert.Contains(t, input, "message instruction")
	assert.Contains(t, input, "recent answer")
	assert.NotContains(t, input, "history-00")
	assert.Less(t, strings.Index(input, "history-39"), strings.Index(input, "recent answer"))
}

func TestLargeRequestContextPreservesToolDataAlongsideAttachments(t *testing.T) {
	toolData := `{"source":"ordinary source","file":"ordinary file","type":"image","text":"ordinary text","content":[{"type":"input_image","image_url":"ordinary business URL"}],"name":"` + strings.Repeat("n", 300) + `","count":0,"ok":false}`
	for _, tc := range []struct {
		name, body, path string
		protocol         conversationProtocol
	}{
		{
			name: "claude tool input", protocol: protocolClaude,
			body: `{"messages":[{"role":"user","content":[{"type":"text","text":"question"},{"type":"image","source":{"type":"base64","data":"attachment-private"}}]},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":` + toolData + `}]}]}`,
			path: "messages.1.content.0.input",
		},
		{
			name: "gemini tool input", protocol: protocolGemini,
			body: `{"contents":[{"role":"user","parts":[{"text":"question"},{"inlineData":{"data":"attachment-private"}}]},{"role":"model","parts":[{"functionCall":{"name":"lookup","args":` + toolData + `}}]}]}`,
			path: "contents.1.parts.0.functionCall.args",
		},
		{
			name: "gemini tool result", protocol: protocolGemini,
			body: `{"contents":[{"role":"user","parts":[{"text":"question"},{"fileData":{"fileUri":"attachment-private"}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":` + toolData + `,"parts":[{"text":"tool result context"},{"inlineData":{"data":"attachment-private"}}]}}]}]}`,
			path: "contents.1.parts.0.functionResponse.response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage, err := common.CreateBodyStorage([]byte(tc.body))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			captured := captureLargeRequest(storage, tc.protocol, defaultMaxContentBytes)
			require.Empty(t, captured.captureError)
			assert.False(t, captured.truncated)
			input := decodedPayloadField(t, captured.body, "user_input")
			_, context, found := strings.Cut(input, "\n\n")
			require.True(t, found)
			assert.NotContains(t, input, "attachment-private")
			assert.JSONEq(t, toolData, gjson.Get(context, tc.path).Raw)
		})
	}
}

func TestCaptureCyberWebSocketPayload(t *testing.T) {
	for _, scenario := range []string{"upstream", "local", "control-then-local"} {
		t.Run(scenario, func(t *testing.T) {
			localFailure := scenario != "upstream"
			db := setupResponseTurnTest(t)
			setCyberCapturePolicy(t, nil)
			const original = `{"type":"response.create","event_id":"private_event","response":{"model":"model","input":[{"type":"function_call_output","output":"private tool"}]}}`
			frames := []string{`{"type":"response.output_text.delta","delta":"private partial"}`, `{"type":"response.failed","response":{"id":"failed","error":{"code":"cyber_policy"}}}`}
			if localFailure {
				frames = []string{`{"type":"error","event_id":"private_event","error":{"code":"cyber_policy"}}`}
			}
			if scenario == "control-then-local" {
				frames = append([]string{`{"type":"error","error":{"code":"invalid_control"}}`}, frames...)
			}
			engine := gin.New()
			engine.POST("/v1/responses", func(c *gin.Context) {
				c.Set(common.RequestIdKey, "ws-cyber")
				c.Set("id", 1)
				c.Request = service.WithRelayAuditWebSocket(c.Request, service.RelayAuditWebSocket{Request: []byte(original), ErrorPayload: func(apiErr *types.NewAPIError) ([]byte, error) {
					assert.Equal(t, "cyber_policy", string(apiErr.GetErrorCode()))
					return []byte(frames[len(frames)-1]), nil
				}})
			}, CaptureResponsesWS(), func(c *gin.Context) {
				if scenario == "control-then-local" {
					service.ObserveRelayAuditPayload(c, []byte(frames[0]), false)
				}
				if !localFailure {
					for index, frame := range frames {
						service.ObserveRelayAuditFrame(c, []byte(frame))
						service.ObserveRelayAuditPayload(c, []byte(frame), index == len(frames)-1)
					}
				}
				service.SetRelayFinalError(c, service.CyberPolicyError(http.StatusForbidden))
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"normalized input"}`))
			request.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(httptest.NewRecorder(), request)
			var audit ConversationAudit
			require.NoError(t, db.Where("request_id = ?", "ws-cyber").Take(&audit).Error)
			assert.True(t, audit.FullPayload)
			assert.Empty(t, audit.CaptureError)
			assert.Equal(t, original, mustDecryptAuditContent(t, &audit, "request"))
			assert.Equal(t, strings.Join(frames, "\n")+"\n", mustDecryptAuditContent(t, &audit, "response"))
		})
	}
}

func TestCyberPayloadSpillEncryptionAndCleanup(t *testing.T) {
	setupResponseTurnTest(t)
	payload := &cyberPayloadCapture{version: "v1", aad: "request-private"}
	t.Cleanup(payload.Close)
	body := strings.Repeat("private response payload", cyberCaptureChunkBytes/10)
	payload.Write([]byte(body))
	require.NotNil(t, payload.file)
	name := payload.file.Name()
	encrypted, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.NotContains(t, string(encrypted), "private response payload")
	info, err := os.Stat(name)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	actual, err := payload.Body()
	require.NoError(t, err)
	assert.Equal(t, body, actual)
	payload.aad = "different request"
	_, err = payload.Body()
	require.Error(t, err)
	payload.Close()
	_, err = os.Stat(name)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
