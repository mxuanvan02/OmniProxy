// Package proxy: antigravity_native_passthrough.go
//
// Native-first Cloud Code control plane, mirroring the mechanism BSL Router
// uses: the language server's own request and credentials are forwarded to
// Google unchanged, and only the model catalog is extended with the pool's
// custom entries.
//
// The previous design answered loadCodeAssist with a synthetic project id and
// rebuilt the catalog from scratch. That worked for custom models but had two
// consequences: the native Antigravity models disappeared from the picker, and
// fetchAvailableModels could never be answered from Google because the project
// id in the forwarded body did not exist there. Forwarding the control plane
// keeps entitlement, project ids and the native catalog authoritative, so both
// native and custom models work at the same time.
package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"omniproxy/config"
	"omniproxy/logger"
)

// agiGoogleCloudCodeBase is the pinned production control-plane origin. It is a
// constant rather than a setting because redirecting the control plane is what
// produced the earlier loop, not a deployment choice.
const agiGoogleCloudCodeBase = "https://cloudcode-pa.googleapis.com"

// agiForwardHeaderAllow lists the request headers the upstream Cloud Code API
// needs. Credentials are forwarded because the language server already
// authenticated; they are copied straight through and never logged.
var agiForwardHeaderAllow = map[string]bool{
	"authorization":        true,
	"x-goog-api-key":       true,
	"content-type":         true,
	"accept":               true,
	"accept-language":      true,
	"user-agent":           true,
	"x-client-data":        true,
	"x-cloud-trace-context": true,
	"x-request-id":         true,
}

// agiForwardResponseHeaderDeny lists response headers that must not be copied
// back: the body is re-read here, so a stale length or encoding would corrupt
// the client's parse.
var agiForwardResponseHeaderDeny = map[string]bool{
	"content-length":    true,
	"content-encoding":  true,
	"transfer-encoding": true,
	"connection":        true,
}

// agiHasNativeCredential reports whether the language server forwarded a Google
// credential. Without one there is nothing to forward and the local response is
// the only option.
func agiHasNativeCredential(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.Header.Get("Authorization")) != "" ||
		strings.TrimSpace(r.Header.Get("X-Goog-Api-Key")) != ""
}

// agiForwardRequest performs one authenticated control-plane call to Google,
// preserving the original method, path and query string.
func (h *Handler) agiForwardRequest(r *http.Request, body []byte, timeout time.Duration) (*http.Response, []byte, error) {
	target := agiGoogleCloudCodeBase + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if !agiForwardHeaderAllow[lower] && !strings.HasPrefix(lower, "x-goog-") && !strings.HasPrefix(lower, "x-client-") {
			continue
		}
		// Accept-Encoding is deliberately dropped: Go negotiates and decodes
		// compression itself, and re-forwarding the client's value would make
		// the body arrive encoded while the response claims it is not.
		if lower == "accept-encoding" || lower == "content-length" {
			continue
		}
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: timeout,
			ForceAttemptHTTP2:     true,
			MaxIdleConnsPerHost:   4,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if readErr != nil {
		return resp, nil, readErr
	}
	return resp, raw, nil
}

// agiForwardControl streams a control-plane response back to the language
// server as-is. Used when there is no custom model to inject, which keeps the
// native path byte-identical to talking to Google directly.
func (h *Handler) agiForwardControl(w http.ResponseWriter, r *http.Request, body []byte) bool {
	resp, raw, err := h.agiForwardRequest(r, body, 45*time.Second)
	if err != nil {
		logger.Warnf("[AGI-Native] forward %s failed: %v", r.URL.Path, err)
		return false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warnf("[AGI-Native] forward %s -> HTTP %d: %s", r.URL.Path, resp.StatusCode, truncateErrBody(raw))
		return false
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
	_, _ = w.Write(raw)
	logger.Infof("[AGI-Native] %s forwarded natively (%d bytes)", r.URL.Path, len(raw))
	return true
}

// agiNativeCatalogFromPool builds a native catalog from an account in the pool
// for the case where the language server forwarded no credential. It is the
// degraded path, not the default: model availability is tied to the account's
// tier, so the live Google catalog is always preferred when it is reachable.
func (h *Handler) agiNativeCatalogFromPool() map[string]interface{} {
	models := map[string]interface{}{}
	ids := []interface{}{}

	add := func(id, name, description string, maxInput, maxOutput int) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, exists := models[id]; exists {
			return
		}
		if strings.TrimSpace(name) == "" {
			name = id
		}
		entry := agiModelDetails(name)
		entry["model"] = id
		if description != "" {
			entry["description"] = description
		}
		if maxInput > 0 {
			entry["maxTokens"] = maxInput
		}
		if maxOutput > 0 {
			entry["maxOutputTokens"] = maxOutput
		}
		models[id] = entry
		ids = append(ids, id)
	}

	for i := range config.GetAccounts() {
		account := config.GetAccounts()[i]
		if !isAntigravityAccount(&account) {
			continue
		}
		list, _, err := fetchAntigravityModels(&account)
		if err != nil && len(list) == 0 {
			continue
		}
		for _, m := range list {
			maxInput, maxOutput := 0, 0
			if m.TokenLimits != nil {
				maxInput = m.TokenLimits.MaxInputTokens
				maxOutput = m.TokenLimits.MaxOutputTokens
			}
			add(m.ModelId, m.ModelName, m.Description, maxInput, maxOutput)
		}
		if len(models) > 0 {
			break
		}
	}

	if len(models) == 0 {
		for _, m := range antigravityFallbackModels() {
			maxInput, maxOutput := 0, 0
			if m.TokenLimits != nil {
				maxInput = m.TokenLimits.MaxInputTokens
				maxOutput = m.TokenLimits.MaxOutputTokens
			}
			add(m.ModelId, m.ModelName, m.Description, maxInput, maxOutput)
		}
		logger.Warnf("[AGI-Native] no native catalog reachable; using %d verified fallback models", len(models))
	}

	catalog := map[string]interface{}{"models": models}
	if len(ids) > 0 {
		catalog["agentModelSorts"] = []interface{}{
			map[string]interface{}{
				"displayName": "Recommended",
				"groups": []interface{}{
					map[string]interface{}{"displayName": "All models", "modelIds": ids},
				},
			},
		}
	}
	return catalog
}

// agiMergeCustomModels appends the pool's custom entries to an existing native
// catalog without disturbing anything already there.
//
// This mirrors BSL Router's merge: native model entries and native sort groups
// are preserved, the custom slugs are added to the containers that already
// exist, and custom ids are extended into the existing sort groups so the
// picker shows one list rather than a competing section.
func agiMergeCustomModels(upstream map[string]interface{}, custom []config.CustomModelEntry) map[string]interface{} {
	catalog := map[string]interface{}{}
	if len(upstream) > 0 {
		if raw, err := json.Marshal(upstream); err == nil {
			_ = json.Unmarshal(raw, &catalog)
		}
	}

	mapEntries := map[string]interface{}{}
	listEntries := []interface{}{}
	slugOrder := []string{}
	for i, cm := range custom {
		if !cm.Enabled {
			continue
		}
		target := cm.Target
		if target == "" {
			target = cm.ID
		}
		if target == "" {
			continue
		}
		slug := agiCustomModelSlug(target)
		if _, dup := mapEntries[slug]; dup {
			continue
		}

		display := agiVisibleModelLabel(cm.DisplayName, target)
		entry := agiModelDetails(display)
		entry["model"] = agiPlaceholderModelID(agiPlaceholderIndex(cm, i))
		mapEntries[slug] = entry

		listEntry := map[string]interface{}{}
		for k, v := range entry {
			listEntry[k] = v
		}
		listEntry["name"] = "models/" + slug
		listEntry["version"] = "1.0"
		listEntry["displayName"] = display
		listEntry["description"] = fmt.Sprintf("OmniProxy (%s)", target)
		listEntries = append(listEntries, listEntry)
		slugOrder = append(slugOrder, slug)
	}
	if len(mapEntries) == 0 {
		return catalog
	}

	containers := []string{}
	for _, key := range []string{"models", "availableModels", "available_models"} {
		if _, exists := catalog[key]; exists {
			containers = append(containers, key)
		}
	}
	if len(containers) == 0 {
		containers = []string{"models"}
	}

	for _, key := range containers {
		if list, ok := catalog[key].([]interface{}); ok {
			kept := make([]interface{}, 0, len(list)+len(listEntries))
			for _, item := range list {
				entry, isMap := item.(map[string]interface{})
				if !isMap {
					kept = append(kept, item)
					continue
				}
				name, _ := entry["name"].(string)
				if strings.HasPrefix(name, "models/") && mapEntries[strings.TrimPrefix(name, "models/")] != nil {
					continue
				}
				kept = append(kept, item)
			}
			catalog[key] = append(kept, listEntries...)
			continue
		}
		existing, ok := catalog[key].(map[string]interface{})
		if !ok {
			existing = map[string]interface{}{}
		}
		for slug, entry := range mapEntries {
			existing[slug] = entry
		}
		catalog[key] = existing
	}

	sorts, _ := catalog["agentModelSorts"].([]interface{})
	merged := false
	for _, item := range sorts {
		sort, isMap := item.(map[string]interface{})
		if !isMap {
			continue
		}
		groups, _ := sort["groups"].([]interface{})
		for _, groupItem := range groups {
			group, isGroup := groupItem.(map[string]interface{})
			if !isGroup {
				continue
			}
			ids, isList := group["modelIds"].([]interface{})
			if !isList {
				continue
			}
			present := map[string]bool{}
			for _, id := range ids {
				if s, isString := id.(string); isString {
					present[s] = true
				}
			}
			for _, slug := range slugOrder {
				if !present[slug] {
					ids = append(ids, slug)
					present[slug] = true
				}
			}
			group["modelIds"] = ids
			merged = true
		}
	}
	if !merged {
		ids := make([]interface{}, 0, len(slugOrder))
		for _, slug := range slugOrder {
			ids = append(ids, slug)
		}
		// The renderer only builds the picker from a sort named "recommended",
		// so a synthesised fallback sort uses that name rather than a custom one.
		sorts = append(sorts, map[string]interface{}{
			"displayName": "Recommended",
			"groups": []interface{}{
				map[string]interface{}{"displayName": "All models", "modelIds": ids},
			},
		})
	}
	catalog["agentModelSorts"] = sorts
	return catalog
}
