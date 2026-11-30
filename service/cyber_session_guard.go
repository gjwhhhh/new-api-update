package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	cyberSessionShadow      = "shadow"
	cyberSessionEnforce     = "enforce"
	CyberSessionBlockedCode = "cyber_session_blocked"
	cyberSessionLogKey      = "cyber_session_guard_log"
	cyberSessionArmKey      = "cyber_session_guard_arm"
	cyberSessionRedisBudget = 250 * time.Millisecond
	// go-redis returns the raw sentinel for Redis PTTL when the key has no expiry.
	cyberSessionNoExpiry = -1 * time.Nanosecond
)

type CyberPolicy = operation_setting.CyberPolicy

type cyberPolicySnapshot struct {
	raw    string
	policy CyberPolicy
}

var cyberSessionDefaults atomic.Pointer[CyberPolicy]
var cyberSessionSnapshot atomic.Pointer[cyberPolicySnapshot]

func CurrentCyberPolicy() CyberPolicy {
	common.OptionMapRWMutex.RLock()
	raw := common.OptionMap[operation_setting.CyberPolicyOptionKey]
	common.OptionMapRWMutex.RUnlock()
	if snapshot := cyberSessionSnapshot.Load(); snapshot != nil && snapshot.raw == raw {
		return snapshot.policy
	}
	var policy CyberPolicy
	decoded := common.UnmarshalJsonStr(raw, &policy) == nil
	if decoded {
		policy.Normalize()
	}
	if raw != "" && decoded && policy.Validate() == nil {
		cyberSessionSnapshot.Store(&cyberPolicySnapshot{raw: raw, policy: policy})
		return policy
	}
	if snapshot := cyberSessionSnapshot.Load(); raw != "" && snapshot != nil {
		return snapshot.policy
	}
	if fallback := cyberSessionDefaults.Load(); fallback != nil {
		return *fallback
	}
	return CyberPolicy{Mode: "off", Scope: "token", TTLSeconds: 600, BlockedAction: "block", CaptureFullPayload: common.GetPointer(true)}
}

var cyberSessionCounters struct {
	checked, ineligible, armed, wouldBlock, blocked, readError, writeError, whitelisted atomic.Uint64
}

func InitCyberSessionGuard() {
	settings, err := loadCyberSessionConfig(os.Getenv)
	if err != nil {
		settings = CyberPolicy{Mode: "off", Scope: "token", TTLSeconds: 600}
		common.SysError("cyber_session_guard disabled: " + err.Error())
	}
	settings.Normalize()
	cyberSessionDefaults.Store(&settings)
	settings = CurrentCyberPolicy()
	if settings.Mode != "off" {
		common.SysLog(fmt.Sprintf("cyber_session_guard mode=%s scope=%s ttl_seconds=%d redis_ready=%t", settings.Mode, settings.Scope, settings.TTLSeconds, common.RedisEnabled && common.RDB != nil))
	}
}

func loadCyberSessionConfig(getEnv func(string) string) (CyberPolicy, error) {
	p := CyberPolicy{Mode: strings.TrimSpace(getEnv("CYBER_SESSION_GUARD_MODE")), Scope: strings.TrimSpace(getEnv("CYBER_SESSION_GUARD_SCOPE")), TTLSeconds: 600}
	if p.Mode == "" {
		p.Mode = "off"
	}
	if p.Scope == "" {
		p.Scope = "token"
	}
	for key, list := range map[string]*[]int{"CYBER_SESSION_GUARD_TOKEN_IDS": &p.TokenIDs, "CYBER_SESSION_GUARD_CHANNEL_IDS": &p.ChannelIDs} {
		for item := range strings.SplitSeq(strings.TrimSpace(getEnv(key)), ",") {
			if item == "" {
				continue
			}
			id, err := strconv.Atoi(strings.TrimSpace(item))
			if err != nil {
				return p, fmt.Errorf("invalid %s", key)
			}
			*list = append(*list, id)
		}
	}
	if value := strings.TrimSpace(getEnv("CYBER_SESSION_GUARD_TTL_SECONDS")); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil {
			return p, fmt.Errorf("invalid CYBER_SESSION_GUARD_TTL_SECONDS")
		}
		p.TTLSeconds = seconds
	}
	if raw := strings.TrimSpace(getEnv("CYBER_SESSION_GUARD_MATCH_MESSAGE")); raw != "" {
		on, err := strconv.ParseBool(raw)
		if err != nil {
			return p, fmt.Errorf("invalid CYBER_SESSION_GUARD_MATCH_MESSAGE")
		}
		p.MatchMessage = on
	}
	p.Normalize()
	return p, p.Validate()
}

func CyberSessionGuardMetrics() map[string]any {
	p := CurrentCyberPolicy()
	return map[string]any{
		"mode": p.Mode, "scope": p.Scope, "ttl_seconds": p.TTLSeconds, "fallback": CyberFallbackMetrics(),
		"permanent":         p.Mode == cyberSessionEnforce && p.TTLSeconds == 0,
		"configured_tokens": len(p.TokenIDs), "redis_ready": common.RedisEnabled && common.RDB != nil,
		"whitelist_users": len(p.Whitelist.UserIDs), "whitelisted": cyberSessionCounters.whitelisted.Load(),
		"checked": cyberSessionCounters.checked.Load(), "ineligible": cyberSessionCounters.ineligible.Load(),
		"armed": cyberSessionCounters.armed.Load(), "would_block": cyberSessionCounters.wouldBlock.Load(), "blocked": cyberSessionCounters.blocked.Load(),
		"read_error": cyberSessionCounters.readError.Load(), "write_error": cyberSessionCounters.writeError.Load(),
	}
}

// CyberSessionGuard runs after token authentication and before routing/billing.
// For Responses WS the same middleware receives one normalized response.create.
func CyberSessionGuard(c *gin.Context) {
	settings := CurrentCyberPolicy()
	userID, tokenID := c.GetInt("id"), c.GetInt("token_id")
	whitelisted := userID > 0 && tokenID > 0 && slices.Contains(settings.Whitelist.UserIDs, userID)
	binding, _ := c.Request.Context().Value(cyberFallbackContextKey{}).(*CyberFallbackBinding)
	bindingOutOfScope := false
	if binding != nil && settings.Scope == "channel" {
		target, _ := parseCyberBanKey(binding.ban.key)
		originalChannel := target.ChannelID
		if originalChannel == 0 {
			originalChannel = binding.ban.meta.SourceChannelID
		}
		bindingOutOfScope = !slices.Contains(settings.ChannelIDs, originalChannel)
	}
	if binding != nil && (whitelisted || settings.Mode != cyberSessionEnforce || settings.BlockedAction != "reroute" || settings.FallbackChannelID != binding.channelID || tokenID != binding.session.tokenID || (settings.Scope == "token" && !slices.Contains(settings.TokenIDs, binding.session.tokenID)) || bindingOutOfScope) {
		apiErr := cyberFallbackError(c, "reconnect_required", http.StatusConflict)
		SetRelayFinalError(c, apiErr)
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	c.Set(cyberMessagePolicyKey, settings.MatchMessage)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), cyberUpstreamContextKey{}, c))
	if whitelisted {
		// Record the decision separately from skip reasons set by local content
		// rejection. Do not install a session or an arming callback on this request.
		c.Set(cyberSessionLogKey, gin.H{"mode": settings.Mode, "action": "skipped", "reason": "whitelist_user"})
		cyberSessionCounters.whitelisted.Add(1)
		return
	}
	if settings.Mode == "off" {
		c.Set(cyberSessionSkipKey, "guard_off")
		return
	}
	if tokenID <= 0 || (settings.Scope == "token" && !slices.Contains(settings.TokenIDs, tokenID)) {
		c.Set(cyberSessionSkipKey, "out_of_scope")
		return
	}
	if c.Request.Method != http.MethodPost || !strings.HasPrefix(c.ContentType(), "application/json") {
		c.Set(cyberSessionSkipKey, "unsupported_request")
		return
	}
	switch c.Request.URL.Path {
	case "/v1/responses", "/v1/responses/compact", "/v1/chat/completions":
	default:
		c.Set(cyberSessionSkipKey, "unsupported_request")
		return
	}
	if (!common.RedisEnabled || common.RDB == nil) && binding == nil {
		c.Set(cyberSessionSkipKey, "redis_unavailable")
		cyberSessionCounters.readError.Add(1)
		return
	}
	if binding != nil && (!common.RedisEnabled || common.RDB == nil) {
		apiErr := cyberFallbackError(c, "state_unavailable", http.StatusServiceUnavailable)
		SetRelayFinalError(c, apiErr)
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		status := http.StatusBadRequest
		if common.IsRequestBodyTooLargeError(err) {
			status = http.StatusRequestEntityTooLarge
		}
		c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"type": "invalid_request_error", "message": http.StatusText(status)}})
		return
	}
	c.Request.Body = io.NopCloser(storage)
	digest, skipReason := cyberSessionFingerprint(storage)
	if skipReason == "duplicate_session" {
		apiErr := types.WithOpenAIError(types.OpenAIError{
			Type: "invalid_request_error", Code: "invalid_request",
			Message: "prompt_cache_key must appear only once",
		}, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		SetRelayFinalError(c, apiErr)
		c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	if binding != nil {
		if skipReason != "" && skipReason != "missing_session" || digest != "" && digest != binding.session.digest {
			apiErr := cyberFallbackError(c, "reconnect_required", http.StatusConflict)
			SetRelayFinalError(c, apiErr)
			c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
			return
		}
		digest = binding.session.digest
	}
	if digest == "" {
		c.Set(cyberSessionSkipKey, skipReason)
		cyberSessionCounters.ineligible.Add(1)
		return
	}
	session := cyberRequestSession{policy: settings, tokenID: tokenID, digest: digest}
	c.Set(cyberSessionRequestKey, session)
	if settings.Mode == cyberSessionEnforce && settings.BlockedAction == "reroute" {
		if apiErr := prepareCyberFallbackBans(c, session, binding); apiErr != nil {
			SetRelayFinalError(c, apiErr)
			c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
			return
		}
	}
	if settings.Scope != "channel" {
		if apiErr := checkCyberSession(c, session, 0); apiErr != nil {
			SetRelayFinalError(c, apiErr)
			c.AbortWithStatusJSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
			return
		}
	}
	arm := sync.OnceFunc(func() { writeCyberSession(c, session) })
	c.Set(cyberSessionArmKey, arm)
	c.Next()
	if failure, failed := FinalRelayFailure(c); failed && shouldArmCyberSession(c, failure.Code) {
		arm()
	}
}

func shouldArmCyberSession(c *gin.Context, code string) bool {
	if IsLocalPromptReject(c) {
		return c.GetBool(relaySensitiveBanSessionKey) && (code == relaycommon.CyberPolicyCode || code == string(types.ErrorCodeSensitiveWordsDetected))
	}
	return code == relaycommon.CyberPolicyCode
}

const cyberSessionSkipKey = "cyber_session_skip"
const cyberSessionRequestKey = "cyber_session_request"
const cyberSessionPrefix = "new-api:cyber-session:v1:"

type cyberRequestSession struct {
	policy  CyberPolicy
	tokenID int
	digest  string
}

func (s cyberRequestSession) redisKey(channelID int) string {
	if channelID > 0 {
		return fmt.Sprintf("%s%s:channel:%d:%d:%s", cyberSessionPrefix, s.policy.Mode, channelID, s.tokenID, s.digest)
	}
	return fmt.Sprintf("%s%s:%d:%s", cyberSessionPrefix, s.policy.Mode, s.tokenID, s.digest)
}

func CheckCyberSessionChannel(c *gin.Context, channelID int) *types.NewAPIError {
	if IsCyberFallback(c) {
		return ValidateCyberFallbackChannel(c, channelID)
	}
	value, _ := c.Get(cyberSessionRequestKey)
	session, ok := value.(cyberRequestSession)
	if !ok || session.policy.Scope != "channel" || !slices.Contains(session.policy.ChannelIDs, channelID) {
		return nil
	}
	return checkCyberSession(c, session, channelID)
}

func checkCyberSession(c *gin.Context, session cyberRequestSession, channelID int) *types.NewAPIError {
	if session.policy.Mode == cyberSessionEnforce && session.policy.BlockedAction == "reroute" {
		if IsCyberFallback(c) {
			return nil
		}
		value, _ := c.Get(cyberFallbackBansKey)
		bans, _ := value.(map[string]cyberFallbackBan)
		ban, found := bans[session.redisKey(channelID)]
		if !found && channelID > 0 {
			ban, found = bans[session.redisKey(0)]
		}
		if found {
			return activateCyberFallback(c, session, ban)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), cyberSessionRedisBudget)
	remaining, err := common.RDB.PTTL(ctx, session.redisKey(channelID)).Result()
	if err == nil && remaining < 0 && remaining != cyberSessionNoExpiry && channelID > 0 {
		remaining, err = common.RDB.PTTL(ctx, session.redisKey(0)).Result()
	}
	cancel()
	if err != nil {
		cyberSessionCounters.readError.Add(1)
	} else {
		cyberSessionCounters.checked.Add(1)
		if remaining >= 0 || remaining == cyberSessionNoExpiry {
			if session.policy.Mode == cyberSessionEnforce {
				cyberSessionCounters.blocked.Add(1)
				if channelID > 0 {
					// Selection may reject this candidate before channel setup runs.
					common.SetContextKey(c, constant.ContextKeyChannelId, channelID)
				}
				permanent := remaining == cyberSessionNoExpiry
				c.Set(cyberSessionLogKey, gin.H{"mode": session.policy.Mode, "action": "blocked", "session_fingerprint": session.digest, "permanent": permanent, "channel_id": channelID})
				message := "This conversation is temporarily blocked after an upstream content policy rejection"
				if permanent {
					message = "This conversation is blocked after an upstream content policy rejection"
				} else {
					c.Header("Retry-After", strconv.FormatInt(max(1, int64((remaining+time.Second-1)/time.Second)), 10))
				}
				clientError := types.OpenAIError{
					Type: "invalid_request", Code: CyberSessionBlockedCode,
					Message: message,
				}
				apiErr := types.WithOpenAIError(clientError, http.StatusForbidden, types.ErrOptionWithSkipRetry())
				// Keep gateway blocks distinct from upstream rejections in relay handling and logs.
				clientError.Code = relaycommon.CyberPolicyCode
				apiErr.RelayError = clientError
				return apiErr
			}
			cyberSessionCounters.wouldBlock.Add(1)
			logger.LogInfo(c, "cyber_session_guard mode=shadow decision=would_block")
		}
	}
	return nil
}

// Keep notification work bounded independently of relay request timeouts.
var cyberBanNotifySlots = make(chan struct{}, 8)

// cyberBanNotifyFn sends a newly armed Cyber session ban webhook. Tests replace it.
var cyberBanNotifyFn = sendCyberBanWebhook

func sendCyberBanWebhook(webhookURL, secret string, data dto.Notify) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return sendWebhookNotify(ctx, webhookURL, secret, data)
}

type cyberBanNotifyPayload struct {
	webhookURL    string
	webhookSecret string
	tokenID       int
	channelID     int
	fingerprint   string
	requestID     string
	ttlSeconds    int
	source        string
}

func writeCyberSession(c *gin.Context, session cyberRequestSession) {
	if route := cyberFallback(c); route != nil {
		rejectCyberFallback(c, route)
		return
	}
	settings := session.policy
	channelID := 0
	if settings.Scope == "channel" {
		channelID = c.GetInt("channel_id")
		if !slices.Contains(settings.ChannelIDs, channelID) {
			c.Set(cyberSessionSkipKey, "out_of_scope")
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), cyberSessionRedisBudget)
	defer cancel()
	requestID := c.GetString(common.RequestIdKey)
	sourceChannelID := c.GetInt("channel_id")
	metadata, err := common.Marshal(CyberBanMetadata{ID: uuid.NewString(), RequestID: requestID, CreatedAt: time.Now().Unix(), SourceChannelID: sourceChannelID})
	if err != nil {
		c.Set(cyberSessionSkipKey, "store_failed")
		return
	}
	created, err := common.RDB.SetNX(ctx, session.redisKey(channelID), metadata, time.Duration(settings.TTLSeconds)*time.Second).Result()
	action := "already_active"
	if err != nil {
		action = "store_failed"
		if cyberSessionCounters.writeError.Add(1) == 1 {
			logger.LogWarn(c, "cyber_session_guard could not store a cooldown; check Redis and guard metrics")
		}
	} else if created {
		action = "armed"
		cyberSessionCounters.armed.Add(1)
		notifyArmedCyberSessionBan(cyberBanNotifyPayload{
			webhookURL:    settings.NotifyWebhookURL,
			webhookSecret: settings.NotifyWebhookSecret,
			tokenID:       session.tokenID,
			channelID:     sourceChannelID,
			fingerprint:   session.digest,
			requestID:     requestID,
			ttlSeconds:    settings.TTLSeconds,
			source:        cyberBanNotifySource(c),
		})
	}
	c.Set(cyberSessionLogKey, gin.H{"mode": settings.Mode, "action": action, "session_fingerprint": session.digest, "configured_ttl_seconds": settings.TTLSeconds, "channel_id": channelID})
}

func cyberBanNotifySource(c *gin.Context) string {
	if IsLocalPromptReject(c) {
		if match, ok := RelayPromptSensitiveMatch(c); ok && match.Rule != "" {
			return "local:" + match.Rule
		}
		return "local"
	}
	return "upstream_cyber_policy"
}

func notifyArmedCyberSessionBan(p cyberBanNotifyPayload) {
	if strings.TrimSpace(p.webhookURL) == "" {
		return
	}
	// Drop excess notifications rather than queueing unbounded work or delaying relay.
	slots := cyberBanNotifySlots
	select {
	case slots <- struct{}{}:
	default:
		common.SysLog("cyber session ban webhook skipped: concurrency limit reached")
		return
	}
	fp := p.fingerprint
	if len(fp) > 8 {
		fp = fp[:8]
	}
	ttl := "permanent"
	if p.ttlSeconds > 0 {
		ttl = fmt.Sprintf("%ds", p.ttlSeconds)
	}
	content := fmt.Sprintf(
		"token_id=%d channel_id=%d fingerprint=%s request_id=%s ttl=%s source=%s",
		p.tokenID, p.channelID, fp, p.requestID, ttl, p.source,
	)
	webhookURL, webhookSecret := p.webhookURL, p.webhookSecret
	notify := cyberBanNotifyFn
	go func() {
		defer func() { <-slots }()
		defer func() {
			if recovered := recover(); recovered != nil {
				common.SysLog(fmt.Sprintf("cyber session ban webhook panic: %v", recovered))
			}
		}()
		if err := notify(webhookURL, webhookSecret, dto.NewNotify(
			dto.NotifyTypeCyberSessionBan,
			"Cyber session banned",
			content,
			nil,
		)); err != nil {
			common.SysLog(fmt.Sprintf("cyber session ban webhook failed: %s", err.Error()))
		}
	}()
}

func cyberSessionFingerprint(storage common.BodyStorage) (string, string) {
	reader, err := storage.NewReader()
	if err != nil {
		return "", "request_body_unavailable"
	}
	defer reader.Close()
	stream := common.NewJSONStream(reader)
	key, reason := "", "missing_session"
	var seen, duplicate bool
	err = stream.Object(func(field string) error {
		if !strings.EqualFold(field, "prompt_cache_key") {
			return stream.Skip()
		}
		if seen {
			duplicate = true
			return stream.Skip()
		}
		seen = true
		reason = "invalid_session"
		kind, err := stream.Kind()
		if err != nil {
			return err
		}
		if kind != '"' {
			return stream.Skip()
		}
		value, truncated, err := stream.String(256)
		if err != nil {
			return err
		}
		// Cache keys are opaque. Preserve their bytes and the existing UUID hash;
		// reject invalid values instead of normalizing or silently truncating them.
		if !truncated && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl) {
			key, reason = value, ""
		}
		return nil
	})
	// Match DecodeJson's first-value semantics used by the relay's disk reader.
	// Rejecting trailing data here alone would let an otherwise accepted request
	// skip the guard while the relay still forwards the first object upstream.
	if duplicate {
		return "", "duplicate_session"
	}
	if err != nil {
		return "", "request_parse_failed"
	}
	if reason != "" {
		return "", reason
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key))), ""
}
