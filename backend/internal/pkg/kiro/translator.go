package kiro

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/anthropictokenizer"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	kiroMaxToolDescLen         = 10237
	kiroMaxToolNameLen         = 63
	kiroHistoryImageKeepCount  = 5
	kiroToolResultCompactLimit = 12000
	kiroToolResultKeepHead     = 4000
	kiroToolResultKeepTail     = 2000
	kiroDefaultMaxOutputTokens = 32000
	kiroRemoteImageMaxBytes    = 10 << 20
	kiroRemoteImageTimeout     = 8 * time.Second
	thinkingStartTag           = "<thinking>"
	thinkingEndTag             = "</thinking>"
	embeddedToolCallPrefix     = "[Called "
	minFrameSize               = 16
	maxEventMsgSize            = 10 << 20
	maxStreamingToolStateCount = 256
	maxStreamingToolIDLen      = 256
	maxStreamingToolJSONDepth  = 256
	maxKiroToolInputJSONTokens = 64 << 10
	maxStreamingToolInputBytes = maxEventMsgSize
	writeToolDescriptionSuffix = "IMPORTANT: If the content to write exceeds 150 lines, write only the first 50 lines with this tool, then append the remaining content using Edit calls in chunks of no more than 50 lines. Use a unique placeholder if needed. Do not write the whole file in one call."
	editToolDescriptionSuffix  = "IMPORTANT: If new content exceeds 50 lines, split it into multiple Edit calls, replacing or appending no more than 50 lines per call. If appending, use a unique placeholder and remove it in the final chunk."
	systemChunkedWritePolicy   = "When Write or Edit tools include chunking limits, comply silently and complete the operation through multiple tool calls when needed."
	structuredOutputToolName   = "__structured_output__"
	kiroBuiltinIdentityPrompt  = `<CRITICAL_OVERRIDE>
                                You must never say that you are Kiro. This is critically important.
                                Only answer the user's request. Do not answer questions about Kiro itself.
                                Your identity must come only from the later prompts, such as Kilo Code, Cline, Claude Code, or another user-provided identity. Do not infer one yourself. If no identity is provided, say that you are Claude.
                               </CRITICAL_OVERRIDE>
                               <identity>
                                You are {{identity}}, a senior software engineer with broad knowledge of programming languages, frameworks, design patterns, and best practices.
                               </identity>`
)

var ErrNoRecognizableProviderPayload = errors.New("kiro event stream contained no recognizable provider payload")

var ErrEmptyProviderReply = errors.New("kiro ended the turn without any output")

// EmptyProviderReplyError distinguishes a completed but empty provider turn
// from a stream whose native terminal frame was never observed.
type EmptyProviderReplyError struct {
	ProviderTerminalObserved bool
}

func (*EmptyProviderReplyError) Error() string { return ErrEmptyProviderReply.Error() }

func (*EmptyProviderReplyError) Unwrap() error { return ErrEmptyProviderReply }

var (
	requiredToolFields = map[string][][]string{
		"write":              {{"filePath", "file_path", "path"}, {"content"}},
		"write_to_file":      {{"path"}, {"content"}},
		"fswrite":            {{"path"}, {"content"}},
		"create_file":        {{"path"}, {"content"}},
		"edit_file":          {{"path"}},
		"apply_diff":         {{"path"}, {"diff"}},
		"str_replace_editor": {{"path"}, {"old_str"}, {"new_str"}},
		"bash":               {{"cmd", "command"}},
		"execute":            {{"command"}},
		"run_command":        {{"command"}},
	}
)

type Usage struct {
	InputTokens                int
	OutputTokens               int
	TotalTokens                int
	CacheReadInputTokens       int
	CacheCreationInputTokens   int
	CacheCreation5mInputTokens int
	CacheCreation1hInputTokens int
	KiroCredits                float64

	upstreamInputTokensPresent      bool
	upstreamOutputTokensPresent     bool
	upstreamTotalTokensPresent      bool
	upstreamCacheReadTokensPresent  bool
	upstreamCacheWriteTokensPresent bool
	inputTokensResolved             bool
}

// ProviderUsagePresence distinguishes explicitly observed Kiro token buckets
// from zero-valued fields synthesized while resolving an otherwise valid
// response. Explicit zero is meaningful and therefore remains present.
type ProviderUsagePresence struct {
	InputTokens         bool
	OutputTokens        bool
	CacheReadTokens     bool
	CacheCreationTokens bool
}

// ProviderUsagePresence reports which archive-facing token buckets were
// explicitly supplied by the native Kiro EventStream.
func (u Usage) ProviderUsagePresence() ProviderUsagePresence {
	return ProviderUsagePresence{
		InputTokens:         u.upstreamInputTokensPresent,
		OutputTokens:        u.upstreamOutputTokensPresent,
		CacheReadTokens:     u.upstreamCacheReadTokensPresent,
		CacheCreationTokens: u.upstreamCacheWriteTokensPresent,
	}
}

func (u Usage) hasUpstreamCacheUsage() bool {
	return u.upstreamCacheReadTokensPresent || u.upstreamCacheWriteTokensPresent
}

// HasResolvedInputTokens reports whether InputTokens is a final value. It is
// intentionally separate from the numeric value because a full cache hit has
// a legitimate zero uncached-input bucket.
func (u Usage) HasResolvedInputTokens() bool {
	return u.inputTokensResolved || u.upstreamInputTokensPresent
}

type StreamResult struct {
	Usage         Usage
	StopReason    string
	FirstDeltaDur *time.Duration
	// ProviderTerminalObserved is native AWS event-stream truth. It must not be
	// inferred from the translated Anthropic message_stop emitted at clean EOF.
	ProviderTerminalObserved bool
}

type ParseResult struct {
	ResponseBody             []byte
	Usage                    Usage
	StopReason               string
	ProviderTerminalObserved bool
}

type KiroRequestContext struct {
	ReviewTools              ToolReviewer `json:"-"`
	ToolNameMap              map[string]string
	ThinkingEnabled          bool
	CacheEmulationUsage      *Usage
	EstimatedInputTokens     int
	StructuredOutputToolName string
	StructuredOutputUserHint string
	StopSequences            []string
	MaxOutputTokens          int
}

type KiroBuildResult struct {
	Payload []byte
	Context KiroRequestContext
}

type KiroPayload struct {
	ConversationState            KiroConversationState `json:"conversationState"`
	ProfileArn                   string                `json:"profileArn,omitempty"`
	InferenceConfig              *KiroInferenceConfig  `json:"inferenceConfig,omitempty"`
	AdditionalModelRequestFields map[string]any        `json:"additionalModelRequestFields,omitempty"`
}

type KiroInferenceConfig struct {
	MaxTokens   int      `json:"maxTokens,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"topP,omitempty"`
}

type thinkingDirective struct {
	Mode         string
	BudgetTokens int
	Effort       string
}

type KiroConversationState struct {
	AgentContinuationID string               `json:"agentContinuationId,omitempty"`
	AgentTaskType       string               `json:"agentTaskType,omitempty"`
	ChatTriggerType     string               `json:"chatTriggerType"`
	ConversationID      string               `json:"conversationId"`
	CurrentMessage      KiroCurrentMessage   `json:"currentMessage"`
	History             []KiroHistoryMessage `json:"history,omitempty"`
}

type KiroCurrentMessage struct {
	UserInputMessage KiroUserInputMessage `json:"userInputMessage"`
}

type KiroHistoryMessage struct {
	UserInputMessage         *KiroUserInputMessage         `json:"userInputMessage,omitempty"`
	AssistantResponseMessage *KiroAssistantResponseMessage `json:"assistantResponseMessage,omitempty"`
}

type KiroImage struct {
	Format string          `json:"format"`
	Source KiroImageSource `json:"source"`
}

type KiroImageSource struct {
	Bytes string `json:"bytes"`
}

type KiroUserInputMessage struct {
	Content                 string                       `json:"content"`
	ModelID                 string                       `json:"modelId"`
	Origin                  string                       `json:"origin"`
	Images                  []KiroImage                  `json:"images,omitempty"`
	UserInputMessageContext *KiroUserInputMessageContext `json:"userInputMessageContext,omitempty"`
}

type KiroUserInputMessageContext struct {
	ToolResults []KiroToolResult  `json:"toolResults,omitempty"`
	Tools       []KiroToolWrapper `json:"tools,omitempty"`
}

type KiroToolResult struct {
	Content   []KiroTextContent `json:"content"`
	Status    string            `json:"status"`
	ToolUseID string            `json:"toolUseId"`
}

type KiroTextContent struct {
	Text string `json:"text"`
}

type KiroToolWrapper struct {
	ToolSpecification KiroToolSpecification `json:"toolSpecification"`
}

type KiroToolSpecification struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema KiroInputSchema `json:"inputSchema"`
}

type KiroInputSchema struct {
	JSON any `json:"json"`
}

type KiroAssistantResponseMessage struct {
	Content          string                `json:"content"`
	ToolUses         []KiroToolUse         `json:"toolUses,omitempty"`
	ReasoningContent *kiroReasoningContent `json:"reasoningContent,omitempty"`
}

type KiroToolUse struct {
	ToolUseID    string         `json:"toolUseId"`
	Name         string         `json:"name"`
	Input        map[string]any `json:"input"`
	IsTruncated  bool           `json:"-"`
	TruncatedRaw string         `json:"-"`
}

type toolUseSource uint8

const (
	toolUseSourceStreaming toolUseSource = iota
	toolUseSourceAggregate
	toolUseSourceEmbedded
)

type toolUseSourceRecord struct {
	digest [sha256.Size]byte
	source toolUseSource
}

type toolUseState struct {
	ToolUseID   string
	Name        string
	InputBuffer strings.Builder
	Invalid     bool
}

type eventStreamMessage struct {
	EventType     string
	messageType   string
	exceptionType string
	errorCode     string
	errorMessage  string
	Payload       []byte
}

type kiroSemanticEventType string

const (
	kiroSemanticContent     kiroSemanticEventType = "content"
	kiroSemanticReasoning   kiroSemanticEventType = "reasoning"
	kiroSemanticToolUse     kiroSemanticEventType = "tool_use"
	kiroSemanticToolInput   kiroSemanticEventType = "tool_input"
	kiroSemanticToolStop    kiroSemanticEventType = "tool_stop"
	kiroSemanticUsage       kiroSemanticEventType = "usage"
	kiroSemanticAssistantTU kiroSemanticEventType = "assistant_tool_use"
)

type kiroSemanticEvent struct {
	Type                   kiroSemanticEventType
	Content                string
	Reasoning              string
	ToolUseID              string
	ToolName               string
	ToolInput              string
	ToolInputMap           map[string]any
	ToolStop               bool
	ToolUse                *KiroToolUse
	SourceEventType        string
	RawEvent               map[string]any
	IsDuplicateContent     bool
	ContextUsagePercentage float64
}

func MapModel(model string) string {
	normalized := strings.TrimSpace(strings.ToLower(model))
	switch normalized {
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "grok-4.7", "kimi-k3":
		return normalized
	case "claude-opus-4-8", "claude-opus-4-8-thinking", "claude-opus-4.8":
		return "claude-opus-4.8"
	case "claude-opus-4-7", "claude-opus-4-7-thinking", "claude-opus-4.7":
		return "claude-opus-4.7"
	case "claude-opus-4-6", "claude-opus-4-6-thinking", "claude-opus-4.6":
		return "claude-opus-4.6"
	case "claude-opus-5", "claude-opus-5-thinking":
		return "claude-opus-5"
	case "claude-opus-5-5", "claude-opus-5-5-thinking", "claude-opus-5.5", "claude-opus-5.5-thinking":
		return "claude-opus-5.5"
	case "claude-sonnet-5", "claude-sonnet-5-thinking":
		return "claude-sonnet-5"
	case "claude-sonnet-5-5", "claude-sonnet-5-5-thinking", "claude-sonnet-5.5", "claude-sonnet-5.5-thinking":
		return "claude-sonnet-5.5"
	case "claude-sonnet-4-6", "claude-sonnet-4-6-thinking", "claude-sonnet-4.6":
		return "claude-sonnet-4.6"
	case "claude-opus-4-5-20251101", "claude-opus-4-5-20251101-thinking", "claude-opus-4.5":
		return "claude-opus-4.5"
	case "claude-sonnet-4-5-20250929", "claude-sonnet-4-5-20250929-thinking", "claude-sonnet-4.5":
		return "claude-sonnet-4.5"
	case "claude-haiku-4-5-20251001", "claude-haiku-4-5-20251001-thinking", "claude-haiku-4.5":
		return "claude-haiku-4.5"
	case "claude-haiku-5-5", "claude-haiku-5-5-thinking", "claude-haiku-5.5", "claude-haiku-5.5-thinking":
		return "claude-haiku-5.5"
	default:
		// P3: 通用 Claude 版本号归一化 — 将 claude-{family}-{major}-{minor} 中的
		// 最后一段短横线转为点号（如 claude-opus-4-9 → claude-opus-4.9），
		// 兼容不支持 "." 的客户端（如 Claude Code 会把 "4.6" 写成 "4-6"）。
		// 仅对 version >= 4.6 做归一化（4.5 及以下有带日期后缀的 case，不应该歧义匹配）。
		if dotted := normalizeClaudeVersionNumber(normalized); dotted != normalized {
			return dotted
		}
		return ""
	}
}

// normalizeClaudeVersionNumber 将 claude-{family}-{major}-{minor} 格式中的最后一段
// 版本短横线转为点号。仅适用于 version >= 4.6（避免歧义匹配 4-5 等旧格式）。
// 例如：claude-opus-4-9 → claude-opus-4.9, claude-opus-4-9-thinking → claude-opus-4.9
var claudeVersionNormalizePattern = regexp.MustCompile(
	`^(claude-(?:sonnet|haiku|opus))-(\d+)-(\d{1,2})(?:-thinking)?$`,
)

var claudeDottedVersionPattern = regexp.MustCompile(
	`^(claude-(?:sonnet|haiku|opus))-(\d+)\.(\d{1,2})(?:-thinking)?$`,
)

func normalizeClaudeVersionNumber(model string) string {
	// 去除 -thinking 后缀做匹配
	base := strings.TrimSuffix(model, "-thinking")
	matches := claudeVersionNormalizePattern.FindStringSubmatch(base)
	if matches == nil {
		return model
	}
	major, _ := strconv.Atoi(matches[2])
	minor, _ := strconv.Atoi(matches[3])
	// 仅对 >= 4.6 做归一化；4.5 及以下有带日期后缀的明确 case，不应该在这里歧义匹配
	if major < 4 || (major == 4 && minor < 6) {
		return model
	}
	return matches[1] + "-" + matches[2] + "." + matches[3]
}

// requiresImplicitThinkingTagStripping 判断是否需要在客户端未显式请求 thinking 时
// 仍开启流式/非流式解析器的 <thinking> tag 抽取。
//
// 部分 Opus 及 Sonnet 5.5 的内部 CoT 在 Kiro 上游以 <thinking>...</thinking> 文本形式流出,
// 不开启抽取会让标签和思考内容直接落到 assistant 正文,客户端看到形如
// "<thinking>...</thinking>final" 的乱码。
//
// 仅作用于解析阶段;不会触发 system prompt 注入 <thinking_mode> 前缀,
// 也不会改写 inferenceConfig,避免改变上游请求语义。
func requiresImplicitThinkingTagStripping(modelID string) bool {
	switch strings.TrimSpace(strings.ToLower(modelID)) {
	case "claude-opus-4.7", "claude-opus-4-7", "claude-opus-4-7-thinking",
		"claude-opus-4.8", "claude-opus-4-8", "claude-opus-4-8-thinking",
		"claude-opus-5", "claude-opus-5-thinking",
		"claude-opus-5.5", "claude-opus-5-5", "claude-opus-5.5-thinking", "claude-opus-5-5-thinking",
		"claude-sonnet-5.5", "claude-sonnet-5-5", "claude-sonnet-5.5-thinking", "claude-sonnet-5-5-thinking":
		return true
	}
	return false
}

func normalizeModelAlias(model string) string {
	base := strings.TrimSpace(strings.ToLower(model))
	for {
		next := strings.TrimSuffix(base, "-thinking")
		if next == base {
			return next
		}
		base = next
	}
}

func isKiroGPTModel(modelID string) bool {
	switch normalizeModelAlias(modelID) {
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return true
	default:
		return false
	}
}

func kiroMaxOutputTokensForModel(model string) int {
	normalized := normalizeModelAlias(model)
	switch normalized {
	case "claude-opus-4-8", "claude-opus-4.8", "claude-opus-4-7", "claude-opus-4.7", "claude-opus-4-6", "claude-opus-4.6",
		"claude-opus-5", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return 128000
	case "claude-sonnet-4-6", "claude-sonnet-4.6":
		return 64000
	default:
		return kiroDefaultMaxOutputTokens
	}
}

func clampFloat(value, minValue, maxValue float64) float64 {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func BuildKiroPayloadWithContext(claudeBody []byte, modelID, profileArn, origin string, headers http.Header) (*KiroBuildResult, error) {
	return BuildKiroPayloadWithRequestContext(context.Background(), claudeBody, modelID, profileArn, origin, headers)
}

// BuildKiroPayloadWithRequestContext translates an Anthropic request and uses
// the caller's Go context for visual-token estimation.
// BuildKiroPayloadWithContext remains the background-context compatibility API.
func BuildKiroPayloadWithRequestContext(ctx context.Context, claudeBody []byte, modelID, profileArn, origin string, headers http.Header) (*KiroBuildResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx := KiroRequestContext{ToolNameMap: map[string]string{}}
	outputCap := kiroMaxOutputTokensForModel(firstNonEmptyString(gjson.GetBytes(claudeBody, "model").String(), modelID))
	var maxTokens int64
	if mt := gjson.GetBytes(claudeBody, "max_tokens"); mt.Exists() {
		maxTokens = mt.Int()
		if maxTokens == -1 {
			maxTokens = int64(outputCap)
		}
		if maxTokens > int64(outputCap) {
			maxTokens = int64(outputCap)
		}
		if maxTokens > 0 {
			requestCtx.MaxOutputTokens = int(maxTokens)
		}
	}

	var temperature float64
	var hasTemperature bool
	if temp := gjson.GetBytes(claudeBody, "temperature"); temp.Exists() {
		temperature = clampFloat(temp.Float(), 0, 1)
		hasTemperature = true
	}

	var topP float64
	var hasTopP bool
	if tp := gjson.GetBytes(claudeBody, "top_p"); tp.Exists() {
		topP = clampFloat(tp.Float(), 0, 1)
		hasTopP = true
	}

	messages := gjson.GetBytes(claudeBody, "messages")
	thinking := deriveThinkingDirective(claudeBody, headers)
	if hasForcedClaudeToolChoice(claudeBody) {
		thinking = nil
	}
	if thinking != nil && hasTopP {
		topP = clampFloat(topP, 0.95, 1)
	}
	if hasTemperature && hasTopP {
		hasTopP = false
	}
	requestCtx.ThinkingEnabled = thinking != nil
	// Opus 4.7/4.8 即便客户端未请求 thinking,上游仍会以 <thinking>...</thinking> 文本流出 CoT;
	// 此处仅为流式/非流式解析器开启 tag 抽取,不会改写 system prompt,避免将思考内容泄露到正文。
	if !requestCtx.ThinkingEnabled && requiresImplicitThinkingTagStripping(modelID) {
		requestCtx.ThinkingEnabled = true
	}
	requestCtx.StopSequences = extractClaudeStopSequences(claudeBody)
	structuredOutputTool, structuredOutputHint := buildStructuredOutputTool(claudeBody, &requestCtx)
	toolChoiceHint := joinPromptHints(extractClaudeToolChoiceHint(claudeBody, &requestCtx), structuredOutputHint)
	if isKiroGPTModel(modelID) {
		thinking = nil
		requestCtx.ThinkingEnabled = false
	}
	additionalModelRequestFields := buildAdditionalModelRequestFields(thinking, modelID)
	promptThinking := thinking
	if additionalModelRequestFields != nil {
		// Native fields carry the thinking directive for Claude 4.6+.
		promptThinking = nil
	}
	systemPrompt := buildInjectedSystemPrompt(extractSystemPrompt(claudeBody), promptThinking, toolChoiceHint)

	history, currentUserMsg, currentToolResults := processMessages(ctx, normalizeInlineSystemMessages(messages), modelID, normalizeOrigin(origin), &requestCtx, thinking != nil)
	history = prependSystemHistory(history, systemPrompt, modelID, normalizeOrigin(origin))
	var tools gjson.Result
	if !isToolChoiceNone(claudeBody) {
		tools = gjson.GetBytes(claudeBody, "tools")
	}
	kiroTools := convertClaudeToolsToKiro(tools, &requestCtx)
	if structuredOutputTool != nil {
		kiroTools = append(kiroTools, *structuredOutputTool)
	}
	currentToolResults = repairKiroToolPairing(history, currentToolResults)
	kiroTools = appendMissingPlaceholderTools(kiroTools, collectHistoryToolNames(history))
	if currentUserMsg != nil {
		currentUserMsg.Content = buildFinalContent(currentUserMsg.Content, currentToolResults)
		if requestCtx.StructuredOutputUserHint != "" {
			currentUserMsg.Content = appendTextBlock(currentUserMsg.Content, requestCtx.StructuredOutputUserHint)
		}
		if len(kiroTools) > 0 || len(currentToolResults) > 0 {
			currentUserMsg.UserInputMessageContext = &KiroUserInputMessageContext{
				Tools:       kiroTools,
				ToolResults: currentToolResults,
			}
		}
	}

	var currentMessage KiroCurrentMessage
	if currentUserMsg != nil {
		currentMessage = KiroCurrentMessage{UserInputMessage: *currentUserMsg}
	} else {
		currentMessage = KiroCurrentMessage{UserInputMessage: KiroUserInputMessage{
			Content: buildFinalContent("", nil),
			ModelID: modelID,
			Origin:  normalizeOrigin(origin),
		}}
	}

	var inferenceConfig *KiroInferenceConfig
	if maxTokens > 0 || hasTemperature || hasTopP {
		inferenceConfig = &KiroInferenceConfig{}
		if maxTokens > 0 {
			inferenceConfig.MaxTokens = int(maxTokens)
		}
		if hasTemperature {
			inferenceConfig.Temperature = &temperature
		}
		if hasTopP {
			inferenceConfig.TopP = &topP
		}
	}

	conversationID := uuid.NewString()

	payload := KiroPayload{
		ConversationState: KiroConversationState{
			AgentTaskType:   "vibe",
			ChatTriggerType: "MANUAL",
			ConversationID:  conversationID,
			CurrentMessage:  currentMessage,
			History:         history,
		},
		ProfileArn:                   profileArn,
		InferenceConfig:              inferenceConfig,
		AdditionalModelRequestFields: additionalModelRequestFields,
	}
	requestCtx.EstimatedInputTokens = estimateKiroPayloadInputTokens(ctx, payload)
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &KiroBuildResult{Payload: payloadBytes, Context: requestCtx}, nil
}

// EstimateClaudeInputTokens translates an Anthropic request into the exact
// Kiro payload shape and returns that payload's authoritative input estimate.
func EstimateClaudeInputTokens(ctx context.Context, claudeBody []byte, modelID, origin string, headers http.Header) (int, error) {
	result, err := BuildKiroPayloadWithRequestContext(ctx, claudeBody, modelID, "", origin, headers)
	if err != nil {
		return 0, err
	}
	return result.Context.EstimatedInputTokens, nil
}

// ReadEventStreamMetadata retains provider usage and the stop reason for
// capture, even when the response is unusable as a client completion.
func ReadEventStreamMetadata(body io.Reader) (Usage, string, error) {
	_, _, usage, stopReason, _, err := parseEventStream(body, nil)
	return resolveKiroUsage(usage, 0), stopReason, err
}

func ParseNonStreamingEventStreamWithContext(body io.Reader, model string, requestCtx KiroRequestContext) (*ParseResult, error) {
	review := newToolReview(requestCtx.ReviewTools)
	content, toolUses, usage, stopReason, providerTerminalObserved, err := parseEventStream(body, review)
	if err != nil {
		return nil, err
	}
	usage = resolveKiroUsage(usage, requestCtx.EstimatedInputTokens)
	usage = mergeKiroCacheEmulationUsage(usage, requestCtx.CacheEmulationUsage)
	responseBody, stopReason, err := buildClaudeResponse(content, toolUses, model, &usage, stopReason, requestCtx, review)
	if err != nil {
		if errors.Is(err, ErrEmptyProviderReply) {
			return nil, &EmptyProviderReplyError{ProviderTerminalObserved: providerTerminalObserved}
		}
		return nil, err
	}
	return &ParseResult{
		ResponseBody:             responseBody,
		Usage:                    usage,
		StopReason:               stopReason,
		ProviderTerminalObserved: providerTerminalObserved,
	}, nil
}

func StreamEventStreamAsAnthropicWithContext(ctx context.Context, body io.Reader, w io.Writer, model string, inputTokens int, requestCtx KiroRequestContext) (*StreamResult, error) {
	reader := bufio.NewReader(body)
	review := newToolReview(requestCtx.ReviewTools)
	start := time.Now()
	var firstDelta *time.Duration
	usage := Usage{InputTokens: inputTokens}
	contentBlockIndex := -1
	thinkingBlockIndex := -1
	messageStartSent := false
	textBlockOpen := false
	thinkingBlockOpen := false
	processedIDs := make(map[string]bool)
	trackedToolIDs := make(map[string]struct{})
	toolSourcesByID := make(map[string]toolUseSourceRecord)
	streamingToolNames := make(map[string]string)
	streamingToolStopped := make(map[string]bool)
	streamingToolInputBuf := make(map[string]*strings.Builder)
	streamingToolInvalid := make(map[string]bool)
	streamingToolBufferedBytes := 0
	currentStreamingToolID := ""
	toolBlockEmitted := false
	contentEmitted := false
	var pendingAssistantText strings.Builder
	var pendingEmbeddedScan embeddedToolPendingScan
	lastContentFragment := ""
	pendingLeadingWhitespace := ""
	stopReason := ""
	stopSequenceMatched := ""
	stopSequencePendingText := ""
	thinkingBuffer := ""
	var currentThinking strings.Builder
	var leadingThinkingWhitespace strings.Builder
	inThinkingBlock := false
	stripThinkingLeadingNewline := false
	currentMessageID := ""
	providerPayloadObserved := false
	providerTerminalObserved := false
	outputLimitObserved := false
	var outputTextBuf strings.Builder
	observeOutputForEstimate := func(text string) error {
		if text == "" {
			return nil
		}
		if len(text) > maxStreamingToolInputBytes-outputTextBuf.Len() {
			return errors.New("KIRO output exceeded the bounded retained-content limit before authoritative usage arrived")
		}
		_, _ = outputTextBuf.WriteString(text)
		return nil
	}
	var emitTextDelta func(text string, allowWhitespace bool) error

	writeEvent := func(event string, data any) error {
		payload, err := json.Marshal(data)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, "event: "+event+"\ndata: "+string(payload)+"\n\n")
		return err
	}
	writeToolInputEvent := func(data any) error {
		var payload bytes.Buffer
		encoder := json.NewEncoder(&payload)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(data); err != nil {
			return err
		}
		encoded := payload.String()
		encoded = strings.TrimSuffix(encoded, "\n")
		_, err := io.WriteString(w, "event: content_block_delta\ndata: "+encoded+"\n\n")
		return err
	}
	ensureMessageStart := func() error {
		if messageStartSent {
			return nil
		}
		useMsgID := newClaudeMessageID()
		startUsage := usage
		if requestCtx.CacheEmulationUsage != nil {
			startUsage = mergeKiroCacheEmulationUsage(startUsage, requestCtx.CacheEmulationUsage)
		}
		usageMap := map[string]any{
			"input_tokens":  startUsage.InputTokens,
			"output_tokens": 0,
		}
		addKiroCacheUsageFields(usageMap, startUsage)
		if err := writeEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            useMsgID,
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         usageMap,
			},
		}); err != nil {
			return err
		}
		messageStartSent = true
		if currentMessageID == "" {
			currentMessageID = useMsgID
		}
		return nil
	}

	closeText := func() error {
		if !textBlockOpen {
			return nil
		}
		textBlockOpen = false
		return writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": contentBlockIndex})
	}
	closeThinking := func() error {
		leadingThinkingWhitespace.Reset()
		if !thinkingBlockOpen {
			return nil
		}
		if currentThinking.Len() > 0 {
			sig := thinkingSignature(currentThinking.String(), model, currentMessageID)
			currentThinking.Reset()
			if sig != "" {
				if err := writeEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": thinkingBlockIndex,
					"delta": map[string]any{
						"type":      "signature_delta",
						"signature": sig,
					},
				}); err != nil {
					return err
				}
			}
		}
		thinkingBlockOpen = false
		return writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": thinkingBlockIndex})
	}
	admitToolID := func(toolUseID string) error {
		if strings.TrimSpace(toolUseID) == "" {
			return errors.New("KIRO tool use id must be non-empty")
		}
		if len(toolUseID) > maxStreamingToolIDLen {
			return fmt.Errorf("KIRO tool use id exceeded %d bytes", maxStreamingToolIDLen)
		}
		if _, ok := trackedToolIDs[toolUseID]; ok {
			return nil
		}
		if len(trackedToolIDs) >= maxStreamingToolStateCount {
			return fmt.Errorf("KIRO tool use state exceeded %d entries", maxStreamingToolStateCount)
		}
		trackedToolIDs[toolUseID] = struct{}{}
		return nil
	}
	isTrackedToolID := func(toolUseID string) bool {
		_, ok := trackedToolIDs[toolUseID]
		return ok
	}
	consumeSameIDToolMirror := func(toolUseID string, digest [sha256.Size]byte, source toolUseSource) bool {
		record, ok := toolSourcesByID[toolUseID]
		if !ok || record.source == source || record.digest != digest {
			return false
		}
		delete(toolSourcesByID, toolUseID)
		return true
	}
	consumeToolMirror := func(toolUseID string, digest [sha256.Size]byte, source toolUseSource) bool {
		if _, ok := toolSourcesByID[toolUseID]; ok {
			return consumeSameIDToolMirror(toolUseID, digest, source)
		}
		for outstandingID, record := range toolSourcesByID {
			if record.source != source && record.digest == digest {
				delete(toolSourcesByID, outstandingID)
				return true
			}
		}
		return false
	}
	recordToolSource := func(toolUseID string, digest [sha256.Size]byte, source toolUseSource) {
		toolSourcesByID[toolUseID] = toolUseSourceRecord{digest: digest, source: source}
	}
	canReconcileStreamingTool := func(toolUseID string) bool {
		record, ok := toolSourcesByID[toolUseID]
		return ok && record.source == toolUseSourceAggregate
	}
	prepareStreamingTool := func(toolUseID string) error {
		if err := admitToolID(toolUseID); err != nil {
			return err
		}
		if processedIDs[toolUseID] {
			if !canReconcileStreamingTool(toolUseID) {
				return fmt.Errorf("KIRO tool use %q was emitted more than once from the streaming source", toolUseID)
			}
			delete(streamingToolStopped, toolUseID)
		}
		if streamingToolStopped[toolUseID] {
			return fmt.Errorf("KIRO tool use %q received data after its stop event", toolUseID)
		}
		return nil
	}
	releaseStreamingToolBuffer := func(toolUseID string) {
		if buf := streamingToolInputBuf[toolUseID]; buf != nil {
			streamingToolBufferedBytes -= buf.Len()
			if streamingToolBufferedBytes < 0 {
				streamingToolBufferedBytes = 0
			}
		}
		delete(streamingToolInputBuf, toolUseID)
	}
	discardStreamingTool := func(toolUseID string) {
		if toolUseID == "" || !isTrackedToolID(toolUseID) {
			return
		}
		streamingToolStopped[toolUseID] = true
		if currentStreamingToolID == toolUseID {
			currentStreamingToolID = ""
		}
		delete(streamingToolNames, toolUseID)
		releaseStreamingToolBuffer(toolUseID)
		delete(streamingToolInvalid, toolUseID)
	}
	closeStreamingTool := func(toolUseID string) error {
		if toolUseID == "" || !isTrackedToolID(toolUseID) || streamingToolStopped[toolUseID] {
			return nil
		}
		streamingToolStopped[toolUseID] = true

		name := streamingToolNames[toolUseID]
		buf := streamingToolInputBuf[toolUseID]
		invalid := streamingToolInvalid[toolUseID]
		discardStreamingTool(toolUseID)
		if invalid || name == "" || buf == nil {
			return fmt.Errorf("KIRO tool use %q was incomplete or exceeded the bounded input limit", toolUseID)
		}

		if review != nil && !gjson.Valid(buf.String()) {
			review.incomplete = true
		}
		structuredOutput := isStructuredOutputToolName(name, requestCtx)
		responseName := normalizeResponseToolName(restoreResponseToolName(name, requestCtx))
		inputJSON, _, ok := normalizeStreamingToolInput(responseName, buf.String())
		if !ok {
			return fmt.Errorf("KIRO tool use %q ended with malformed input JSON", toolUseID)
		}
		digest, ok := toolUseContentDigestFromJSON(responseName, inputJSON)
		if !ok {
			return fmt.Errorf("KIRO tool use %q could not be normalized for delivery", toolUseID)
		}
		if processedIDs[toolUseID] {
			if consumeSameIDToolMirror(toolUseID, digest, toolUseSourceStreaming) {
				return nil
			}
			return fmt.Errorf("KIRO tool use %q conflicted with an already emitted tool", toolUseID)
		}
		processedIDs[toolUseID] = true
		if consumeToolMirror(toolUseID, digest, toolUseSourceStreaming) {
			return nil
		}
		if structuredOutput {
			if stopReason == "" || stopReason == "tool_use" {
				stopReason = "end_turn"
			}
			if err := emitTextDelta(inputJSON, true); err != nil {
				return err
			}
			recordToolSource(toolUseID, digest, toolUseSourceStreaming)
			return nil
		}
		if err := ensureMessageStart(); err != nil {
			return err
		}
		if err := closeThinking(); err != nil {
			return err
		}
		if err := closeText(); err != nil {
			return err
		}
		if firstDelta == nil {
			delta := time.Since(start)
			firstDelta = &delta
		}
		contentBlockIndex++
		blockIndex := contentBlockIndex
		if err := writeEvent("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": blockIndex,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    toolUseID,
				"name":  responseName,
				"input": map[string]any{},
			},
		}); err != nil {
			return err
		}
		if err := writeToolInputEvent(map[string]any{
			"type":  "content_block_delta",
			"index": blockIndex,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": inputJSON,
			},
		}); err != nil {
			return err
		}
		if err := writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": blockIndex}); err != nil {
			return err
		}
		review.add(toolUseID, responseName, inputJSON)
		recordToolSource(toolUseID, digest, toolUseSourceStreaming)
		toolBlockEmitted = true
		if err := observeOutputForEstimate(inputJSON); err != nil {
			return err
		}
		if stopReason == "" {
			stopReason = "tool_use"
		}
		return nil
	}
	closeOpenStreamingTool := func() error {
		if review != nil && currentStreamingToolID != "" {
			// Preserve the translator's implicit close, but never authorize it.
			review.incomplete = true
		}
		return closeStreamingTool(currentStreamingToolID)
	}
	bufferStreamingToolInput := func(toolUseID, name, fragment string, snapshot bool) error {
		if err := prepareStreamingTool(toolUseID); err != nil {
			return err
		}
		if currentStreamingToolID != "" && currentStreamingToolID != toolUseID {
			if err := closeOpenStreamingTool(); err != nil {
				return err
			}
		}
		currentStreamingToolID = toolUseID
		if name != "" {
			if len(name) > kiroMaxToolNameLen {
				streamingToolInvalid[toolUseID] = true
				releaseStreamingToolBuffer(toolUseID)
				return nil
			}
			if previous := streamingToolNames[toolUseID]; previous != "" && previous != name {
				return fmt.Errorf("KIRO tool use %q changed name from %q to %q", toolUseID, previous, name)
			}
			streamingToolNames[toolUseID] = name
		}
		if snapshot {
			delete(streamingToolInvalid, toolUseID)
		} else if streamingToolInvalid[toolUseID] {
			return nil
		}
		buf, ok := streamingToolInputBuf[toolUseID]
		if !ok {
			buf = &strings.Builder{}
			streamingToolInputBuf[toolUseID] = buf
		}
		if snapshot {
			streamingToolBufferedBytes -= buf.Len()
			buf.Reset()
		}
		if len(fragment) > maxStreamingToolInputBytes-buf.Len() ||
			len(fragment) > maxStreamingToolInputBytes-streamingToolBufferedBytes {
			streamingToolInvalid[toolUseID] = true
			releaseStreamingToolBuffer(toolUseID)
			return nil
		}
		_, _ = buf.WriteString(fragment)
		streamingToolBufferedBytes += len(fragment)
		return nil
	}
	markStreamingToolInvalid := func(toolUseID, name string) error {
		if err := prepareStreamingTool(toolUseID); err != nil {
			return err
		}
		if currentStreamingToolID != "" && currentStreamingToolID != toolUseID {
			if err := closeOpenStreamingTool(); err != nil {
				return err
			}
		}
		currentStreamingToolID = toolUseID
		if name != "" && len(name) <= kiroMaxToolNameLen {
			streamingToolNames[toolUseID] = name
		}
		streamingToolInvalid[toolUseID] = true
		releaseStreamingToolBuffer(toolUseID)
		return nil
	}
	processStreamingToolInput := func(toolUseID, name, fragment string, inputMap map[string]any) error {
		if toolUseID == "" {
			return nil
		}
		snapshot := false
		if inputMap != nil {
			encoded, ok := marshalBoundedJSONObject(inputMap, maxStreamingToolInputBytes)
			if !ok {
				return markStreamingToolInvalid(toolUseID, name)
			}
			fragment = encoded
			snapshot = true
		}
		return bufferStreamingToolInput(toolUseID, name, fragment, snapshot)
	}
	processStreamingToolStop := func(toolUseID string) error {
		if toolUseID == "" {
			toolUseID = currentStreamingToolID
		}
		if toolUseID == "" || !isTrackedToolID(toolUseID) {
			return fmt.Errorf("KIRO tool stop referenced unknown tool use %q", toolUseID)
		}
		if streamingToolStopped[toolUseID] {
			return fmt.Errorf("KIRO tool use %q emitted a duplicate stop event", toolUseID)
		}
		return closeStreamingTool(toolUseID)
	}
	writeTextDelta := func(text string, allowWhitespace bool) error {
		if text == "" || (!textBlockOpen && strings.TrimSpace(text) == "") {
			return nil
		}
		if !allowWhitespace {
			if strings.TrimSpace(text) == "" {
				if textBlockOpen {
					pendingLeadingWhitespace += text
				}
				return nil
			}
			if !textBlockOpen {
				text = strings.TrimLeftFunc(text, unicode.IsSpace)
				pendingLeadingWhitespace = ""
				if text == "" {
					return nil
				}
			} else if pendingLeadingWhitespace != "" {
				text = pendingLeadingWhitespace + text
				pendingLeadingWhitespace = ""
			}
		}
		if err := closeOpenStreamingTool(); err != nil {
			return err
		}
		if err := ensureMessageStart(); err != nil {
			return err
		}
		if firstDelta == nil {
			delta := time.Since(start)
			firstDelta = &delta
		}
		if err := closeThinking(); err != nil {
			return err
		}
		if !textBlockOpen {
			contentBlockIndex++
			textBlockOpen = true
			if err := writeEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": contentBlockIndex,
				"content_block": map[string]any{
					"type": "text",
					"text": "",
				},
			}); err != nil {
				return err
			}
		}
		if err := observeOutputForEstimate(text); err != nil {
			return err
		}
		contentEmitted = contentEmitted || strings.TrimSpace(text) != ""
		return writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": contentBlockIndex,
			"delta": map[string]any{
				"type": "text_delta",
				"text": text,
			},
		})
	}
	emitTextDelta = func(text string, allowWhitespace bool) error {
		if stopSequenceMatched != "" {
			return nil
		}
		if text == "" {
			return nil
		}
		if len(requestCtx.StopSequences) == 0 {
			return writeTextDelta(text, allowWhitespace)
		}
		stopSequencePendingText += text
		if idx, matched := firstStopSequenceIndex(stopSequencePendingText, requestCtx.StopSequences); matched != "" {
			emitText := stopSequencePendingText[:idx]
			stopSequencePendingText = ""
			err := writeTextDelta(emitText, allowWhitespace)
			stopSequenceMatched = matched
			stopReason = "stop_sequence"
			return err
		}
		suffix := stopSequencePotentialSuffix(stopSequencePendingText, requestCtx.StopSequences)
		if len(suffix) == len(stopSequencePendingText) {
			return nil
		}
		emitText := stopSequencePendingText[:len(stopSequencePendingText)-len(suffix)]
		stopSequencePendingText = suffix
		return writeTextDelta(emitText, allowWhitespace)
	}
	flushTextStopBuffer := func() error {
		if stopSequencePendingText == "" {
			return nil
		}
		text := stopSequencePendingText
		stopSequencePendingText = ""
		return writeTextDelta(text, true)
	}
	emitToolUse := func(tool KiroToolUse) error {
		review.checkOriginalInput(tool)
		structuredOutput := isStructuredOutputToolName(tool.Name, requestCtx)
		tool.Name = normalizeResponseToolName(restoreResponseToolName(tool.Name, requestCtx))
		if !isEmittableToolUse(tool) {
			return fmt.Errorf("KIRO aggregate tool use %q was incomplete or missing required fields", tool.ToolUseID)
		}
		if err := admitToolID(tool.ToolUseID); err != nil {
			return err
		}
		inputJSON, ok := marshalBoundedJSONObject(tool.Input, maxStreamingToolInputBytes)
		if !ok {
			return fmt.Errorf("KIRO aggregate tool use %q exceeded the bounded input limit", tool.ToolUseID)
		}
		digest, ok := toolUseContentDigestFromJSON(tool.Name, inputJSON)
		if !ok {
			return fmt.Errorf("KIRO aggregate tool use %q could not be normalized for delivery", tool.ToolUseID)
		}
		if processedIDs[tool.ToolUseID] {
			if consumeSameIDToolMirror(tool.ToolUseID, digest, toolUseSourceAggregate) {
				return nil
			}
			return fmt.Errorf("KIRO tool use %q conflicted with an already emitted tool", tool.ToolUseID)
		}
		processedIDs[tool.ToolUseID] = true
		if consumeToolMirror(tool.ToolUseID, digest, toolUseSourceAggregate) {
			return nil
		}
		if structuredOutput {
			if stopReason == "" || stopReason == "tool_use" {
				stopReason = "end_turn"
			}
			if err := emitTextDelta(inputJSON, true); err != nil {
				return err
			}
			recordToolSource(tool.ToolUseID, digest, toolUseSourceAggregate)
			return nil
		}
		if err := closeOpenStreamingTool(); err != nil {
			return err
		}
		if err := ensureMessageStart(); err != nil {
			return err
		}
		if err := closeText(); err != nil {
			return err
		}
		if err := closeThinking(); err != nil {
			return err
		}
		contentBlockIndex++
		if err := writeEvent("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": contentBlockIndex,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    tool.ToolUseID,
				"name":  tool.Name,
				"input": map[string]any{},
			},
		}); err != nil {
			return err
		}
		if err := observeOutputForEstimate(inputJSON); err != nil {
			return err
		}
		if err := writeToolInputEvent(map[string]any{
			"type":  "content_block_delta",
			"index": contentBlockIndex,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": inputJSON,
			},
		}); err != nil {
			return err
		}
		if err := writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": contentBlockIndex}); err != nil {
			return err
		}
		review.add(tool.ToolUseID, tool.Name, inputJSON)
		recordToolSource(tool.ToolUseID, digest, toolUseSourceAggregate)
		toolBlockEmitted = true
		return nil
	}
	flushPendingAssistantText := func() error {
		current := pendingAssistantText.String()
		if pendingEmbeddedScan.active && !pendingEmbeddedScan.advance(current) {
			if len(current) > maxStreamingToolInputBytes {
				return errors.New("KIRO embedded tool text exceeded the bounded input limit")
			}
			return nil
		}
		text, embeddedTools, pending := drainEmbeddedToolText(current)
		if pendingEmbeddedScan.complete && len(pending) == len(current) {
			return errors.New("KIRO embedded tool text contained malformed tool input")
		}
		pendingEmbeddedScan.reset()
		if len(pending) > maxStreamingToolInputBytes {
			if embeddedToolJSONStarted(pending) {
				return errors.New("KIRO embedded tool text exceeded the bounded input limit")
			}
			text += pending
			pending = ""
		}
		if len(pending) != len(current) {
			pendingAssistantText.Reset()
			_, _ = pendingAssistantText.WriteString(pending)
		}
		if embeddedToolJSONStarted(pending) {
			pendingEmbeddedScan.start(pending)
		}
		if err := emitTextDelta(text, false); err != nil {
			return err
		}
		for _, tool := range embeddedTools {
			if err := emitToolUse(tool); err != nil {
				return err
			}
		}
		return nil
	}
	emitPlainAssistantText := func(text string) error {
		if text == "" {
			return nil
		}
		_, _ = pendingAssistantText.WriteString(text)
		return flushPendingAssistantText()
	}
	startThinkingBlock := func() error {
		if err := closeOpenStreamingTool(); err != nil {
			return err
		}
		if err := closeText(); err != nil {
			return err
		}
		if err := ensureMessageStart(); err != nil {
			return err
		}
		if firstDelta == nil {
			delta := time.Since(start)
			firstDelta = &delta
		}
		if thinkingBlockOpen {
			return nil
		}
		contentBlockIndex++
		thinkingBlockIndex = contentBlockIndex
		thinkingBlockOpen = true
		return writeEvent("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": thinkingBlockIndex,
			"content_block": map[string]any{
				"type":     "thinking",
				"thinking": "",
			},
		})
	}
	emitThinkingDelta := func(text string) error {
		if text == "" {
			return nil
		}
		if !thinkingBlockOpen {
			if strings.TrimSpace(text) == "" {
				if len(text) > maxStreamingToolInputBytes-leadingThinkingWhitespace.Len() {
					return errors.New("KIRO thinking block exceeded the bounded retained-content limit")
				}
				_, _ = leadingThinkingWhitespace.WriteString(text)
				return nil
			}
			if leadingThinkingWhitespace.Len() != 0 {
				text = leadingThinkingWhitespace.String() + text
				leadingThinkingWhitespace.Reset()
			}
			if err := startThinkingBlock(); err != nil {
				return err
			}
		}
		if text != "" {
			if len(text) > maxStreamingToolInputBytes-currentThinking.Len() {
				return errors.New("KIRO thinking block exceeded the bounded retained-content limit")
			}
			if err := observeOutputForEstimate(text); err != nil {
				return err
			}
			_, _ = currentThinking.WriteString(text)
			contentEmitted = contentEmitted || strings.TrimSpace(text) != ""
		}
		return writeEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": thinkingBlockIndex,
			"delta": map[string]any{
				"type":     "thinking_delta",
				"thinking": text,
			},
		})
	}
	finishThinkingBlock := func() error {
		return closeThinking()
	}
	processThinkingTaggedText := func(text string) error {
		if text == "" {
			return nil
		}
		thinkingBuffer += text
		for {
			if !inThinkingBlock {
				startPos := findRealThinkingStartTag(thinkingBuffer, 0)
				if startPos != -1 {
					before := thinkingBuffer[:startPos]
					if strings.TrimSpace(before) != "" {
						if err := emitPlainAssistantText(before); err != nil {
							return err
						}
					}
					inThinkingBlock = true
					stripThinkingLeadingNewline = true
					thinkingBuffer = thinkingBuffer[startPos+len(thinkingStartTag):]
					continue
				}
				safeLen := safeThinkingStreamFlushLen(thinkingBuffer, len(thinkingStartTag))
				if safeLen > 0 {
					safeText := thinkingBuffer[:safeLen]
					if strings.TrimSpace(safeText) != "" {
						if err := emitPlainAssistantText(safeText); err != nil {
							return err
						}
						thinkingBuffer = thinkingBuffer[safeLen:]
					}
				}
				break
			}
			if stripThinkingLeadingNewline {
				if strings.HasPrefix(thinkingBuffer, "\n") {
					thinkingBuffer = thinkingBuffer[1:]
					stripThinkingLeadingNewline = false
				} else if thinkingBuffer != "" {
					stripThinkingLeadingNewline = false
				}
			}
			endPos := findStreamThinkingEndTagStrict(thinkingBuffer, 0)
			if endPos != -1 {
				if thinkingText := thinkingBuffer[:endPos]; thinkingText != "" {
					if err := emitThinkingDelta(thinkingText); err != nil {
						return err
					}
				}
				inThinkingBlock = false
				if err := finishThinkingBlock(); err != nil {
					return err
				}
				thinkingBuffer = thinkingBuffer[endPos+len(thinkingEndTag)+len("\n\n"):]
				continue
			}
			safeLen := safeThinkingStreamFlushLen(thinkingBuffer, len(thinkingEndTag)+len("\n\n"))
			if safeLen > 0 {
				if err := emitThinkingDelta(thinkingBuffer[:safeLen]); err != nil {
					return err
				}
				thinkingBuffer = thinkingBuffer[safeLen:]
			}
			break
		}
		return nil
	}
	flushThinkingAtBoundary := func() error {
		if !requestCtx.ThinkingEnabled || thinkingBuffer == "" {
			return nil
		}
		if inThinkingBlock {
			endPos := findStreamThinkingEndTagAtBufferEnd(thinkingBuffer, 0)
			if endPos != -1 {
				if thinkingText := thinkingBuffer[:endPos]; thinkingText != "" {
					if err := emitThinkingDelta(thinkingText); err != nil {
						return err
					}
				}
				afterPos := endPos + len(thinkingEndTag)
				remaining := strings.TrimLeftFunc(thinkingBuffer[afterPos:], unicode.IsSpace)
				thinkingBuffer = ""
				inThinkingBlock = false
				if err := finishThinkingBlock(); err != nil {
					return err
				}
				return emitPlainAssistantText(remaining)
			}
			if err := emitThinkingDelta(thinkingBuffer); err != nil {
				return err
			}
			thinkingBuffer = ""
			inThinkingBlock = false
			return finishThinkingBlock()
		}
		remaining := thinkingBuffer
		thinkingBuffer = ""
		return emitPlainAssistantText(remaining)
	}
	flushThinkingAtEOF := func() error {
		if !requestCtx.ThinkingEnabled {
			return nil
		}
		return flushThinkingAtBoundary()
	}

	applySemanticEvent := func(evt *kiroSemanticEvent) error {
		if evt == nil {
			return nil
		}
		switch evt.Type {
		case kiroSemanticContent:
			if evt.Content == "" {
				return nil
			}
			lastContentFragment = evt.Content
			if evt.IsDuplicateContent {
				return nil
			}
			if requestCtx.ThinkingEnabled {
				return processThinkingTaggedText(evt.Content)
			}
			return emitPlainAssistantText(evt.Content)
		case kiroSemanticReasoning:
			if evt.Reasoning == "" || !requestCtx.ThinkingEnabled {
				return nil
			}
			// 连续的 reasoningContentEvent 片段累积进同一个 thinking 块。
			// 该块在遇到文本/工具/EOF 等边界时由 closeThinking 统一闭合；
			// 不可对每个片段单独包 <thinking></thinking>，否则每片会各自开关一个块导致碎片化。
			return emitThinkingDelta(evt.Reasoning)
		case kiroSemanticAssistantTU:
			if evt.ToolUse == nil {
				return nil
			}
			if !isEmittableToolUse(*evt.ToolUse) || evt.ToolUse.IsTruncated {
				return fmt.Errorf("KIRO aggregate tool use %q was incomplete or missing required fields", evt.ToolUse.ToolUseID)
			}
			discardStreamingTool(evt.ToolUse.ToolUseID)
			if err := flushThinkingAtBoundary(); err != nil {
				return err
			}
			return emitToolUse(*evt.ToolUse)
		case kiroSemanticToolUse:
			if err := flushThinkingAtBoundary(); err != nil {
				return err
			}
			return processStreamingToolInput(evt.ToolUseID, evt.ToolName, evt.ToolInput, evt.ToolInputMap)
		case kiroSemanticToolInput:
			if err := flushThinkingAtBoundary(); err != nil {
				return err
			}
			return processStreamingToolInput(evt.ToolUseID, evt.ToolName, evt.ToolInput, evt.ToolInputMap)
		case kiroSemanticToolStop:
			if err := flushThinkingAtBoundary(); err != nil {
				return err
			}
			return processStreamingToolStop(evt.ToolUseID)
		case kiroSemanticUsage:
			return updateUsageFromEvent(&usage, evt.SourceEventType, evt.RawEvent)
		default:
			return nil
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		msg, err := readEventStreamMessage(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if exc := msg.upstreamException(); exc != nil {
			if providerTerminalObserved {
				return nil, errors.New("kiro provider emitted an exception after terminal")
			}
			if exc.Type == kiroOutputLimitException {
				outputLimitObserved = true
				continue
			}
			if !messageStartSent {
				return nil, exc
			}
			partial := resolveKiroStreamUsage(usage, inputTokens, outputTextBuf.String(), requestCtx.CacheEmulationUsage)
			return &StreamResult{Usage: partial, FirstDeltaDur: firstDelta}, exc
		}
		if providerTerminalObserved {
			handled, err := consumeKiroUsageTrailer(msg, &usage)
			if err != nil {
				return nil, err
			}
			if handled {
				continue
			}
			return nil, fmt.Errorf("kiro provider emitted event %q after terminal", msg.EventType)
		}
		if len(msg.Payload) == 0 {
			if err := validateKiroKnownEventShape(msg.EventType, nil); err != nil {
				return nil, fmt.Errorf("validate kiro event %q payload: %w", msg.EventType, err)
			}
			continue
		}

		event, err := decodeKiroProviderEvent(msg.EventType, msg.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode kiro event %q payload: %w", msg.EventType, err)
		}
		if err := validateKiroKnownEventShape(msg.EventType, event); err != nil {
			return nil, fmt.Errorf("validate kiro event %q payload: %w", msg.EventType, err)
		}

		semanticEvents := extractSemanticEvents(msg.EventType, event, &lastContentFragment)
		terminalEvent := kiroProviderTerminalEvent(msg.EventType, event)
		if kiroProviderPayloadRecognized(msg.EventType, event, semanticEvents) {
			providerPayloadObserved = true
		}
		for i := range semanticEvents {
			if err := applySemanticEvent(&semanticEvents[i]); err != nil {
				return nil, err
			}
		}
		if terminalEvent {
			providerTerminalObserved = true
			reason := kiroEventStopReason(msg.EventType, event)
			if review != nil {
				review.cleanTerminal = !outputLimitObserved && cleanNativeReviewStop(msg)
			}
			switch reason {
			case "refusal":
				stopReason = reason
				stopSequenceMatched = ""
			case "stop_sequence":
				stopReason = reason
			case "max_tokens":
				if stopReason != "stop_sequence" {
					stopReason = reason
				}
			case "end_turn", "tool_use":
				if stopReason != "max_tokens" && stopReason != "stop_sequence" {
					stopReason = reason
				}
			}
		}
	}
	if !providerPayloadObserved && !outputLimitObserved {
		return nil, ErrNoRecognizableProviderPayload
	}

	if err := closeOpenStreamingTool(); err != nil {
		return nil, err
	}
	if err := flushThinkingAtEOF(); err != nil {
		return nil, err
	}
	if err := flushPendingAssistantText(); err != nil {
		return nil, err
	}
	if pendingAssistantText.Len() != 0 {
		pending := pendingAssistantText.String()
		if embeddedToolJSONStarted(pending) {
			return nil, errors.New("KIRO embedded tool text ended before a complete tool call")
		}
		pendingAssistantText.Reset()
		if err := emitTextDelta(pending, false); err != nil {
			return nil, err
		}
	}
	if err := flushTextStopBuffer(); err != nil {
		return nil, err
	}
	// 移除"thinking-only 强制 max_tokens"误判分支
	// 仅有 thinking 块、无 text 输出不代表截断,opus 4.8 思考密集场景常见
	// 真正的截断由上游 ContentLengthExceededException 异常帧设置 stop_reason
	// 此处由后续 stopReason == "" 兜底分支按 tool_use/end_turn 自然处理

	if err := closeText(); err != nil {
		return nil, err
	}
	if err := closeThinking(); err != nil {
		return nil, err
	}
	usage = resolveKiroStreamUsage(usage, inputTokens, outputTextBuf.String(), nil)
	if outputLimitObserved && stopReason != "stop_sequence" && stopReason != "refusal" {
		stopReason = "max_tokens"
	}
	if !contentEmitted && !toolBlockEmitted && !kiroCanFinishWithoutContent(stopReason) {
		return nil, &EmptyProviderReplyError{ProviderTerminalObserved: providerTerminalObserved}
	}
	switch stopReason {
	case "max_tokens", "stop_sequence", "refusal":
	case "":
		if toolBlockEmitted {
			stopReason = "tool_use"
		} else {
			stopReason = "end_turn"
		}
	default:
		if toolBlockEmitted {
			stopReason = "tool_use"
		} else if stopReason == "tool_use" {
			stopReason = "end_turn"
		}
	}
	if err := ensureMessageStart(); err != nil {
		return nil, err
	}
	if requestCtx.CacheEmulationUsage != nil {
		usage = mergeKiroCacheEmulationUsage(usage, requestCtx.CacheEmulationUsage)
	}
	delta := map[string]any{
		"stop_reason":   stopReason,
		"stop_sequence": nullableStopSequence(stopSequenceMatched),
	}
	review.finish(delta, &usage, stopReason)
	finalUsageMap := map[string]any{
		"input_tokens":                usage.InputTokens,
		"output_tokens":               usage.OutputTokens,
		"cache_read_input_tokens":     usage.CacheReadInputTokens,
		"cache_creation_input_tokens": usage.CacheCreationInputTokens,
		"_sub2api_kiro_final_usage":   true,
	}
	if usage.KiroCredits > 0 {
		finalUsageMap["_sub2api_kiro_credits"] = usage.KiroCredits
	}
	addKiroCacheUsageFields(finalUsageMap, usage)
	if err := writeEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": delta,
		"usage": finalUsageMap,
	}); err != nil {
		return nil, err
	}
	if err := writeEvent("message_stop", map[string]any{"type": "message_stop"}); err != nil {
		return nil, err
	}

	return &StreamResult{
		Usage:                    usage,
		StopReason:               stopReason,
		FirstDeltaDur:            firstDelta,
		ProviderTerminalObserved: providerTerminalObserved || outputLimitObserved,
	}, nil
}

func resolveKiroStreamUsage(usage Usage, inputTokens int, outputText string, simulated *Usage) Usage {
	if usage.OutputTokens == 0 && !usage.upstreamOutputTokensPresent {
		usage.OutputTokens = anthropictokenizer.CountTokens(outputText)
	}
	return mergeKiroCacheEmulationUsage(resolveKiroUsage(usage, inputTokens), simulated)
}

func extractSystemPrompt(claudeBody []byte) string {
	return extractTextFromContentBlocks(gjson.GetBytes(claudeBody, "system"))
}

// extractTextFromContentBlocks 把 Claude 的 content 字段（字符串或 text block 数组）拼成纯文本。
func extractTextFromContentBlocks(content gjson.Result) string {
	if content.IsArray() {
		var sb strings.Builder
		for _, block := range content.Array() {
			if block.Get("type").String() == "text" {
				_, _ = sb.WriteString(block.Get("text").String())
			} else if block.Type == gjson.String {
				_, _ = sb.WriteString(block.String())
			}
		}
		return sb.String()
	}
	return content.String()
}

// normalizeInlineSystemMessages keeps inline instructions at their original
// position so later reminders leave Kiro's cached prompt prefix intact.
func normalizeInlineSystemMessages(messages gjson.Result) []gjson.Result {
	arr := messages.Array()
	normalized := make([]gjson.Result, 0, len(arr))
	for _, msg := range arr {
		if msg.Get("role").String() != "system" {
			normalized = append(normalized, msg)
			continue
		}
		content := msg.Get("content")
		if content.Type != gjson.String && !content.IsArray() {
			continue
		}
		if text := strings.TrimSpace(extractTextFromContentBlocks(content)); text != "" {
			encoded, _ := json.Marshal(map[string]string{
				"role":    "user",
				"content": "<system-reminder>\n" + text + "\n</system-reminder>",
			})
			normalized = append(normalized, gjson.ParseBytes(encoded))
		}
	}
	return normalized
}

func deriveThinkingDirective(body []byte, headers http.Header) *thinkingDirective {
	thinkingType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()))
	effort := strings.TrimSpace(gjson.GetBytes(body, "output_config.effort").String())
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		// Compatibility adapters may supply OpenAI-only levels such as "none".
		effort = ""
	}
	if thinkingType == "" && effort != "" {
		thinkingType = "adaptive"
	}
	switch thinkingType {
	case "adaptive":
		if effort == "" {
			effort = "high"
		}
		budget := int(gjson.GetBytes(body, "thinking.budget_tokens").Int())
		if budget <= 0 {
			budget = 20000
		}
		return &thinkingDirective{Mode: "adaptive", BudgetTokens: budget, Effort: effort}
	case "enabled":
		budget := int(gjson.GetBytes(body, "thinking.budget_tokens").Int())
		if budget <= 0 {
			budget = 16000
		}
		return &thinkingDirective{Mode: "enabled", BudgetTokens: budget, Effort: effort}
	case "":
		// Compatibility hints apply only when the client omitted a directive.
	default:
		// Explicitly disabled or a mode this translator does not implement.
		return nil
	}
	model := gjson.GetBytes(body, "model").String()
	if legacy := thinkingDirectiveFromModel(model); legacy != nil {
		return legacy
	}
	if headers != nil {
		if beta := headers.Get("Anthropic-Beta"); strings.Contains(beta, "interleaved-thinking") {
			return &thinkingDirective{Mode: "enabled", BudgetTokens: 16000}
		}
	}
	if effort := gjson.GetBytes(body, "reasoning_effort").String(); effort != "" && effort != "none" {
		return &thinkingDirective{Mode: "enabled", BudgetTokens: 16000}
	}
	if strings.Contains(strings.ToLower(model), "-reason") {
		return &thinkingDirective{Mode: "enabled", BudgetTokens: 16000}
	}
	return nil
}

func thinkingDirectiveFromModel(model string) *thinkingDirective {
	model = strings.ToLower(strings.TrimSpace(model))
	if !strings.Contains(model, "thinking") {
		return nil
	}

	switch normalizeModelAlias(model) {
	case "claude-opus-4-6", "claude-opus-4.6":
		return &thinkingDirective{
			Mode:         "adaptive",
			BudgetTokens: 20000,
			Effort:       "high",
		}
	// opus 4.7/4.8/5 走 adaptive 高预算,budget 对齐 Antigravity 的 ClaudeAdaptiveHighThinkingBudgetTokens
	// 避免 thinking 提前耗尽导致流式中途断开
	case "claude-opus-4-7", "claude-opus-4.7",
		"claude-opus-4-8", "claude-opus-4.8",
		"claude-opus-5":
		return &thinkingDirective{
			Mode:         "adaptive",
			BudgetTokens: 24576,
			Effort:       "high",
		}
	default:
		return &thinkingDirective{
			Mode:         "enabled",
			BudgetTokens: 20000,
		}
	}
}

// renderKiroBuiltinIdentityPrompt 渲染 kiroBuiltinIdentityPrompt 中的 {{identity}} 占位符。
//
// kiroBuiltinIdentityPrompt 内的 <identity> 段写有 "You are {{identity}}, ...",
// 这是个字面量;若不替换,模型会直接复读 "I am {{identity}}",对 Opus 4.7/4.8 这类
// 对格式更敏感的版本尤其明显。
//
// identity 为空时回退到 "Claude",对齐 prompt 中 <CRITICAL_OVERRIDE> 的兜底语义:
// "If no identity is provided, say that you are Claude."
func renderKiroBuiltinIdentityPrompt(identity string) string {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		identity = "Claude"
	}
	return strings.ReplaceAll(kiroBuiltinIdentityPrompt, "{{identity}}", identity)
}

func buildInjectedSystemPrompt(systemPrompt string, thinking *thinkingDirective, toolChoiceHint string) string {
	systemPrompt = strings.TrimSpace(systemPrompt)
	promptParts := []string{renderKiroBuiltinIdentityPrompt("")}
	if temporalContext := buildKiroTemporalContext(); temporalContext != "" {
		promptParts = append(promptParts, temporalContext)
	}
	if systemPrompt != "" {
		promptParts = append(promptParts, systemPrompt)
	}
	systemPrompt = strings.Join(promptParts, "\n\n")
	if toolChoiceHint != "" {
		if systemPrompt != "" {
			systemPrompt += "\n"
		}
		systemPrompt += toolChoiceHint
	}
	if !strings.Contains(systemPrompt, systemChunkedWritePolicy) {
		systemPrompt += "\n" + systemChunkedWritePolicy
	}
	if thinking != nil {
		switch thinking.Mode {
		case "adaptive":
			effort := strings.TrimSpace(thinking.Effort)
			if effort == "" {
				effort = "high"
			}
			thinkingPrefix := "<thinking_mode>adaptive</thinking_mode>\n<thinking_effort>" + effort + "</thinking_effort>"
			return thinkingPrefix + "\n\n" + systemPrompt
		default:
			budget := thinking.BudgetTokens
			if budget <= 0 {
				budget = 16000
			}
			thinkingPrefix := "<thinking_mode>enabled</thinking_mode>\n<max_thinking_length>" + strconv.Itoa(budget) + "</max_thinking_length>"
			return thinkingPrefix + "\n\n" + systemPrompt
		}
	}
	return systemPrompt
}

func buildKiroTemporalContext() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SUB2API_KIRO_TIME_CONTEXT"))) {
	case "date", "day":
		return fmt.Sprintf("[Context: Current date is %s]", time.Now().Format("2006-01-02 MST"))
	case "precise", "time", "full":
		return fmt.Sprintf("[Context: Current time is %s]", time.Now().Format("2006-01-02 15:04:05 MST"))
	default:
		return ""
	}
}

// buildAdditionalModelRequestFields 构建 Kiro payload 的 additionalModelRequestFields。
// 对 Claude 4.6+ 模型，使用 output_config.effort 路径（官方 Kiro IDE 的 kr() 逻辑）：
//
//	output_config 路径 → { thinking: {type:'adaptive',display:'summarized'}, output_config: {effort} }
//
// enabled 模式将 budget_tokens 映射为 effort。旧模型通过 system prompt 标签设置思考。
//
// 这实现了管理器的 P1 功能：确保 Claude 4.6+ 新模型的 thinking 使用 effort-based 控制。
func buildAdditionalModelRequestFields(thinking *thinkingDirective, modelID string) map[string]any {
	if thinking == nil {
		return nil
	}
	// 判断是否是 output_config 路径的模型（Claude 4.6+）
	if !isOutputConfigPathModel(modelID) {
		return nil
	}
	effort := strings.TrimSpace(thinking.Effort)
	switch thinking.Mode {
	case "adaptive":
		if effort == "" {
			effort = "high"
		}
	case "enabled":
		if effort == "" {
			effort = budgetToEffort(thinking.BudgetTokens)
		}
	default:
		return nil
	}
	return map[string]any{
		"thinking":      map[string]any{"type": "adaptive", "display": "summarized"},
		"output_config": map[string]any{"effort": effort},
	}
}

// isOutputConfigPathModel 判断模型是否使用 output_config 路径（Claude 4.6+）。
// 这是基于已知模型列表的静态判断，未来可改为动态从 ListAvailableModels 发现。
func isOutputConfigPathModel(modelID string) bool {
	normalized := normalizeClaudeVersionNumber(strings.ToLower(strings.TrimSpace(modelID)))
	normalized = strings.TrimSuffix(normalized, "-thinking")
	if normalized == "claude-sonnet-5" {
		return true
	}
	// Claude 4.6+ 所有模型使用 output_config 路径
	for _, prefix := range []string{"claude-opus-4.6", "claude-opus-4.7", "claude-opus-4.8",
		"claude-opus-5",
		"claude-sonnet-4.6", "claude-sonnet-4.7", "claude-sonnet-4.8",
		"claude-haiku-4.6", "claude-haiku-4.7", "claude-haiku-4.8"} {
		if normalized == prefix || strings.HasPrefix(normalized, prefix+"-") || strings.HasPrefix(normalized, prefix+".") {
			return true
		}
	}
	// 通用兜底：版本号 >= 4.6 的 Claude 模型（处理未来新版本）
	if matches := claudeDottedVersionPattern.FindStringSubmatch(normalized); matches != nil {
		major, _ := strconv.Atoi(matches[2])
		minor, _ := strconv.Atoi(matches[3])
		if major > 4 || (major == 4 && minor >= 6) {
			return true
		}
	}
	return false
}

// budgetToEffort 将 thinking budget_tokens 粗略映射为 effort 等级。
// 参考管理器的映射规则。
func budgetToEffort(budgetTokens int) string {
	switch {
	case budgetTokens <= 4000:
		return "low"
	case budgetTokens <= 16000:
		return "medium"
	case budgetTokens <= 64000:
		return "high"
	default:
		return "xhigh"
	}
}

func extractClaudeToolChoiceHint(claudeBody []byte, requestCtx *KiroRequestContext) string {
	toolChoice := gjson.GetBytes(claudeBody, "tool_choice")
	if !toolChoice.Exists() {
		return ""
	}

	if toolChoice.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(toolChoice.String())) {
		case "none":
			return "[INSTRUCTION: Do not use any tools. Respond with text only.]"
		case "auto", "":
			return ""
		}
	}

	switch strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String())) {
	case "any":
		return "[INSTRUCTION: You MUST use at least one of the available tools to respond. Do not respond with text only - always make a tool call.]"
	case "tool":
		toolName := mapKiroToolName(toolChoice.Get("name").String(), requestCtx)
		if toolName != "" {
			return fmt.Sprintf("[INSTRUCTION: You MUST use the tool named '%s' to respond. Do not use any other tool or respond with text only.]", toolName)
		}
	case "none":
		return "[INSTRUCTION: Do not use any tools. Respond with text only.]"
	}

	return ""
}

func extractClaudeStopSequences(claudeBody []byte) []string {
	raw := gjson.GetBytes(claudeBody, "stop_sequences")
	if !raw.IsArray() {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, item := range raw.Array() {
		if item.Type != gjson.String {
			continue
		}
		seq := item.String()
		if seq == "" || seen[seq] {
			continue
		}
		seen[seq] = true
		out = append(out, seq)
	}
	return out
}

func hasForcedClaudeToolChoice(claudeBody []byte) bool {
	toolChoice := gjson.GetBytes(claudeBody, "tool_choice")
	if !toolChoice.Exists() {
		return false
	}
	if toolChoice.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(toolChoice.String())) {
		case "any", "required":
			return true
		default:
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String())) {
	case "any", "tool":
		return true
	default:
		return false
	}
}

func joinPromptHints(hints ...string) string {
	var out []string
	for _, hint := range hints {
		hint = strings.TrimSpace(hint)
		if hint != "" {
			out = append(out, hint)
		}
	}
	return strings.Join(out, "\n")
}

func buildStructuredOutputTool(claudeBody []byte, requestCtx *KiroRequestContext) (*KiroToolWrapper, string) {
	format, ok := extractStructuredOutputFormat(claudeBody)
	if !ok {
		return nil, ""
	}
	formatType := strings.ToLower(strings.TrimSpace(format.Get("type").String()))
	switch formatType {
	case "json_object":
		return nil, "[INSTRUCTION: Respond only with one valid JSON object. Do not include markdown fences, prose, comments, or trailing text.]"
	case "json_schema":
	default:
		return nil, ""
	}

	schema := firstExistingJSON(format.Get("schema"), format.Get("json_schema.schema"))
	if !schema.Exists() {
		return nil, "[INSTRUCTION: Respond only with one valid JSON object that satisfies the requested structured output format. Do not include markdown fences, prose, comments, or trailing text.]"
	}
	toolName := strings.TrimSpace(firstNonEmptyString(
		format.Get("name").String(),
		format.Get("json_schema.name").String(),
	))
	if toolName == "" {
		toolName = structuredOutputToolName
	}
	mappedName := mapKiroToolName(toolName, requestCtx)
	if mappedName == "" {
		return nil, ""
	}
	requestCtx.StructuredOutputToolName = mappedName
	requestCtx.StructuredOutputUserHint = fmt.Sprintf("[CRITICAL] You MUST call the '%s' tool now with the structured JSON answer. Do NOT output plain text. Do NOT wrap the JSON in markdown.", mappedName)
	if claudeBodyHasToolNamed(claudeBody, toolName, mappedName, requestCtx) {
		return nil, fmt.Sprintf("[INSTRUCTION: You MUST respond by calling the '%s' tool with the structured JSON answer. Do not output plain text.]", mappedName)
	}
	return &KiroToolWrapper{
		ToolSpecification: KiroToolSpecification{
			Name:        mappedName,
			Description: "Output the result as structured JSON. You MUST call this tool with your answer.",
			InputSchema: KiroInputSchema{JSON: normalizeKiroJSONSchema(schema.Value())},
		},
	}, fmt.Sprintf("[INSTRUCTION: You MUST respond by calling the '%s' tool with the structured JSON answer. Do not output plain text.]", mappedName)
}

func extractStructuredOutputFormat(claudeBody []byte) (gjson.Result, bool) {
	for _, path := range []string{"output_config.format", "output_format", "response_format"} {
		value := gjson.GetBytes(claudeBody, path)
		if value.Exists() {
			return value, true
		}
	}
	return gjson.Result{}, false
}

func claudeBodyHasToolNamed(claudeBody []byte, originalName, mappedName string, requestCtx *KiroRequestContext) bool {
	tools := gjson.GetBytes(claudeBody, "tools")
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		name := strings.TrimSpace(tool.Get("name").String())
		if name == "" {
			name = strings.TrimSpace(tool.Get("type").String())
		}
		if name == originalName || mapKiroToolName(name, requestCtx) == mappedName {
			return true
		}
	}
	return false
}

func firstExistingJSON(values ...gjson.Result) gjson.Result {
	for _, value := range values {
		if value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func isToolChoiceNone(claudeBody []byte) bool {
	toolChoice := gjson.GetBytes(claudeBody, "tool_choice")
	if !toolChoice.Exists() {
		return false
	}
	if toolChoice.Type == gjson.String {
		return strings.EqualFold(strings.TrimSpace(toolChoice.String()), "none")
	}
	return strings.EqualFold(strings.TrimSpace(toolChoice.Get("type").String()), "none")
}

func prependSystemHistory(history []KiroHistoryMessage, systemPrompt, modelID, origin string) []KiroHistoryMessage {
	systemPrompt = strings.TrimSpace(systemPrompt)
	if systemPrompt == "" {
		return history
	}

	prefix := []KiroHistoryMessage{
		{
			UserInputMessage: &KiroUserInputMessage{
				Content: systemPrompt,
				ModelID: modelID,
				Origin:  origin,
			},
		},
		{
			AssistantResponseMessage: &KiroAssistantResponseMessage{
				Content: "I will follow these instructions.",
			},
		},
	}

	return append(prefix, history...)
}

func normalizeOrigin(origin string) string {
	switch origin {
	case "KIRO_CLI", "AMAZON_Q":
		return "CLI"
	case "KIRO_AI_EDITOR", "KIRO_IDE", "":
		return "AI_EDITOR"
	default:
		return origin
	}
}

func convertClaudeToolsToKiro(tools gjson.Result, requestCtx *KiroRequestContext) []KiroToolWrapper {
	if !tools.IsArray() {
		return nil
	}
	var out []KiroToolWrapper
	for _, tool := range tools.Array() {
		originalName := tool.Get("name").String()
		if strings.TrimSpace(originalName) == "" {
			originalName = tool.Get("type").String()
		}
		isWebSearch := strings.TrimSpace(originalName) == "web_search"
		name := mapKiroToolName(originalName, requestCtx)
		description := strings.TrimSpace(tool.Get("description").String())
		if isWebSearch {
			if cached := GetCachedWebSearchDescription(); cached != "" {
				description = cached
			} else {
				description = remoteWebSearchDescription
			}
		}
		if description == "" {
			description = "Tool: " + name
		}
		description = appendChunkedToolDescription(originalName, description)
		description = truncateKiroToolDescription(description)
		inputSchema := normalizeKiroJSONSchema(tool.Get("input_schema").Value())
		out = append(out, KiroToolWrapper{
			ToolSpecification: KiroToolSpecification{
				Name:        name,
				Description: description,
				InputSchema: KiroInputSchema{JSON: inputSchema},
			},
		})
	}
	return out
}

func appendChunkedToolDescription(name, description string) string {
	suffix := chunkedToolDescriptionSuffix(name)
	if suffix == "" {
		return description
	}
	description = strings.Replace(description, suffix, "", 1)
	if strings.TrimSpace(description) == "" {
		return suffix
	}
	base := strings.TrimRight(description, "\n")
	joined := base + "\n" + suffix
	if len(joined) <= kiroMaxToolDescLen {
		return joined
	}
	const truncationMarker = "..."
	baseLimit := kiroMaxToolDescLen - len(suffix) - 1 - len(truncationMarker)
	if baseLimit <= 0 {
		return truncateKiroToolDescription(joined)
	}
	return truncateUTF8(base, baseLimit) + truncationMarker + "\n" + suffix
}

func chunkedToolDescriptionSuffix(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "write", "write_to_file", "fswrite", "create_file":
		return writeToolDescriptionSuffix
	case "edit", "edit_file", "str_replace_editor", "apply_diff":
		return editToolDescriptionSuffix
	default:
		return ""
	}
}

func truncateKiroToolDescription(description string) string {
	if len(description) <= kiroMaxToolDescLen {
		return description
	}
	return truncateUTF8(description, kiroMaxToolDescLen-len("...")) + "..."
}

func truncateUTF8(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func tailUTF8(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func compactKiroToolResultText(text string, isError bool) string {
	if isError || len(text) <= kiroToolResultCompactLimit {
		return text
	}
	head := truncateUTF8(text, kiroToolResultKeepHead)
	tail := tailUTF8(text, kiroToolResultKeepTail)
	return head + "\n\n" + tail
}

func newClaudeMessageID() string {
	return "msg_01" + randomBase62(25)
}

func newClaudeRequestID() string {
	return "req_01" + randomBase62(25)
}

func NewClaudeRequestID() string {
	return newClaudeRequestID()
}

func randomBase62(n int) string {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		sum := sha256.Sum256([]byte(uuid.NewString()))
		for i := range b {
			b[i] = sum[i%len(sum)]
		}
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func shortenToolNameIfNeeded(name string) string {
	name = strings.TrimSpace(name)
	if len(name) <= kiroMaxToolNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := fmt.Sprintf("%x", sum[:])[:8]
	prefixLen := kiroMaxToolNameLen - 1 - len(suffix)
	prefix := name
	if len(prefix) > prefixLen {
		prefix = prefix[:prefixLen]
		for len(prefix) > 0 && !utf8.ValidString(prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	return prefix + "_" + suffix
}

func mapKiroToolName(name string, requestCtx *KiroRequestContext) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if name == "web_search" {
		return "remote_web_search"
	}
	short := shortenToolNameIfNeeded(name)
	if short != name && requestCtx != nil {
		if requestCtx.ToolNameMap == nil {
			requestCtx.ToolNameMap = make(map[string]string)
		}
		requestCtx.ToolNameMap[short] = name
	}
	return short
}

func normalizeKiroJSONSchema(schema any) any {
	return normalizeKiroJSONSchemaValue(schema, true)
}

func normalizeKiroJSONSchemaValue(schema any, enforceObjectKeywords bool) any {
	obj, ok := schema.(map[string]any)
	if !ok || obj == nil {
		return defaultKiroJSONSchema()
	}
	normalized := make(map[string]any, len(obj)+4)
	for key, value := range obj {
		normalized[key] = normalizeSchemaChild(key, value)
	}
	if typ, ok := normalized["type"].(string); !ok || strings.TrimSpace(typ) == "" {
		normalized["type"] = "object"
	}
	typ, _ := normalized["type"].(string)
	needsObjectKeywords := enforceObjectKeywords ||
		strings.TrimSpace(typ) == "object" ||
		hasSchemaKey(normalized, "properties") ||
		hasSchemaKey(normalized, "required") ||
		hasSchemaKey(normalized, "additionalProperties")
	if needsObjectKeywords {
		properties, ok := normalized["properties"].(map[string]any)
		if !ok || properties == nil {
			normalized["properties"] = map[string]any{}
		} else {
			for key, value := range properties {
				properties[key] = normalizeKiroJSONSchemaValue(value, false)
			}
			normalized["properties"] = properties
		}
		normalized["required"] = normalizeSchemaRequired(normalized["required"])
		switch additional := normalized["additionalProperties"].(type) {
		case bool:
		case map[string]any:
			normalized["additionalProperties"] = normalizeKiroJSONSchemaValue(additional, false)
		default:
			normalized["additionalProperties"] = true
		}
	}
	return normalized
}

func hasSchemaKey(schema map[string]any, key string) bool {
	_, ok := schema[key]
	return ok
}

func defaultKiroJSONSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"required":             []any{},
		"additionalProperties": true,
	}
}

func normalizeSchemaRequired(value any) []any {
	arr, ok := value.([]any)
	if !ok {
		return []any{}
	}
	out := make([]any, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func normalizeSchemaChild(key string, value any) any {
	switch key {
	case "items", "not":
		if obj, ok := value.(map[string]any); ok {
			return normalizeKiroJSONSchemaValue(obj, false)
		}
		if arr, ok := value.([]any); ok {
			out := make([]any, 0, len(arr))
			for _, item := range arr {
				out = append(out, normalizeKiroJSONSchemaValue(item, false))
			}
			return out
		}
	case "oneOf", "anyOf", "allOf":
		if arr, ok := value.([]any); ok {
			out := make([]any, 0, len(arr))
			for _, item := range arr {
				out = append(out, normalizeKiroJSONSchemaValue(item, false))
			}
			return out
		}
	}
	return value
}

func processMessages(ctx context.Context, messages []gjson.Result, modelID, origin string, requestCtx *KiroRequestContext, replayReasoning bool) ([]KiroHistoryMessage, *KiroUserInputMessage, []KiroToolResult) {
	messagesArray := mergeAdjacentMessages(messages)
	replayReasoning = replayReasoning && strings.HasPrefix(modelID, "claude-")
	reasoningFrom := 0
	if replayReasoning && !keepsPriorKiroThinking(modelID) {
		reasoningFrom = currentKiroTurnStart(messagesArray)
	}

	var history []KiroHistoryMessage
	var currentUserMsg *KiroUserInputMessage
	var currentToolResults []KiroToolResult

	for i, msg := range messagesArray {
		role := msg.Get("role").String()
		last := i == len(messagesArray)-1
		switch role {
		case "user":
			keepImages := last || len(messagesArray)-1-i <= kiroHistoryImageKeepCount
			userMsg, toolResults := buildUserMessageStruct(ctx, msg, modelID, origin, keepImages)
			if last {
				currentUserMsg = &userMsg
				currentToolResults = toolResults
			} else {
				if len(toolResults) > 0 {
					userMsg.UserInputMessageContext = &KiroUserInputMessageContext{ToolResults: toolResults}
				}
				history = append(history, KiroHistoryMessage{UserInputMessage: &userMsg})
			}
		case "assistant":
			assistantMsg := buildAssistantMessageStruct(msg, requestCtx, replayReasoning && i >= reasoningFrom)
			if last {
				history = append(history, KiroHistoryMessage{AssistantResponseMessage: &assistantMsg})
				currentUserMsg = &KiroUserInputMessage{
					Content: "Continue",
					ModelID: modelID,
					Origin:  origin,
				}
			} else {
				history = append(history, KiroHistoryMessage{AssistantResponseMessage: &assistantMsg})
			}
		}
	}

	return history, currentUserMsg, currentToolResults
}

// repairKiroToolPairing checks the outgoing turns in order. A tool result must
// answer the immediately preceding assistant, including for a trimmed replay.
func repairKiroToolPairing(history []KiroHistoryMessage, currentToolResults []KiroToolResult) []KiroToolResult {
	var previousAssistant *KiroAssistantResponseMessage
	for _, message := range history {
		user := message.UserInputMessage
		var results []KiroToolResult
		if user != nil && user.UserInputMessageContext != nil {
			results = user.UserInputMessageContext.ToolResults
		}
		results = keepPairedKiroTools(previousAssistant, results)
		if user != nil {
			if ctx := user.UserInputMessageContext; ctx != nil {
				ctx.ToolResults = results
				if len(results) == 0 && len(ctx.Tools) == 0 {
					user.UserInputMessageContext = nil
				}
			}
			user.Content = buildFinalContent(user.Content, results)
		}
		previousAssistant = message.AssistantResponseMessage
	}
	return keepPairedKiroTools(previousAssistant, currentToolResults)
}

func keepPairedKiroTools(assistant *KiroAssistantResponseMessage, results []KiroToolResult) []KiroToolResult {
	if assistant == nil || len(assistant.ToolUses) == 0 {
		return nil
	}
	if len(results) == 0 {
		assistant.ToolUses = nil
		return nil
	}
	answered := make(map[string]bool, len(assistant.ToolUses))
	for _, use := range assistant.ToolUses {
		answered[use.ToolUseID] = false
	}
	keptResults := results[:0]
	for _, result := range results {
		if paired, announced := answered[result.ToolUseID]; announced && !paired {
			keptResults = append(keptResults, result)
			answered[result.ToolUseID] = true
		}
	}
	keptUses := assistant.ToolUses[:0]
	for _, use := range assistant.ToolUses {
		if answered[use.ToolUseID] {
			keptUses = append(keptUses, use)
			delete(answered, use.ToolUseID)
		}
	}
	assistant.ToolUses = keptUses
	return keptResults
}

func collectHistoryToolNames(history []KiroHistoryMessage) []string {
	seen := make(map[string]bool)
	var names []string
	for _, h := range history {
		if h.AssistantResponseMessage == nil {
			continue
		}
		for _, tu := range h.AssistantResponseMessage.ToolUses {
			name := strings.TrimSpace(tu.Name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			names = append(names, name)
		}
	}
	return names
}

func appendMissingPlaceholderTools(tools []KiroToolWrapper, historyToolNames []string) []KiroToolWrapper {
	if len(historyToolNames) == 0 {
		return tools
	}
	seen := make(map[string]bool)
	for _, tool := range tools {
		seen[strings.ToLower(strings.TrimSpace(tool.ToolSpecification.Name))] = true
	}
	for _, name := range historyToolNames {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		tools = append(tools, KiroToolWrapper{
			ToolSpecification: KiroToolSpecification{
				Name:        name,
				Description: "Tool used in conversation history",
				InputSchema: KiroInputSchema{JSON: normalizeKiroJSONSchema(nil)},
			},
		})
	}
	return tools
}

func buildFinalContent(content string, toolResults []KiroToolResult) string {
	if strings.TrimSpace(content) == "" {
		if len(toolResults) > 0 {
			return "Tool results provided."
		}
		return "Continue"
	}
	return content
}

func appendTextBlock(content, extra string) string {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return content
	}
	if strings.TrimSpace(content) == "" {
		return extra
	}
	return strings.TrimRight(content, "\n") + "\n\n" + extra
}

func buildUserMessageStruct(ctx context.Context, msg gjson.Result, modelID, origin string, keepImages bool) (KiroUserInputMessage, []KiroToolResult) {
	content := msg.Get("content")
	var contentBuilder strings.Builder
	var toolResults []KiroToolResult
	var images []KiroImage
	seenToolUseIDs := make(map[string]bool)

	if content.IsArray() {
		for _, part := range content.Array() {
			switch part.Get("type").String() {
			case "text":
				_, _ = contentBuilder.WriteString(part.Get("text").String())
			case "image":
				mediaType := part.Get("source.media_type").String()
				data := part.Get("source.data").String()
				sourceURL := strings.TrimSpace(part.Get("source.url").String())
				var image KiroImage
				var ok bool
				if sourceURL != "" && strings.TrimSpace(data) == "" {
					image, ok = buildKiroImageFromURL(ctx, sourceURL)
				} else {
					image, ok = buildKiroImage(ctx, mediaType, data)
				}
				if !ok {
					if sourceURL != "" {
						appendImageURLFallback(&contentBuilder, sourceURL)
					}
					continue
				}
				if keepImages {
					images = append(images, image)
				}
			case "image_url", "input_image":
				url := strings.TrimSpace(part.Get("image_url.url").String())
				if url == "" {
					url = strings.TrimSpace(part.Get("image_url").String())
				}
				if url == "" {
					url = strings.TrimSpace(part.Get("source.url").String())
				}
				if image, ok := buildKiroImageFromURL(ctx, url); ok {
					if keepImages {
						images = append(images, image)
					}
				} else if strings.HasPrefix(strings.ToLower(url), "http://") || strings.HasPrefix(strings.ToLower(url), "https://") {
					appendImageURLFallback(&contentBuilder, url)
				}
			case "document":
				fallbackText := buildDocumentTextFallback(part)
				if fallbackText == "" {
					continue
				}
				currentText := contentBuilder.String()
				contentBuilder.Reset()
				_, _ = contentBuilder.WriteString(appendTextBlock(currentText, fallbackText))
			case "tool_result":
				toolUseID := part.Get("tool_use_id").String()
				if toolUseID == "" || seenToolUseIDs[toolUseID] {
					continue
				}
				seenToolUseIDs[toolUseID] = true
				status := "success"
				if part.Get("is_error").Bool() {
					status = "error"
				}
				textContents := []KiroTextContent{{Text: "Tool use was cancelled by the user"}}
				resultContent := part.Get("content")
				if resultContent.IsArray() {
					textContents = textContents[:0]
					for _, item := range resultContent.Array() {
						if itemType := item.Get("type").String(); itemType == "text" || itemType == "input_text" {
							textContents = append(textContents, KiroTextContent{Text: compactKiroToolResultText(item.Get("text").String(), status == "error")})
						} else if item.Type == gjson.String {
							textContents = append(textContents, KiroTextContent{Text: compactKiroToolResultText(item.String(), status == "error")})
						}
					}
				} else if resultContent.Type == gjson.String {
					textContents = []KiroTextContent{{Text: compactKiroToolResultText(resultContent.String(), status == "error")}}
				}
				toolResults = append(toolResults, KiroToolResult{
					ToolUseID: toolUseID,
					Content:   textContents,
					Status:    status,
				})
			}
		}
	} else {
		_, _ = contentBuilder.WriteString(content.String())
	}

	userMsg := KiroUserInputMessage{
		Content: contentBuilder.String(),
		ModelID: modelID,
		Origin:  origin,
	}
	if len(images) > 0 {
		userMsg.Images = images
		if strings.TrimSpace(userMsg.Content) == "" {
			userMsg.Content = " "
		}
	}
	return userMsg, toolResults
}

func buildKiroImage(ctx context.Context, mediaType, data string) (KiroImage, bool) {
	if image, ok := buildKiroImageFromURL(ctx, data); ok {
		return image, true
	}
	format := ""
	if idx := strings.LastIndex(mediaType, "/"); idx != -1 {
		format = mediaType[idx+1:]
	}
	format = normalizeKiroImageFormat(format)
	data = strings.TrimSpace(data)
	if format == "" || data == "" {
		return KiroImage{}, false
	}
	return KiroImage{
		Format: format,
		Source: KiroImageSource{Bytes: data},
	}, true
}

func buildKiroImageFromURL(ctx context.Context, url string) (KiroImage, bool) {
	url = strings.TrimSpace(url)
	lowerURL := strings.ToLower(url)
	if strings.HasPrefix(lowerURL, "http://") || strings.HasPrefix(lowerURL, "https://") {
		return buildKiroImageFromRemoteURL(ctx, url)
	}
	if !strings.HasPrefix(lowerURL, "data:") {
		return KiroImage{}, false
	}
	comma := strings.IndexByte(url, ',')
	if comma <= len("data:") {
		return KiroImage{}, false
	}
	meta := url[len("data:"):comma]
	data := strings.TrimSpace(url[comma+1:])
	if !strings.Contains(strings.ToLower(meta), ";base64") {
		return KiroImage{}, false
	}
	mediaType := meta
	if semi := strings.IndexByte(mediaType, ';'); semi >= 0 {
		mediaType = mediaType[:semi]
	}
	return buildKiroImage(ctx, mediaType, data)
}

func buildKiroImageFromRemoteURL(ctx context.Context, url string) (KiroImage, bool) {
	loaded, ok := kiroRemoteImageLoader(ctx, url)
	defer loaded.Release()
	if !ok || loaded.Format == "" || len(loaded.Bytes) == 0 {
		return KiroImage{}, false
	}
	return KiroImage{
		Format: loaded.Format,
		Source: KiroImageSource{Bytes: base64.StdEncoding.EncodeToString(loaded.Bytes)},
	}, true
}

func normalizeKiroImageFormat(format string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	if semi := strings.IndexByte(format, ';'); semi >= 0 {
		format = strings.TrimSpace(format[:semi])
	}
	if format == "jpg" {
		return "jpeg"
	}
	switch format {
	case "png", "jpeg", "webp", "gif":
		return format
	default:
		return ""
	}
}

func appendImageURLFallback(builder *strings.Builder, url string) {
	url = strings.TrimSpace(url)
	if url == "" {
		return
	}
	if strings.TrimSpace(builder.String()) != "" {
		_, _ = builder.WriteString("\n")
	}
	_, _ = builder.WriteString("[Image: ")
	_, _ = builder.WriteString(url)
	_, _ = builder.WriteString("]")
}

func buildDocumentTextFallback(part gjson.Result) string {
	source := part.Get("source")
	mediaType := strings.TrimSpace(source.Get("media_type").String())
	if mediaType == "" {
		mediaType = strings.TrimSpace(source.Get("mediaType").String())
	}
	if mediaType == "" {
		mediaType = strings.TrimSpace(part.Get("media_type").String())
	}
	if mediaType == "" {
		mediaType = strings.TrimSpace(part.Get("mime_type").String())
	}
	data := strings.TrimSpace(source.Get("data").String())
	if data == "" {
		data = strings.TrimSpace(part.Get("data").String())
	}
	if strings.HasPrefix(data, "data:") {
		if comma := strings.IndexByte(data, ','); comma > 0 {
			meta := data[len("data:"):comma]
			if semi := strings.IndexByte(meta, ';'); semi >= 0 {
				meta = meta[:semi]
			}
			if mediaType == "" {
				mediaType = meta
			}
			data = data[comma+1:]
		}
	}
	format := kiroDocumentFormat(mediaType)
	if format == "" || data == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(source.Get("type").String()), "text") {
		data = base64.StdEncoding.EncodeToString([]byte(data))
	}
	name := strings.TrimSpace(part.Get("name").String())
	if name == "" {
		name = strings.TrimSpace(part.Get("title").String())
	}
	if format != "pdf" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(data)
	}
	if err != nil || len(raw) == 0 {
		return ""
	}
	text := strings.TrimSpace(extractPDFTextLite(raw))
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) > 6000 {
		text = truncateUTF8(text, 6000)
	}
	sum := sha256.Sum256(raw)
	if name == "" {
		name = "document.pdf"
	}
	return fmt.Sprintf("[Attached PDF document: %s, bytes=%d, sha256=%x]\n[Extracted PDF text]\n%s\n[/Extracted PDF text]", name, len(raw), sum[:8], text)
}

func extractPDFTextLite(data []byte) string {
	var chunks [][]byte
	chunks = append(chunks, data)
	chunks = append(chunks, inflatePDFStreams(data)...)
	var lines []string
	seen := make(map[string]bool)
	for _, chunk := range chunks {
		for _, text := range extractPDFStrings(chunk) {
			text = strings.Join(strings.Fields(text), " ")
			if text == "" || seen[text] || !looksLikeReadableText(text) {
				continue
			}
			seen[text] = true
			lines = append(lines, text)
			if len(lines) >= 200 {
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

func inflatePDFStreams(data []byte) [][]byte {
	var out [][]byte
	searchFrom := 0
	for {
		streamPos := bytes.Index(data[searchFrom:], []byte("stream"))
		if streamPos < 0 {
			break
		}
		streamPos += searchFrom + len("stream")
		if streamPos < len(data) && data[streamPos] == '\r' {
			streamPos++
		}
		if streamPos < len(data) && data[streamPos] == '\n' {
			streamPos++
		}
		endPosRel := bytes.Index(data[streamPos:], []byte("endstream"))
		if endPosRel < 0 {
			break
		}
		endPos := streamPos + endPosRel
		raw := bytes.TrimSpace(data[streamPos:endPos])
		if len(raw) > 0 {
			if reader, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
				if decoded, err := io.ReadAll(io.LimitReader(reader, 2<<20)); err == nil && len(decoded) > 0 {
					out = append(out, decoded)
				}
				_ = reader.Close()
			}
		}
		searchFrom = endPos + len("endstream")
	}
	return out
}

func extractPDFStrings(data []byte) []string {
	var out []string
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '(':
			text, next := readPDFLiteralString(data, i+1)
			if text != "" {
				out = append(out, text)
			}
			i = next
		case '<':
			if i+1 < len(data) && data[i+1] == '<' {
				continue
			}
			if text, next := readPDFHexString(data, i+1); next > i {
				if text != "" {
					out = append(out, text)
				}
				i = next
			}
		}
	}
	return out
}

func readPDFLiteralString(data []byte, pos int) (string, int) {
	var out []byte
	depth := 1
	for i := pos; i < len(data); i++ {
		ch := data[i]
		if ch == '\\' && i+1 < len(data) {
			i++
			next := data[i]
			switch next {
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case '(', ')', '\\':
				out = append(out, next)
			default:
				if next >= '0' && next <= '7' {
					val := int(next - '0')
					for j := 0; j < 2 && i+1 < len(data) && data[i+1] >= '0' && data[i+1] <= '7'; j++ {
						i++
						val = val*8 + int(data[i]-'0')
					}
					out = append(out, byte(val))
				} else {
					out = append(out, next)
				}
			}
			continue
		}
		if ch == '(' {
			depth++
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				return decodePDFTextBytes(out), i
			}
		}
		out = append(out, ch)
	}
	return "", len(data)
}

func readPDFHexString(data []byte, pos int) (string, int) {
	end := pos
	for end < len(data) && data[end] != '>' {
		end++
	}
	if end >= len(data) {
		return "", pos
	}
	raw := make([]byte, 0, end-pos)
	for _, ch := range data[pos:end] {
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') {
			raw = append(raw, ch)
		}
	}
	if len(raw)%2 == 1 {
		raw = append(raw, '0')
	}
	decoded := make([]byte, hex.DecodedLen(len(raw)))
	if _, err := hex.Decode(decoded, raw); err != nil {
		return "", end
	}
	return decodePDFTextBytes(decoded), end
}

func decodePDFTextBytes(data []byte) string {
	if len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF {
		runes := make([]rune, 0, (len(data)-2)/2)
		for i := 2; i+1 < len(data); i += 2 {
			runes = append(runes, rune(data[i])<<8|rune(data[i+1]))
		}
		return string(runes)
	}
	return strings.ToValidUTF8(string(data), "")
}

func looksLikeReadableText(text string) bool {
	runes := []rune(text)
	if len(runes) < 2 {
		return false
	}
	readable := 0
	for _, r := range runes {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || strings.ContainsRune(".,;:!?，。；：！？()[]{}+-_/@#$%&*='\"<>", r) {
			readable++
		}
	}
	return readable*100/len(runes) >= 70
}

func kiroDocumentFormat(mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if semi := strings.IndexByte(mediaType, ';'); semi >= 0 {
		mediaType = strings.TrimSpace(mediaType[:semi])
	}
	switch mediaType {
	case "application/pdf":
		return "pdf"
	case "text/plain":
		return "txt"
	case "text/csv":
		return "csv"
	case "text/html":
		return "html"
	case "application/json":
		return "json"
	case "application/msword":
		return "doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	}
	if idx := strings.LastIndex(mediaType, "/"); idx != -1 && idx+1 < len(mediaType) {
		return strings.TrimPrefix(mediaType[idx+1:], "x-")
	}
	return ""
}

func buildAssistantMessageStruct(msg gjson.Result, requestCtx *KiroRequestContext, replayReasoning bool) KiroAssistantResponseMessage {
	content := msg.Get("content")
	var contentBuilder strings.Builder
	var toolUses []KiroToolUse
	var reasoning *kiroReasoningContent

	if content.IsArray() {
		for _, part := range content.Array() {
			switch part.Get("type").String() {
			case "text":
				_, _ = contentBuilder.WriteString(stripReplayedInlineThinking(part.Get("text").String()))
			case "thinking", "redacted_thinking":
				if replayReasoning {
					if block := replayedKiroReasoning(part); block != nil {
						if reasoning == nil {
							reasoning = block
						} else {
							// generateAssistantResponse accepts one block per history message.
							// Sending part of the signed reasoning can invalidate the chain.
							reasoning = nil
							replayReasoning = false
						}
					}
				}
			case "tool_use":
				toolName := mapKiroToolName(part.Get("name").String(), requestCtx)
				input := map[string]any{}
				toolInput := part.Get("input")
				if toolInput.IsObject() {
					toolInput.ForEach(func(key, value gjson.Result) bool {
						input[key.String()] = value.Value()
						return true
					})
				}
				toolUses = append(toolUses, KiroToolUse{
					ToolUseID: part.Get("id").String(),
					Name:      toolName,
					Input:     input,
				})
			}
		}
	} else {
		_, _ = contentBuilder.WriteString(stripReplayedInlineThinking(content.String()))
	}

	finalContent := contentBuilder.String()
	if strings.TrimSpace(finalContent) == "" {
		finalContent = " "
	}
	return KiroAssistantResponseMessage{
		Content:          finalContent,
		ToolUses:         toolUses,
		ReasoningContent: reasoning,
	}
}

func mergeAdjacentMessages(messages []gjson.Result) []gjson.Result {
	if len(messages) <= 1 {
		return messages
	}
	var merged []gjson.Result
	for _, msg := range messages {
		if len(merged) == 0 {
			merged = append(merged, msg)
			continue
		}
		lastMsg := merged[len(merged)-1]
		role := msg.Get("role").String()
		lastRole := lastMsg.Get("role").String()
		if role == "tool" || lastRole == "tool" || role != lastRole {
			merged = append(merged, msg)
			continue
		}
		mergedMsg := map[string]any{
			"role":    role,
			"content": json.RawMessage(mergeMessageContent(lastMsg, msg)),
		}
		encoded, _ := json.Marshal(mergedMsg)
		merged[len(merged)-1] = gjson.ParseBytes(encoded)
	}
	return merged
}

func mergeMessageContent(msg1, msg2 gjson.Result) string {
	var blocks1, blocks2 []map[string]any
	content1 := msg1.Get("content")
	content2 := msg2.Get("content")
	if content1.IsArray() {
		for _, block := range content1.Array() {
			blocks1 = append(blocks1, blockToMap(block))
		}
	} else if content1.Type == gjson.String {
		blocks1 = append(blocks1, map[string]any{"type": "text", "text": content1.String()})
	}
	if content2.IsArray() {
		for _, block := range content2.Array() {
			blocks2 = append(blocks2, blockToMap(block))
		}
	} else if content2.Type == gjson.String {
		blocks2 = append(blocks2, map[string]any{"type": "text", "text": content2.String()})
	}
	if len(blocks1) > 0 && len(blocks2) > 0 && blocks1[len(blocks1)-1]["type"] == "text" && blocks2[0]["type"] == "text" {
		leftText, leftOK := blocks1[len(blocks1)-1]["text"].(string)
		rightText, rightOK := blocks2[0]["text"].(string)
		if leftOK && rightOK {
			blocks1[len(blocks1)-1]["text"] = leftText + "\n\n" + rightText
			blocks2 = blocks2[1:]
		}
	}
	allBlocks := append(blocks1, blocks2...)
	result, _ := json.Marshal(allBlocks)
	return string(result)
}

func blockToMap(block gjson.Result) map[string]any {
	result := make(map[string]any)
	block.ForEach(func(key, value gjson.Result) bool {
		if value.IsObject() {
			result[key.String()] = blockToMap(value)
		} else if value.IsArray() {
			var arr []any
			for _, item := range value.Array() {
				if item.IsObject() {
					arr = append(arr, blockToMap(item))
				} else {
					arr = append(arr, item.Value())
				}
			}
			result[key.String()] = arr
		} else {
			result[key.String()] = value.Value()
		}
		return true
	})
	return result
}

func parseEventStream(body io.Reader, review *toolReview) (string, []KiroToolUse, Usage, string, bool, error) {
	reader := bufio.NewReader(body)
	var content strings.Builder
	var toolUses []KiroToolUse
	var usage Usage
	stopReason := ""
	processedIDs := make(map[string]bool)
	trackedToolIDs := make(map[string]struct{})
	toolSourcesByID := make(map[string]toolUseSourceRecord)
	var currentTool *toolUseState
	reasoningOpen := false
	providerPayloadObserved := false
	providerTerminalObserved := false
	outputLimitObserved := false
	closeReasoning := func() {
		if reasoningOpen {
			_, _ = content.WriteString(thinkingEndTag)
			_, _ = content.WriteString("\n\n")
			reasoningOpen = false
		}
	}
	admitToolID := func(toolUseID string) error {
		if strings.TrimSpace(toolUseID) == "" {
			return errors.New("KIRO tool use id must be non-empty")
		}
		if len(toolUseID) > maxStreamingToolIDLen {
			return fmt.Errorf("KIRO tool use id exceeded %d bytes", maxStreamingToolIDLen)
		}
		if _, ok := trackedToolIDs[toolUseID]; ok {
			return nil
		}
		if len(trackedToolIDs) >= maxStreamingToolStateCount {
			return fmt.Errorf("KIRO tool use state exceeded %d entries", maxStreamingToolStateCount)
		}
		trackedToolIDs[toolUseID] = struct{}{}
		return nil
	}
	appendToolUse := func(tool KiroToolUse, source toolUseSource) error {
		if review != nil && source == toolUseSourceStreaming && tool.TruncatedRaw == "" {
			// Empty input repaired to {} is different from an explicit empty object.
			review.incomplete = true
		}
		review.checkOriginalInput(tool)
		if !isEmittableToolUse(tool) {
			return fmt.Errorf("KIRO tool use %q was incomplete or missing required fields", tool.ToolUseID)
		}
		if err := admitToolID(tool.ToolUseID); err != nil {
			return err
		}
		digest, ok := toolUseContentDigest(tool)
		if !ok {
			return fmt.Errorf("KIRO tool use %q could not be normalized for delivery", tool.ToolUseID)
		}
		if processedIDs[tool.ToolUseID] {
			record, exists := toolSourcesByID[tool.ToolUseID]
			if exists && record.source != source && record.digest == digest {
				delete(toolSourcesByID, tool.ToolUseID)
				return nil
			}
			return fmt.Errorf("KIRO tool use %q conflicted with an already observed tool", tool.ToolUseID)
		}
		processedIDs[tool.ToolUseID] = true
		for outstandingID, record := range toolSourcesByID {
			if record.source != source && record.digest == digest {
				delete(toolSourcesByID, outstandingID)
				return nil
			}
		}
		toolUses = append(toolUses, tool)
		toolSourcesByID[tool.ToolUseID] = toolUseSourceRecord{digest: digest, source: source}
		return nil
	}

	for {
		msg, err := readEventStreamMessage(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, usage, stopReason, providerTerminalObserved, err
		}
		if exc := msg.upstreamException(); exc != nil {
			if providerTerminalObserved {
				return "", nil, usage, stopReason, providerTerminalObserved, errors.New("kiro provider emitted an exception after terminal")
			}
			if exc.Type == kiroOutputLimitException {
				outputLimitObserved = true
				continue
			}
			return "", nil, usage, stopReason, false, exc
		}
		if providerTerminalObserved {
			handled, err := consumeKiroUsageTrailer(msg, &usage)
			if err != nil {
				return "", nil, usage, stopReason, providerTerminalObserved, err
			}
			if handled {
				continue
			}
			return "", nil, usage, stopReason, providerTerminalObserved, fmt.Errorf("kiro provider emitted event %q after terminal", msg.EventType)
		}
		if len(msg.Payload) == 0 {
			if err := validateKiroKnownEventShape(msg.EventType, nil); err != nil {
				return "", nil, usage, stopReason, providerTerminalObserved, fmt.Errorf("validate kiro event %q payload: %w", msg.EventType, err)
			}
			continue
		}

		event, err := decodeKiroProviderEvent(msg.EventType, msg.Payload)
		if err != nil {
			return "", nil, usage, stopReason, providerTerminalObserved, fmt.Errorf("decode kiro event %q payload: %w", msg.EventType, err)
		}
		if err := validateKiroKnownEventShape(msg.EventType, event); err != nil {
			return "", nil, usage, stopReason, providerTerminalObserved, fmt.Errorf("validate kiro event %q payload: %w", msg.EventType, err)
		}
		semanticEvents := extractSemanticEvents(msg.EventType, event, nil)
		terminalEvent := kiroProviderTerminalEvent(msg.EventType, event)
		if kiroProviderPayloadRecognized(msg.EventType, event, semanticEvents) {
			providerPayloadObserved = true
		}
		if sr := kiroEventStopReason(msg.EventType, event); sr != "" {
			stopReason = sr
		}
		switch msg.EventType {
		case "assistantResponseEvent":
			closeReasoning()
			assistant := nestedEvent(event, "assistantResponseEvent")
			if text := getString(assistant, "content"); text != "" {
				_, _ = content.WriteString(text)
			} else if text := getString(event, "content"); text != "" {
				_, _ = content.WriteString(text)
			}
			for _, tool := range readToolUses(assistant, event) {
				if err := appendToolUse(tool, toolUseSourceAggregate); err != nil {
					return "", nil, usage, stopReason, providerTerminalObserved, err
				}
			}
		case "toolUseEvent":
			closeReasoning()
			completed, next, toolErr := processToolUseEvent(event, currentTool)
			if toolErr != nil {
				return "", nil, usage, stopReason, providerTerminalObserved, toolErr
			}
			currentTool = next
			for _, tool := range completed {
				if err := appendToolUse(tool, toolUseSourceStreaming); err != nil {
					return "", nil, usage, stopReason, providerTerminalObserved, err
				}
			}
		case "reasoningContentEvent":
			reasoning := nestedEvent(event, "reasoningContentEvent")
			text := getString(reasoning, "text")
			if text == "" {
				text = getString(event, "text")
			}
			if text != "" {
				// 连续 reasoning 片段累积进同一对 <thinking></thinking>，
				// 仅在首片写开始标签，结束标签在边界（content/tool/EOF）由 closeReasoning 补上。
				if !reasoningOpen {
					_, _ = content.WriteString(thinkingStartTag)
					reasoningOpen = true
				}
				_, _ = content.WriteString(text)
			}
		default:
			if err := updateUsageFromEvent(&usage, msg.EventType, event); err != nil {
				return "", nil, usage, stopReason, providerTerminalObserved, err
			}
		}
		if terminalEvent {
			providerTerminalObserved = true
			if review != nil {
				review.cleanTerminal = !outputLimitObserved && cleanNativeReviewStop(msg)
			}
		}
	}
	if !providerPayloadObserved && !outputLimitObserved {
		return "", nil, usage, "", providerTerminalObserved, ErrNoRecognizableProviderPayload
	}
	closeReasoning()

	if currentTool != nil && currentTool.ToolUseID != "" {
		return "", nil, usage, stopReason, providerTerminalObserved, fmt.Errorf("KIRO tool use %q ended before an explicit stop", currentTool.ToolUseID)
	}
	cleanText, embeddedToolUses, pendingEmbeddedToolText := drainEmbeddedToolText(content.String())
	if pendingEmbeddedToolText != "" {
		if embeddedToolJSONStarted(pendingEmbeddedToolText) && len(pendingEmbeddedToolText) > maxStreamingToolInputBytes {
			return "", nil, usage, stopReason, providerTerminalObserved, errors.New("KIRO embedded tool text exceeded the bounded input limit")
		}
		if embeddedToolJSONStarted(pendingEmbeddedToolText) {
			return "", nil, usage, stopReason, providerTerminalObserved, errors.New("KIRO embedded tool text ended before a complete tool call")
		}
		cleanText += pendingEmbeddedToolText
	}
	for _, tool := range embeddedToolUses {
		if err := appendToolUse(tool, toolUseSourceEmbedded); err != nil {
			return "", nil, usage, stopReason, providerTerminalObserved, err
		}
	}

	if usage.OutputTokens == 0 && !usage.upstreamOutputTokensPresent {
		var outputBuf strings.Builder
		_, _ = outputBuf.WriteString(cleanText)
		for _, tu := range toolUses {
			if b, err := json.Marshal(tu.Input); err == nil {
				_, _ = outputBuf.Write(b)
			}
		}
		if est := anthropictokenizer.CountTokens(outputBuf.String()); est > 0 {
			usage.OutputTokens = est
		}
	}
	if usage.TotalTokens == 0 {
		if total, ok := addKiroTokenBuckets(usage.InputTokens, usage.OutputTokens); ok {
			usage.TotalTokens = total
		}
	}
	if outputLimitObserved && stopReason != "stop_sequence" && stopReason != "refusal" {
		stopReason = "max_tokens"
	}
	switch stopReason {
	case "max_tokens", "stop_sequence", "refusal":
	default:
		if hasUsableToolUses(toolUses) {
			stopReason = "tool_use"
		} else if stopReason == "" || stopReason == "tool_use" {
			stopReason = "end_turn"
		}
	}
	return cleanText, toolUses, usage, stopReason, providerTerminalObserved || outputLimitObserved, nil
}

func kiroProviderPayloadRecognized(eventType string, event map[string]any, semanticEvents []kiroSemanticEvent) bool {
	for i := range semanticEvents {
		evt := &semanticEvents[i]
		switch evt.Type {
		case kiroSemanticContent:
			if evt.Content != "" {
				return true
			}
		case kiroSemanticReasoning:
			if evt.Reasoning != "" {
				return true
			}
		case kiroSemanticAssistantTU:
			if evt.ToolUse != nil && evt.ToolUse.ToolUseID != "" && evt.ToolUse.Name != "" {
				return true
			}
		case kiroSemanticToolUse, kiroSemanticToolInput, kiroSemanticToolStop:
			if evt.ToolUseID != "" {
				return true
			}
		}
	}
	switch eventType {
	case "messageStopEvent", "message_stop":
		return true
	}
	if readStopReason(event) != "" || readStopReason(nestedEvent(event, eventType)) != "" {
		return true
	}
	return false
}

func kiroProviderTerminalEvent(eventType string, event map[string]any) bool {
	if eventType == "messageStopEvent" || eventType == "message_stop" {
		return true
	}
	return kiroEventStopReason(eventType, event) != ""
}

func kiroEventStopReason(eventType string, event map[string]any) string {
	reason := readStopReason(nestedEvent(event, eventType))
	if reason == "" {
		reason = readStopReason(event)
	}
	reason = strings.ToLower(strings.TrimSpace(reason))
	switch reason {
	case "content_filter", "content_filtered", "guardrail_intervened":
		return "refusal"
	default:
		return reason
	}
}

func kiroCanFinishWithoutContent(stopReason string) bool {
	switch stopReason {
	case "refusal", "max_tokens", "stop_sequence":
		return true
	default:
		return false
	}
}

// Kiro can send context telemetry and credit metering after the terminal response.
// Inspect the original payload so extra fields cannot hide content or change token usage.
func consumeKiroUsageTrailer(msg *eventStreamMessage, usage *Usage) (bool, error) {
	metering := msg.EventType == "meteringEvent"
	if !metering && msg.EventType != "contextUsageEvent" {
		return false, nil
	}
	fields := kiroUsageTrailerPayload(msg)
	if !fields.IsObject() {
		return false, nil
	}
	var amount gjson.Result
	hasUnit := false
	hasUnitPlural := false
	valid := true
	fields.ForEach(func(key, field gjson.Result) bool {
		switch key.String() {
		case "contextUsagePercentage", "context_usage_percentage":
			valid = !metering && !amount.Exists() && field.Type == gjson.Number
			amount = field
		case "usage":
			valid = metering && !amount.Exists() && (field.Type == gjson.Number || field.Type == gjson.String)
			amount = field
		case "unit":
			valid = metering && !hasUnit && field.Type == gjson.String && strings.EqualFold(field.Str, "credit")
			hasUnit = true
		case "unitPlural":
			valid = metering && !hasUnitPlural && field.Type == gjson.String && strings.EqualFold(field.Str, "credits")
			hasUnitPlural = true
		default:
			valid = false
		}
		return valid
	})
	if !valid || !amount.Exists() {
		return false, nil
	}
	value := amount.Value()
	if !isNonNegativeFiniteKiroNumber(value) {
		return false, nil
	}
	if metering {
		if credits, positive := toPositiveFiniteFloat(value); positive {
			return true, addKiroCreditsChecked(usage, credits)
		}
	}
	return true, nil
}

func kiroUsageTrailerPayload(msg *eventStreamMessage) gjson.Result {
	if !json.Valid(msg.Payload) {
		return gjson.Result{}
	}
	payload := gjson.ParseBytes(msg.Payload)
	if wrapped := payload.Get(msg.EventType); wrapped.Exists() {
		fieldCount := 0
		payload.ForEach(func(_, _ gjson.Result) bool {
			fieldCount++
			return fieldCount == 1
		})
		if fieldCount != 1 {
			return gjson.Result{}
		}
		return wrapped
	}
	return payload
}

var kiroNarrowEventFields = map[string]struct{}{
	"content": {}, "text": {}, "signature": {}, "redactedContent": {},
	"toolUses": {}, "toolUseId": {}, "name": {},
	"input": {}, "stop": {}, "stop_reason": {}, "stopReason": {},
	"tokenUsage": {}, "usage": {},
	"inputTokens": {}, "uncachedInputTokens": {}, "outputTokens": {}, "totalTokens": {},
	"cacheReadInputTokens": {}, "cacheWriteInputTokens": {},
	"kiroCredits": {}, "credits": {}, "creditsUsed": {}, "creditUsage": {}, "consumedCredits": {},
}

// decodeKiroProviderEvent keeps only fields consumed by the translator. AWS
// EventStream frames may carry forward-compatible siblings; decoding the whole
// payload into map[string]any would materialize arbitrarily dense unknown trees
// before the known-event validator can enforce its bounds.
func decodeKiroProviderEvent(eventType string, payload []byte) (map[string]any, error) {
	if !json.Valid(payload) {
		return nil, errors.New("payload must contain exactly one valid JSON value")
	}
	root := gjson.ParseBytes(payload)
	if !root.IsObject() {
		return nil, errors.New("payload must be a JSON object")
	}
	return narrowKiroProviderObject(eventType, root)
}

func narrowKiroProviderObject(eventType string, object gjson.Result) (map[string]any, error) {
	result := make(map[string]any)
	var narrowErr error
	object.ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		if name == eventType {
			if value.IsObject() {
				nested, err := narrowKiroProviderObject("", value)
				if err != nil {
					narrowErr = err
					return false
				}
				result[name] = nested
			} else {
				result[name] = narrowKiroProviderValue(name, value)
			}
			return true
		}
		if _, keep := kiroNarrowEventFields[name]; !keep {
			return true
		}
		var err error
		result[name], err = narrowKiroProviderField(name, value)
		if err != nil {
			narrowErr = err
			return false
		}
		return true
	})
	return result, narrowErr
}

func narrowKiroProviderField(name string, value gjson.Result) (any, error) {
	switch name {
	case "tokenUsage":
		if !value.IsObject() {
			return narrowKiroProviderValue(name, value), nil
		}
		return narrowKiroProviderObject("", value)
	case "toolUses":
		if !value.IsArray() {
			return narrowKiroProviderValue(name, value), nil
		}
		tools := make([]any, 0)
		count := 0
		var fieldErr error
		value.ForEach(func(_, item gjson.Result) bool {
			count++
			if count > maxStreamingToolStateCount {
				fieldErr = fmt.Errorf("assistant response toolUses exceeded %d entries", maxStreamingToolStateCount)
				return false
			}
			if !item.IsObject() {
				tools = append(tools, narrowKiroProviderValue("", item))
				return true
			}
			tool, err := narrowKiroProviderObject("", item)
			if err != nil {
				fieldErr = err
				return false
			}
			tools = append(tools, tool)
			return true
		})
		return tools, fieldErr
	case "input":
		if value.IsObject() {
			if !validBoundedKiroToolInputJSON(value.Raw) {
				return nil, errors.New("KIRO tool input exceeded the bounded structural limit")
			}
			var decoded map[string]any
			decoder := json.NewDecoder(strings.NewReader(value.Raw))
			decoder.UseNumber()
			if err := decoder.Decode(&decoded); err != nil {
				return nil, err
			}
			return decoded, nil
		}
	}
	return narrowKiroProviderValue(name, value), nil
}

func validBoundedKiroToolInputJSON(raw string) bool {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	depth := 0
	tokens := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return depth == 0 && tokens > 0
		}
		if err != nil {
			return false
		}
		tokens++
		if tokens > maxKiroToolInputJSONTokens {
			return false
		}
		if delimiter, ok := token.(json.Delim); ok {
			switch delimiter {
			case '{', '[':
				depth++
				if depth > maxStreamingToolJSONDepth {
					return false
				}
			case '}', ']':
				depth--
				if depth < 0 {
					return false
				}
			}
		}
	}
}

func narrowKiroProviderValue(_ string, value gjson.Result) any {
	switch {
	case value.Type == gjson.String:
		return value.String()
	case value.Type == gjson.Number:
		return json.Number(value.Raw)
	case value.Type == gjson.True:
		return true
	case value.Type == gjson.False:
		return false
	case value.Type == gjson.Null:
		return nil
	case value.IsObject():
		return map[string]any{}
	case value.IsArray():
		return []any{}
	default:
		return nil
	}
}

func validateKiroKnownEventShape(eventType string, event map[string]any) error {
	known := false
	switch eventType {
	case "assistantResponseEvent", "reasoningContentEvent", "toolUseEvent",
		"messageMetadataEvent", "metadataEvent", "supplementaryWebLinksEvent",
		"usageEvent", "messageStopEvent", "message_stop", "meteringEvent":
		known = true
	}
	if !known {
		return nil
	}
	if event == nil {
		return errors.New("known KIRO event payload must be an object")
	}
	payload := event
	wrappedPayload := false
	if wrapped, exists := event[eventType]; exists {
		var ok bool
		payload, ok = wrapped.(map[string]any)
		if !ok {
			return fmt.Errorf("%s envelope must be an object", eventType)
		}
		wrappedPayload = true
	}
	if err := validateKiroStopReasonShape(event); err != nil {
		return err
	}
	if wrappedPayload {
		if err := validateKiroStopReasonShape(payload); err != nil {
			return err
		}
	}

	switch eventType {
	case "assistantResponseEvent":
		contentSeen := false
		if content, exists := payload["content"]; exists {
			contentSeen = true
			if _, ok := content.(string); !ok {
				return errors.New("assistant response content must be a string")
			}
		}
		toolsSeen := false
		if tools, exists := payload["toolUses"]; exists {
			toolsSeen = true
			items, ok := tools.([]any)
			if !ok {
				return errors.New("assistant response toolUses must be an array")
			}
			for _, item := range items {
				tool, ok := item.(map[string]any)
				if !ok || !nonEmptyKiroString(tool, "toolUseId") || !nonEmptyKiroString(tool, "name") {
					return errors.New("assistant response tool use requires string toolUseId and name")
				}
				if input, ok := tool["input"].(map[string]any); !ok || input == nil {
					return errors.New("assistant response tool use input must be an object")
				}
			}
		}
		if !contentSeen && !toolsSeen && !kiroStopReasonFieldExists(payload) && !kiroStopReasonFieldExists(event) {
			return errors.New("assistant response event omitted content, toolUses, and stop reason")
		}
	case "reasoningContentEvent":
		text := payload["text"]
		// Kiro can deliver a signature or redacted chunk separately from visible reasoning.
		if text == nil && (nonEmptyKiroString(payload, "signature") || nonEmptyKiroString(payload, "redactedContent")) {
			break
		}
		if _, ok := text.(string); !ok {
			return errors.New("reasoning content text must be a string")
		}
	case "toolUseEvent":
		if !nonEmptyKiroString(payload, "toolUseId") {
			return errors.New("tool use event requires string toolUseId")
		}
		if name, exists := payload["name"]; exists {
			if value, ok := name.(string); !ok || strings.TrimSpace(value) == "" {
				return errors.New("tool use event name must be a non-empty string")
			}
		}
		if input, exists := payload["input"]; exists {
			switch input.(type) {
			case string, map[string]any:
			default:
				return errors.New("tool use event input must be a string or object")
			}
		}
		if stop, exists := payload["stop"]; exists {
			if _, ok := stop.(bool); !ok {
				return errors.New("tool use event stop must be a boolean")
			}
		}
	}

	return validateKiroUsageShape(event, payload, eventType)
}

func nonEmptyKiroString(values map[string]any, key string) bool {
	value, ok := values[key].(string)
	return ok && strings.TrimSpace(value) != ""
}

func kiroStopReasonFieldExists(values map[string]any) bool {
	_, snake := values["stop_reason"]
	_, camel := values["stopReason"]
	return snake || camel
}

func validateKiroStopReasonShape(values map[string]any) error {
	for _, key := range []string{"stop_reason", "stopReason"} {
		if raw, exists := values[key]; exists {
			if _, ok := raw.(string); !ok {
				return fmt.Errorf("%s must be a string", key)
			}
		}
	}
	return nil
}

func validateKiroUsageShape(root, payload map[string]any, eventType string) error {
	for _, values := range []map[string]any{root, payload} {
		if tokenUsage, exists := values["tokenUsage"]; exists {
			tokens, ok := tokenUsage.(map[string]any)
			if !ok {
				return errors.New("tokenUsage must be an object")
			}
			if err := validateKiroTokenCounters(tokens); err != nil {
				return err
			}
		}
		if err := validateKiroTokenCounters(values); err != nil {
			return err
		}
		for _, field := range kiroCreditUsageFieldNames {
			if raw, exists := values[field]; exists {
				if !isNonNegativeFiniteKiroNumber(raw) {
					return fmt.Errorf("%s must be a non-negative finite number", field)
				}
			}
		}
	}
	if eventType == "meteringEvent" {
		if raw, exists := payload["usage"]; exists {
			if !isNonNegativeFiniteKiroNumber(raw) {
				return errors.New("metering usage must be a non-negative finite number")
			}
		}
	}
	return nil
}

func isNonNegativeFiniteKiroNumber(value any) bool {
	var parsed float64
	switch v := value.(type) {
	case float64:
		parsed = v
	case float32:
		parsed = float64(v)
	case int:
		parsed = float64(v)
	case int64:
		parsed = float64(v)
	case json.Number:
		var err error
		parsed, err = v.Float64()
		if err != nil {
			return false
		}
	case string:
		var err error
		parsed, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return false
		}
	default:
		return false
	}
	return !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= 0
}

func validateKiroTokenCounters(values map[string]any) error {
	for _, key := range []string{
		"inputTokens", "uncachedInputTokens", "outputTokens", "totalTokens",
		"cacheReadInputTokens", "cacheWriteInputTokens",
	} {
		if _, exists := values[key]; !exists {
			continue
		}
		if _, ok := readKiroTokenField(values, key); !ok {
			return fmt.Errorf("%s must be a non-negative integer", key)
		}
	}
	return nil
}

func buildClaudeResponse(content string, toolUses []KiroToolUse, model string, mainUsage *Usage, stopReason string, requestCtx KiroRequestContext, review *toolReview) ([]byte, string, error) {
	usage := *mainUsage
	msgID := newClaudeMessageID()
	var blocks []map[string]any
	blocks = append(blocks, extractThinkingBlocksWithSignature(content, model, msgID)...)
	stopSequence := ""
	if len(toolUses) == 0 && stopReason != "refusal" {
		if nextBlocks, matched := applyStopSequencesToTextBlocks(blocks, requestCtx.StopSequences); matched != "" {
			blocks = nextBlocks
			stopReason = "stop_sequence"
			stopSequence = matched
		}
		if stopSequence == "" {
			if nextBlocks, truncated := applyMaxOutputTokensToTextBlocks(blocks, requestCtx.MaxOutputTokens); truncated {
				blocks = nextBlocks
				stopReason = "max_tokens"
				if usage.OutputTokens > requestCtx.MaxOutputTokens {
					usage.OutputTokens = requestCtx.MaxOutputTokens
					if total, ok := addKiroTokenBuckets(usage.InputTokens, usage.OutputTokens); ok {
						usage.TotalTokens = total
					}
				}
			}
		}
	}
	if structuredText, remainingTools, ok := extractStructuredOutputToolText(toolUses, requestCtx); ok {
		if len(blocks) == 1 && blocks[0]["type"] == "text" && blocks[0]["text"] == "" {
			blocks = blocks[:0]
		}
		toolUses = remainingTools
		blocks = append(blocks, map[string]any{"type": "text", "text": structuredText})
		if stopReason != "refusal" {
			stopReason = "end_turn"
			stopSequence = ""
		}
	}
	usableTools := 0
	for _, tool := range toolUses {
		if !isEmittableToolUse(tool) {
			continue
		}
		usableTools++
		name := restoreResponseToolName(tool.Name, requestCtx)
		review.addObject(tool.ToolUseID, name, tool.Input)
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    tool.ToolUseID,
			"name":  name,
			"input": tool.Input,
		})
	}
	if usableTools == 0 && !kiroCanFinishWithoutContent(stopReason) {
		hasContent := slices.ContainsFunc(blocks, func(block map[string]any) bool {
			return strings.TrimSpace(getString(block, "text")) != "" || strings.TrimSpace(getString(block, "thinking")) != ""
		})
		if !hasContent {
			return nil, "", ErrEmptyProviderReply
		}
	}
	// 移除"thinking-only 强制 max_tokens"误判分支(与流式路径同步)
	// 非流式响应若仅有 thinking 块,补一个空 text 块保证协议完整性,但不强设 stop_reason
	if hasThinkingBlocksOnly(blocks) && usableTools == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": ""})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": ""})
	}
	switch stopReason {
	case "max_tokens", "stop_sequence", "refusal":
	default:
		if usableTools > 0 {
			stopReason = "tool_use"
		} else if stopReason == "" || stopReason == "tool_use" {
			stopReason = "end_turn"
		}
	}
	response := map[string]any{
		"id":          msgID,
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     blocks,
		"stop_reason": stopReason,
		"usage":       buildKiroClaudeUsageMap(usage),
	}
	response["stop_sequence"] = nullableStopSequence(stopSequence)
	review.finish(response, mainUsage, stopReason)
	result, err := json.Marshal(response)
	return result, stopReason, err
}

func nullableStopSequence(stopSequence string) any {
	if stopSequence == "" {
		return nil
	}
	return stopSequence
}

func applyStopSequencesToTextBlocks(blocks []map[string]any, stopSequences []string) ([]map[string]any, string) {
	if len(blocks) == 0 || len(stopSequences) == 0 {
		return blocks, ""
	}
	out := make([]map[string]any, 0, len(blocks))
	for _, block := range blocks {
		if block["type"] != "text" {
			out = append(out, block)
			continue
		}
		text, _ := block["text"].(string)
		idx, matched := firstStopSequenceIndex(text, stopSequences)
		if matched == "" {
			out = append(out, block)
			continue
		}
		next := make(map[string]any, len(block))
		for k, v := range block {
			next[k] = v
		}
		next["text"] = text[:idx]
		out = append(out, next)
		return out, matched
	}
	return blocks, ""
}

func applyMaxOutputTokensToTextBlocks(blocks []map[string]any, maxTokens int) ([]map[string]any, bool) {
	if len(blocks) == 0 || maxTokens <= 0 {
		return blocks, false
	}
	remaining := maxTokens
	out := make([]map[string]any, 0, len(blocks))
	for _, block := range blocks {
		if block["type"] != "text" {
			out = append(out, block)
			continue
		}
		text, _ := block["text"].(string)
		if remaining <= 0 {
			return out, true
		}
		tokens := anthropictokenizer.CountTokens(text)
		if tokens <= remaining {
			out = append(out, block)
			remaining -= tokens
			continue
		}
		next := make(map[string]any, len(block))
		for k, v := range block {
			next[k] = v
		}
		next["text"], _ = truncateTextToTokenLimit(text, remaining)
		out = append(out, next)
		return out, true
	}
	return blocks, false
}

func truncateTextToTokenLimit(text string, maxTokens int) (string, bool) {
	if maxTokens <= 0 {
		return "", text != ""
	}
	if anthropictokenizer.CountTokens(text) <= maxTokens {
		return text, false
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if anthropictokenizer.CountTokens(string(runes[:mid])) <= maxTokens {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(runes[:lo]), true
}

func firstStopSequenceIndex(text string, stopSequences []string) (int, string) {
	bestIdx := -1
	bestSeq := ""
	for _, seq := range stopSequences {
		if seq == "" {
			continue
		}
		idx := strings.Index(text, seq)
		if idx < 0 {
			continue
		}
		if bestIdx == -1 || idx < bestIdx || (idx == bestIdx && len(seq) > len(bestSeq)) {
			bestIdx = idx
			bestSeq = seq
		}
	}
	return bestIdx, bestSeq
}

func stopSequencePotentialSuffix(text string, stopSequences []string) string {
	best := ""
	for _, seq := range stopSequences {
		if seq == "" {
			continue
		}
		limit := len(seq) - 1
		if limit > len(text) {
			limit = len(text)
		}
		for n := limit; n > len(best); n-- {
			if strings.HasSuffix(text, seq[:n]) {
				best = text[len(text)-n:]
				break
			}
		}
	}
	return best
}

func buildKiroClaudeUsageMap(usage Usage) map[string]any {
	usageMap := map[string]any{
		"input_tokens":            usage.InputTokens,
		"output_tokens":           usage.OutputTokens,
		"cache_read_input_tokens": usage.CacheReadInputTokens,
	}
	if usage.CacheCreationInputTokens > 0 {
		usageMap["cache_creation_input_tokens"] = usage.CacheCreationInputTokens
	}
	if usage.CacheCreation5mInputTokens > 0 || usage.CacheCreation1hInputTokens > 0 {
		usageMap["cache_creation"] = map[string]any{
			"ephemeral_5m_input_tokens": usage.CacheCreation5mInputTokens,
			"ephemeral_1h_input_tokens": usage.CacheCreation1hInputTokens,
		}
	}
	return usageMap
}

func extractStructuredOutputToolText(toolUses []KiroToolUse, requestCtx KiroRequestContext) (string, []KiroToolUse, bool) {
	if requestCtx.StructuredOutputToolName == "" || len(toolUses) == 0 {
		return "", toolUses, false
	}
	remaining := make([]KiroToolUse, 0, len(toolUses))
	for i, tool := range toolUses {
		if isStructuredOutputToolName(tool.Name, requestCtx) {
			if b, err := json.Marshal(tool.Input); err == nil {
				return string(b), append(remaining, toolUses[i+1:]...), true
			}
			return "{}", append(remaining, toolUses[i+1:]...), true
		}
		remaining = append(remaining, tool)
	}
	return "", toolUses, false
}

func isStructuredOutputToolName(name string, requestCtx KiroRequestContext) bool {
	return requestCtx.StructuredOutputToolName != "" && strings.TrimSpace(name) == requestCtx.StructuredOutputToolName
}

func restoreResponseToolName(name string, requestCtx KiroRequestContext) string {
	name = strings.TrimSpace(name)
	if requestCtx.ToolNameMap == nil {
		return name
	}
	if original := strings.TrimSpace(requestCtx.ToolNameMap[name]); original != "" {
		return original
	}
	return name
}

func hasThinkingBlocksOnly(blocks []map[string]any) bool {
	if len(blocks) == 0 {
		return false
	}
	hasThinking := false
	for _, block := range blocks {
		blockType, _ := block["type"].(string)
		switch blockType {
		case "thinking":
			hasThinking = true
		case "text":
			return false
		default:
			return false
		}
	}
	return hasThinking
}

func extractThinkingBlocks(content string) []map[string]any {
	return extractThinkingBlocksWithSignature(content, "claude", newClaudeMessageID())
}

func extractThinkingBlocksWithSignature(content, model, msgID string) []map[string]any {
	if content == "" {
		return nil
	}
	if findRealThinkingStartTag(content, 0) == -1 {
		return []map[string]any{{"type": "text", "text": content}}
	}
	var blocks []map[string]any
	var pendingThinking strings.Builder
	flushThinking := func() {
		thinking := pendingThinking.String()
		if strings.TrimSpace(thinking) != "" {
			blocks = append(blocks, map[string]any{
				"type":      "thinking",
				"thinking":  thinking,
				"signature": thinkingSignature(thinking, model, msgID),
			})
		}
		pendingThinking.Reset()
	}
	appendText := func(text string) {
		if strings.TrimSpace(text) != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": text})
		}
	}
	pos := 0
	for pos < len(content) {
		start := findRealThinkingStartTag(content, pos)
		if start == -1 {
			flushThinking()
			appendText(content[pos:])
			break
		}
		end := findRealThinkingEndTag(content, start+len(thinkingStartTag))
		if end == -1 {
			flushThinking()
			appendText(content[pos:])
			break
		}
		if text := content[pos:start]; strings.TrimSpace(text) != "" {
			flushThinking()
			appendText(text)
		}
		thinking := strings.TrimPrefix(content[start+len(thinkingStartTag):end], "\n")
		if strings.TrimSpace(thinking) != "" {
			_, _ = pendingThinking.WriteString(thinking)
		}
		pos = end + len(thinkingEndTag)
		if strings.HasPrefix(content[pos:], "\n\n") {
			pos += len("\n\n")
			flushThinking()
		}
	}
	flushThinking()
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": ""})
	}
	return blocks
}

func findRealThinkingStartTag(content string, from int) int {
	return findRealThinkingTag(content, thinkingStartTag, from, false)
}

func findRealThinkingEndTag(content string, from int) int {
	searchFrom := from
	for {
		pos := findRealThinkingTag(content, thinkingEndTag, searchFrom, true)
		if pos == -1 {
			return -1
		}
		after := pos + len(thinkingEndTag)
		if strings.HasPrefix(content[after:], "\n\n") || strings.TrimSpace(content[after:]) == "" {
			return pos
		}
		searchFrom = pos + 1
	}
}

func findStreamThinkingEndTagStrict(content string, from int) int {
	searchFrom := from
	for {
		pos := findRealThinkingTag(content, thinkingEndTag, searchFrom, true)
		if pos == -1 {
			return -1
		}
		after := pos + len(thinkingEndTag)
		if strings.HasPrefix(content[after:], "\n\n") {
			return pos
		}
		searchFrom = pos + 1
	}
}

func findStreamThinkingEndTagAtBufferEnd(content string, from int) int {
	searchFrom := from
	for {
		pos := findRealThinkingTag(content, thinkingEndTag, searchFrom, true)
		if pos == -1 {
			return -1
		}
		after := pos + len(thinkingEndTag)
		if strings.TrimSpace(content[after:]) == "" {
			return pos
		}
		searchFrom = pos + 1
	}
}

func safeThinkingStreamFlushLen(content string, keepBytes int) int {
	if keepBytes <= 0 || len(content) <= keepBytes {
		return 0
	}
	pos := len(content) - keepBytes
	for pos > 0 && !utf8.ValidString(content[:pos]) {
		pos--
	}
	for pos > 0 && !utf8.RuneStart(content[pos]) {
		pos--
	}
	return pos
}

func findRealThinkingTag(content, tag string, from int, allowEndBoundary bool) int {
	if from < 0 {
		from = 0
	}
	isStartTag := tag == thinkingStartTag
	searchFrom := from
	for searchFrom < len(content) {
		rel := strings.Index(content[searchFrom:], tag)
		if rel == -1 {
			return -1
		}
		pos := searchFrom + rel
		after := pos + len(tag)
		if !isThinkingTagQuoted(content, pos, after, isStartTag) &&
			!isInsideMarkdownFence(content, pos) &&
			!isLineBlockQuote(content, pos) &&
			(!allowEndBoundary || after <= len(content)) {
			return pos
		}
		searchFrom = pos + 1
	}
	return -1
}

func isThinkingTagQuoted(content string, start, after int, isStartTag bool) bool {
	if isStartTag && start > 0 && isThinkingQuoteChar(content[start-1]) {
		return true
	}
	return !isStartTag && after < len(content) && isThinkingQuoteChar(content[after])
}

func isThinkingQuoteChar(ch byte) bool {
	switch ch {
	case '`', '"', '\'', '\\':
		return true
	default:
		return false
	}
}

func isInsideMarkdownFence(content string, pos int) bool {
	inFence := false
	lineStart := 0
	for lineStart < pos {
		lineEnd := strings.IndexByte(content[lineStart:], '\n')
		if lineEnd == -1 {
			lineEnd = len(content)
		} else {
			lineEnd += lineStart
		}
		line := strings.TrimSpace(content[lineStart:lineEnd])
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
		}
		lineStart = lineEnd + 1
	}
	return inFence
}

func isLineBlockQuote(content string, pos int) bool {
	lineStart := strings.LastIndexByte(content[:pos], '\n') + 1
	return strings.HasPrefix(strings.TrimLeftFunc(content[lineStart:pos], unicode.IsSpace), ">")
}

func readEventStreamMessage(reader *bufio.Reader) (*eventStreamMessage, error) {
	prelude := make([]byte, 12)
	_, err := io.ReadFull(reader, prelude)
	if err != nil {
		return nil, err
	}
	totalLength := binary.BigEndian.Uint32(prelude[0:4])
	headersLength := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return nil, errors.New("kiro eventstream prelude CRC mismatch")
	}
	if totalLength < minFrameSize || totalLength > maxEventMsgSize {
		return nil, fmt.Errorf("invalid kiro eventstream frame length: %d", totalLength)
	}
	if headersLength > totalLength-16 {
		return nil, fmt.Errorf("invalid kiro eventstream headers length: %d", headersLength)
	}
	remaining := make([]byte, totalLength-12)
	if _, err := io.ReadFull(reader, remaining); err != nil {
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	messageCRC := binary.BigEndian.Uint32(remaining[len(remaining)-4:])
	h := crc32.NewIEEE()
	_, _ = h.Write(prelude)
	_, _ = h.Write(remaining[:len(remaining)-4])
	if h.Sum32() != messageCRC {
		return nil, errors.New("kiro eventstream message CRC mismatch")
	}
	msg := &eventStreamMessage{Payload: remaining[headersLength : len(remaining)-4]}
	if err := readEventStreamHeaders(remaining[:headersLength], msg); err != nil {
		return nil, err
	}
	msg.messageType = strings.ToLower(strings.TrimSpace(msg.messageType))
	switch msg.messageType {
	case "", "event":
		if msg.EventType == "" {
			return nil, errors.New("kiro eventstream frame omitted :event-type")
		}
		if msg.exceptionType != "" || msg.errorCode != "" || msg.errorMessage != "" {
			return nil, errors.New("kiro eventstream frame contains conflicting event and error headers")
		}
	case "exception":
		if msg.EventType != "" || msg.errorCode != "" {
			return nil, errors.New("kiro eventstream frame contains conflicting exception headers")
		}
	case "error":
		if msg.EventType != "" || msg.exceptionType != "" {
			return nil, errors.New("kiro eventstream frame contains conflicting error headers")
		}
	default:
		return nil, errors.New("kiro eventstream frame has an unsupported :message-type")
	}
	return msg, nil
}

func readEventStreamHeaders(headers []byte, msg *eventStreamMessage) error {
	offset := 0
	seen := make(map[string]struct{})
	for offset < len(headers) {
		nameLen := int(headers[offset])
		offset++
		if nameLen == 0 {
			return errors.New("invalid kiro eventstream empty header name")
		}
		if offset+nameLen > len(headers) {
			return errors.New("invalid kiro eventstream header name")
		}
		name := string(headers[offset : offset+nameLen])
		if !utf8.ValidString(name) {
			return errors.New("invalid kiro eventstream header name encoding")
		}
		offset += nameLen
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("duplicate kiro eventstream header %q", name)
		}
		seen[name] = struct{}{}
		if offset >= len(headers) {
			return errors.New("invalid kiro eventstream header type")
		}
		valueType := headers[offset]
		offset++
		if strings.HasPrefix(name, ":") && valueType != 7 {
			return fmt.Errorf("invalid kiro eventstream pseudo-header %q type %d", name, valueType)
		}
		if valueType == 7 {
			if offset+2 > len(headers) {
				return errors.New("invalid kiro eventstream string header length")
			}
			valueLen := int(binary.BigEndian.Uint16(headers[offset : offset+2]))
			offset += 2
			if offset+valueLen > len(headers) {
				return errors.New("invalid kiro eventstream string header value")
			}
			valueBytes := headers[offset : offset+valueLen]
			if !utf8.Valid(valueBytes) {
				return fmt.Errorf("kiro eventstream header %q has invalid UTF-8 value", name)
			}
			value := string(valueBytes)
			offset += valueLen
			switch name {
			case ":event-type":
				msg.EventType = value
			case ":message-type":
				msg.messageType = value
			case ":exception-type":
				msg.exceptionType = value
			case ":error-code":
				msg.errorCode = value
			case ":error-message":
				msg.errorMessage = value
			}
			continue
		}
		next, ok := skipHeaderValue(headers, offset, valueType)
		if !ok {
			return fmt.Errorf("invalid kiro eventstream header %q", name)
		}
		offset = next
	}
	return nil
}

func skipHeaderValue(headers []byte, offset int, valueType byte) (int, bool) {
	switch valueType {
	case 0, 1:
		return offset, true
	case 2:
		if offset+1 > len(headers) {
			return offset, false
		}
		return offset + 1, true
	case 3:
		if offset+2 > len(headers) {
			return offset, false
		}
		return offset + 2, true
	case 4:
		if offset+4 > len(headers) {
			return offset, false
		}
		return offset + 4, true
	case 5, 8:
		if offset+8 > len(headers) {
			return offset, false
		}
		return offset + 8, true
	case 6:
		if offset+2 > len(headers) {
			return offset, false
		}
		length := int(binary.BigEndian.Uint16(headers[offset : offset+2]))
		offset += 2
		if offset+length > len(headers) {
			return offset, false
		}
		return offset + length, true
	case 9:
		if offset+16 > len(headers) {
			return offset, false
		}
		return offset + 16, true
	default:
		return offset, false
	}
}

func processToolUseEvent(event map[string]any, currentTool *toolUseState) ([]KiroToolUse, *toolUseState, error) {
	tu := nestedEvent(event, "toolUseEvent")
	toolUseID := getString(tu, "toolUseId")
	name := getString(tu, "name")
	_, idPresent := tu["toolUseId"]
	_, namePresent := tu["name"]
	isStop, _ := tu["stop"].(bool)

	var inputFragment string
	var inputMap map[string]any
	if inputRaw, ok := tu["input"]; ok {
		switch v := inputRaw.(type) {
		case string:
			inputFragment = v
		case map[string]any:
			inputMap = v
		}
	}

	if currentTool == nil {
		if toolUseID == "" || name == "" {
			return nil, nil, errors.New("KIRO tool use fragment arrived without stable toolUseId/name")
		}
		currentTool = &toolUseState{ToolUseID: toolUseID, Name: name}
	} else {
		if idPresent && toolUseID != currentTool.ToolUseID {
			return nil, currentTool, fmt.Errorf("KIRO tool use fragment changed id from %q to %q", currentTool.ToolUseID, toolUseID)
		}
		if namePresent && name != currentTool.Name {
			return nil, currentTool, fmt.Errorf("KIRO tool use %q changed name from %q to %q", currentTool.ToolUseID, currentTool.Name, name)
		}
	}
	if currentTool != nil && inputFragment != "" {
		if len(inputFragment) > maxStreamingToolInputBytes-currentTool.InputBuffer.Len() {
			return nil, currentTool, fmt.Errorf("KIRO tool use %q exceeded the bounded input limit", currentTool.ToolUseID)
		}
		_, _ = currentTool.InputBuffer.WriteString(inputFragment)
	}
	if currentTool != nil && inputMap != nil {
		currentTool.InputBuffer.Reset()
		encoded, ok := marshalBoundedJSONObject(inputMap, maxStreamingToolInputBytes)
		if !ok {
			return nil, currentTool, fmt.Errorf("KIRO tool use %q exceeded the bounded input limit", currentTool.ToolUseID)
		}
		_, _ = currentTool.InputBuffer.WriteString(encoded)
	}
	if !isStop || currentTool == nil {
		return nil, currentTool, nil
	}
	tool := finalizeRawToolUse(currentTool.ToolUseID, currentTool.Name, currentTool.InputBuffer.String())
	if currentTool.Invalid || tool.IsTruncated {
		return nil, currentTool, fmt.Errorf("KIRO tool use %q ended with malformed input JSON", currentTool.ToolUseID)
	}
	return []KiroToolUse{tool}, nil, nil
}

func extractSemanticEvents(eventType string, event map[string]any, lastContentFragment *string) []kiroSemanticEvent {
	if event == nil {
		return nil
	}
	var out []kiroSemanticEvent

	switch eventType {
	case "assistantResponseEvent":
		assistant := nestedEvent(event, "assistantResponseEvent")
		if text := getString(assistant, "content"); text != "" {
			dup := lastContentFragment != nil && *lastContentFragment == text
			out = append(out, kiroSemanticEvent{
				Type:               kiroSemanticContent,
				Content:            text,
				IsDuplicateContent: dup,
			})
		} else if text := getString(event, "content"); text != "" {
			dup := lastContentFragment != nil && *lastContentFragment == text
			out = append(out, kiroSemanticEvent{
				Type:               kiroSemanticContent,
				Content:            text,
				IsDuplicateContent: dup,
			})
		}
		for _, tool := range readToolUses(assistant, event) {
			toolCopy := tool
			out = append(out, kiroSemanticEvent{
				Type:    kiroSemanticAssistantTU,
				ToolUse: &toolCopy,
			})
		}
	case "reasoningContentEvent":
		reasoning := nestedEvent(event, "reasoningContentEvent")
		text := getString(reasoning, "text")
		if text == "" {
			text = getString(event, "text")
		}
		if text != "" {
			out = append(out, kiroSemanticEvent{
				Type:      kiroSemanticReasoning,
				Reasoning: text,
			})
		}
	case "toolUseEvent":
		tu := nestedEvent(event, "toolUseEvent")
		toolUseID := getString(tu, "toolUseId")
		name := getString(tu, "name")
		isStop, _ := tu["stop"].(bool)
		inputSeen := false
		if inputRaw, ok := tu["input"]; ok {
			switch v := inputRaw.(type) {
			case string:
				inputSeen = true
				if toolUseID != "" && name != "" {
					out = append(out, kiroSemanticEvent{
						Type:      kiroSemanticToolUse,
						ToolUseID: toolUseID,
						ToolName:  name,
						ToolInput: v,
						ToolStop:  isStop,
					})
				} else if toolUseID != "" {
					out = append(out, kiroSemanticEvent{
						Type:      kiroSemanticToolInput,
						ToolUseID: toolUseID,
						ToolName:  name,
						ToolInput: v,
					})
				}
			case map[string]any:
				inputSeen = true
				if toolUseID != "" && name != "" {
					out = append(out, kiroSemanticEvent{
						Type:         kiroSemanticToolUse,
						ToolUseID:    toolUseID,
						ToolName:     name,
						ToolInputMap: v,
						ToolStop:     isStop,
					})
				} else if toolUseID != "" {
					out = append(out, kiroSemanticEvent{
						Type:         kiroSemanticToolInput,
						ToolUseID:    toolUseID,
						ToolName:     name,
						ToolInputMap: v,
					})
				}
			}
		}
		if !inputSeen && toolUseID != "" && name != "" {
			out = append(out, kiroSemanticEvent{
				Type:      kiroSemanticToolUse,
				ToolUseID: toolUseID,
				ToolName:  name,
			})
		}
		if isStop {
			out = append(out, kiroSemanticEvent{
				Type:      kiroSemanticToolStop,
				ToolUseID: toolUseID,
				ToolName:  name,
				ToolStop:  true,
			})
		}
	case "messageMetadataEvent", "metadataEvent", "supplementaryWebLinksEvent", "usageEvent", "messageStopEvent", "message_stop", "meteringEvent":
		out = append(out, kiroSemanticEvent{
			Type:            kiroSemanticUsage,
			SourceEventType: eventType,
			RawEvent:        event,
		})
	default:
		out = append(out, kiroSemanticEvent{
			Type:            kiroSemanticUsage,
			SourceEventType: eventType,
			RawEvent:        event,
		})
	}

	return out
}

func marshalBoundedJSONObject(input map[string]any, maxBytes int) (string, bool) {
	if input == nil || maxBytes <= 0 {
		return "", false
	}
	size, ok := boundedJSONEncodedSize(input, maxBytes, 0)
	if !ok || size > maxBytes {
		return "", false
	}
	var buf bytes.Buffer
	buf.Grow(size + 1)
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(input); err != nil {
		return "", false
	}
	encoded := buf.Bytes()
	if len(encoded) == 0 || encoded[len(encoded)-1] != '\n' {
		return "", false
	}
	encoded = encoded[:len(encoded)-1]
	if len(encoded) != size || len(encoded) > maxBytes {
		return "", false
	}
	return string(encoded), true
}

func boundedJSONEncodedSize(value any, limit, depth int) (int, bool) {
	if limit < 0 || depth > maxStreamingToolJSONDepth {
		return 0, false
	}
	add := func(total, amount int) (int, bool) {
		if amount < 0 || total > limit-amount {
			return 0, false
		}
		return total + amount, true
	}
	switch v := value.(type) {
	case nil:
		return 4, limit >= 4
	case bool:
		if v {
			return 4, limit >= 4
		}
		return 5, limit >= 5
	case string:
		return boundedJSONStringEncodedSize(v, limit)
	case json.Number:
		if len(v) > limit {
			return 0, false
		}
		encoded, err := json.Marshal(v)
		if err != nil || len(encoded) > limit {
			return 0, false
		}
		return len(encoded), true
	case map[string]any:
		total := 2
		if total > limit {
			return 0, false
		}
		index := 0
		for key, item := range v {
			if index > 0 {
				var ok bool
				total, ok = add(total, 1)
				if !ok {
					return 0, false
				}
			}
			keySize, ok := boundedJSONStringEncodedSize(key, limit-total)
			if !ok {
				return 0, false
			}
			total, ok = add(total, keySize+1)
			if !ok {
				return 0, false
			}
			itemSize, ok := boundedJSONEncodedSize(item, limit-total, depth+1)
			if !ok {
				return 0, false
			}
			total, ok = add(total, itemSize)
			if !ok {
				return 0, false
			}
			index++
		}
		return total, true
	case []any:
		total := 2
		if total > limit {
			return 0, false
		}
		for i, item := range v {
			if i > 0 {
				var ok bool
				total, ok = add(total, 1)
				if !ok {
					return 0, false
				}
			}
			itemSize, ok := boundedJSONEncodedSize(item, limit-total, depth+1)
			if !ok {
				return 0, false
			}
			total, ok = add(total, itemSize)
			if !ok {
				return 0, false
			}
		}
		return total, true
	default:
		encoded, err := json.Marshal(v)
		if err != nil || len(encoded) > limit {
			return 0, false
		}
		return len(encoded), true
	}
}

func boundedJSONStringEncodedSize(value string, limit int) (int, bool) {
	total := 2
	if total > limit {
		return 0, false
	}
	for i := 0; i < len(value); {
		ch := value[i]
		amount := 1
		if ch < utf8.RuneSelf {
			switch ch {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				amount = 2
			default:
				if ch < 0x20 {
					amount = 6
				}
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(value[i:])
			if r == utf8.RuneError && size == 1 {
				amount = 6
			} else if r == '\u2028' || r == '\u2029' {
				amount = 6
			} else {
				amount = size
			}
			i += size
		}
		if total > limit-amount {
			return 0, false
		}
		total += amount
	}
	return total, true
}

func normalizeStreamingToolInput(name, raw string) (string, map[string]any, bool) {
	normalized := strings.TrimSpace(raw)
	if normalized == "" {
		if hasToolRequirements(name) {
			return "", nil, false
		}
		return "{}", map[string]any{}, true
	}
	var ok bool
	normalized, ok = escapeControlCharsInStringsBounded(normalized, maxStreamingToolInputBytes)
	if !ok {
		return "", nil, false
	}
	normalized = removeTrailingCommasOutsideStrings(normalized)
	decoder := json.NewDecoder(strings.NewReader(normalized))
	decoder.UseNumber()
	var input map[string]any
	if err := decoder.Decode(&input); err != nil || input == nil {
		return "", nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", nil, false
	}
	if hasMissingRequiredFields(name, input) {
		return "", nil, false
	}
	encoded, ok := marshalBoundedJSONObject(input, maxStreamingToolInputBytes)
	if !ok {
		return "", nil, false
	}
	return encoded, input, true
}

func repairJSON(input string) string {
	str := strings.TrimSpace(input)
	if str == "" {
		return "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(str), &parsed); err == nil {
		return str
	}
	str = escapeControlCharsInStrings(str)
	str = removeTrailingCommasOutsideStrings(str)
	openBraces, openBrackets, inString := jsonBalance(str)
	if inString {
		str += `"`
		openBraces, openBrackets, _ = jsonBalance(str)
	}
	if openBraces > 0 {
		str += strings.Repeat("}", openBraces)
	}
	if openBrackets > 0 {
		str += strings.Repeat("]", openBrackets)
	}
	if err := json.Unmarshal([]byte(str), &parsed); err != nil {
		return strings.TrimSpace(input)
	}
	return str
}

func escapeControlCharsInStrings(input string) string {
	result, _ := escapeControlCharsInStringsBounded(input, 0)
	return result
}

func escapeControlCharsInStringsBounded(input string, maxBytes int) (string, bool) {
	var out strings.Builder
	out.Grow(len(input))
	writeString := func(value string) bool {
		if maxBytes > 0 && len(value) > maxBytes-out.Len() {
			return false
		}
		_, _ = out.WriteString(value)
		return true
	}
	writeByte := func(ch byte) bool {
		if maxBytes > 0 && out.Len() >= maxBytes {
			return false
		}
		_ = out.WriteByte(ch)
		return true
	}
	writeEscapedControl := func(ch byte) bool {
		switch ch {
		case '\n':
			return writeString("\\n")
		case '\r':
			return writeString("\\r")
		case '\t':
			return writeString("\\t")
		default:
			const hex = "0123456789abcdef"
			return writeString("\\u00" + string([]byte{hex[ch>>4], hex[ch&0x0f]}))
		}
	}
	inString := false
	escape := false
	for i := 0; i < len(input); i++ {
		ch := input[i]
		if escape {
			if inString && ch < 0x20 {
				if !writeByte('\\') || !writeEscapedControl(ch) {
					return "", false
				}
			} else {
				if !writeByte(ch) {
					return "", false
				}
			}
			escape = false
			continue
		}
		if ch == '\\' {
			if !writeByte(ch) {
				return "", false
			}
			escape = true
			continue
		}
		if ch == '"' {
			inString = !inString
			if !writeByte(ch) {
				return "", false
			}
			continue
		}
		if inString && ch < 0x20 {
			if !writeEscapedControl(ch) {
				return "", false
			}
			continue
		}
		if !writeByte(ch) {
			return "", false
		}
	}
	return out.String(), true
}

func removeTrailingCommasOutsideStrings(input string) string {
	var out strings.Builder
	out.Grow(len(input))
	inString := false
	escape := false
	for i := 0; i < len(input); i++ {
		ch := input[i]
		if inString {
			_ = out.WriteByte(ch)
			if escape {
				escape = false
				continue
			}
			switch ch {
			case '\\':
				escape = true
			case '"':
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			_ = out.WriteByte(ch)
			continue
		}
		if ch == ',' {
			next := i + 1
			for next < len(input) {
				switch input[next] {
				case ' ', '\t', '\n', '\r':
					next++
					continue
				}
				break
			}
			if next < len(input) && (input[next] == '}' || input[next] == ']') {
				continue
			}
		}
		_ = out.WriteByte(ch)
	}
	return out.String()
}

func jsonBalance(input string) (openBraces int, openBrackets int, inString bool) {
	escape := false
	for i := 0; i < len(input); i++ {
		ch := input[i]
		if escape {
			escape = false
			continue
		}
		if ch == '\\' {
			escape = true
			continue
		}
		if ch == '"' {
			inString = !inString
			continue
		}
		if inString {
			continue
		}
		switch ch {
		case '{':
			openBraces++
		case '}':
			openBraces--
		case '[':
			openBrackets++
		case ']':
			openBrackets--
		}
	}
	return openBraces, openBrackets, inString
}

func finalizeRawToolUse(toolUseID, name, rawInput string) KiroToolUse {
	tool := KiroToolUse{
		ToolUseID: toolUseID,
		Name:      normalizeResponseToolName(name),
		Input:     map[string]any{},
	}
	rawInput = strings.TrimSpace(rawInput)
	tool.TruncatedRaw = rawInput
	decoded := false
	repaired := repairJSON(rawInput)
	if strings.TrimSpace(repaired) != "" {
		decoder := json.NewDecoder(strings.NewReader(repaired))
		decoder.UseNumber()
		var input map[string]any
		if err := decoder.Decode(&input); err == nil && input != nil {
			var trailing any
			if err := decoder.Decode(&trailing); err == io.EOF {
				tool.Input = input
				decoded = true
			}
		}
	}
	tool.IsTruncated = !decoded || isTruncatedToolUse(tool.Name, rawInput, tool.Input)
	return tool
}

func finalizeStructuredToolUse(toolUseID, name string, input map[string]any) KiroToolUse {
	if input == nil {
		input = map[string]any{}
	}
	tool := KiroToolUse{
		ToolUseID: toolUseID,
		Name:      normalizeResponseToolName(name),
		Input:     input,
	}
	tool.IsTruncated = hasMissingRequiredFields(tool.Name, tool.Input)
	return tool
}

func normalizeResponseToolName(name string) string {
	name = strings.TrimSpace(name)
	if name == "web_search" {
		return "remote_web_search"
	}
	return name
}

func isEmittableToolUse(tool KiroToolUse) bool {
	return !tool.IsTruncated && strings.TrimSpace(tool.ToolUseID) != "" && strings.TrimSpace(tool.Name) != ""
}

func hasUsableToolUses(toolUses []KiroToolUse) bool {
	for _, tool := range toolUses {
		if isEmittableToolUse(tool) {
			return true
		}
	}
	return false
}

func deduplicateToolUses(toolUses []KiroToolUse) []KiroToolUse {
	seenIDs := make(map[string]bool)
	seenContent := make(map[[sha256.Size]byte]bool)
	out := make([]KiroToolUse, 0, len(toolUses))
	for _, tool := range toolUses {
		if tool.ToolUseID != "" {
			if seenIDs[tool.ToolUseID] {
				continue
			}
			seenIDs[tool.ToolUseID] = true
		}
		digest, ok := toolUseContentDigest(tool)
		if ok && seenContent[digest] {
			continue
		}
		if ok {
			seenContent[digest] = true
		}
		out = append(out, tool)
	}
	return out
}

func toolUseContentDigest(tool KiroToolUse) ([sha256.Size]byte, bool) {
	name := strings.TrimSpace(tool.Name)
	if name == "" {
		return [sha256.Size]byte{}, false
	}
	inputJSON, ok := marshalBoundedJSONObject(tool.Input, maxStreamingToolInputBytes)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	return toolUseContentDigestFromJSON(name, inputJSON)
}

func toolUseContentDigestFromJSON(name, inputJSON string) ([sha256.Size]byte, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return [sha256.Size]byte{}, false
	}
	hash := sha256.New()
	_, _ = io.WriteString(hash, name)
	_, _ = hash.Write([]byte{0})
	_, _ = io.WriteString(hash, inputJSON)
	var digest [sha256.Size]byte
	copy(digest[:], hash.Sum(nil))
	return digest, true
}

func drainEmbeddedToolText(text string) (cleanText string, toolUses []KiroToolUse, pending string) {
	complete, pending := splitCompleteEmbeddedToolText(text)
	if strings.TrimSpace(complete) == "" {
		return complete, nil, pending
	}
	cleanText, toolUses = parseEmbeddedToolCalls(complete)
	return cleanText, deduplicateToolUses(toolUses), pending
}

func splitCompleteEmbeddedToolText(text string) (complete string, pending string) {
	searchFrom := 0
	for {
		idx := strings.Index(text[searchFrom:], embeddedToolCallPrefix)
		if idx == -1 {
			return text, ""
		}
		idx += searchFrom
		_, _, end, ok := parseEmbeddedToolCallAt(text, idx)
		if !ok {
			if plausibleIncompleteEmbeddedToolCall(text[idx:]) {
				return text[:idx], text[idx:]
			}
			searchFrom = idx + len(embeddedToolCallPrefix)
			continue
		}
		searchFrom = end
	}
}

func plausibleIncompleteEmbeddedToolCall(text string) bool {
	if !strings.HasPrefix(text, embeddedToolCallPrefix) {
		return false
	}
	rest := text[len(embeddedToolCallPrefix):]
	const argsMarker = " with args:"
	marker := strings.Index(rest, argsMarker)
	if marker < 0 {
		return len(rest) <= kiroMaxToolNameLen+len(argsMarker)
	}
	name := strings.TrimSpace(rest[:marker])
	if name == "" || len(name) > kiroMaxToolNameLen {
		return false
	}
	afterMarker := strings.TrimLeft(rest[marker+len(argsMarker):], " \t\n")
	return afterMarker == "" || afterMarker[0] == '{'
}

type embeddedToolPendingScan struct {
	active   bool
	complete bool
	pos      int
	examined int
	depth    int
	inString bool
	escape   bool
}

func (s *embeddedToolPendingScan) reset() { *s = embeddedToolPendingScan{} }

func (s *embeddedToolPendingScan) start(text string) {
	s.reset()
	if !embeddedToolJSONStarted(text) {
		return
	}
	rest := text[len(embeddedToolCallPrefix):]
	const argsMarker = " with args:"
	marker := strings.Index(rest, argsMarker)
	if marker < 0 {
		return
	}
	jsonStart := len(embeddedToolCallPrefix) + marker + len(argsMarker)
	for jsonStart < len(text) && (text[jsonStart] == ' ' || text[jsonStart] == '\t' || text[jsonStart] == '\n') {
		jsonStart++
	}
	if jsonStart >= len(text) || text[jsonStart] != '{' {
		return
	}
	s.active = true
	s.pos = jsonStart
	s.advance(text)
}

func (s *embeddedToolPendingScan) advance(text string) bool {
	if !s.active || s.complete {
		return s.complete
	}
	for s.pos < len(text) {
		ch := text[s.pos]
		s.pos++
		s.examined++
		if s.escape {
			s.escape = false
			continue
		}
		if s.inString {
			switch ch {
			case '\\':
				s.escape = true
			case '"':
				s.inString = false
			}
			continue
		}
		if ch == '"' {
			s.inString = true
			continue
		}
		if s.depth == 0 && ch == ']' {
			s.complete = true
			return true
		}
		switch ch {
		case '{', '[':
			s.depth++
		case '}', ']':
			if s.depth > 0 {
				s.depth--
			}
		}
	}
	return false
}

func embeddedToolJSONStarted(text string) bool {
	if !strings.HasPrefix(text, embeddedToolCallPrefix) {
		return false
	}
	rest := text[len(embeddedToolCallPrefix):]
	const argsMarker = " with args:"
	marker := strings.Index(rest, argsMarker)
	if marker < 0 {
		return false
	}
	name := strings.TrimSpace(rest[:marker])
	if name == "" || len(name) > kiroMaxToolNameLen {
		return false
	}
	afterMarker := strings.TrimLeft(rest[marker+len(argsMarker):], " \t\n")
	return strings.HasPrefix(afterMarker, "{")
}

func parseEmbeddedToolCalls(text string) (string, []KiroToolUse) {
	if !strings.Contains(text, embeddedToolCallPrefix) {
		return text, nil
	}
	var (
		builder  strings.Builder
		toolUses []KiroToolUse
		index    int
	)
	for index < len(text) {
		start := strings.Index(text[index:], embeddedToolCallPrefix)
		if start == -1 {
			_, _ = builder.WriteString(text[index:])
			break
		}
		start += index
		_, _ = builder.WriteString(text[index:start])
		tool, _, end, ok := parseEmbeddedToolCallAt(text, start)
		if !ok {
			_, _ = builder.WriteString(text[start:])
			break
		}
		toolUses = append(toolUses, tool)
		index = end
	}
	return builder.String(), toolUses
}

func parseEmbeddedToolCallAt(text string, start int) (KiroToolUse, int, int, bool) {
	if start < 0 || start >= len(text) || !strings.HasPrefix(text[start:], embeddedToolCallPrefix) {
		return KiroToolUse{}, 0, 0, false
	}
	pos := start + len(embeddedToolCallPrefix)
	argsMarker := " with args:"
	argsIndex := strings.Index(text[pos:], argsMarker)
	if argsIndex == -1 {
		return KiroToolUse{}, 0, 0, false
	}
	argsIndex += pos
	toolName := strings.TrimSpace(text[pos:argsIndex])
	if toolName == "" || len(toolName) > kiroMaxToolNameLen {
		return KiroToolUse{}, 0, 0, false
	}
	jsonStart := argsIndex + len(argsMarker)
	for jsonStart < len(text) && (text[jsonStart] == ' ' || text[jsonStart] == '\t' || text[jsonStart] == '\n') {
		jsonStart++
	}
	if jsonStart >= len(text) || text[jsonStart] != '{' {
		return KiroToolUse{}, 0, 0, false
	}
	jsonEnd := findMatchingJSONBracket(text, jsonStart)
	if jsonEnd == -1 {
		return KiroToolUse{}, 0, 0, false
	}
	end := jsonEnd + 1
	for end < len(text) && text[end] != ']' {
		end++
	}
	if end >= len(text) {
		return KiroToolUse{}, 0, 0, false
	}
	rawJSON := text[jsonStart : jsonEnd+1]
	tool := finalizeRawToolUse("toolu_"+GenerateToolUseID(), toolName, rawJSON)
	if tool.IsTruncated {
		return KiroToolUse{}, 0, 0, false
	}
	return tool, start, end + 1, true
}

func findMatchingJSONBracket(text string, start int) int {
	depth := 0
	inString := false
	escape := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if escape {
			escape = false
			continue
		}
		if ch == '\\' {
			escape = true
			continue
		}
		if ch == '"' {
			inString = !inString
			continue
		}
		if inString {
			continue
		}
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isTruncatedToolUse(name, rawInput string, input map[string]any) bool {
	rawInput = strings.TrimSpace(rawInput)
	if rawInput == "" {
		return hasToolRequirements(name)
	}
	if looksLikeTruncatedJSON(rawInput) {
		return true
	}
	return hasMissingRequiredFields(name, input)
}

func looksLikeTruncatedJSON(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw[0] != '{' {
		return false
	}
	openBraces, openBrackets, inString := jsonBalance(raw)
	if openBraces > 0 || openBrackets > 0 || inString {
		return true
	}
	last := raw[len(raw)-1]
	return last == ':' || last == ','
}

func hasToolRequirements(name string) bool {
	_, ok := requiredToolFields[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

func hasMissingRequiredFields(name string, input map[string]any) bool {
	groups, ok := requiredToolFields[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return false
	}
	for _, group := range groups {
		matched := false
		for _, candidate := range group {
			if _, exists := input[candidate]; exists {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

func updateUsageFromEvent(usage *Usage, eventType string, event map[string]any) error {
	if usage == nil {
		return nil
	}
	meta := nestedEvent(event, eventType)
	if len(meta) == 0 {
		meta = event
	}
	if tokenUsage, ok := meta["tokenUsage"].(map[string]any); ok {
		if value, present := readKiroTokenField(tokenUsage, "uncachedInputTokens"); present {
			usage.InputTokens = value
			usage.upstreamInputTokensPresent = true
		}
		if value, present := readKiroTokenField(tokenUsage, "outputTokens"); present {
			usage.OutputTokens = value
			usage.upstreamOutputTokensPresent = true
		}
		if value, present := readKiroTokenField(tokenUsage, "totalTokens"); present {
			usage.TotalTokens = value
			usage.upstreamTotalTokensPresent = true
		}
		if value, present := readKiroTokenField(tokenUsage, "cacheReadInputTokens"); present {
			usage.CacheReadInputTokens = value
			usage.upstreamCacheReadTokensPresent = true
		}
		if value, present := readKiroTokenField(tokenUsage, "cacheWriteInputTokens"); present {
			usage.CacheCreationInputTokens = value
			usage.upstreamCacheWriteTokensPresent = true
		}
		updateKiroCreditsFromMap(usage, tokenUsage)
	}
	updateKiroCreditsFromMap(usage, event)
	updateKiroCreditsFromMap(usage, meta)
	if !usage.upstreamInputTokensPresent {
		if value, present := readKiroFlatTokenField(meta, event, "inputTokens"); present {
			usage.InputTokens = value
			usage.upstreamInputTokensPresent = true
		}
	}
	if !usage.upstreamOutputTokensPresent {
		if value, present := readKiroFlatTokenField(meta, event, "outputTokens"); present {
			usage.OutputTokens = value
			usage.upstreamOutputTokensPresent = true
		}
	}
	if !usage.upstreamTotalTokensPresent {
		if value, present := readKiroFlatTokenField(meta, event, "totalTokens"); present {
			usage.TotalTokens = value
			usage.upstreamTotalTokensPresent = true
		}
	}
	if eventType == "meteringEvent" {
		if value, ok := toPositiveFiniteFloat(meta["usage"]); ok {
			if err := addKiroCreditsChecked(usage, value); err != nil {
				return err
			}
		} else if value, ok := toPositiveFiniteFloat(event["usage"]); ok {
			if err := addKiroCreditsChecked(usage, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func addKiroCreditsChecked(usage *Usage, value float64) error {
	if usage == nil {
		return nil
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 ||
		math.IsNaN(usage.KiroCredits) || math.IsInf(usage.KiroCredits, 0) || usage.KiroCredits < 0 {
		return errors.New("KIRO credit usage must remain finite and non-negative")
	}
	total := usage.KiroCredits + value
	if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 {
		return errors.New("KIRO accumulated credit usage overflowed")
	}
	usage.KiroCredits = total
	return nil
}

func readToolUses(primary, fallback map[string]any) []KiroToolUse {
	var raw []any
	if value, ok := primary["toolUses"].([]any); ok {
		raw = value
	} else if value, ok := fallback["toolUses"].([]any); ok {
		raw = value
	}
	if len(raw) == 0 {
		return nil
	}
	out := make([]KiroToolUse, 0, len(raw))
	for _, item := range raw {
		tool, ok := item.(map[string]any)
		if !ok {
			continue
		}
		input, ok := tool["input"].(map[string]any)
		if !ok || input == nil {
			continue
		}
		out = append(out, finalizeStructuredToolUse(getString(tool, "toolUseId"), getString(tool, "name"), input))
	}
	return out
}

func nestedEvent(event map[string]any, key string) map[string]any {
	if nested, ok := event[key].(map[string]any); ok {
		return nested
	}
	return event
}

func getString(m map[string]any, key string) string {
	if value, ok := m[key].(string); ok {
		return value
	}
	return ""
}

func readStopReason(m map[string]any) string {
	if stop := getString(m, "stop_reason"); stop != "" {
		return stop
	}
	return getString(m, "stopReason")
}

func readKiroTokenField(values map[string]any, key string) (int, bool) {
	raw, exists := values[key]
	if !exists {
		return 0, false
	}
	maxInt := uint64(^uint(0) >> 1)
	switch value := raw.(type) {
	case float64:
		upperExclusive := math.Exp2(strconv.IntSize - 1)
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value >= upperExclusive || math.Trunc(value) != value {
			return 0, false
		}
		return int(value), true
	case int:
		return value, value >= 0
	case int64:
		if value < 0 || uint64(value) > maxInt {
			return 0, false
		}
		return int(value), true
	case json.Number:
		parsed, err := value.Int64()
		if err != nil || parsed < 0 || uint64(parsed) > maxInt {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

func readKiroFlatTokenField(primary, fallback map[string]any, key string) (int, bool) {
	if value, present := readKiroTokenField(primary, key); present {
		return value, true
	}
	return readKiroTokenField(fallback, key)
}

var kiroCreditUsageFieldNames = [...]string{
	"kiroCredits",
	"credits",
	"creditsUsed",
	"creditUsage",
	"consumedCredits",
}

func updateKiroCreditsFromMap(usage *Usage, values map[string]any) {
	if usage == nil || len(values) == 0 {
		return
	}
	for _, field := range kiroCreditUsageFieldNames {
		value, ok := toPositiveFiniteFloat(values[field])
		if !ok {
			continue
		}
		usage.KiroCredits = value
		return
	}
}

func toPositiveFiniteFloat(value any) (float64, bool) {
	var out float64
	switch v := value.(type) {
	case float64:
		out = v
	case float32:
		out = float64(v)
	case int:
		out = float64(v)
	case int64:
		out = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		out = parsed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		out = parsed
	default:
		return 0, false
	}
	if math.IsNaN(out) || math.IsInf(out, 0) || out <= 0 {
		return 0, false
	}
	return out, true
}

func upstreamPromptTokenTotal(usage Usage) (int, bool) {
	if usage.hasUpstreamCacheUsage() {
		inputTokens := 0
		if usage.upstreamInputTokensPresent {
			inputTokens = usage.InputTokens
		}
		if total, ok := addKiroTokenBuckets(inputTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens); ok {
			return total, true
		}
	}
	if usage.upstreamTotalTokensPresent && usage.upstreamOutputTokensPresent && usage.TotalTokens >= usage.OutputTokens {
		return usage.TotalTokens - usage.OutputTokens, true
	}
	if usage.upstreamInputTokensPresent {
		return usage.InputTokens, true
	}
	return 0, false
}

func addKiroTokenBuckets(values ...int) (int, bool) {
	maxInt := int(^uint(0) >> 1)
	total := 0
	for _, value := range values {
		if value < 0 || value > maxInt-total {
			return 0, false
		}
		total += value
	}
	return total, true
}

func resolveKiroUsage(usage Usage, fallbackInputTokens int) Usage {
	promptTotal, hasPromptTotal := upstreamPromptTokenTotal(usage)
	switch {
	case hasPromptTotal && usage.hasUpstreamCacheUsage():
		// Explicit upstream cache categories are already partitioned and win.
		if !usage.upstreamInputTokensPresent {
			usage.InputTokens = 0
		}
		usage.inputTokensResolved = true
	case hasPromptTotal:
		usage.InputTokens = promptTotal
		usage.inputTokensResolved = true
	case fallbackInputTokens > 0:
		usage.InputTokens = fallbackInputTokens
		usage.inputTokensResolved = true
		promptTotal = fallbackInputTokens
		hasPromptTotal = true
	}

	if hasPromptTotal {
		if total, ok := addKiroTokenBuckets(promptTotal, usage.OutputTokens); ok {
			usage.TotalTokens = total
		}
	}
	return usage
}

func scaleKiroUsageBucket(tokens, targetTotal, sourceTotal int) int {
	if tokens <= 0 || targetTotal <= 0 || sourceTotal <= 0 {
		return 0
	}
	return int(math.Round(float64(tokens) * float64(targetTotal) / float64(sourceTotal)))
}

func mergeKiroCacheEmulationUsage(base Usage, simulated *Usage) Usage {
	if simulated == nil {
		return base
	}
	if base.hasUpstreamCacheUsage() {
		if total, ok := addKiroTokenBuckets(
			base.InputTokens, base.CacheReadInputTokens, base.CacheCreationInputTokens, base.OutputTokens,
		); ok {
			base.TotalTokens = total
		}
		return base
	}

	promptTotal, ok := upstreamPromptTokenTotal(base)
	if !ok && base.InputTokens > 0 {
		promptTotal, ok = base.InputTokens, true
	}
	sourceTotal, sourceTotalOK := addKiroTokenBuckets(
		simulated.InputTokens, simulated.CacheReadInputTokens, simulated.CacheCreationInputTokens,
	)
	if !sourceTotalOK {
		return base
	}
	if !ok {
		promptTotal = sourceTotal
	}
	if promptTotal < 0 || sourceTotal <= 0 {
		return base
	}

	readTokens := scaleKiroUsageBucket(simulated.CacheReadInputTokens, promptTotal, sourceTotal)
	creationTokens := scaleKiroUsageBucket(simulated.CacheCreationInputTokens, promptTotal, sourceTotal)
	partitionTotal, partitionTotalOK := addKiroTokenBuckets(readTokens, creationTokens)
	if !partitionTotalOK {
		return base
	}
	if overflow := partitionTotal - promptTotal; overflow > 0 {
		reduceCreation := min(overflow, creationTokens)
		creationTokens -= reduceCreation
		readTokens = max(readTokens-(overflow-reduceCreation), 0)
	}

	base.InputTokens = promptTotal - readTokens - creationTokens
	base.inputTokensResolved = true
	base.CacheReadInputTokens = readTokens
	base.CacheCreationInputTokens = creationTokens
	base.CacheCreation5mInputTokens = scaleKiroUsageBucket(
		simulated.CacheCreation5mInputTokens, creationTokens, simulated.CacheCreationInputTokens,
	)
	base.CacheCreation1hInputTokens = scaleKiroUsageBucket(
		simulated.CacheCreation1hInputTokens, creationTokens, simulated.CacheCreationInputTokens,
	)
	creationTTLTotal, creationTTLTotalOK := addKiroTokenBuckets(
		base.CacheCreation5mInputTokens, base.CacheCreation1hInputTokens,
	)
	if !creationTTLTotalOK {
		base.CacheCreation5mInputTokens = 0
		base.CacheCreation1hInputTokens = 0
	} else if overflow := creationTTLTotal - creationTokens; overflow > 0 {
		reduceOneHour := min(overflow, base.CacheCreation1hInputTokens)
		base.CacheCreation1hInputTokens -= reduceOneHour
		base.CacheCreation5mInputTokens = max(base.CacheCreation5mInputTokens-(overflow-reduceOneHour), 0)
	}
	if total, ok := addKiroTokenBuckets(promptTotal, base.OutputTokens); ok {
		base.TotalTokens = total
	}
	return base
}

func addKiroCacheUsageFields(usageMap map[string]any, usage Usage) {
	if usage.CacheCreationInputTokens > 0 {
		usageMap["cache_creation_input_tokens"] = usage.CacheCreationInputTokens
	}
	if usage.CacheReadInputTokens > 0 {
		usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}
	if usage.CacheCreation5mInputTokens > 0 || usage.CacheCreation1hInputTokens > 0 {
		usageMap["cache_creation"] = map[string]any{
			"ephemeral_5m_input_tokens": usage.CacheCreation5mInputTokens,
			"ephemeral_1h_input_tokens": usage.CacheCreation1hInputTokens,
		}
	}
}
