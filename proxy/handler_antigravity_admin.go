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
}

type ideSettingStatus struct {
	Path   string `json:"path"`
	Status string `json:"status"`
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
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) apiPatchAntigravity(w http.ResponseWriter, r *http.Request) {
	scriptPath := "/Users/van/Tools/OmniProxy/scripts/antigravity_bridge.py"

	cmd := exec.Command("python3", scriptPath, "patch")
	output, err := cmd.CombinedOutput()
	if err != nil {
		logger.Warnf("[Antigravity] patch failed: %v, output: %s", err, string(output))
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"success": false,
			"error":   err.Error(),
			"output":  string(output),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"output":  string(output),
	})
}

func (h *Handler) apiRestoreAntigravity(w http.ResponseWriter, r *http.Request) {
	scriptPath := "/Users/van/Tools/OmniProxy/scripts/antigravity_bridge.py"

	cmd := exec.Command("python3", scriptPath, "restore")
	output, err := cmd.CombinedOutput()
	if err != nil {
		logger.Warnf("[Antigravity] restore failed: %v, output: %s", err, string(output))
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"success": false,
			"error":   err.Error(),
			"output":  string(output),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"output":  string(output),
	})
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
