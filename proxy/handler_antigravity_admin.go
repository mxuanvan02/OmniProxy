package proxy

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"omniproxy/config"
	"omniproxy/logger"
)

type antigravityStatusResponse struct {
	AsarPath     string                    `json:"asarPath"`
	AsarStatus   string                    `json:"asarStatus"`
	BackupExists bool                      `json:"backupExists"`
	IDESettings  []ideSettingStatus        `json:"ideSettings"`
	CustomModels []config.CustomModelEntry `json:"customModels"`
	PoolModels   []string                  `json:"poolModels"`
}

type ideSettingStatus struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

func (h *Handler) getAvailablePoolModelIDs() []string {
	h.modelsCacheMu.RLock()
	cached := h.cachedModels
	h.modelsCacheMu.RUnlock()

	seen := make(map[string]bool)
	var list []string

	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && m != "auto" && !seen[m] {
			seen[m] = true
			list = append(list, m)
		}
	}

	// Priority Chinese / Flagship models
	defaults := []string{
		"qwen3.8-max", "qwen3.7-plus", "qwen4-max", "deepseek-v4.1-flash-1017",
		"deepseek-chat", "deepseek-reasoner", "glm-4", "glm-5.3-flash-max",
		"MiniMax-M3", "claude-3-5-sonnet-20241022", "gpt-4o",
	}
	for _, m := range defaults {
		add(m)
	}

	for _, m := range cached {
		add(m.ModelId)
	}
	for _, m := range h.codexModelsList() {
		if id, ok := m["id"].(string); ok {
			add(id)
		}
	}
	return list
}

func (h *Handler) apiGetAntigravityStatus(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	asarPath := "/Applications/Antigravity.app/Contents/Resources/app.asar"
	backupPath := "/Applications/Antigravity.app/Contents/Resources/app.asar.original.bak"

	idePaths := []string{
		filepath.Join(home, "Library/Application Support/Antigravity/User/settings.json"),
		filepath.Join(home, "Library/Application Support/Antigravity IDE/User/settings.json"),
	}

	var ideSettings []ideSettingStatus
	for _, p := range idePaths {
		data, err := os.ReadFile(p)
		if err != nil {
			ideSettings = append(ideSettings, ideSettingStatus{Path: p, Status: "missing"})
			continue
		}
		if strings.Contains(string(data), `"jetski.cloudCodeUrl": "http://127.0.0.1:8080"`) {
			ideSettings = append(ideSettings, ideSettingStatus{Path: p, Status: "patched"})
		} else {
			ideSettings = append(ideSettings, ideSettingStatus{Path: p, Status: "original"})
		}
	}

	asarStatus := "missing"
	if asarData, err := os.ReadFile(asarPath); err == nil {
		if strings.Contains(string(asarData), "omniproxy-antigravity-patch") {
			asarStatus = "patched"
		} else {
			asarStatus = "original"
		}
	}

	_, backupErr := os.Stat(backupPath)
	backupExists := (backupErr == nil)

	resp := antigravityStatusResponse{
		AsarPath:     asarPath,
		AsarStatus:   asarStatus,
		BackupExists: backupExists,
		IDESettings:  ideSettings,
		CustomModels: config.GetCustomModels(),
		PoolModels:   h.getAvailablePoolModelIDs(),
	}

	writeJSON(w, http.StatusOK, resp)
}

// antigravityBridgeScript resolves the bridge script next to the running binary.
//
// The previous hardcoded /Users/van/... path only worked on one machine; a
// relative lookup keeps the admin action working from any checkout.
func antigravityBridgeScript() string {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "scripts", "antigravity_bridge.py")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	if wd, err := os.Getwd(); err == nil {
		candidate := filepath.Join(wd, "scripts", "antigravity_bridge.py")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	return filepath.Join("scripts", "antigravity_bridge.py")
}

// runAntigravityBridge executes one bridge command and decodes its JSON result.
//
// The bridge is invoked with --json: progress goes to stderr and exactly one JSON
// document lands on stdout. A non-zero exit with a parsable payload (exit 3 =
// needs privilege) is still a valid answer, not an infrastructure failure, so
// the payload is returned alongside the exit error.
func runAntigravityBridge(command string) (map[string]interface{}, int, string) {
	scriptPath := antigravityBridgeScript()
	cmd := exec.Command("python3", scriptPath, "--json", command)

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	raw := strings.TrimSpace(stdout.String())
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}

	payload := map[string]interface{}{}
	if raw != "" {
		if jsonErr := json.Unmarshal([]byte(raw), &payload); jsonErr != nil {
			// Not JSON: surface the raw text instead of pretending it parsed.
			payload["success"] = false
			payload["error"] = "bridge returned non-JSON output"
			payload["raw"] = raw
		}
	} else {
		payload["success"] = false
		payload["error"] = "bridge produced no output"
	}

	// Attach the stderr tail: it holds the human-readable progress trail and is
	// where a Python traceback would appear if the script itself broke.
	if s := strings.TrimSpace(stderr.String()); s != "" {
		payload["log"] = s
	}
	return payload, code, strings.TrimSpace(stderr.String())
}

// writeAntigravityBridgeResult maps a bridge payload onto an HTTP response.
//
// exit 3 means the OS refused the write and the bridge could not elevate; that
// is actionable by the operator (grant App Management, accept the prompt), so it
// is reported as 409 with a dedicated field rather than a generic 500.
func writeAntigravityBridgeResult(w http.ResponseWriter, label string, payload map[string]interface{}, code int) {
	success, _ := payload["success"].(bool)
	if success {
		writeJSON(w, http.StatusOK, payload)
		return
	}

	needsPriv, _ := payload["needs_privilege"].(bool)
	if needsPriv || code == 3 {
		logger.Warnf("[Antigravity] %s needs privilege: %v", label, payload["error"])
		payload["needsPrivilege"] = true
		writeJSON(w, http.StatusConflict, payload)
		return
	}

	logger.Warnf("[Antigravity] %s failed (exit %d): %v", label, code, payload["error"])
	writeJSON(w, http.StatusInternalServerError, payload)
}

func (h *Handler) apiPatchAntigravity(w http.ResponseWriter, r *http.Request) {
	payload, code, _ := runAntigravityBridge("patch")
	writeAntigravityBridgeResult(w, "patch", payload, code)
}

func (h *Handler) apiRestoreAntigravity(w http.ResponseWriter, r *http.Request) {
	payload, code, _ := runAntigravityBridge("restore")
	writeAntigravityBridgeResult(w, "restore", payload, code)
}

func (h *Handler) apiGetCustomModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"models":  config.GetCustomModels(),
	})
}

func (h *Handler) apiSaveCustomModels(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Models []config.CustomModelEntry `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
		return
	}

	if err := config.SetCustomModels(body.Models); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"models":  config.GetCustomModels(),
	})
}
