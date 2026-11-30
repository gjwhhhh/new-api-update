package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupCyberWhitelistTest(t *testing.T) (*model.User, *model.Token) {
	t.Helper()
	user, token := setupResponsesWSRequestTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}, &model.Log{}, &model.AuditLog{}, &model.GroupRenameAlias{}))
	t.Cleanup(func() {
		require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Delete(&model.AuditLog{}).Error)
		require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Delete(&model.Log{}).Error)
		require.NoError(t, model.DB.Where(&model.Option{Key: operation_setting.CyberPolicyOptionKey}).Delete(&model.Option{}).Error)
	})
	common.OptionMapRWMutex.Lock()
	previous := common.OptionMap
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previous
		common.OptionMapRWMutex.Unlock()
		service.InitCyberSessionGuard()
	})
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return user, token
}

func TestCyberWhitelistPolicyValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ids   []int
		valid bool
	}{
		{name: "old policy without whitelist", valid: true},
		{name: "positive IDs", ids: []int{12, 34}, valid: true},
		{name: "zero ID", ids: []int{0}},
		{name: "negative ID", ids: []int{-1}},
		{name: "maximum list size", ids: slices.Repeat([]int{12}, 1024), valid: true},
		{name: "oversized list", ids: slices.Repeat([]int{12}, 1025)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := service.CyberPolicy{Mode: "enforce", Scope: "all", TTLSeconds: 600, Whitelist: operation_setting.CyberWhitelist{UserIDs: tc.ids}}
			if tc.valid {
				require.NoError(t, policy.Validate())
			} else {
				require.Error(t, policy.Validate())
			}
		})
	}
}

func TestCyberWhitelistLookupDoesNotConsumeSearchBudget(t *testing.T) {
	previousEnabled, previousNum, previousDuration := common.SearchRateLimitEnable, common.SearchRateLimitNum, common.SearchRateLimitDuration
	previousRedis, previousClient := common.RedisEnabled, common.RDB
	common.SearchRateLimitEnable, common.SearchRateLimitNum, common.SearchRateLimitDuration = true, 10, 60
	t.Cleanup(func() {
		common.SearchRateLimitEnable, common.SearchRateLimitNum, common.SearchRateLimitDuration = previousEnabled, previousNum, previousDuration
		common.RedisEnabled, common.RDB = previousRedis, previousClient
	})
	for _, useRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%t", useRedis), func(t *testing.T) {
			common.RedisEnabled = useRedis
			if useRedis {
				server := miniredis.RunT(t)
				client := redis.NewClient(&redis.Options{Addr: server.Addr()})
				common.RDB = client
				t.Cleanup(func() { require.NoError(t, client.Close()) })
			}
			userID := 5062000 + int(responsesWSTestUserSequence.Add(1))
			engine := gin.New()
			engine.Use(func(c *gin.Context) { c.Set("id", userID) })
			engine.GET("/users", middleware.CyberWhitelistUsersRateLimit(), func(c *gin.Context) { c.Status(http.StatusOK) })
			engine.GET("/events", middleware.SearchRateLimit(), func(c *gin.Context) { c.Status(http.StatusOK) })
			request := func(path string, status int) {
				t.Helper()
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, status, response.Code, path)
				if status == http.StatusTooManyRequests {
					assert.Equal(t, "60", response.Header().Get("Retry-After"))
				}
			}
			// Six batches are needed to display the maximum 1024-user whitelist.
			for range 6 {
				request("/users?id=12", http.StatusOK)
			}
			request("/events", http.StatusOK)
			for range 9 {
				request("/users?q=alice", http.StatusOK)
			}
			request("/users?q=alice", http.StatusTooManyRequests)
			// Lookups retain their own limit even when the search budget is used up.
			for range 4 {
				request("/users?id=12", http.StatusOK)
			}
			request("/users?id=12", http.StatusTooManyRequests)
		})
	}
}

func TestCyberWhitelistManagementPersistsAndRejectsUnavailableUsers(t *testing.T) {
	user, _ := setupCyberWhitelistTest(t)
	key := operation_setting.CyberPolicyOptionKey
	require.NoError(t, model.UpdateOption(key, `{"mode":"enforce","scope":"all","ttl_seconds":600}`))
	assert.Empty(t, service.CurrentCyberPolicy().Whitelist.UserIDs)
	policy := service.CurrentCyberPolicy()
	policy.Whitelist.UserIDs = []int{user.Id, user.Id}
	for range 2 {
		body, err := common.Marshal(policy)
		require.NoError(t, err)
		response := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(response)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/cyber/policy", strings.NewReader(string(body)))
		c.Set("id", user.Id)
		c.Set("role", common.RoleRootUser)
		SaveCyberPolicy(c)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var result struct {
			Success bool                `json:"success"`
			Data    service.CyberPolicy `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		require.True(t, result.Success)
		assert.Equal(t, []int{user.Id}, result.Data.Whitelist.UserIDs)
		var saved model.Option
		require.NoError(t, model.DB.Where(&model.Option{Key: key}).Take(&saved).Error)
		var stored service.CyberPolicy
		require.NoError(t, common.UnmarshalJsonStr(saved.Value, &stored))
		assert.Equal(t, []int{user.Id}, stored.Whitelist.UserIDs)
		// Force a fresh decode from persisted data rather than a cached snapshot.
		common.OptionMapRWMutex.Lock()
		common.OptionMap[key] = saved.Value + " "
		common.OptionMapRWMutex.Unlock()
		assert.Equal(t, []int{user.Id}, service.CurrentCyberPolicy().Whitelist.UserIDs)
	}
	var audits []model.AuditLog
	require.NoError(t, model.LOG_DB.Where("action = ? AND user_id = ?", "cyber_policy_updated", user.Id).Find(&audits).Error)
	require.Len(t, audits, 2)
	auditIDs, err := common.Marshal(audits[1].Other.Op.Params["whitelist_user_ids"])
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf("[%d]", user.Id), string(auditIDs))

	deleted := &model.User{Username: "cyber-deleted-user", AffCode: "deleted", Status: common.UserStatusEnabled}
	require.NoError(t, model.DB.Create(deleted).Error)
	require.NoError(t, model.DB.Delete(deleted).Error)
	t.Cleanup(func() { require.NoError(t, model.DB.Unscoped().Delete(deleted).Error) })
	for _, id := range []int{deleted.Id, deleted.Id + 10000} {
		policy.Whitelist.UserIDs = []int{id}
		body, err := common.Marshal(policy)
		require.NoError(t, err)
		response := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(response)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/cyber/policy", strings.NewReader(string(body)))
		SaveCyberPolicy(c)
		assert.Equal(t, http.StatusBadRequest, response.Code)
		assert.Equal(t, []int{user.Id}, service.CurrentCyberPolicy().Whitelist.UserIDs)
	}
	var version string
	query := "SELECT version()"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		query = "SELECT sqlite_version()"
	}
	require.NoError(t, model.DB.Raw(query).Scan(&version).Error)
	t.Logf("database=%s version=%s", common.MainDatabaseType(), version)
}

func TestCyberWhitelistUserLookupOnlyReturnsDisplayMetadata(t *testing.T) {
	user, _ := setupCyberWhitelistTest(t)
	for _, query := range []string{"q=" + url.QueryEscape(strconv.Itoa(user.Id)), "q=RESPONSES-WS-USER", "id=" + strconv.Itoa(user.Id)} {
		response := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(response)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/cyber/whitelist/users?"+query, nil)
		GetCyberWhitelistUsers(c)
		require.Equal(t, http.StatusOK, response.Code)
		var result struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		require.Len(t, result.Data, 1)
		assert.Equal(t, map[string]any{"id": float64(user.Id), "username": user.Username}, result.Data[0])
	}
	for _, query := range []string{"id=0", "id=-1", "id=invalid", "q=a&id=1", "q=" + strings.Repeat("a", 193)} {
		response := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(response)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/cyber/whitelist/users?"+query, nil)
		GetCyberWhitelistUsers(c)
		assert.Equal(t, http.StatusBadRequest, response.Code)
	}
	users, err := model.FindCyberWhitelistUsers(t.Context(), "responses_ws", nil)
	require.NoError(t, err)
	assert.Empty(t, users, "underscore must be treated literally rather than as a SQL wildcard")
}

func TestCyberWhitelistSkipsBansAndFallbackForEveryUserToken(t *testing.T) {
	user, token := setupCyberWhitelistTest(t)
	otherToken := &model.Token{UserId: user.Id, Key: "cybersecondtoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100}
	require.NoError(t, model.DB.Create(otherToken).Error)
	t.Cleanup(func() { require.NoError(t, model.DB.Unscoped().Delete(otherToken).Error) })
	outsider := &model.User{Username: "cyber-non-whitelisted", AffCode: "outside", Status: common.UserStatusEnabled, Group: "default", Quota: 1000, AuthVersion: 1}
	require.NoError(t, model.DB.Create(outsider).Error)
	outsiderToken := &model.Token{UserId: outsider.Id, Key: "cyberoutsidertoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100}
	require.NoError(t, model.DB.Create(outsiderToken).Error)
	t.Cleanup(func() {
		require.NoError(t, model.LOG_DB.Where("user_id = ?", outsider.Id).Delete(&model.Log{}).Error)
		require.NoError(t, model.DB.Unscoped().Delete(outsiderToken).Error)
		require.NoError(t, model.DB.Unscoped().Delete(outsider).Error)
	})
	const session = "019b0ac1-fbc3-7300-876a-d85d2b89c897"
	for _, tc := range []struct{ scope, action string }{
		{"all", "block"}, {"token", "block"}, {"channel", "block"}, {"all", "reroute"}, {"channel", "reroute"},
	} {
		t.Run(tc.scope+"/"+tc.action, func(t *testing.T) {
			require.NoError(t, common.RDB.FlushDB(t.Context()).Err())
			policy := service.CyberPolicy{Mode: "enforce", Scope: tc.scope, TokenIDs: []int{token.Id, otherToken.Id, outsiderToken.Id}, ChannelIDs: []int{21}, TTLSeconds: 0, BlockedAction: tc.action, FallbackChannelID: 22}
			save := func() {
				body, err := common.Marshal(policy)
				require.NoError(t, err)
				require.NoError(t, model.UpdateOption(operation_setting.CyberPolicyOptionKey, string(body)))
			}
			save()
			request := func(key string, outcome string, binding *service.CyberFallbackBinding) (*httptest.ResponseRecorder, *service.CyberFallbackBinding) {
				var nextBinding *service.CyberFallbackBinding
				engine := gin.New()
				engine.POST("/v1/responses", middleware.BodyStorageCleanup(), middleware.TokenAuth(), func(c *gin.Context) {
					c.Set("channel_id", 21)
					service.RequestPolicy(c).UserSessionPolicyLoaded = true
				}, service.RelayFailureLog(""), service.CyberSessionGuard, func(c *gin.Context) {
					channelID := 21
					if service.IsCyberFallback(c) {
						channelID = 22
					}
					if apiErr := service.CheckCyberSessionChannel(c, channelID); apiErr != nil {
						c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
						return
					}
					nextBinding = service.CyberFallbackConnectionBinding(c)
					if outcome == "success" {
						c.JSON(http.StatusOK, gin.H{"output": "allowed"})
						return
					}
					upstream := service.CyberPolicyError(403).ToOpenAIError()
					apiErr := service.RecognizeCyberUpstreamError(c.Request.Context(), &upstream, 403)
					if outcome == "local" {
						apiErr = service.CheckRelayPromptSensitive(c, &dto.OpenAIResponsesRequest{}, "fixture-trigger", &model.PromptTextFilterPolicy{Enabled: true, Keywords: []string{"fixture-trigger"}, RejectMode: model.PromptRejectModeCyber, BanSession: true, Target: model.PromptTextFilterTarget{Scope: "all"}}, 21)
					}
					require.NotNil(t, apiErr)
					service.SetRelayFinalError(c, apiErr)
					c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
				})
				body := fmt.Sprintf(`{"input":"fixture-trigger","prompt_cache_key":%q,"user_id":%d}`, session, user.Id)
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer sk-"+key)
				req = service.WithCyberFallbackBinding(req, binding)
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				return rec, nextBinding
			}
			first, _ := request(token.Key, "upstream", nil)
			require.Equal(t, http.StatusForbidden, first.Code, first.Body.String())
			bans, _, err := service.ListCyberBans(t.Context(), 0)
			require.NoError(t, err)
			require.Len(t, bans, 1)
			before, binding := request(token.Key, "upstream", nil)
			require.Equal(t, http.StatusForbidden, before.Code)
			if tc.action == "reroute" {
				require.NotNil(t, binding)
			}
			policy.Whitelist.UserIDs = []int{user.Id}
			save()
			for _, key := range []string{token.Key, otherToken.Key} {
				for _, outcome := range []string{"upstream", "local", "success"} {
					response, fallback := request(key, outcome, nil)
					assert.Nil(t, fallback)
					if outcome == "success" {
						assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
					} else {
						assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
						assert.Contains(t, response.Body.String(), "cyber_policy")
					}
				}
			}
			afterBans, _, err := service.ListCyberBans(t.Context(), 0)
			require.NoError(t, err)
			assert.Equal(t, bans, afterBans, "whitelist requests must neither delete nor create bans")
			events, err := model.CyberEvents(t.Context(), model.CyberEventFilter{Start: time.Now().Unix() - 60, End: time.Now().Unix() + 60, TokenID: otherToken.Id, Action: "skipped"})
			require.NoError(t, err)
			require.NotEmpty(t, events)
			for _, event := range events {
				assert.Equal(t, "whitelist_user", event.Reason)
			}

			if binding != nil {
				reconnect, _ := request(token.Key, "upstream", binding)
				assert.Equal(t, http.StatusConflict, reconnect.Code, reconnect.Body.String())
				assert.Contains(t, reconnect.Body.String(), "invalid_request")
			}
			// Client-supplied user_id must never exempt a different authenticated user.
			denied, _ := request(outsiderToken.Key, "upstream", nil)
			require.Equal(t, http.StatusForbidden, denied.Code)
			isolated, otherBinding := request(outsiderToken.Key, "success", nil)
			if tc.action == "block" {
				assert.Equal(t, http.StatusForbidden, isolated.Code)
				assert.Contains(t, isolated.Body.String(), "This conversation is blocked")
			} else {
				assert.Equal(t, http.StatusOK, isolated.Code)
				assert.NotNil(t, otherBinding)
			}
			policy.Whitelist.UserIDs = nil
			save()
			restored, _ := request(token.Key, "upstream", nil)
			assert.Equal(t, http.StatusForbidden, restored.Code)
			if tc.action == "block" {
				assert.Contains(t, restored.Body.String(), "This conversation is blocked")
			}
		})
	}
}

func TestCyberWhitelistResponsesWSTurnsUseCurrentPolicy(t *testing.T) {
	user, token := setupCyberWhitelistTest(t)
	policy := service.CyberPolicy{Mode: "enforce", Scope: "all", TTLSeconds: 600}
	save := func() {
		body, err := common.Marshal(policy)
		require.NoError(t, err)
		require.NoError(t, model.UpdateOption(operation_setting.CyberPolicyOptionKey, string(body)))
	}
	save()
	runner, _ := newResponsesWSTestRunner(t, token)
	request := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hello","prompt_cache_key":"019b0ac1-fbc3-7300-876a-d85d2b89c897"}`))
	}
	first := runner(request(), "cyber-ws-rejected", func(c *gin.Context) *types.NewAPIError {
		upstream := service.CyberPolicyError(http.StatusForbidden).ToOpenAIError()
		return service.RecognizeCyberUpstreamError(c.Request.Context(), &upstream, http.StatusForbidden)
	})
	require.NotNil(t, first)
	called := false
	handle := func(c *gin.Context) *types.NewAPIError {
		called = true
		return nil
	}
	require.NotNil(t, runner(request(), "cyber-ws-blocked", handle))
	require.False(t, called, "existing session ban must block the next turn")
	policy.Whitelist.UserIDs = []int{user.Id}
	save()
	require.Nil(t, runner(request(), "cyber-ws-exempt", handle))
	require.True(t, called, "the same connection must observe whitelist additions on its next turn")
	policy.Whitelist.UserIDs = nil
	save()
	called = false
	require.NotNil(t, runner(request(), "cyber-ws-restored", handle))
	assert.False(t, called, "removal must restore the existing ban on the next turn")
}
