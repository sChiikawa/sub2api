package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func normalizeSIWCBody(body []byte) ([]byte, error) {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_INVALID_REQUEST", "Invalid Responses request")
	}
	// This route has no server-side conversation storage or hosted tool_search.
	// prompt_cache_key / prompt_cache_retention / prompt_cache_options stay:
	// they are the official Responses prompt-cache identity, not stored state.
	for _, key := range []string{"background", "conversation", "previous_response_id", "max_output_tokens", "max_completion_tokens", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "client_metadata"} {
		delete(payload, key)
	}
	payload["store"] = false
	payload["stream"] = true
	if text, ok := payload["input"].(string); ok {
		payload["input"] = []any{map[string]any{"type": "message", "role": "user", "content": text}}
	}
	if payload["input"] == nil {
		payload["input"] = []any{}
	}
	if items, ok := payload["input"].([]any); ok {
		kept := make([]any, 0, len(items))
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				if item["type"] == "configuration_update" {
					if update, ok := item["reasoning"].(map[string]any); ok {
						if effort, ok := update["effort"].(string); ok && effort != "" {
							reasoning, _ := payload["reasoning"].(map[string]any)
							if reasoning == nil {
								reasoning = map[string]any{}
							}
							reasoning["effort"] = effort
							payload["reasoning"] = reasoning
						}
					}
					continue
				}
				if item["type"] == "agent_message" {
					if converted := siwcMessageFromAgentMessage(item); converted != nil {
						kept = append(kept, converted)
					}
					continue
				}
				if item["role"] == "system" {
					item["role"] = "developer"
				}
			}
			kept = append(kept, raw)
		}
		payload["input"] = kept
	}
	if tools, ok := payload["tools"].([]any); ok {
		var local []any
		grouped := make([]any, 0, len(tools))
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				return nil, errors.New("invalid SIWC tool declaration")
			}
			switch tool["type"] {
			case "function", "custom":
				local = append(local, tool)
			case "namespace":
				children, _ := tool["tools"].([]any)
				for _, child := range children {
					entry, ok := child.(map[string]any)
					if !ok || (entry["type"] != "function" && entry["type"] != "custom") {
						return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC namespaces support function/custom tools")
					}
				}
				ensureSIWCNamespaceDescription(tool)
				grouped = append(grouped, tool)
			case "web_search", "web_search_preview":
				grouped = append(grouped, tool)
			default:
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC does not support this hosted tool; select Codex or use function/custom tools")
			}
		}
		if len(local) > 0 {
			merged := false
			for _, raw := range grouped {
				if namespace, ok := raw.(map[string]any); ok && namespace["type"] == "namespace" && namespace["name"] == "functions" {
					children, _ := namespace["tools"].([]any)
					namespace["tools"] = append(children, local...)
					merged = true
					break
				}
			}
			if !merged {
				namespace := map[string]any{"type": "namespace", "name": "functions", "tools": local}
				ensureSIWCNamespaceDescription(namespace)
				grouped = append(grouped, namespace)
			}
		}
		payload["tools"] = grouped
	}
	return json.Marshal(payload)
}

// SIWC rejects agent_message. Codex uses that item to pass a task between
// agents; the readable text, images and files are rewritten as a user message.
func siwcMessageFromAgentMessage(item map[string]any) map[string]any {
	content := siwcAgentMessageContent(item["content"])
	if len(content) == 0 {
		return nil
	}
	return map[string]any{"type": "message", "role": "user", "content": content}
}

func siwcAgentMessageContent(raw any) []any {
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return nil
		}
		return []any{map[string]any{"type": "input_text", "text": value}}
	case []any:
		kept := make([]any, 0, len(value))
		for _, part := range value {
			entry, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch entry["type"] {
			case "input_text", "text", "output_text":
				text, _ := entry["text"].(string)
				if strings.TrimSpace(text) == "" {
					continue
				}
				kept = append(kept, map[string]any{"type": "input_text", "text": text})
			case "encrypted_content":
				// Custom providers store the task body here in plaintext. SIWC
				// cannot decrypt Codex ciphertext, but a text part is accepted.
				text, _ := entry["encrypted_content"].(string)
				if strings.TrimSpace(text) == "" {
					continue
				}
				kept = append(kept, map[string]any{"type": "input_text", "text": text})
			case "input_image", "input_file":
				kept = append(kept, entry)
			}
		}
		return kept
	default:
		return nil
	}
}

// The Responses API rejects a namespace that has no description
// ("Missing required parameter: 'tools[N].description'").
func ensureSIWCNamespaceDescription(namespace map[string]any) {
	if text, _ := namespace["description"].(string); strings.TrimSpace(text) != "" {
		return
	}
	name, _ := namespace["name"].(string)
	namespace["description"] = "Tools in the " + name + " namespace."
}

func (s *OpenAIGatewayService) buildSIWCRequest(ctx context.Context, c *gin.Context, body []byte, token string) (*http.Request, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses; compact and other endpoints are unavailable")
	}
	if token == "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_AUTH_REQUIRED", "Authorize SIWC for this account first")
	}
	normalized, err := normalizeSIWCBody(body)
	if err != nil {
		return nil, err
	}
	account := codexAccountIdentitySource(c, nil)
	seed := siwcClientSessionSeed(c)
	if seed == "" {
		seed = strings.TrimSpace(gjson.GetBytes(normalized, "prompt_cache_key").String())
	}
	sessionID := ""
	if seed != "" {
		isolated := isolateOpenAIUpstreamSessionID(getAPIKeyIDFromContext(c), account, seed)
		sessionID = generateSessionUUID(isolated)
		normalized, err = sjson.SetBytes(normalized, "prompt_cache_key", isolated)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(normalized))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req = withSIWCRequestIdentity(req, sessionID)
	applySIWCRequestHeaders(req)
	return req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI)), nil
}

func (s *OpenAIGatewayService) forwardSIWC(ctx context.Context, c *gin.Context, account *Account, body []byte, start time.Time) (*OpenAIForwardResult, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses only")
	}
	reqModel := gjson.GetBytes(body, "model").String()
	mapped := normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, reqModel, ""))
	upstream, err := sjson.SetBytes(body, "model", mapped)
	if err != nil {
		return nil, err
	}
	// Validate before acquiring tokens. Preserve the downstream stream preference;
	// the shared parser converts the upstream SSE terminal response to JSON.
	if _, err = normalizeSIWCBody(upstream); err != nil {
		return nil, err
	}
	// Acquire before token lookup so a request-triggered SIWC refresh and the
	// inference share one exit until the response is consumed or canceled.
	proxyCtx, releaseProxy, err := s.beginOpenAIRequestProxy(ctx, c, account)
	if err != nil {
		return nil, err
	}
	defer releaseProxy()
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	return s.forwardOpenAIPassthrough(withOpenAITransportMode(proxyCtx, "siwc"), c, account, body, upstream, reqModel, false, extractOpenAIReasoningEffortFromBody(body, reqModel), gjson.GetBytes(body, "stream").Bool(), start)
}
