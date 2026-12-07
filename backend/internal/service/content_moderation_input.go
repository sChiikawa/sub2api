package service

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	"github.com/tidwall/gjson"
)

func ExtractContentModerationText(protocol string, body []byte) string {
	return ExtractContentModerationInput(protocol, body).Text
}

// ExtractContentModerationConversation returns the user and assistant turns in
// order. System prompts are omitted. Semantic moderation does not use this text.
func ExtractContentModerationConversation(protocol string, body []byte) string {
	return extractContentModerationConversation(protocol, body, false)
}

// ExtractContentModerationBlockConversation keeps the system prompt and every
// user prompt for an interception record. Tool payloads stay omitted.
func ExtractContentModerationBlockConversation(protocol string, body []byte) string {
	return extractContentModerationConversation(protocol, body, true)
}

func extractContentModerationConversation(protocol string, body []byte, includeSystem bool) string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ""
	}
	var turns []conversationTurn
	if includeSystem {
		collectTopLevelSystemPrompts(protocol, body, &turns)
	}
	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		collectMessageConversation(gjson.GetBytes(body, "messages"), &turns, includeSystem)
	case ContentModerationProtocolOpenAIChat:
		collectMessageConversation(gjson.GetBytes(body, "messages"), &turns, includeSystem)
	case ContentModerationProtocolOpenAIResponses:
		collectResponsesConversation(gjson.GetBytes(body, "input"), &turns, includeSystem)
	case ContentModerationProtocolGemini:
		collectGeminiConversation(gjson.GetBytes(body, "contents"), &turns, includeSystem)
	case ContentModerationProtocolOpenAIImages:
		appendConversationTurn(&turns, "user", gjson.GetBytes(body, "prompt").String())
	case ContentModerationProtocolTypeSafeSystemOne:
		return ""
	default:
		collectResponsesConversation(gjson.GetBytes(body, "input"), &turns, includeSystem)
		if !conversationHasUserTurn(turns) {
			collectMessageConversation(gjson.GetBytes(body, "messages"), &turns, includeSystem)
		}
		if !conversationHasUserTurn(turns) {
			collectGeminiConversation(gjson.GetBytes(body, "contents"), &turns, includeSystem)
		}
	}
	return formatConversationTurns(turns)
}

func conversationHasUserTurn(turns []conversationTurn) bool {
	for _, turn := range turns {
		if turn.role == "user" {
			return true
		}
	}
	return false
}

func collectTopLevelSystemPrompts(protocol string, body []byte, turns *[]conversationTurn) {
	root := gjson.ParseBytes(body)
	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		appendStructuredPrompt(turns, "system", root.Get("system"), true)
	case ContentModerationProtocolGemini:
		appendStructuredPrompt(turns, "system", firstExisting(root, "systemInstruction", "system_instruction"), true)
	case ContentModerationProtocolOpenAIResponses:
		appendStructuredPrompt(turns, "instructions", root.Get("instructions"), true)
	case ContentModerationProtocolOpenAIChat, ContentModerationProtocolOpenAIImages, ContentModerationProtocolTypeSafeSystemOne:
	default:
		appendStructuredPrompt(turns, "instructions", root.Get("instructions"), true)
		appendStructuredPrompt(turns, "system", root.Get("system"), true)
		appendStructuredPrompt(turns, "system", firstExisting(root, "systemInstruction", "system_instruction"), true)
	}
}

func firstExisting(root gjson.Result, keys ...string) gjson.Result {
	for _, key := range keys {
		if value := root.Get(key); value.Exists() {
			return value
		}
	}
	return gjson.Result{}
}

func appendStructuredPrompt(turns *[]conversationTurn, role string, value gjson.Result, includeSystem bool) {
	if !value.Exists() {
		return
	}
	var parts []string
	if value.IsObject() && (value.Get("parts").IsArray()) {
		value.Get("parts").ForEach(func(_, part gjson.Result) bool {
			appendConversationPiece(&parts, part.Get("text").String(), includeSystem)
			return true
		})
	} else {
		collectConversationText(value, &parts, includeSystem)
	}
	appendConversationTurn(turns, role, strings.Join(parts, "\n"))
}

type conversationTurn struct {
	role string
	text string
}

func collectMessageConversation(messages gjson.Result, turns *[]conversationTurn, includeSystem bool) {
	if !messages.IsArray() {
		return
	}
	messages.ForEach(func(_, message gjson.Result) bool {
		role, ok := conversationRole(message.Get("role").String(), includeSystem)
		if !ok {
			return true
		}
		appendConversationTurn(turns, role, conversationItemText(message, includeSystem))
		return true
	})
}

func collectResponsesConversation(input gjson.Result, turns *[]conversationTurn, includeSystem bool) {
	switch {
	case !input.Exists():
		return
	case input.Type == gjson.String:
		appendConversationTurn(turns, "user", input.String())
	case input.IsArray():
		input.ForEach(func(_, item gjson.Result) bool {
			collectResponsesConversationItem(item, turns, includeSystem)
			return true
		})
	case input.IsObject():
		collectResponsesConversationItem(input, turns, includeSystem)
	}
}

func collectResponsesConversationItem(item gjson.Result, turns *[]conversationTurn, includeSystem bool) {
	role, ok := conversationRole(item.Get("role").String(), includeSystem)
	if !ok {
		if strings.TrimSpace(item.Get("role").String()) != "" {
			return
		}
		typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
		if typ != "" && typ != "message" && typ != "input_text" && typ != "text" {
			return
		}
		if conversationItemText(item, includeSystem) == "" {
			return
		}
		role = "user"
	}
	appendConversationTurn(turns, role, conversationItemText(item, includeSystem))
}

func collectGeminiConversation(contents gjson.Result, turns *[]conversationTurn, includeSystem bool) {
	if !contents.IsArray() {
		return
	}
	contents.ForEach(func(_, content gjson.Result) bool {
		role, ok := conversationRole(content.Get("role").String(), includeSystem)
		if !ok {
			return true
		}
		var parts []string
		if arr := content.Get("parts"); arr.IsArray() {
			arr.ForEach(func(_, part gjson.Result) bool {
				appendConversationPiece(&parts, part.Get("text").String(), includeSystem)
				return true
			})
		}
		appendConversationTurn(turns, role, strings.Join(parts, "\n"))
		return true
	})
}

func conversationRole(role string, includeSystem bool) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		return "user", true
	case "assistant", "model":
		return "assistant", true
	case "system":
		if includeSystem {
			return "system", true
		}
	case "developer":
		if includeSystem {
			return "developer", true
		}
	}
	return "", false
}

func conversationItemText(item gjson.Result, includeSystem bool) string {
	var parts []string
	if content := item.Get("content"); content.Exists() {
		collectConversationText(content, &parts, includeSystem)
	} else {
		collectConversationText(item, &parts, includeSystem)
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func collectConversationText(value gjson.Result, parts *[]string, includeSystem bool) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		appendConversationPiece(parts, value.String(), includeSystem)
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collectConversationText(item, parts, includeSystem)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "", "text", "input_text", "output_text", "message":
			if value.Get("text").Exists() {
				appendConversationPiece(parts, value.Get("text").String(), includeSystem)
			}
			if value.Get("content").Exists() {
				collectConversationText(value.Get("content"), parts, includeSystem)
			}
		}
	}
}

func appendConversationPiece(parts *[]string, text string, includeSystem bool) {
	text = strings.TrimSpace(text)
	if text == "" || (!includeSystem && strings.Contains(text, "<system-reminder>")) {
		return
	}
	*parts = append(*parts, text)
}

func appendConversationTurn(turns *[]conversationTurn, role, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	*turns = append(*turns, conversationTurn{role: role, text: text})
}

func formatConversationTurns(turns []conversationTurn) string {
	if len(turns) == 0 {
		return ""
	}
	var b strings.Builder
	for i, turn := range turns {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(turn.role)
		b.WriteString(":\n")
		b.WriteString(turn.text)
	}
	return b.String()
}

func ExtractContentModerationInput(protocol string, body []byte) ContentModerationInput {
	return extractContentModerationInput(protocol, body, true, false)
}

// Keyword checks share semantic moderation's current-user boundaries, but must
// inspect client-supplied reminder blocks as ordinary user text.
func extractContentModerationKeywordText(protocol string, body []byte) string {
	return extractContentModerationInput(protocol, body, false, false).Text
}

type moderationTextCollector struct {
	filterReminders bool
	keywordParts    *[]string
}

func extractContentModerationInput(protocol string, body []byte, filterReminders, recovered bool) ContentModerationInput {
	return extractContentModerationInputCore(protocol, body, filterReminders, true, nil, recovered)
}

// extractContentModerationInputFast 单次遍历请求体，同时产出语义审核输入（过滤 <system-reminder>）与本地关键词文本（保留 <system-reminder>）。
func extractContentModerationInputFast(protocol string, body []byte, includeKeywords, includeImages bool, recoveredContext ...bool) (ContentModerationInput, string) {
	recovered := len(recoveredContext) > 0 && recoveredContext[0]
	var kwParts []string
	var kwPtr *[]string
	if includeKeywords {
		kwPtr = &kwParts
	}
	content := extractContentModerationInputCore(protocol, body, true, includeImages, kwPtr, recovered)
	return content, normalizeContentModerationText(strings.Join(kwParts, "\n"))
}

func extractContentModerationInputCore(protocol string, body []byte, filterReminders, includeImages bool, keywordParts *[]string, recovered bool) ContentModerationInput {
	collector := moderationTextCollector{filterReminders: filterReminders, keywordParts: keywordParts}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ContentModerationInput{}
	}
	var parts []string
	var images []string
	var imagesPtr *[]string
	if includeImages {
		imagesPtr = &images
	}
	switch protocol {
	case ContentModerationProtocolAnthropicMessages:
		collector.collectLastAnthropicUserMessage(gjson.GetBytes(body, "messages"), &parts, imagesPtr)
	case ContentModerationProtocolOpenAIChat:
		collector.collectLastRoleMessage(gjson.GetBytes(body, "messages"), "user", &parts, imagesPtr)
	case ContentModerationProtocolOpenAIResponses:
		if recovered {
			// A rebuilt task can end in a gateway-authored historical user
			// marker. Audit its recovered context, not only that final marker.
			collector.collectRecoveredResponsesValue(gjson.GetBytes(body, "instructions"), &parts, imagesPtr)
			collector.collectRecoveredResponsesValue(gjson.GetBytes(body, "input"), &parts, imagesPtr)
		} else {
			collector.collectLastResponsesInput(gjson.GetBytes(body, "input"), &parts, imagesPtr)
		}
	case ContentModerationProtocolGemini:
		collector.collectLastGeminiContent(gjson.GetBytes(body, "contents"), &parts, imagesPtr)
	case ContentModerationProtocolOpenAIImages:
		collector.addModerationText(&parts, gjson.GetBytes(body, "prompt").String())
		collector.collectContentValue(gjson.GetBytes(body, "images"), &parts, imagesPtr)
	case ContentModerationProtocolTypeSafeSystemOne:
		// System One carries no client-harness reminder blocks, so a literal
		// <system-reminder> is ordinary user text and must never be skipped.
		moderationTextCollector{keywordParts: keywordParts}.collectSystemOneInput(body, &parts)
	default:
		collector.collectLastResponsesInput(gjson.GetBytes(body, "input"), &parts, imagesPtr)
		collector.collectLastRoleMessage(gjson.GetBytes(body, "messages"), "user", &parts, imagesPtr)
		collector.collectLastGeminiContent(gjson.GetBytes(body, "contents"), &parts, imagesPtr)
	}
	out := ContentModerationInput{
		Text:   normalizeContentModerationText(strings.Join(parts, "\n")),
		Images: normalizeModerationImages(images),
	}
	if filterReminders {
		out.Normalize()
	}
	return out
}

// Only the server-owned recovered-context provenance enables this traversal.
// Read supported plaintext and images without interpreting opaque fields or
// changing the request sent to the provider. Ordinary requests retain their
// current-user boundary.
func (collector moderationTextCollector) collectRecoveredResponsesValue(value gjson.Result, parts *[]string, images *[]string) {
	if value.IsArray() {
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectRecoveredResponsesValue(item, parts, images)
			return true
		})
		return
	}
	if value.IsObject() {
		switch value.Get("type").String() {
		case "function_call_output", "custom_tool_call_output":
			collector.collectRecoveredResponsesValue(value.Get("output"), parts, images)
			return
		case "output_text", "summary_text":
			collector.addModerationText(parts, value.Get("text").String())
			return
		}
		if content := value.Get("content"); content.Exists() {
			collector.collectRecoveredResponsesValue(content, parts, images)
			return
		}
	}
	collector.collectContentValue(value, parts, images)
}

// collectSystemOneInput moderates every client-controlled text of a System One
// request: question IDs, every question field except the validated type,
// unknown top-level extension fields, and the evaluated state. Object keys are
// sent to Jev as part of the JSON, so they are moderated like values.
func (collector moderationTextCollector) collectSystemOneInput(body []byte, parts *[]string) {
	root := gjson.ParseBytes(body)
	questions := root.Get("questions")
	if !questions.IsObject() {
		collector.collectSystemOneText(questions, parts)
	}
	questions.ForEach(func(id, question gjson.Result) bool {
		collector.addModerationText(parts, id.String())
		if !question.IsObject() {
			collector.collectSystemOneText(question, parts)
			return true
		}
		question.ForEach(func(field, value gjson.Result) bool {
			switch field.String() {
			case "type":
				return true
			case "instructions", "criteria":
			default:
				collector.addModerationText(parts, field.String())
			}
			collector.collectSystemOneText(value, parts)
			return true
		})
		return true
	})
	root.ForEach(func(field, value gjson.Result) bool {
		switch field.String() {
		case "model", "stream", "state", "questions":
			return true
		}
		collector.addModerationText(parts, field.String())
		collector.collectSystemOneText(value, parts)
		return true
	})
	collector.collectSystemOneText(root.Get("state"), parts)
}

func (collector moderationTextCollector) collectSystemOneText(value gjson.Result, parts *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, child gjson.Result) bool {
			collector.collectSystemOneText(child, parts)
			return true
		})
	case value.IsObject():
		value.ForEach(func(key, child gjson.Result) bool {
			collector.addModerationText(parts, key.String())
			collector.collectSystemOneText(child, parts)
			return true
		})
	}
}

func lastJSONArrayElement(arr gjson.Result) (gjson.Result, bool) {
	var last gjson.Result
	var found bool
	arr.ForEach(func(_, item gjson.Result) bool {
		last = item
		found = true
		return true
	})
	return last, found
}

func (collector moderationTextCollector) collectLastRoleMessage(messages gjson.Result, role string, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	last, ok := lastJSONArrayElement(messages)
	if !ok {
		return
	}
	if strings.ToLower(strings.TrimSpace(last.Get("role").String())) != role {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	sub.collectContentValue(last.Get("content"), &candidate, candidateImagesPtr)
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectLastAnthropicUserMessage(messages gjson.Result, parts *[]string, images *[]string) {
	if !messages.IsArray() {
		return
	}
	// Anthropic requests may append a system message after the user turn. It
	// does not represent a new model/tool turn, so retain the latest user
	// content while continuing to reject assistant/tool-ended loops.
	var lastNonSystem gjson.Result
	var lastRole string
	var found bool
	messages.ForEach(func(_, item gjson.Result) bool {
		r := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
		if r == "system" {
			return true
		}
		lastNonSystem = item
		lastRole = r
		found = true
		return true
	})
	if !found || lastRole != "user" {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	sub.collectAnthropicUserContentValue(lastNonSystem.Get("content"), &candidate, candidateImagesPtr)
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectAnthropicUserContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		raw := value.String()
		if !collector.filterReminders || !isAnthropicSystemReminderText(raw) {
			collector.addModerationText(parts, raw)
		} else if collector.keywordParts != nil {
			collector.addKeywordOnlyText(raw)
		}
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectAnthropicUserContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		switch typ {
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				raw := value.Get("text").String()
				if !collector.filterReminders || !isAnthropicSystemReminderText(raw) {
					collector.addModerationText(parts, raw)
				} else if collector.keywordParts != nil {
					collector.addKeywordOnlyText(raw)
				}
			}
			if value.Get("content").Exists() {
				collector.collectAnthropicUserContentValue(value.Get("content"), parts, images)
			}
		case "image_url", "input_image", "image":
			collector.collectContentValue(value, parts, images)
		}
	}
}

func isAnthropicSystemReminderText(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>")
}

func (collector moderationTextCollector) collectLastResponsesInput(input gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !input.Exists():
		return
	case input.Type == gjson.String:
		collector.addModerationText(parts, input.String())
	case input.IsArray():
		array := input.Array()
		if len(array) == 0 {
			return
		}
		// Agent turns commonly end in a tool result or an assistant item.
		// Keep the latest readable user input and the tool outputs that follow
		// it, rather than treating a non-user tail as an empty request. Delta
		// requests may contain only tool outputs, which still need auditing.
		start := 0
		for i := len(array) - 1; i >= 0; i-- {
			if collector.isResponsesUserTextItem(array[i]) {
				start = i
				break
			}
		}
		for _, item := range array[start:] {
			collector.collectResponsesAuditItem(item, parts, images)
		}
	case input.IsObject():
		collector.collectResponsesAuditItem(input, parts, images)
	}
}

func (collector moderationTextCollector) collectResponsesAuditItem(item gjson.Result, parts *[]string, images *[]string) {
	switch item.Get("type").String() {
	case "function_call_output", "custom_tool_call_output":
		collector.collectContentValue(item.Get("output"), parts, images)
		return
	}
	if collector.isResponsesUserTextItem(item) {
		collector.collectContentValue(item.Get("content"), parts, images)
		if item.Get("type").String() == "input_text" || item.Get("text").Exists() {
			collector.collectContentValue(item, parts, images)
		}
	}
}

func (collector moderationTextCollector) isResponsesUserTextItem(item gjson.Result) bool {
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if role == "user" {
		return collector.responseItemHasModerationText(item)
	}
	if role != "" {
		return false
	}
	return collector.responseItemHasModerationText(item)
}

func (collector moderationTextCollector) responseItemHasModerationText(item gjson.Result) bool {
	collector.keywordParts = nil
	collector.filterReminders = false
	var parts []string
	var images []string
	collector.collectContentValue(item.Get("content"), &parts, &images)
	if item.Get("type").String() == "input_text" || item.Get("text").Exists() {
		collector.collectContentValue(item, &parts, &images)
	}
	return normalizeContentModerationText(strings.Join(parts, "\n")) != "" || len(images) > 0
}

func (collector moderationTextCollector) collectLastGeminiContent(contents gjson.Result, parts *[]string, images *[]string) {
	if !contents.IsArray() {
		return
	}
	last, ok := lastJSONArrayElement(contents)
	if !ok {
		return
	}
	role := strings.ToLower(strings.TrimSpace(last.Get("role").String()))
	if role != "" && role != "user" {
		return
	}
	var candidate []string
	var candidateKeywords []string
	var candidateImages []string
	sub := moderationTextCollector{filterReminders: collector.filterReminders}
	if collector.keywordParts != nil {
		sub.keywordParts = &candidateKeywords
	}
	var candidateImagesPtr *[]string
	if images != nil {
		candidateImagesPtr = &candidateImages
	}
	if arr := last.Get("parts"); arr.IsArray() {
		arr.ForEach(func(_, part gjson.Result) bool {
			sub.addModerationText(&candidate, part.Get("text").String())
			if candidateImagesPtr != nil {
				addGeminiModerationImage(candidateImagesPtr, part)
			}
			return true
		})
	}
	hasText := normalizeContentModerationText(strings.Join(candidate, "\n")) != "" ||
		(len(candidateKeywords) > 0 && normalizeContentModerationText(strings.Join(candidateKeywords, "\n")) != "")
	if !hasText && len(candidateImages) == 0 {
		return
	}
	*parts = append(*parts, candidate...)
	if collector.keywordParts != nil && len(candidateKeywords) > 0 {
		*collector.keywordParts = append(*collector.keywordParts, candidateKeywords...)
	}
	if images != nil {
		*images = append(*images, candidateImages...)
	}
}

func (collector moderationTextCollector) collectContentValue(value gjson.Result, parts *[]string, images *[]string) {
	switch {
	case !value.Exists():
		return
	case value.Type == gjson.String:
		collector.addModerationText(parts, value.String())
	case value.IsArray():
		value.ForEach(func(_, item gjson.Result) bool {
			collector.collectContentValue(item, parts, images)
			return true
		})
	case value.IsObject():
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		if images != nil {
			addModerationImage(images, value.Get("image_url.url").String())
			addModerationImage(images, value.Get("image_url").String())
			addModerationImage(images, value.Get("url").String())
			// Anthropic URL image sources ({"type":"url","url":...}) are forwarded
			// upstream as-is, so they must be moderated like any other image URL.
			addModerationImage(images, value.Get("source.url").String())
			addModerationImageData(images, value.Get("source.media_type").String(), value.Get("source.data").String())
			addModerationImageData(images, value.Get("source.mediaType").String(), value.Get("source.data").String())
			addModerationImageData(images, value.Get("media_type").String(), value.Get("data").String())
			addModerationImageData(images, value.Get("mime_type").String(), value.Get("data").String())
			addModerationImageData(images, value.Get("mimeType").String(), value.Get("data").String())
			addModerationImage(images, value.Get("source.data").String())
			addModerationImage(images, value.Get("data").String())
			addModerationImage(images, value.Get("base64").String())
		}
		switch typ {
		case "", "text", "input_text", "message":
			if value.Get("text").Exists() {
				collector.addModerationText(parts, value.Get("text").String())
			}
			if value.Get("content").Exists() {
				collector.collectContentValue(value.Get("content"), parts, images)
			}
		case "image_url", "input_image", "image":
		}
	}
}

func addGeminiModerationImage(images *[]string, part gjson.Result) {
	if inlineData := part.Get("inline_data"); inlineData.IsObject() {
		mimeType := strings.TrimSpace(inlineData.Get("mime_type").String())
		data := strings.TrimSpace(inlineData.Get("data").String())
		if mimeType != "" && data != "" {
			addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
		}
	}
	if inlineData := part.Get("inlineData"); inlineData.IsObject() {
		mimeType := strings.TrimSpace(inlineData.Get("mimeType").String())
		data := strings.TrimSpace(inlineData.Get("data").String())
		if mimeType != "" && data != "" {
			addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
		}
	}
	addModerationImage(images, part.Get("file_data.file_uri").String())
	addModerationImage(images, part.Get("fileData.fileUri").String())
}

func addModerationImageData(images *[]string, mimeType string, data string) {
	mimeType = strings.TrimSpace(mimeType)
	data = strings.TrimSpace(data)
	if mimeType == "" || data == "" {
		return
	}
	addModerationImage(images, fmt.Sprintf("data:%s;base64,%s", mimeType, data))
}

func addModerationImage(images *[]string, image string) {
	image = strings.TrimSpace(image)
	if image == "" {
		return
	}
	if strings.HasPrefix(image, "data:") || strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") {
		*images = append(*images, image)
	}
}

func normalizeModerationImages(images []string) []string {
	out := make([]string, 0, len(images))
	seen := make(map[string]struct{}, len(images))
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" {
			continue
		}
		if _, ok := seen[image]; ok {
			continue
		}
		seen[image] = struct{}{}
		out = append(out, image)
	}
	return out
}

func limitContentModerationImages(images []string) []string {
	if len(images) <= maxContentModerationInputImages {
		return images
	}
	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(images))))
	if err != nil {
		return images[:maxContentModerationInputImages]
	}
	return []string{images[int(idx.Int64())]}
}

func (collector moderationTextCollector) addKeywordOnlyText(text string) {
	if collector.keywordParts == nil {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	*collector.keywordParts = append(*collector.keywordParts, text)
}

func (collector moderationTextCollector) addModerationText(parts *[]string, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if collector.keywordParts != nil {
		*collector.keywordParts = append(*collector.keywordParts, text)
	}
	if collector.filterReminders && strings.Contains(text, "<system-reminder>") {
		return
	}
	*parts = append(*parts, text)
}

func normalizeContentModerationText(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}
