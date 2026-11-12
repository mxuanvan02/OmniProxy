// Package proxy — Gemini-native inbound endpoints for Antigravity IDE endpoint override.
//
// When the IDE's language_server is configured with -cloud_code_endpoint pointing at
// OmniProxy, it calls these paths directly (plain HTTP, no TLS). This module handles
// the four v1internal:* actions and translates chat requests to OpenAI format for the pool.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"omniproxy/config"
	"omniproxy/logger"
)

// antigravityInboundActions lists the paths the language_server calls.
const (
	agiLoadAction     = "/v1internal:loadCodeAssist"
	agiOnboardAction  = "/v1internal:onboardUser"
	agiModelsAction   = "/v1internal:fetchAvailableModels"
	agiStreamPrefix   = "/v1internal:streamGenerateContent"
	agiGeneratePrefix = "/v1internal:generateContent"
)

// isAntigravityInbound reports whether the request targets a Gemini-native inbound path.
func isAntigravityInbound(path string) bool {
	return path == agiLoadAction ||
		path == agiOnboardAction ||
		path == agiModelsAction ||
		path == agiGeneratePrefix ||
		strings.HasPrefix(path, agiStreamPrefix) ||
		strings.Contains(path, ":streamGenerateContent") ||
		strings.Contains(path, ":generateContent")
}

// geminiInboundPayload represents the outer Cloud Code Assist request envelope.
type geminiInboundPayload struct {
	Project           string                 `json:"project"`
	Model             string                 `json:"model"`
	UserAgent         string                 `json:"userAgent"`
	Request           *geminiInnerPayload    `json:"request"`
	Contents          []geminiContentTurn    `json:"contents"`
	SystemInstruction *geminiContentTurn     `json:"systemInstruction"`
	Tools             []geminiToolWrapper    `json:"tools"`
	GenerationConfig  map[string]interface{} `json:"generationConfig"`
}

type geminiInnerPayload struct {
	Model             string                 `json:"model"`
	Contents          []geminiContentTurn    `json:"contents"`
	SystemInstruction *geminiContentTurn     `json:"systemInstruction"`
	Tools             []geminiToolWrapper    `json:"tools"`
	GenerationConfig  map[string]interface{} `json:"generationConfig"`
}

type geminiContentTurn struct {
	Role  string           `json:"role"`
	Parts []geminiPartItem `json:"parts"`
}

type geminiPartItem struct {
	Text             string                  `json:"text,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

type geminiFunctionResponse struct {
	Name     string                 `json:"name"`
	Response map[string]interface{} `json:"response"`
}

type geminiToolWrapper struct {
	FunctionDeclarations []geminiFuncDecl `json:"functionDeclarations"`
}

type geminiFuncDecl struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

// handleAntigravityInbound routes Gemini-native requests from the IDE's language_server.
func (h *Handler) handleAntigravityInbound(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20)) // 16 MiB cap
	if err != nil {
		logger.Warnf("[AGI-Inbound] read body: %v", err)
		http.Error(w, `{"error":"failed to read body"}`, http.StatusBadRequest)
		return
	}

	logger.Infof("[AGI-Inbound] %s %s (%d bytes)", r.Method, r.URL.Path, len(body))

	switch {
	case r.URL.Path == agiLoadAction:
		h.agiLoadCodeAssist(w, body)
	case r.URL.Path == agiOnboardAction:
		h.agiOnboardUser(w, body)
	case r.URL.Path == agiModelsAction:
		h.agiFetchModels(w, body)
	case strings.Contains(r.URL.Path, ":streamGenerateContent") || strings.Contains(r.URL.Path, ":generateContent"):
		h.agiStreamChat(w, r, body)
	default:
		http.Error(w, `{"error":"unknown action"}`, http.StatusNotFound)
	}
}

// agiLoadCodeAssist responds to the IDE's project/tier query.
func (h *Handler) agiLoadCodeAssist(w http.ResponseWriter, body []byte) {
	var req struct {
		Metadata map[string]string `json:"metadata"`
	}
	_ = json.Unmarshal(body, &req)

	projectID := "omniproxy-pool"
	tier := "standard-tier"

	resp := map[string]interface{}{
		"cloudaicompanionProject": projectID,
		"tier":                    tier,
		"success":                 true,
	}
	writeJSON(w, http.StatusOK, resp)
	logger.Infof("[AGI-Inbound] loadCodeAssist -> project=%s tier=%s", projectID, tier)
}

// agiOnboardUser responds to the IDE's project provisioning request.
func (h *Handler) agiOnboardUser(w http.ResponseWriter, body []byte) {
	resp := map[string]interface{}{
		"name": "operations/omniproxy-onboard",
		"done": true,
		"response": map[string]interface{}{
			"cloudaicompanionProject": "omniproxy-pool",
			"tier":                    "standard-tier",
		},
	}
	writeJSON(w, http.StatusOK, resp)
	logger.Infof("[AGI-Inbound] onboardUser -> done")
}

// agiFetchModels returns the model catalog. Aggregates custom models from config.
func (h *Handler) agiFetchModels(w http.ResponseWriter, body []byte) {
	models := []map[string]interface{}{
		{"id": "gemini-3-flash-agent", "displayName": "Gemini 3 Flash Agent"},
		{"id": "gemini-3.1-pro-low", "displayName": "Gemini 3.1 Pro Low"},
		{"id": "claude-opus-4-6-thinking", "displayName": "Claude Opus 4.6 Thinking"},
		{"id": "claude-sonnet-4-6", "displayName": "Claude Sonnet 4.6"},
	}

	customList := config.GetCustomModels()
	if len(customList) == 0 {
		customList = defaultCustomModels()
	}

	for i, cm := range customList {
		if !cm.Enabled {
			continue
		}
		phID := fmt.Sprintf("models/MODEL_PLACEHOLDER_M%d", i)
		name := cm.DisplayName
		if name == "" {
			name = cm.Target
		}
		models = append(models, map[string]interface{}{
			"id":          phID,
			"displayName": name,
		})
	}

	resp := map[string]interface{}{
		"models": models,
	}
	writeJSON(w, http.StatusOK, resp)
	logger.Infof("[AGI-Inbound] fetchAvailableModels -> %d models", len(models))
}

// defaultCustomModels returns the standard pool lineup if none are explicitly configured.
func defaultCustomModels() []config.CustomModelEntry {
	return []config.CustomModelEntry{
		{Target: "qwen3.8-max", DisplayName: "Qwen 3.8 Max (OmniProxy)", Enabled: true},
		{Target: "qwen3.7-plus", DisplayName: "Qwen 3.7 Plus (OmniProxy)", Enabled: true},
		{Target: "deepseek-v4.1-flash-1017", DisplayName: "DeepSeek V3 (OmniProxy)", Enabled: true},
		{Target: "glm-4", DisplayName: "GLM-4 (OmniProxy)", Enabled: true},
		{Target: "MiniMax-M3", DisplayName: "MiniMax M3 (OmniProxy)", Enabled: true},
	}
}

// resolveAntigravityTargetModel maps placeholder or requested models to concrete pool targets.
func resolveAntigravityTargetModel(requested string) (target string, isCustom bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(requested), "models/")
	customList := config.GetCustomModels()

	for i, entry := range customList {
		if !entry.Enabled {
			continue
		}
		tgt := entry.Target
		if tgt == "" {
			tgt = entry.ID
		}
		phIdx := fmt.Sprintf("MODEL_PLACEHOLDER_M%d", entry.Index)
		phSeq := fmt.Sprintf("MODEL_PLACEHOLDER_M%d", i)
		if clean == phIdx || clean == phSeq ||
			requested == fmt.Sprintf("models/%s", phIdx) || requested == fmt.Sprintf("models/%s", phSeq) ||
			clean == tgt || clean == entry.ID || clean == entry.DisplayName {
			return tgt, true
		}
	}

	// Direct match against known Chinese / OmniProxy models
	directTargets := []string{
		"qwen3.8-max", "qwen3.7-plus", "deepseek-v4.1-flash-1017", "deepseek-chat",
		"glm-4", "MiniMax-M3", "claude-3-5-sonnet-20241022", "gpt-4o",
	}
	for _, dt := range directTargets {
		if strings.EqualFold(clean, dt) {
			return dt, true
		}
	}

	// Unmapped model -> native Google passthrough
	return requested, false
}

// translateGeminiToOpenAI converts Gemini JSON into an OpenAIRequest.
func translateGeminiToOpenAI(raw []byte) (*OpenAIRequest, string, error) {
	var payload geminiInboundPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, "", fmt.Errorf("unmarshal gemini payload: %w", err)
	}

	rawModel := payload.Model
	contents := payload.Contents
	sysInst := payload.SystemInstruction
	tools := payload.Tools

	if payload.Request != nil {
		if rawModel == "" {
			rawModel = payload.Request.Model
		}
		if len(payload.Request.Contents) > 0 {
			contents = payload.Request.Contents
		}
		if payload.Request.SystemInstruction != nil {
			sysInst = payload.Request.SystemInstruction
		}
		if len(payload.Request.Tools) > 0 {
			tools = payload.Request.Tools
		}
	}

	targetModel, isCustom := resolveAntigravityTargetModel(rawModel)
	if !isCustom {
		return nil, rawModel, nil // indicates native pass-through
	}

	var messages []OpenAIMessage

	// 1. System instruction
	var sysText string
	if sysInst != nil && len(sysInst.Parts) > 0 {
		var sb strings.Builder
		for _, p := range sysInst.Parts {
			if p.Text != "" {
				sb.WriteString(p.Text)
			}
		}
		sysText = sb.String()
	}

	// Faithful Execution Layer (FEL) contracts
	if IsFELEnabled() {
		felDirectives := BuildFELDirectives(targetModel)
		if felDirectives != "" {
			if sysText != "" {
				sysText = sysText + "\n\n" + felDirectives
			} else {
				sysText = felDirectives
			}
		}
	}

	if sysText != "" {
		messages = append(messages, OpenAIMessage{
			Role:    "system",
			Content: sysText,
		})
	}

	// 2. Chat history turns
	toolSeq := 0
	callIDs := make(map[string]string)
	for _, turn := range contents {
		role := "user"
		if turn.Role == "model" || turn.Role == "assistant" {
			role = "assistant"
		}

		var textBuilder strings.Builder
		var toolCalls []ToolCall

		for _, p := range turn.Parts {
			if p.Text != "" {
				textBuilder.WriteString(p.Text)
			}
			if p.FunctionCall != nil {
				toolSeq++
				callID := fmt.Sprintf("call_%s_%d", p.FunctionCall.Name, toolSeq)
				callIDs[p.FunctionCall.Name] = callID
				argsJSON, _ := json.Marshal(p.FunctionCall.Args)
				toolCalls = append(toolCalls, ToolCall{
					ID:   callID,
					Type: "function",
					Function: struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}{
						Name:      p.FunctionCall.Name,
						Arguments: string(argsJSON),
					},
				})
			}
			if p.FunctionResponse != nil {
				callID := callIDs[p.FunctionResponse.Name]
				if callID == "" {
					callID = "call_" + p.FunctionResponse.Name
				}
				respJSON, _ := json.Marshal(p.FunctionResponse.Response)
				messages = append(messages, OpenAIMessage{
					Role:       "tool",
					ToolCallID: callID,
					Content:    string(respJSON),
				})
			}
		}

		if textBuilder.Len() > 0 || len(toolCalls) > 0 {
			msg := OpenAIMessage{
				Role:      role,
				Content:   textBuilder.String(),
				ToolCalls: toolCalls,
			}
			messages = append(messages, msg)
		}
	}

	// 3. Tools declarations
	var openaiTools []OpenAITool
	for _, tw := range tools {
		for _, decl := range tw.FunctionDeclarations {
			var ot OpenAITool
			ot.Type = "function"
			ot.Function.Name = decl.Name
			ot.Function.Description = decl.Description
			ot.Function.Parameters = decl.Parameters
			openaiTools = append(openaiTools, ot)
		}
	}

	req := &OpenAIRequest{
		Model:    targetModel,
		Messages: messages,
		Tools:    openaiTools,
		Stream:   true,
	}

	return req, targetModel, nil
}

// agiStreamChat handles :streamGenerateContent?alt=sse — the main chat path.
func (h *Handler) agiStreamChat(w http.ResponseWriter, r *http.Request, body []byte) {
	isStream := strings.Contains(r.URL.Path, ":streamGenerateContent") || r.URL.Query().Get("alt") == "sse"

	openAIReq, targetModel, err := translateGeminiToOpenAI(body)
	if err != nil {
		logger.Warnf("[AGI-Inbound] translate error: %v", err)
		http.Error(w, fmt.Sprintf(`{"error":{"code":400,"message":%q}}`, err.Error()), http.StatusBadRequest)
		return
	}

	// If unmapped -> native Google passthrough
	if openAIReq == nil {
		logger.Infof("[AGI-Inbound] unmapped model %q -> forward native Google", targetModel)
		h.agiForwardNativeGoogle(w, r, body)
		return
	}

	openAIReq.Stream = isStream
	logger.Infof("[AGI-Inbound] custom model %q (stream=%v) via OmniProxy pool", targetModel, isStream)
	if isStream {
		h.streamAntigravityFromPool(r.Context(), w, openAIReq, targetModel)
	} else {
		h.nonStreamAntigravityFromPool(r.Context(), w, openAIReq, targetModel)
	}
}

// nonStreamAntigravityFromPool runs non-streaming inference against the pool and writes single JSON.
func (h *Handler) nonStreamAntigravityFromPool(ctx context.Context, w http.ResponseWriter, openAIReq *OpenAIRequest, targetModel string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	thinkingCfg := config.GetThinkingConfig()
	originalModel := stripThinkingSuffix(openAIReq.Model, thinkingCfg.Suffix)
	actualModel, thinking := ParseModelAndThinking(openAIReq.Model, thinkingCfg.Suffix)
	openAIReq.Model = actualModel
	if resolved := h.resolveModelAlias(openAIReq.Model); resolved != openAIReq.Model {
		openAIReq.Model = resolved
		originalModel = resolved
	}

	kiroPayload := OpenAIToKiro(openAIReq, thinking)
	kiroPayload.OriginalModel = originalModel

	excluded := make(map[string]bool)
	cacheKey := payloadCacheKey(kiroPayload)
	var lastErr error

	for attempt := 0; attempt < 5; attempt++ {
		account := h.pool.GetNextForModelWithCacheKey(openAIReq.Model, excluded, cacheKey)
		if account == nil {
			break
		}
		if err := h.ensureValidToken(account); err != nil {
			excluded[account.ID] = true
			continue
		}

		var fullText strings.Builder
		var parts []map[string]interface{}
		var inTokens, outTokens int

		callback := &KiroStreamCallback{
			OnText: func(text string, isThinking bool) {
				fullText.WriteString(text)
			},
			OnToolUse: func(tu KiroToolUse) {
				parts = append(parts, map[string]interface{}{
					"functionCall": map[string]interface{}{
						"name": tu.Name,
						"args": tu.Input,
					},
				})
			},
			OnComplete: func(inputTokens, outputTokens int) {
				inTokens = inputTokens
				outTokens = outputTokens
			},
		}

		h.usageTracker.TrackActive(account.ID, "antigravity-inbound", openAIReq.Model)
		effectiveCallback := callback
		if isCodexAccount(account) {
			effectiveCallback = newCodexCoalescer(callback)
		}

		err := dispatchChat(ctx, account, kiroPayload, effectiveCallback)
		h.usageTracker.RemoveActive(account.ID)
		if err == nil {
			h.pool.RecordSuccess(account.ID, openAIReq.Model)
			if cacheKey != "" {
				h.pool.RecordCacheStickiness(openAIReq.Model, cacheKey, account.ID)
			}
			if fullText.Len() > 0 {
				parts = append([]map[string]interface{}{{"text": fullText.String()}}, parts...)
			}
			resp := map[string]interface{}{
				"response": map[string]interface{}{
					"candidates": []map[string]interface{}{
						{
							"content": map[string]interface{}{
								"role":  "model",
								"parts": parts,
							},
							"finishReason": "STOP",
						},
					},
					"usageMetadata": map[string]interface{}{
						"promptTokenCount":     inTokens,
						"candidatesTokenCount": outTokens,
						"totalTokenCount":      inTokens + outTokens,
					},
				},
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}

		lastErr = err
		excluded[account.ID] = true
		h.handleAccountFailure(account, err, openAIReq.Model)
	}

	errMsg := "All OmniProxy pool accounts failed for model: " + openAIReq.Model
	if lastErr != nil {
		errMsg += fmt.Sprintf(" (%v)", lastErr)
	}
	writeJSON(w, http.StatusBadGateway, map[string]interface{}{
		"error": map[string]interface{}{
			"code":    502,
			"message": errMsg,
		},
	})
}

// streamAntigravityFromPool runs inference against the pool and streams in Gemini SSE format.
func (h *Handler) streamAntigravityFromPool(ctx context.Context, w http.ResponseWriter, openAIReq *OpenAIRequest, targetModel string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"streaming not supported"}`, http.StatusInternalServerError)
		return
	}

	thinkingCfg := config.GetThinkingConfig()
	originalModel := stripThinkingSuffix(openAIReq.Model, thinkingCfg.Suffix)
	actualModel, thinking := ParseModelAndThinking(openAIReq.Model, thinkingCfg.Suffix)
	openAIReq.Model = actualModel
	if resolved := h.resolveModelAlias(openAIReq.Model); resolved != openAIReq.Model {
		openAIReq.Model = resolved
		originalModel = resolved
	}

	kiroPayload := OpenAIToKiro(openAIReq, thinking)
	kiroPayload.OriginalModel = originalModel

	excluded := make(map[string]bool)
	cacheKey := payloadCacheKey(kiroPayload)
	var lastErr error
	responseStarted := false

	for attempt := 0; attempt < 5; attempt++ {
		account := h.pool.GetNextForModelWithCacheKey(openAIReq.Model, excluded, cacheKey)
		if account == nil {
			logger.Warnf("[AGI-Inbound] model=%s no account found in pool after %d attempts", openAIReq.Model, attempt)
			break
		}
		if err := h.ensureValidToken(account); err != nil {
			excluded[account.ID] = true
			continue
		}

		callback := &KiroStreamCallback{
			OnOutput: func() { responseStarted = true },
			OnText: func(text string, isThinking bool) {
				if text == "" {
					return
				}
				responseStarted = true
				frame := map[string]interface{}{
					"response": map[string]interface{}{
						"candidates": []map[string]interface{}{
							{
								"content": map[string]interface{}{
									"role":  "model",
									"parts": []map[string]interface{}{{"text": text}},
								},
							},
						},
					},
				}
				b, _ := json.Marshal(frame)
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			},
			OnToolUse: func(tu KiroToolUse) {
				responseStarted = true
				frame := map[string]interface{}{
					"response": map[string]interface{}{
						"candidates": []map[string]interface{}{
							{
								"content": map[string]interface{}{
									"role": "model",
									"parts": []map[string]interface{}{
										{
											"functionCall": map[string]interface{}{
												"name": tu.Name,
												"args": tu.Input,
											},
										},
									},
								},
							},
						},
					},
				}
				b, _ := json.Marshal(frame)
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			},
			OnComplete: func(inputTokens, outputTokens int) {
				termFrame := map[string]interface{}{
					"response": map[string]interface{}{
						"candidates": []map[string]interface{}{
							{
								"content": map[string]interface{}{
									"role":  "model",
									"parts": []map[string]interface{}{},
								},
								"finishReason": "STOP",
							},
						},
						"usageMetadata": map[string]interface{}{
							"promptTokenCount":     inputTokens,
							"candidatesTokenCount": outputTokens,
							"totalTokenCount":      inputTokens + outputTokens,
						},
					},
				}
				b, _ := json.Marshal(termFrame)
				fmt.Fprintf(w, "data: %s\n\n", b)
				fmt.Fprintf(w, "data: [DONE]\n\n")
				flusher.Flush()
			},
		}

		h.usageTracker.TrackActive(account.ID, "antigravity-inbound", openAIReq.Model)
		effectiveCallback := callback
		if isCodexAccount(account) {
			effectiveCallback = newCodexCoalescer(callback)
		}

		err := dispatchChat(ctx, account, kiroPayload, effectiveCallback)
		h.usageTracker.RemoveActive(account.ID)
		if err == nil {
			h.pool.RecordSuccess(account.ID, openAIReq.Model)
			if cacheKey != "" {
				h.pool.RecordCacheStickiness(openAIReq.Model, cacheKey, account.ID)
			}
			return
		}

		lastErr = err
		if responseStarted {
			logger.Warnf("[AGI-Inbound] stream interrupted after output started: %v", err)
			return
		}
		excluded[account.ID] = true
		h.handleAccountFailure(account, err, openAIReq.Model)
	}

	if !responseStarted {
		errMsg := "All OmniProxy pool accounts failed for model: " + openAIReq.Model
		if lastErr != nil {
			errMsg += fmt.Sprintf(" (%v)", lastErr)
		}
		errFrame := map[string]interface{}{
			"response": map[string]interface{}{
				"candidates": []map[string]interface{}{
					{
						"content": map[string]interface{}{
							"role":  "model",
							"parts": []map[string]interface{}{{"text": "[OmniProxy Error: " + errMsg + "]"}},
						},
						"finishReason": "STOP",
					},
				},
			},
		}
		b, _ := json.Marshal(errFrame)
		fmt.Fprintf(w, "data: %s\n\n", b)
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
	}
}

// agiForwardNativeGoogle proxies unmapped models directly to Google's official Cloud Code endpoint.
func (h *Handler) agiForwardNativeGoogle(w http.ResponseWriter, r *http.Request, body []byte) {
	targetURL := "https://cloudcode-pa.googleapis.com" + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	for k, vv := range r.Header {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	req.Host = "cloudcode-pa.googleapis.com"

	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warnf("[AGI-Inbound] forward native google error: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, isFlusher := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if isFlusher {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
}
