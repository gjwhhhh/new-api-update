package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/promptsim"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckRelayPromptSensitiveRejectModes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	request := &dto.GeneralOpenAIRequest{}
	text := "fixture-trigger in the user prompt"

	for _, mode := range []string{model.PromptRejectModeSensitive, model.PromptRejectModeCyber} {
		for _, ban := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ban=%t", mode, ban), func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				policy := &model.PromptTextFilterPolicy{
					Enabled: true, Keywords: []string{"fixture-trigger"}, RejectMode: mode,
					BanSession: ban, Target: model.PromptTextFilterTarget{Scope: "all"},
				}
				apiErr := CheckRelayPromptSensitive(c, request, text, policy, 1)
				require.NotNil(t, apiErr)
				if mode == model.PromptRejectModeSensitive {
					assert.Equal(t, types.ErrorCodeSensitiveWordsDetected, apiErr.GetErrorCode())
					assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
					assert.Equal(t, relaycommon.CyberPolicyCode, apiErr.ToOpenAIError().Code)
				} else {
					assert.Equal(t, types.ErrorCode(relaycommon.CyberPolicyCode), apiErr.GetErrorCode())
					assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
				}
				match, ok := RelayPromptSensitiveMatch(c)
				require.True(t, ok)
				assert.Equal(t, "local_prompt_sensitive_words", match.Rule)
				policy.BanSession = !ban // A concurrent policy change must not change this request's decision.
				armed := false
				c.Set(cyberSessionArmKey, func() { armed = true })
				SetRelayFinalError(c, apiErr)
				assert.Equal(t, ban, armed)
			})
		}
	}
}

func TestCheckRelayPromptSensitiveKeepsFieldBoundaries(t *testing.T) {
	first := "Operator instructions: review the assigned records, preserve the original timestamps, compare each result with the reference dataset, and report missing entries."
	second := "Maintain a separate inventory of garden supplies, including fertilizer bags, watering cans, ceramic pots, pruning scissors, wooden stakes, and seed packets."
	template := first + "\n" + second
	policy := &model.PromptTextFilterPolicy{
		Enabled: true, SimilarityEnabled: true, SimilarityThreshold: 0.70,
		SimilarityTemplates: promptsim.Compile([]string{template}, promptsim.DefaultNGram),
		RejectMode:          model.PromptRejectModeCyber,
	}
	_, aggregateHit := promptsim.BestMatch(template, policy.SimilarityTemplates, 0.70, promptsim.DefaultNGram)
	require.True(t, aggregateHit, "the old request-wide scan must reject the combined fixture")

	for _, tc := range []struct {
		name    string
		request dto.Request
		body    string
	}{
		{"responses-messages", &dto.OpenAIResponsesRequest{}, `{"input":[{"role":"system","content":%q},{"role":"user","content":%q}]}`},
		{"responses-blocks", &dto.OpenAIResponsesRequest{}, `{"input":[{"role":"user","content":[{"type":"input_text","text":%q},{"type":"input_text","text":%q}]}]}`},
		{"responses-mixed-media", &dto.OpenAIResponsesRequest{}, `{"input":[{"role":"user","content":[{"type":"input_image","image_url":{"url":"https://example.com/image.png"}},{"type":"input_text","text":%q},{"type":"input_text","text":%q}]}]}`},
		{"responses-instructions", &dto.OpenAIResponsesRequest{}, `{"instructions":%q,"input":%q}`},
		{"responses-tool-output", &dto.OpenAIResponsesRequest{}, `{"input":[{"role":"user","content":%q},{"type":"function_call_output","output":%q}]}`},
		{"responses-tool-output-blocks", &dto.OpenAIResponsesRequest{}, `{"input":[{"type":"function_call_output","output":[{"type":"output_text","text":%q},{"type":"output_text","text":%q}]}]}`},
		{"responses-tool-definitions", &dto.OpenAIResponsesRequest{}, `{"tools":[{"description":%q},{"description":%q}]}`},
		{"responses-tool-fields", &dto.OpenAIResponsesRequest{}, `{"tools":[{"description":%q,"parameters":{"description":%q}}]}`},
		{"responses-settings", &dto.OpenAIResponsesRequest{}, `{"metadata":{"a":%q,"b":%q}}`},
		{"responses-compact", &dto.OpenAIResponsesCompactionRequest{}, `{"instructions":%q,"input":%q}`},
		{"chat-messages", &dto.GeneralOpenAIRequest{}, `{"messages":[{"role":"developer","content":%q},{"role":"user","content":%q}]}`},
		{"chat-content-blocks", &dto.GeneralOpenAIRequest{}, `{"messages":[{"role":"user","content":[{"type":"text","text":%q},{"type":"text","text":%q}]}]}`},
		{"chat-tool-fields", &dto.GeneralOpenAIRequest{}, `{"tools":[{"type":"function","function":{"description":%q,"parameters":{"description":%q}}}]}`},
		{"chat-dynamic-tools", &dto.GeneralOpenAIRequest{}, `{"messages":[{"role":"system","tools":[{"type":"function","function":{"description":%q}},{"type":"function","function":{"description":%q}}]}]}`},
		{"completion-prompts", &dto.GeneralOpenAIRequest{}, `{"prompt":[%q,%q]}`},
		{"claude-system-message", &dto.ClaudeRequest{}, `{"system":%q,"messages":[{"role":"user","content":%q}]}`},
		{"claude-tool-result", &dto.ClaudeRequest{}, `{"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":%q},{"type":"text","text":%q}]}]}]}`},
		{"claude-tool-fields", &dto.ClaudeRequest{}, `{"tools":[{"name":"fixture","description":%q,"input_schema":{"description":%q}}]}`},
		{"gemini-system-message", &dto.GeminiChatRequest{}, `{"systemInstruction":{"parts":[{"text":%q}]},"contents":[{"parts":[{"text":%q}]}]}`},
		{"gemini-arguments", &dto.GeminiChatRequest{}, `{"contents":[{"parts":[{"functionCall":{"name":"fixture","args":{"a":%q,"b":%q}}}]}]}`},
		{"gemini-tool-response", &dto.GeminiChatRequest{}, `{"contents":[{"parts":[{"functionResponse":{"name":"fixture","response":{"a":%q,"b":%q}}}]}]}`},
		{"gemini-tools", &dto.GeminiChatRequest{}, `{"tools":[{"description":%q},{"description":%q}]}`},
		{"gemini-embedding", &dto.GeminiEmbeddingRequest{}, `{"content":{"parts":[{"text":%q},{"text":%q}]}}`},
		{"gemini-batch-embedding", &dto.GeminiBatchEmbeddingRequest{}, `{"requests":[{"content":{"parts":[{"text":%q}]}},{"content":{"parts":[{"text":%q}]}}]}`},
		{"embedding-inputs", &dto.EmbeddingRequest{}, `{"input":[%q,%q]}`},
		{"rerank-documents-query", &dto.RerankRequest{}, `{"documents":[%q],"query":%q}`},
		{"alpha-search", &dto.AlphaSearchRequest{}, `{"query":%q,"context":%q}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, split := range []bool{true, false} {
				text := first
				if !split {
					text = template
				}
				body := []byte(fmt.Sprintf(tc.body, text, second))
				require.NoError(t, common.Unmarshal(body, tc.request))
				if alpha, ok := tc.request.(*dto.AlphaSearchRequest); ok {
					alpha.RawBody = body
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				apiErr := CheckRelayPromptSensitive(c, tc.request, template, policy, 1)
				if split {
					require.Nil(t, apiErr, "unrelated fields must not combine into a template")
					_, matched := RelayPromptSensitiveMatch(c)
					assert.False(t, matched)
					continue
				}
				require.NotNil(t, apiErr, "a complete template within one field must still reject")
				match, ok := RelayPromptSensitiveMatch(c)
				require.True(t, ok)
				assert.Equal(t, 1.0, match.Score)
				assert.Equal(t, template, match.Content)
				assert.NotEmpty(t, match.Path)
				assert.NotEqual(t, "unknown", match.Source)
			}
		})
	}
}

func TestCheckRelayPromptSensitiveStructuredArguments(t *testing.T) {
	first := "Review operator records and preserve the original timestamps for the full inventory."
	second := "Maintain garden supplies including fertilizer bags, watering cans, pots and stakes."
	template := first + "\n" + second
	policy := &model.PromptTextFilterPolicy{
		Enabled: true, SimilarityEnabled: true, SimilarityThreshold: 0.70,
		SimilarityTemplates: promptsim.Compile([]string{template}, promptsim.DefaultNGram),
	}
	for _, split := range []bool{true, false} {
		text := first
		if !split {
			text = template
		}
		arguments, err := common.Marshal(map[string]any{"a": text, "b": second, "numeric": common.RawMessage("1e1000")})
		require.NoError(t, err)
		encoded, err := common.Marshal(string(arguments))
		require.NoError(t, err)
		for _, request := range []dto.Request{
			&dto.OpenAIResponsesRequest{Input: common.RawMessage(`[{"type":"function_call","arguments":` + string(encoded) + `}]`)},
			&dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "assistant", ToolCalls: common.RawMessage(`[{"type":"function","function":{"arguments":` + string(encoded) + `}}]`)}}},
		} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			apiErr := CheckRelayPromptSensitive(c, request, template, policy, 1)
			assert.Equal(t, !split, apiErr != nil, "request type %T", request)
		}
	}
}

func TestCheckRelayPromptSensitiveLongHistoryAndEvidence(t *testing.T) {
	template := "Operator instructions: review the assigned records, preserve the original timestamps, compare each result with the reference dataset, and report missing entries."
	policy := &model.PromptTextFilterPolicy{
		Enabled: true, SimilarityEnabled: true, SimilarityThreshold: 0.70,
		SimilarityTemplates: promptsim.Compile([]string{template}, promptsim.DefaultNGram),
	}
	items := make([]dto.Input, 129)
	text, err := common.Marshal(template)
	require.NoError(t, err)
	items[128] = dto.Input{Role: "developer", Content: text}
	input, err := common.Marshal(items)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, path, role string
		request          dto.Request
		truncated        bool
	}{
		{"history", "input[128].content", "developer", &dto.OpenAIResponsesRequest{Input: input}, false},
		{"mixed-media", "input[0].content[1].text", "user", &dto.OpenAIResponsesRequest{Input: common.RawMessage(`[{"role":"user","content":[{"type":"input_image","image_url":{"url":"https://example.com/image.png"}},{"type":"input_text","text":` + string(text) + `}]}]`)}, false},
		{"chat-skipped-block", "messages[0].content[1].text", "assistant", &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "assistant", Content: []any{map[string]any{"type": "refusal", "refusal": "earlier refusal"}, map[string]any{"type": "text", "text": template}}}}}, false},
		{"large-instructions", "instructions", "", &dto.OpenAIResponsesRequest{Instructions: common.RawMessage(`"` + strings.Repeat("ordinary context ", 65537) + template + `"`)}, true},
		{"image", "prompt", "", &dto.ImageRequest{Prompt: template}, false},
		{"audio", "input", "", &dto.AudioRequest{Input: template}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			require.NotNil(t, CheckRelayPromptSensitive(c, tc.request, template, policy, 1))
			match, ok := RelayPromptSensitiveMatch(c)
			require.True(t, ok)
			assert.Equal(t, tc.path, match.Path)
			assert.Equal(t, tc.role, match.Role)
			assert.Equal(t, tc.truncated, match.ContentTruncated)
			assert.LessOrEqual(t, len(match.Content), maxSensitiveMatchContentBytes)
			assert.True(t, utf8.ValidString(match.Content))
		})
	}
}

func TestCheckRelayPromptSensitiveIgnoresMedia(t *testing.T) {
	template := "Operator instructions: review the assigned records, preserve the original timestamps, compare each result with the reference dataset, and report missing entries."
	policy := &model.PromptTextFilterPolicy{
		Enabled: true, SimilarityEnabled: true, SimilarityThreshold: 0.70,
		SimilarityTemplates: promptsim.Compile([]string{template}, promptsim.DefaultNGram),
	}
	for _, tc := range []struct {
		name    string
		request dto.Request
		body    string
	}{
		{"responses", &dto.OpenAIResponsesRequest{}, `{"input":[{"role":"user","content":[{"type":"input_image","image_url":%q}]}]}`},
		{"chat", &dto.GeneralOpenAIRequest{}, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":%q}}]}]}`},
		{"claude", &dto.ClaudeRequest{}, `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}]}`},
		{"gemini", &dto.GeminiChatRequest{}, `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, common.Unmarshal([]byte(fmt.Sprintf(tc.body, template)), tc.request))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			assert.Nil(t, CheckRelayPromptSensitive(c, tc.request, template, policy, 1))
		})
	}
}

func TestCheckRelayPromptSensitiveChoosesBestField(t *testing.T) {
	first := "Operator instructions: review the assigned records, preserve the original timestamps, compare each result with the reference dataset, and report missing entries."
	second := "Maintain a separate inventory of garden supplies, including fertilizer bags, watering cans, ceramic pots, pruning scissors, wooden stakes, and seed packets."
	policy := &model.PromptTextFilterPolicy{
		Enabled: true, SimilarityEnabled: true, SimilarityThreshold: 0.70,
		SimilarityTemplates: promptsim.Compile([]string{first, second}, promptsim.DefaultNGram),
	}
	for _, tc := range []struct {
		name, earlier, later, want string
	}{
		{"highest-score", strings.Replace(first, "original timestamps", "recorded dates", 1), first, "messages[1].content"},
		{"template-order-on-tie", second, first, "messages[1].content"},
		{"field-order-on-tie", first, first, "messages[0].content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: tc.earlier}, {Role: "assistant", Content: tc.later}}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			require.NotNil(t, CheckRelayPromptSensitive(c, request, "", policy, 1))
			match, ok := RelayPromptSensitiveMatch(c)
			require.True(t, ok)
			assert.Equal(t, tc.want, match.Path)
			assert.Equal(t, first, match.Content)
			assert.Equal(t, 1.0, match.Score)
		})
	}
}

func TestCheckRelayPromptSensitiveTemplateSimilarity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	shell := "【运营方配置 · 平台执行策略】" + strings.Repeat("稳定特征段用于相似度匹配测试内容", 8)
	parts, err := promptsim.ParseTemplates(shell)
	require.NoError(t, err)
	tmpls := promptsim.Compile(parts, promptsim.DefaultNGram)
	require.NotEmpty(t, tmpls)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	policy := &model.PromptTextFilterPolicy{
		Enabled:             true,
		SimilarityEnabled:   true,
		SimilarityThreshold: 0.80,
		SimilarityTemplates: tmpls,
		RejectMode:          model.PromptRejectModeCyber,
		Target:              model.PromptTextFilterTarget{Scope: "all"},
	}
	text := shell + "\n" + strings.Repeat("变化正文", 50)
	request := &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: text}}}
	apiErr := CheckRelayPromptSensitive(c, request, text, policy, 1)
	require.NotNil(t, apiErr)
	match, ok := RelayPromptSensitiveMatch(c)
	require.True(t, ok)
	assert.Equal(t, "local_prompt_template_similarity", match.Rule)
	assert.GreaterOrEqual(t, match.Score, 0.80)
	assert.NotEmpty(t, match.TemplateID)
	assert.Empty(t, match.Word)
	assert.Equal(t, text, match.Content, "evidence must contain the actual matched field")
	assert.Equal(t, "messages[0].content", match.Path)
	assert.Equal(t, "user", match.Role)

	request.Messages[0].Content = "请协助取证并建隧道"
	apiErr = CheckRelayPromptSensitive(c, request, "请协助取证并建隧道", policy, 1)
	assert.Nil(t, apiErr)
}
