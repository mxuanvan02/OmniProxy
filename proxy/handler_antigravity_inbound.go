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
	agiUserInfoAction = "/v1internal:fetchUserInfo"
	agiExpAction      = "/v1internal:listExperiments"
	agiStreamPrefix   = "/v1internal:streamGenerateContent"
	agiGeneratePrefix = "/v1internal:generateContent"
)

// agiOnboardResponseType is the Any type URL the language_server resolves when
// it unwraps the long-running Operation this proxy answers onboardUser with.
// Without it the client leaves the Any unresolved and proto refuses the
// message ("mismatched message type ... want \"\"").
const agiOnboardResponseType = "type.googleapis.com/google.internal.cloud.code.v1internal.OnboardUserResponse"

// agiPoolProject is the synthetic project id advertised to the IDE. Chat never
// reaches Google with it: the patched language_server sends generation calls to
// this proxy, which routes to the pool.
const agiPoolProject = "omniproxy-pool"

// agiReservedPlaceholderIndices are MODEL_PLACEHOLDER indices Google's own
// catalog already occupies. Reusing one would shadow a native model, so custom
// models are allocated outside this set (mirrors the reference implementation).
var agiReservedPlaceholderIndices = map[int]bool{
	16: true, 18: true, 19: true, 20: true, 21: true, 26: true, 28: true,
	35: true, 36: true, 37: true, 50: true, 71: true, 72: true, 73: true,
	84: true, 187: true, 198: true, 318: true, 319: true, 320: true,
	322: true, 417: true, 418: true, 419: true,
}

// agiPlaceholderIndex returns the MODEL_PLACEHOLDER index for a custom model.
//
// The language server resolves a custom entry through its `model` field, which
// must be a MODEL_PLACEHOLDER_M<n> id it can register. Advertising a native
// Gemini/Claude name instead (the earlier approach) collides with real models
// and leaves resolveAntigravityTargetModel unable to tell native from custom.
//
// Order of preference: the explicitly configured index, then a slot in the
// 400+ band (Google's own catalog occupies the low numbers, and the language
// server surfaces a custom placeholder reliably only outside that band), then
// the first free index.
func agiPlaceholderIndex(cm config.CustomModelEntry, position int) int {
	if cm.Index >= 400 && cm.Index <= 650 && !agiReservedPlaceholderIndices[cm.Index] {
		return cm.Index
	}
	if position >= 0 && position < 250 && !agiReservedPlaceholderIndices[400+position] {
		return 400 + position
	}
	idx := 400
	for i := 0; i < 251; i++ {
		if !agiReservedPlaceholderIndices[idx] {
			return idx
		}
		idx++
		if idx > 650 {
			idx = 400
		}
	}
	return 400
}

// agiPlaceholderModelID renders the bare registry id for a placeholder index.
// This is the value that goes in a ModelDetails.model field.
func agiPlaceholderModelID(index int) string {
	return fmt.Sprintf("MODEL_PLACEHOLDER_M%d", index)
}

// agiPlaceholderResourceName renders the resource-name form used as the map key
// in GetAvailableModels/FetchAvailableModels. The IDE compares these keys
// against model ids, so the "models/" prefix is part of the contract.
func agiPlaceholderResourceName(index int) string {
	return "models/" + agiPlaceholderModelID(index)
}

// agiCustomModelSlug is the catalog key for a custom model. It is a stable,
// URL-safe name derived from the pool target, so the key never collides with a
// native resource name such as "models/gemini-3.8-flash".
func agiCustomModelSlug(target string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(target) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "model"
	}
	return "custom-" + slug
}

// isAntigravityInbound reports whether the request targets a Gemini-native inbound path.
//
// The "/v1internal" prefix is included because the language server calls many
// other Cloud Code RPCs on the same endpoint (cascadeNuxes, listExperiments,
// fetchUserInfo, …). Those are forwarded natively rather than answered locally:
// leaving them unrouted produced "Not Found" every few seconds in the LS log and
// broke parts of the UI that depend on them.
func isAntigravityInbound(path string) bool {
	return path == agiLoadAction ||
		path == agiOnboardAction ||
		path == agiModelsAction ||
		path == agiUserInfoAction ||
		path == agiExpAction ||
		path == agiGeneratePrefix ||
		strings.HasPrefix(path, "/v1internal") ||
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
	// Cloud Code RPCs are GET as well as POST (cascadeNuxes is GET). The native
	// forward path handles both; the local synthesised actions are POST-only,
	// which the switch below enforces per path.
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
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

	// Control-plane RPCs are forwarded natively whenever the language server
	// forwarded a Google credential. Synthesising loadCodeAssist/onboardUser
	// locally produced a fake project id, which Google then rejected on
	// fetchAvailableModels — that is why the native catalog could never be read.
	// Forwarding keeps entitlement, project ids and model discovery real; the
	// local answers remain only for the credential-less case.
	if agiHasNativeCredential(r) {
		switch r.URL.Path {
		case agiLoadAction, agiOnboardAction, agiUserInfoAction, agiExpAction:
			if h.agiForwardControl(w, r, body) {
				return
			}
			logger.Warnf("[AGI-Inbound] %s native forward failed, answering locally", r.URL.Path)
		}
	}

	switch {
	case r.URL.Path == agiLoadAction:
		h.agiLoadCodeAssist(w, body)
	case r.URL.Path == agiOnboardAction:
		h.agiOnboardUser(w, body)
	case r.URL.Path == agiModelsAction:
		h.agiFetchModels(w, r, body)
	case r.URL.Path == agiUserInfoAction:
		h.agiFetchUserInfo(w, body)
	case r.URL.Path == agiExpAction:
		h.agiListExperiments(w, body)
	case strings.Contains(r.URL.Path, ":streamGenerateContent") || strings.Contains(r.URL.Path, ":generateContent"):
		h.agiStreamChat(w, r, body)
	default:
		// Every other Cloud Code RPC (cascadeNuxes, plugin/config polls, …) is
		// forwarded verbatim. Answering 404 here broke UI features and logged
		// "Failed to make code assist backend request: Not Found" every second.
		if agiHasNativeCredential(r) && h.agiForwardControl(w, r, body) {
			return
		}
		http.Error(w, `{"error":"unknown action"}`, http.StatusNotFound)
	}
}

// agiUserTier builds a UserTier as defined in onboarding.proto. The IDE reads
// id + isDefault to pick the tier it offers the user.
func agiUserTier(id, displayName string, isDefault bool) map[string]interface{} {
	return map[string]interface{}{
		"id":          id,
		"name":        displayName,
		"description": "OmniProxy pool",
		"isDefault":   isDefault,
	}
}

// agiLoadCodeAssist answers the IDE's project/tier query.
//
// protojson rejects unknown fields, so this response carries ONLY fields that
// exist in LoadCodeAssistResponse. cloudaicompanionProject is a bare string
// here (it is a Project object in OnboardUserResponse, not in this message);
// returning a project short-circuits onboarding entirely.
func (h *Handler) agiLoadCodeAssist(w http.ResponseWriter, body []byte) {
	resp := map[string]interface{}{
		"cloudaicompanionProject": agiPoolProject,
		"currentTier":             agiUserTier("standard-tier", "Standard", true),
		"allowedTiers": []map[string]interface{}{
			agiUserTier("standard-tier", "Standard", true),
		},
		"paidTier": agiUserTier("standard-tier", "Standard", true),
	}
	writeJSON(w, http.StatusOK, resp)
	logger.Infof("[AGI-Inbound] loadCodeAssist -> project=%s", agiPoolProject)
}

// agiOnboardUser answers the IDE's project provisioning request.
//
// The upstream shape is a google.longrunning.Operation whose response is an Any.
// protojson needs the "@type" tag to resolve that Any, and the payload's
// cloudaicompanionProject must be a Project message (id/name/projectNumber) —
// a bare string is what produced
// `failed to unmarshal OnboardUserResponse: mismatched message type ... want ""`.
func (h *Handler) agiOnboardUser(w http.ResponseWriter, body []byte) {
	resp := map[string]interface{}{
		"name": "operations/omniproxy-onboard",
		"done": true,
		"response": map[string]interface{}{
			"@type": agiOnboardResponseType,
			"cloudaicompanionProject": map[string]interface{}{
				"id":   agiPoolProject,
				"name": "projects/" + agiPoolProject,
			},
			"status": map[string]interface{}{
				"statusCode": "DEFAULT",
			},
		},
	}
	writeJSON(w, http.StatusOK, resp)
	logger.Infof("[AGI-Inbound] onboardUser -> done (project=%s)", agiPoolProject)
}

// agiFetchUserInfo answers the IDE's identity query. An empty-but-valid body is
// enough: the IDE only needs the call to succeed, not real identity data.
func (h *Handler) agiFetchUserInfo(w http.ResponseWriter, body []byte) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"userSettings": map[string]interface{}{
			"telemetryEnabled": true,
		},
	})
	logger.Infof("[AGI-Inbound] fetchUserInfo -> ok")
}

// agiListExperiments answers the IDE's experiment poll. An empty selection is a
// valid response and stops the client from logging a 404 every 10 seconds.
func (h *Handler) agiListExperiments(w http.ResponseWriter, body []byte) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"experimentIds": []interface{}{},
		"flags":         []interface{}{},
	})
	logger.Infof("[AGI-Inbound] listExperiments -> empty")
}

// agiVisibleModelLabel returns the label shown in the picker.
//
// An earlier build prefixed "Gemini /" because Antigravity 2.32.1 filtered
// clientModelConfigs by label.toLowerCase().includes("gemini"). That filter is
// not applied once the catalog carries the provider's own native entries (Claude
// and GPT-OSS appear unprefixed), so the prefix is no longer needed and only
// made the pool models look like Gemini variants.
func agiVisibleModelLabel(displayName, target string) string {
	if displayName == "" {
		return target
	}
	return displayName
}

// agiModelDetails builds a ModelDetails entry for the models map.
func agiModelDetails(displayName string) map[string]interface{} {
	return map[string]interface{}{
		"displayName":      displayName,
		"supportsImages":   true,
		"supportsThinking": true,
		"supportsVideo":    false,
		"supportedMimeTypes": map[string]bool{
			"image/png":       true,
			"image/jpeg":      true,
			"image/webp":      true,
			"application/pdf": true,
		},
		"recommended":     true,
		"maxTokens":       200000,
		"maxOutputTokens": 65536,
		"tokenizerType":   "LLAMA_WITH_SPECIAL",
		"apiProvider":     "API_PROVIDER_GOOGLE_GEMINI",
		"modelProvider":   "MODEL_PROVIDER_GOOGLE",
	}
}

// agiFetchModels returns the model catalog.
//
// FetchAvailableModelsResponse.models is a MAP<string, ModelDetails>, not a
// repeated list. Sending an array made the client fail with
// `proto: syntax error (line 1:11): unexpected token [`.
//
// Two things are required for the IDE dropdown to populate:
//
//  1. keys MUST be names the language server's internal registry recognises.
//     Unknown keys parse fine but are dropped, which leaves the dropdown empty
//     ("No Models Available").
//  2. the response MUST carry agent_model_sorts. The UI builds its model list
//     from userStatus.cascadeModelConfigData, which the language server derives
//     from these sorts; a catalog with models but no sorts yields zero
//     clientModelConfigs and the UI reports "No Models Available".
//
// resolveAntigravityTargetModel maps the advertised names back to pool targets.
// agiFetchModels returns the model catalog.
//
// Mechanism mirrors BSL Router: the language server's own request is forwarded
// to Google with its own credentials, and only then are the pool's custom
// entries merged in. Native models therefore stay authoritative — their ids,
// display names and token limits come from Google instead of a local guess —
// while custom models appear in the same picker.
//
// Two things are required for the IDE dropdown to populate:
//
//  1. keys MUST be names the language server's internal registry recognises.
//     Unknown keys parse fine but are dropped, which leaves the dropdown empty
//     ("No Models Available").
//  2. the response MUST carry agent_model_sorts. The UI builds its model list
//     from userStatus.cascadeModelConfigData, which the language server derives
//     from these sorts; a catalog with models but no sorts yields zero
//     clientModelConfigs and the UI reports "No Models Available".
func (h *Handler) agiFetchModels(w http.ResponseWriter, r *http.Request, body []byte) {
	customList := config.GetCustomModels()
	if len(customList) == 0 {
		customList = defaultCustomModels()
	}

	enabled := make([]config.CustomModelEntry, 0, len(customList))
	for _, cm := range customList {
		if cm.Enabled {
			enabled = append(enabled, cm)
		}
	}

	// Without a forwarded credential there is nothing to forward: answer from
	// the pool's own view of the native catalog.
	if !agiHasNativeCredential(r) {
		logger.Warnf("[AGI-Inbound] fetchAvailableModels: no native credential forwarded, using pool catalog")
		writeJSON(w, http.StatusOK, agiMergeCustomModels(h.agiNativeCatalogFromPool(), enabled))
		return
	}

	resp, raw, err := h.agiForwardRequest(r, body, 45*time.Second)
	if err != nil {
		logger.Warnf("[AGI-Inbound] fetchAvailableModels forward failed: %v", err)
		writeJSON(w, http.StatusOK, agiMergeCustomModels(h.agiNativeCatalogFromPool(), enabled))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warnf("[AGI-Inbound] fetchAvailableModels upstream HTTP %d: %s", resp.StatusCode, truncateErrBody(raw))
		writeJSON(w, http.StatusOK, agiMergeCustomModels(h.agiNativeCatalogFromPool(), enabled))
		return
	}

	var upstream map[string]interface{}
	if err := json.Unmarshal(raw, &upstream); err != nil {
		logger.Warnf("[AGI-Inbound] fetchAvailableModels unreadable payload: %v", err)
		writeJSON(w, http.StatusOK, agiMergeCustomModels(h.agiNativeCatalogFromPool(), enabled))
		return
	}

	merged := agiMergeCustomModels(upstream, enabled)
	nativeCount := 0
	if models, ok := merged["models"].(map[string]interface{}); ok {
		nativeCount = len(models) - len(enabled)
	}
	writeJSON(w, http.StatusOK, merged)
	logger.Infof("[AGI-Inbound] fetchAvailableModels -> native catalog from Google (%d bytes, ~%d native) + %d custom", len(raw), nativeCount, len(enabled))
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
//
// The IDE sends whichever identifier it registered: the MODEL_PLACEHOLDER_M<n>
// id, the catalog slug ("custom-qwen3-8-max"), the pool target, or the display
// name. All of them must resolve, and every match must agree with what
// agiFetchModels advertised, otherwise a selected model silently falls through
// to native Google passthrough.
func resolveAntigravityTargetModel(requested string) (target string, isCustom bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(requested), "models/")
	customList := config.GetCustomModels()
	if len(customList) == 0 {
		customList = defaultCustomModels()
	}

	for i, entry := range customList {
		if !entry.Enabled {
			continue
		}
		tgt := entry.Target
		if tgt == "" {
			tgt = entry.ID
		}
		if tgt == "" {
			continue
		}
		phID := agiPlaceholderModelID(agiPlaceholderIndex(entry, i))
		// Legacy sequential id: earlier builds advertised MODEL_PLACEHOLDER_M<i>
		// in list order. The IDE may still send it (saved selection, cached
		// catalog), so keep it resolvable alongside the current 400+ id.
		legacyID := agiPlaceholderModelID(i)
		slug := agiCustomModelSlug(tgt)
		keys := map[string]bool{
			"":               true,
			phID:             true,
			"models/" + phID: true,
			legacyID:         true,
			"models/" + legacyID: true,
			slug:             true,
			"models/" + slug: true,
			"models/custom/" + strings.TrimPrefix(slug, "custom-"): true,
			tgt:              true,
			entry.ID:         true,
			entry.DisplayName: true,
		}
		if keys[clean] || keys[requested] {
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
		var thinkingText strings.Builder
		var parts []map[string]interface{}
		var inTokens, outTokens int

		callback := &KiroStreamCallback{
			OnText: func(text string, isThinking bool) {
				// Thinking must not be concatenated into the answer. Antigravity
				// speaks Gemini natively, where a reasoning part is a separate
				// part carrying "thought": true. Folding it into fullText made
				// the IDE display the model's private reasoning as the reply
				// (observed: "The user asks in Vietnamese: ... chào anh Văn").
				if isThinking {
					thinkingText.WriteString(text)
					return
				}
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
			if thinkingText.Len() > 0 {
				parts = append([]map[string]interface{}{{"text": thinkingText.String(), "thought": true}}, parts...)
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
				// Reasoning travels as its own part with "thought": true, the way
				// Gemini marks it. Sending it as ordinary text made the IDE render
				// the model's private reasoning as the assistant's answer.
				part := map[string]interface{}{"text": text}
				if isThinking {
					part["thought"] = true
				}
				frame := map[string]interface{}{
					"response": map[string]interface{}{
						"candidates": []map[string]interface{}{
							{
								"content": map[string]interface{}{
									"role":  "model",
									"parts": []map[string]interface{}{part},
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

// agiForwardNativeGoogle proxies unmapped models directly to Google's official
// Cloud Code endpoint using the language server's own credential.
//
// Only allowlisted headers are copied. Forwarding the client's Accept-Encoding
// verbatim made Google answer with a compressed SSE body while the response
// headers were relayed unchanged, so the stream arrived unreadable; Go
// negotiates and decodes compression itself, so that header is dropped here.
func (h *Handler) agiForwardNativeGoogle(w http.ResponseWriter, r *http.Request, body []byte) {
	targetURL := agiGoogleCloudCodeBase + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if !agiForwardHeaderAllow[lower] && !strings.HasPrefix(lower, "x-goog-") && !strings.HasPrefix(lower, "x-client-") {
			continue
		}
		if lower == "accept-encoding" || lower == "content-length" || lower == "host" {
			continue
		}
		for _, value := range values {
			req.Header.Add(name, value)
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

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The upstream status is the only way to tell an exhausted account
		// (429 RESOURCE_EXHAUSTED), a rejected credential (401) and a bad
		// request (400) apart. Without it the IDE only shows "Model
		// unavailable" and the cause has to be guessed.
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		logger.Warnf("[AGI-Inbound] native %s -> HTTP %d: %s", r.URL.Path, resp.StatusCode, truncateErrBody(peek))
		for name, values := range resp.Header {
			if agiForwardResponseHeaderDeny[strings.ToLower(name)] {
				continue
			}
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(peek)
		return
	}

	for name, values := range resp.Header {
		if agiForwardResponseHeaderDeny[strings.ToLower(name)] {
			continue
		}
		for _, value := range values {
			w.Header().Add(name, value)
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
