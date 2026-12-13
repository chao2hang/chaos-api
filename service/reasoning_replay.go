package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/cachex"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/samber/hot"
)

const (
	reasoningReplayCacheNamespace = "new-api:reasoning_replay:v2"
	reasoningReplayTTLSeconds     = 6 * 60 * 60
	reasoningReplayCacheCapacity  = 50_000
	ReasoningReplayModeOff        = "off"
	ReasoningReplayModeChat       = "chat"
	ReasoningReplayModeResponses  = "responses"
	ReasoningReplayModeAll        = "all"
	ReasoningReplayModeAuto       = "auto"
	ReasoningReplayModeForce      = "force"
)

// ReasoningReplayScope is derived from the selected channel, never the model's
// other candidate channels. Credential is hashed and never stored or logged.
// Without an explicit session, an exact history prefix is required and any
// conflicting capture permanently disables that prefix until its TTL expires.
type ReasoningReplayScope struct {
	ChannelID         int
	Credential        string
	SessionID         string
	UpstreamModel     string
	Endpoint          string
	RequestedGroup    string
	HeaderFingerprint string
	SharedChannel     bool // 官方 DeepSeek 多渠道池：key 不绑定 ChannelID/Credential
}

type reasoningReplayEntry struct {
	Reasoning string            `json:"reasoning,omitempty"`
	Items     []json.RawMessage `json:"items,omitempty"`
	Ambiguous bool              `json:"ambiguous,omitempty"`
	// Recent is the scope-level safety net: the last few captures of this
	// conversation with no history anchor at all. Used only when every exact
	// anchor misses, and only on the official DeepSeek pool.
	Recent []reasoningReplayRecent `json:"recent,omitempty"`
}

// reasoningReplayRecent keeps one capture that can be matched by the assistant
// text alone. Answer holds a normalized prefix, not the whole message.
type reasoningReplayRecent struct {
	Reasoning string `json:"r,omitempty"`
	Answer    string `json:"a,omitempty"`
	At        int64  `json:"t,omitempty"`
}

var (
	reasoningReplayCacheOnce sync.Once
	reasoningReplayCache     *cachex.HybridCache[reasoningReplayEntry]
	reasoningReplayMu        sync.Mutex
)

func newReasoningReplayCache() *cachex.HybridCache[reasoningReplayEntry] {
	return cachex.NewHybridCache[reasoningReplayEntry](cachex.HybridCacheConfig[reasoningReplayEntry]{
		Namespace:     cachex.Namespace(reasoningReplayCacheNamespace),
		RedisProvider: func() *redis.Client { return common.RDB },
		RedisEnabled:  func() bool { return common.RedisEnabled && common.RDB != nil },
		RedisCodec:    cachex.JSONCodec[reasoningReplayEntry]{},
		Memory: func() *hot.HotCache[string, reasoningReplayEntry] {
			return hot.NewHotCache[string, reasoningReplayEntry](hot.LRU, reasoningReplayCacheCapacity).WithTTL(reasoningReplayTTLSeconds * time.Second).WithJanitor().Build()
		},
	})
}
func getReasoningReplayCache() *cachex.HybridCache[reasoningReplayEntry] {
	reasoningReplayCacheOnce.Do(func() { reasoningReplayCache = newReasoningReplayCache() })
	return reasoningReplayCache
}
func NormalizeReasoningReplayMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ReasoningReplayModeOff:
		return ReasoningReplayModeOff
	case ReasoningReplayModeChat:
		return ReasoningReplayModeChat
	case ReasoningReplayModeResponses:
		return ReasoningReplayModeResponses
	case ReasoningReplayModeAll:
		return ReasoningReplayModeAll
	case ReasoningReplayModeForce:
		return ReasoningReplayModeForce
	default:
		return ReasoningReplayModeAuto
	}
}
func ReasoningReplayAllows(mode, surface string) bool {
	switch NormalizeReasoningReplayMode(mode) {
	case ReasoningReplayModeOff:
		return false
	case ReasoningReplayModeChat:
		return surface == ReasoningReplayModeChat
	case ReasoningReplayModeResponses:
		return surface == ReasoningReplayModeResponses
	default:
		return true
	}
}

// IsOfficialDeepSeekChannel reports whether the selected channel targets
// api.deepseek.com over HTTPS on the default port.
func IsOfficialDeepSeekChannel(info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelMeta == nil {
		return false
	}
	baseURL := info.ChannelBaseUrl
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(info.ChannelType)
	}
	endpoint, err := url.Parse(baseURL)
	return info.ChannelType == constant.ChannelTypeDeepSeek && err == nil && endpoint.Scheme == "https" && strings.EqualFold(endpoint.Hostname(), "api.deepseek.com") && (endpoint.Port() == "" || endpoint.Port() == "443")
}

// ReasoningReplayPolicyForChannel resolves the final channel instance and actual
// outbound protocol. An opt-in for Responses never enables Chat replay or vice
// versa. Turning replay off does not discard valid DeepSeek client history.
func ReasoningReplayPolicyForChannel(info *relaycommon.RelayInfo, surface string) (strip, replay bool) {
	if info == nil || info.ChannelMeta == nil {
		return surface == ReasoningReplayModeChat, false
	}
	settings := info.ChannelOtherSettings
	officialDeepSeek := IsOfficialDeepSeekChannel(info)
	mode := NormalizeReasoningReplayMode(settings.ReasoningReplay)
	replay = ReasoningReplayAllows(mode, surface)
	if mode == ReasoningReplayModeAuto {
		replay = replay && (officialDeepSeek || (info.ChannelType == constant.ChannelTypeCodex && surface == ReasoningReplayModeResponses))
	}
	strip = surface == ReasoningReplayModeChat && (settings.StripReasoningContent || (!officialDeepSeek && !replay))
	if settings.StripReasoningContent {
		replay = false
	}
	// A Codex user agent means "the client round-trips provider state itself".
	// That holds for signed upstreams (codex channels), but api.deepseek.com
	// validates only that reasoning_content is present, and Codex-flagged
	// clients that talk chat/completions frequently send the assistant turn
	// without it. Dropping replay there turns every multi-turn request into a
	// 400, so official DeepSeek keeps replay and only fills blanks — a value the
	// client already sent is never overwritten.
	if IsCodexClient(ClientUserAgent(info.RequestHeaders)) && !officialDeepSeek {
		replay = false
	}
	if surface == ReasoningReplayModeChat && !officialDeepSeek {
		// An unstable header fingerprint means the upstream identity cannot be
		// pinned, which forbids sharing cached state between accounts. The
		// official DeepSeek pool has no such identity (reasoning_content is not
		// bound to a key), so it drops the fingerprint instead of failing closed.
		if _, stable := chatReasoningHeaderFingerprint(info); !stable {
			replay = false
		}
	}
	return
}

// Header overrides may select an upstream account through any vendor-specific
// field. Do not infer identity from a client-controlled placeholder or a rule
// matching arbitrary header names; static overrides and plugin effects are
// included verbatim in the hash, never persisted or logged as plaintext.
func chatReasoningHeaderFingerprint(info *relaycommon.RelayInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	overrides := relaycommon.GetEffectiveHeaderOverride(info)
	for name, value := range overrides {
		key := strings.ToLower(strings.TrimSpace(name))
		text, ok := value.(string)
		if !ok || key == "*" || strings.HasPrefix(key, "re:") || strings.HasPrefix(key, "regex:") || strings.Contains(text, "{client_header:") {
			return "", false
		}
	}
	raw, err := common.Marshal([]any{overrides, info.RequestPluginHeaders})
	if err != nil {
		return "", false
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), true
}

const chatReasoningReplayHeadersKey = "chat_reasoning_replay_headers"

// MarkChatReasoningReplay snapshots the identity-affecting header configuration
// before later plugin stages. The sender must check it immediately before I/O.
func MarkChatReasoningReplay(c *gin.Context, info *relaycommon.RelayInfo) {
	fingerprint, stable := chatReasoningHeaderFingerprint(info)
	if !stable {
		fingerprint = "unstable"
	}
	c.Set(chatReasoningReplayHeadersKey, fingerprint)
}

// ChatReasoningReplayHeadersMatch rejects a replayed body if a later plugin or
// parameter override changed its upstream identity after cache lookup.
func ChatReasoningReplayHeadersMatch(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if c == nil {
		return true
	}
	expected := c.GetString(chatReasoningReplayHeadersKey)
	if expected == "" {
		return true
	}
	actual, stable := chatReasoningHeaderFingerprint(info)
	return stable && expected == actual
}

// ChatReasoningReplayMarked reports whether this attempt inserted cached thinking.
func ChatReasoningReplayMarked(c *gin.Context) bool {
	return c != nil && c.GetString(chatReasoningReplayHeadersKey) != ""
}

// ResetChatReasoningReplay clears a previous attempt's snapshot before retry.
func ResetChatReasoningReplay(c *gin.Context) { c.Set(chatReasoningReplayHeadersKey, "") }
func ReasoningReplayScopeForChannel(info *relaycommon.RelayInfo) ReasoningReplayScope {
	if info == nil || info.ChannelMeta == nil {
		return ReasoningReplayScope{}
	}
	baseURL := info.ChannelBaseUrl
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(info.ChannelType)
	}
	settings := info.ChannelOtherSettings
	scope := ReasoningReplayScope{ChannelID: info.ChannelId, Credential: info.ApiKey, UpstreamModel: info.GetUpstreamModelName(), Endpoint: strings.TrimRight(baseURL, "/"), RequestedGroup: info.TokenGroup}
	// Only the official api.deepseek.com pool may share state across channels.
	crossChannel := settings.ReasoningReplayCrossChannel
	if IsOfficialDeepSeekChannel(info) && (crossChannel == nil || *crossChannel) {
		scope.SharedChannel = true
	}
	if _, chat := info.Request.(*dto.GeneralOpenAIRequest); chat {
		fingerprint, stable := chatReasoningHeaderFingerprint(info)
		if !stable {
			// The official DeepSeek pool has no per-account upstream identity to
			// pin: reasoning_content is plain text the API only checks for
			// presence. Keep the scope usable with a constant marker instead of
			// dropping the key, otherwise a dynamic header override silently
			// disables replay for every request on that channel.
			if !IsOfficialDeepSeekChannel(info) {
				return ReasoningReplayScope{}
			}
			fingerprint = "dynamic"
		}
		scope.HeaderFingerprint = fingerprint
	}
	if req, ok := info.Request.(*dto.GeneralOpenAIRequest); ok && req != nil && strings.TrimSpace(req.PromptCacheKey) != "" {
		scope.SessionID = "prompt_cache_key:" + req.PromptCacheKey
		return scope
	}
	for _, name := range []string{"session_id", "x-session-id"} {
		for k, v := range info.RequestHeaders {
			if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
				scope.SessionID = name + ":" + v
				return scope
			}
		}
	}
	if req, ok := info.Request.(*dto.OpenAIResponsesRequest); ok && req != nil {
		var key string
		if common.Unmarshal(req.PromptCacheKey, &key) == nil && strings.TrimSpace(key) != "" {
			scope.SessionID = "prompt_cache_key:" + key
		}
	}
	return scope
}
func reasoningReplayKey(tokenID int, model, history string, scopes ...ReasoningReplayScope) string {
	if tokenID <= 0 || len(scopes) != 1 || scopes[0].ChannelID <= 0 || scopes[0].Credential == "" || history == "" {
		return ""
	}
	scope := scopes[0]
	channel, credential := strconv.Itoa(scope.ChannelID), scope.Credential
	// reasoning_content 是上游返回的明文状态，api.deepseek.com 不把状态绑定到某个
	// API Key；tokenID + Endpoint + UpstreamModel 已足以隔离租户与会话，因此同 token
	// 跨渠道复用是安全的。
	if scope.SharedChannel {
		channel, credential = "shared", "shared"
	}
	raw, _ := common.Marshal([]string{strconv.Itoa(tokenID), model, channel, credential, scope.SessionID, scope.UpstreamModel, scope.Endpoint, scope.RequestedGroup, scope.HeaderFingerprint, history})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A compare-and-set is essential for opaque provider state: two concurrent
// completions for the same visible history must not silently overwrite each
// other's encrypted blob. A text-only chat entry cannot be forged or replayed
// against a signed upstream state, so the newest one wins instead of poisoning
// the slot as ambiguous — a stale-but-plausible reasoning text still satisfies
// the upstream "must be passed back" check.
func storeReasoningReplay(key string, entry reasoningReplayEntry) bool {
	if key == "" {
		return false
	}
	raw, err := common.Marshal(entry)
	if err != nil {
		return false
	}
	cache := getReasoningReplayCache()
	if len(entry.Items) == 0 {
		if err := cache.SetWithTTL(key, entry, reasoningReplayTTLSeconds*time.Second); err != nil {
			return false
		}
		return true
	}
	if common.RedisEnabled && common.RDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		const script = `local old=redis.call('GET',KEYS[1]); if not old or old==ARGV[1] then redis.call('SET',KEYS[1],ARGV[1],'EX',ARGV[2]); return 1 end; redis.call('SET',KEYS[1],'{"ambiguous":true}','EX',ARGV[2]); return 0`
		result, err := common.RDB.Eval(ctx, script, []string{cache.FullKey(key)}, string(raw), reasoningReplayTTLSeconds).Int()
		return err == nil && result == 1
	}
	reasoningReplayMu.Lock()
	defer reasoningReplayMu.Unlock()
	previous, found, err := cache.Get(key)
	if err != nil {
		return false
	}
	if found {
		old, _ := common.Marshal(previous)
		if string(old) != string(raw) {
			entry = reasoningReplayEntry{Ambiguous: true}
		}
	}
	if cache.SetWithTTL(key, entry, reasoningReplayTTLSeconds*time.Second) != nil {
		return false
	}
	return !entry.Ambiguous
}

// ChatReasoningAnchor describes the complete visible prefix, including tool IDs
// and results. It deliberately excludes only assistant reasoning fields.
func ChatReasoningAnchor(req *dto.GeneralOpenAIRequest) string {
	if req == nil || len(req.Messages) == 0 {
		return ""
	}
	messages := make([]dto.Message, len(req.Messages))
	copy(messages, req.Messages)
	for i := range messages {
		messages[i].ReasoningContent = nil
		messages[i].Reasoning = nil
		if messages[i].Content == nil {
			messages[i].Content = ""
		}
	}
	raw, err := common.Marshal(messages)
	if err != nil {
		return ""
	}
	return "chat|" + string(raw)
}

// chatReasoningNormalizeText collapses whitespace so a client that trims,
// reflows or re-indents echoed text still produces the same signature.
func chatReasoningNormalizeText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// chatReasoningLoosePart is one message reduced to what survives a client
// round-trip: role, normalized text and tool identity. Wire-level fields such
// as content shape (string vs parts array), annotations or refusal are dropped
// because clients routinely rewrite them.
type chatReasoningLoosePart struct {
	Role       string   `json:"role"`
	Text       string   `json:"text,omitempty"`
	ToolCallID string   `json:"tool_call_id,omitempty"`
	ToolCalls  []string `json:"tool_calls,omitempty"`
}

func chatReasoningLooseParts(messages []dto.Message) []chatReasoningLoosePart {
	parts := make([]chatReasoningLoosePart, 0, len(messages))
	for i := range messages {
		message := &messages[i]
		part := chatReasoningLoosePart{
			Role:       message.Role,
			Text:       chatReasoningNormalizeText(message.StringContent()),
			ToolCallID: strings.TrimSpace(message.ToolCallId),
		}
		if len(message.ToolCalls) > 0 {
			var calls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			}
			if common.Unmarshal(message.ToolCalls, &calls) == nil {
				for _, call := range calls {
					part.ToolCalls = append(part.ToolCalls, strings.TrimSpace(call.ID)+"|"+strings.TrimSpace(call.Function.Name)+"|"+chatReasoningNormalizeText(call.Function.Arguments))
				}
			}
		}
		parts = append(parts, part)
	}
	return parts
}

// ChatReasoningAnchorLoose is the second tier: the same visible prefix after
// whitespace and content-shape normalization. It rescues turns where the client
// re-serialized assistant text without changing what was actually said.
func ChatReasoningAnchorLoose(req *dto.GeneralOpenAIRequest) string {
	if req == nil || len(req.Messages) == 0 {
		return ""
	}
	raw, err := common.Marshal(chatReasoningLooseParts(req.Messages))
	if err != nil {
		return ""
	}
	return "chatloose|" + string(raw)
}

// ChatReasoningTurnAnchor is the third tier: the last user message, the ordinal
// of the assistant turn, and a short prefix of the assistant text. It survives
// clients that re-serialize or truncate the tail of what they echo back, which
// is the common residual miss. The prefix (plus ordinal) keeps unrelated turns
// apart, and token + model + scope still isolate conversations.
const chatReasoningTurnPrefixRunes = 16

func ChatReasoningTurnAnchor(req *dto.GeneralOpenAIRequest) string {
	if req == nil || len(req.Messages) == 0 {
		return ""
	}
	parts := chatReasoningLooseParts(req.Messages)
	index := len(parts) - 1
	if parts[index].Role != "assistant" {
		return ""
	}
	prompt := ""
	for i := index - 1; i >= 0; i-- {
		if parts[i].Role == "user" {
			prompt = parts[i].Text
			break
		}
	}
	if prompt == "" {
		return ""
	}
	ordinal := 0
	for i := 0; i < index; i++ {
		if parts[i].Role == "assistant" {
			ordinal++
		}
	}
	answer := []rune(parts[index].Text)
	if len(answer) > chatReasoningTurnPrefixRunes {
		answer = answer[:chatReasoningTurnPrefixRunes]
	}
	return "chatturn|" + strconv.Itoa(ordinal) + "|" + prompt + "|" + string(answer)
}

// chatReasoningRecentAnchor is the last-resort slot: it carries no history at
// all, so it cannot miss on rewriting. Entries inside it are matched by the
// assistant text itself, which is the only thing the client always echoes.
const chatReasoningRecentAnchor = "chatrecent|"
const chatReasoningRecentLimit = 4

// chatReasoningAnchors lists the lookup tiers in decreasing strictness. The
// caller tries them in order and stops at the first hit.
func chatReasoningAnchors(req *dto.GeneralOpenAIRequest) []string {
	return []string{ChatReasoningAnchor(req), ChatReasoningAnchorLoose(req), ChatReasoningTurnAnchor(req)}
}

// chatReasoningAnswerPrefix returns the normalized head of an assistant message,
// used to match the last-resort slot.
func chatReasoningAnswerPrefix(message *dto.Message) string {
	text := chatReasoningNormalizeText(message.StringContent())
	runes := []rune(text)
	if len(runes) > 64 {
		runes = runes[:64]
	}
	return string(runes)
}

// rememberChatReasoningRecent appends one capture to the history-free slot.
func rememberChatReasoningRecent(tokenID int, model string, scope ReasoningReplayScope, assistant dto.Message) {
	if tokenID <= 0 || scope.ChannelID <= 0 || scope.Credential == "" {
		return
	}
	key := reasoningReplayKey(tokenID, model, chatReasoningRecentAnchor, scope)
	if key == "" {
		return
	}
	cache := getReasoningReplayCache()
	entry, found, err := cache.Get(key)
	if err != nil || !found {
		entry = reasoningReplayEntry{}
	}
	recent := reasoningReplayRecent{
		Reasoning: assistant.GetReasoningContent(),
		Answer:    chatReasoningAnswerPrefix(&assistant),
		At:        time.Now().Unix(),
	}
	entry.Recent = append([]reasoningReplayRecent{recent}, entry.Recent...)
	if len(entry.Recent) > chatReasoningRecentLimit {
		entry.Recent = entry.Recent[:chatReasoningRecentLimit]
	}
	entry.Ambiguous = false
	_ = cache.SetWithTTL(key, entry, reasoningReplayTTLSeconds*time.Second)
}

// recallChatReasoningRecent matches the history-free slot by the assistant text
// the client echoed back: an exact prefix match first, then a containment match
// so a client that truncated or extended the tail still resolves.
func recallChatReasoningRecent(tokenID int, model string, message *dto.Message, scope ReasoningReplayScope) string {
	key := reasoningReplayKey(tokenID, model, chatReasoningRecentAnchor, scope)
	if key == "" {
		return ""
	}
	entry, found, err := getReasoningReplayCache().Get(key)
	if err != nil || !found || len(entry.Recent) == 0 {
		return ""
	}
	answer := chatReasoningAnswerPrefix(message)
	if answer == "" {
		return ""
	}
	for _, recent := range entry.Recent {
		if recent.Reasoning == "" || recent.Answer == "" {
			continue
		}
		if recent.Answer == answer {
			return recent.Reasoning
		}
	}
	for _, recent := range entry.Recent {
		if recent.Reasoning == "" || recent.Answer == "" {
			continue
		}
		shorter, longer := recent.Answer, answer
		if len([]rune(shorter)) > len([]rune(longer)) {
			shorter, longer = longer, shorter
		}
		if len([]rune(shorter)) >= 24 && strings.HasPrefix(longer, shorter) {
			return recent.Reasoning
		}
	}
	return ""
}

// CaptureChatReasoning cannot safely associate a text-only capture with the
// assistant actually returned. Call CaptureChatReasoningTurn with that message.
func CaptureChatReasoning(tokenID int, model string, req *dto.GeneralOpenAIRequest, reasoning string) bool {
	return false
}
func CaptureChatReasoningTurn(tokenID int, model string, scope ReasoningReplayScope, req *dto.GeneralOpenAIRequest, assistant dto.Message) bool {
	if req == nil || strings.TrimSpace(assistant.GetReasoningContent()) == "" {
		return false
	}
	history := &dto.GeneralOpenAIRequest{Messages: append(append([]dto.Message{}, req.Messages...), assistant)}
	entry := reasoningReplayEntry{Reasoning: assistant.GetReasoningContent()}
	// Store every tier. The exact anchor keeps today's precise behaviour; the
	// looser tiers are the safety net for clients that rewrite what they echo
	// back on the next turn.
	stored := false
	for _, anchor := range chatReasoningAnchors(history) {
		if key := reasoningReplayKey(tokenID, model, anchor, scope); key != "" && storeReasoningReplay(key, entry) {
			stored = true
		}
	}
	if scope.SharedChannel {
		rememberChatReasoningRecent(tokenID, model, scope, assistant)
	}
	return stored
}
func ReplayChatReasoning(tokenID int, model, mode string, req *dto.GeneralOpenAIRequest, scopes ...ReasoningReplayScope) bool {
	if req == nil || !ReasoningReplayAllows(mode, ReasoningReplayModeChat) {
		return false
	}
	changed := false
	for i := range req.Messages {
		message := &req.Messages[i]
		// An empty string or blank value is as unusable upstream as a missing
		// field; clients that "clear" reasoning this way must still be patched.
		if message.Role != "assistant" || strings.TrimSpace(message.GetReasoningContent()) != "" {
			continue
		}
		filled := false
		for _, anchor := range chatReasoningAnchors(&dto.GeneralOpenAIRequest{Messages: req.Messages[:i+1]}) {
			key := reasoningReplayKey(tokenID, model, anchor, scopes...)
			if key == "" {
				continue
			}
			entry, found, err := getReasoningReplayCache().Get(key)
			if err != nil || !found || entry.Ambiguous || entry.Reasoning == "" {
				continue
			}
			reasoning := entry.Reasoning
			message.ReasoningContent = &reasoning
			message.Reasoning = nil
			filled = true
			changed = true
			break
		}
		if filled {
			continue
		}
		// Last resort: the history-free slot, matched on the assistant text the
		// client echoed. Only the official DeepSeek pool keeps that slot, and
		// reasoning_content there is unsigned text, so a near-match still
		// satisfies the upstream check that would otherwise be a hard 400.
		for _, scope := range scopes {
			if !scope.SharedChannel {
				continue
			}
			if reasoning := recallChatReasoningRecent(tokenID, model, message, scope); reasoning != "" {
				message.ReasoningContent = &reasoning
				message.Reasoning = nil
				changed = true
				break
			}
		}
	}
	return changed
}

// ReplayChatReasoningBody patches only absent assistant reasoning fields in the
// final wire JSON. Provider extensions and numeric values remain untouched.
//
// Two sources can satisfy the patch, and they are not interchangeable with the
// cache-hit condition: a client that echoes the previous turn under the
// Anthropic-style `reasoning` key already carries the text in the request, so it
// needs no cached turn at all. Gating the whole function on a cache hit is what
// let DeepSeek Harness requests through with `reasoning` set and
// `reasoning_content` missing, which api.deepseek.com answers with
// `The reasoning_content in the thinking mode must be passed back to the API`.
func ReplayChatReasoningBody(tokenID int, model, mode string, body []byte, scope ReasoningReplayScope) ([]byte, bool) {
	var request dto.GeneralOpenAIRequest
	if common.Unmarshal(body, &request) != nil {
		return body, false
	}
	replayed := ReplayChatReasoning(tokenID, model, mode, &request, scope)
	doc := ojson.NewDoc(body)
	changed := false
	for i, message := range request.Messages {
		if message.Role != "assistant" {
			continue
		}
		index := strconv.Itoa(i)
		original := ojson.GetBytes(body, "messages."+index+".reasoning_content")
		// An existing but blank field is the same upstream failure as a missing
		// one, so only a non-blank value blocks the patch.
		if strings.TrimSpace(original.String()) != "" {
			continue
		}
		var fill string
		legacy := ojson.GetBytes(body, "messages."+index+".reasoning")
		switch {
		case strings.TrimSpace(legacy.Str) != "":
			// The client used the Anthropic/DSH spelling. DeepSeek only reads
			// `reasoning_content`, so copy the value across instead of treating
			// the legacy key as "already passed back". Result.Str is the already
			// decoded string; a non-string value leaves it empty and is skipped.
			fill = legacy.Str
		case replayed && message.ReasoningContent != nil && strings.TrimSpace(*message.ReasoningContent) != "":
			fill = *message.ReasoningContent
		default:
			continue
		}
		if doc.Set("messages."+index+".reasoning_content", fill) != nil {
			return body, false
		}
		changed = true
	}
	if !changed {
		return body, false
	}
	return doc.Bytes(), true
}
func IsCodexClient(userAgent string) bool {
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	for _, marker := range []string{"codex_cli_rs", "codex-cli", "codex/", "openai-codex", "codex_rs"} {
		if strings.Contains(ua, marker) {
			return true
		}
	}
	return false
}
func ClientUserAgent(headers map[string]string) string {
	for k, v := range headers {
		if strings.EqualFold(k, "User-Agent") {
			return v
		}
	}
	return ""
}

// responsesVisibleItem canonicalizes only the fields clients routinely omit
// when echoing output as input. Unknown provider fields remain part of identity.
func responsesVisibleItem(raw json.RawMessage) (json.RawMessage, string) {
	var item map[string]json.RawMessage
	if common.Unmarshal(raw, &item) != nil {
		return nil, ""
	}
	var kind, role string
	_ = common.Unmarshal(item["type"], &kind)
	_ = common.Unmarshal(item["role"], &role)
	if kind == "reasoning" {
		return nil, kind
	}
	if kind == "" && role != "" {
		kind = "message"
		item["type"] = json.RawMessage(`"message"`)
	}
	delete(item, "id")
	delete(item, "status")
	if kind == "message" {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if common.Unmarshal(item["content"], &parts) == nil && len(parts) > 0 {
			text := ""
			allText := true
			for _, part := range parts {
				if part.Type != "output_text" && part.Type != "input_text" && part.Type != "text" {
					allText = false
					break
				}
				text += part.Text
			}
			if allText {
				item["content"], _ = common.Marshal(text)
			}
		}
	}
	normalized, err := common.Marshal(item)
	if err != nil {
		return nil, ""
	}
	return normalized, kind
}
func responsesReasoningAnchor(items []json.RawMessage) string {
	visible := make([]json.RawMessage, 0, len(items))
	for _, raw := range items {
		item, kind := responsesVisibleItem(raw)
		if kind == "reasoning" {
			continue
		}
		if item == nil {
			return ""
		}
		visible = append(visible, item)
	}
	if len(visible) == 0 {
		return ""
	}
	raw, err := common.Marshal(visible)
	if err != nil {
		return ""
	}
	return "responses|" + string(raw)
}
func ReplayResponsesReasoning(tokenID int, model, mode string, body []byte, scopes ...ReasoningReplayScope) ([]byte, bool) {
	return ReplayResponsesReasoningWithPolicy(tokenID, model, mode, body, false, scopes...)
}
func ReplayResponsesReasoningWithPolicy(tokenID int, model, mode string, body []byte, clientIsCodex bool, scopes ...ReasoningReplayScope) ([]byte, bool) {
	if clientIsCodex || !ReasoningReplayAllows(mode, ReasoningReplayModeResponses) {
		return body, false
	}
	var payload map[string]json.RawMessage
	if common.Unmarshal(body, &payload) != nil {
		return body, false
	}
	var items []json.RawMessage
	if common.Unmarshal(payload["input"], &items) != nil {
		return body, false
	}
	history := make([]json.RawMessage, 0, len(items))
	out := make([]json.RawMessage, 0, len(items))
	changed, hasReasoning := false, false
	for _, raw := range items {
		_, kind := responsesVisibleItem(raw)
		if kind == "reasoning" {
			hasReasoning = true
			out = append(out, raw)
			continue
		}
		history = append(history, raw)
		var item struct {
			Role string `json:"role"`
		}
		_ = common.Unmarshal(raw, &item)
		assistant := item.Role == "assistant" || kind == "function_call" || kind == "custom_tool_call"
		if assistant && !hasReasoning {
			key := reasoningReplayKey(tokenID, model, responsesReasoningAnchor(history), scopes...)
			if key != "" {
				entry, found, err := getReasoningReplayCache().Get(key)
				if err == nil && found && !entry.Ambiguous && len(entry.Items) > 0 {
					out = append(out, entry.Items...)
					changed = true
					hasReasoning = true
				}
			}
		}
		out = append(out, raw)
		if !assistant {
			hasReasoning = false
		}
	}
	if !changed {
		return body, false
	}
	payload["input"], _ = common.Marshal(out)
	encoded, err := common.Marshal(payload)
	if err != nil {
		return body, false
	}
	return encoded, true
}
func CaptureResponsesReasoningRaw(tokenID int, model string, input json.RawMessage, payload []byte, scopes ...ReasoningReplayScope) bool {
	var response struct {
		Output   []json.RawMessage `json:"output"`
		Response *struct {
			Output []json.RawMessage `json:"output"`
		} `json:"response"`
	}
	if common.Unmarshal(payload, &response) != nil {
		return false
	}
	output := response.Output
	if len(output) == 0 && response.Response != nil {
		output = response.Response.Output
	}
	encodedOutput, err := common.Marshal(output)
	if err != nil {
		return false
	}
	return CaptureResponsesReasoning(tokenID, model, input, encodedOutput, scopes...)
}
func CaptureResponsesReasoning(tokenID int, model string, input, output json.RawMessage, scopes ...ReasoningReplayScope) bool {
	var history, items []json.RawMessage
	if common.Unmarshal(input, &history) != nil {
		var text string
		if common.Unmarshal(input, &text) != nil || text == "" {
			return false
		}
		user, err := common.Marshal(map[string]any{"role": "user", "content": text})
		if err != nil {
			return false
		}
		history = []json.RawMessage{user}
	}
	if common.Unmarshal(output, &items) != nil {
		return false
	}
	pending := []json.RawMessage{}
	stored := false
	for _, raw := range items {
		_, kind := responsesVisibleItem(raw)
		if kind == "reasoning" {
			pending = append(pending, raw)
			continue
		}
		history = append(history, raw)
		if len(pending) == 0 {
			continue
		}
		// Opaque upstream state needs an explicit session/owner binding. A visible
		// history match alone cannot prove ownership of a provider-issued blob.
		opaque := false
		for _, reasoning := range pending {
			var item struct {
				Encrypted string `json:"encrypted_content"`
			}
			if common.Unmarshal(reasoning, &item) != nil || item.Encrypted != "" {
				opaque = true
			}
		}
		if !opaque || (len(scopes) == 1 && scopes[0].SessionID != "") {
			stored = storeReasoningReplay(reasoningReplayKey(tokenID, model, responsesReasoningAnchor(history), scopes...), reasoningReplayEntry{Items: pending}) || stored
		}
		pending = nil
	}
	return stored
}
