package proxy

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"omniproxy/config"
	"omniproxy/logger"
)

// Identity forensics admin surface.
//
// Three endpoints, all operator-initiated. There is deliberately no scheduler:
// each run spends real tokens against real accounts (one request per probe per
// model), so it must be a deliberate act with a visible cost, not a background
// job that quietly bills every hour.
//
//	capture  — run the probes against a trusted account and freeze the result
//	baselines — list what has been frozen
//	audit    — run the probes against a suspect account and compare

// identityResolveAccount resolves and validates the account named in a request.
// Returns the account, or writes an error response and returns nil.
//
// Pinning the account is the whole point of this feature: the question is
// "what does THIS account actually serve", not "what would the pool route to".
// A pool-routed probe could silently measure a different account than the one
// the operator asked about.
func (h *Handler) identityResolveAccount(w http.ResponseWriter, accountID string) *config.Account {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "accountId is required"})
		return nil
	}
	account := h.pool.GetByID(accountID)
	if account == nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "Account not found"})
		return nil
	}
	// Service adapters (search/image) have no chat path; probing them would
	// misroute their credentials through the chat dispatcher.
	if isServiceAccount(account) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Service accounts cannot run chat-based identity probes"})
		return nil
	}
	if err := h.ensureValidToken(account); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "Token refresh failed: " + err.Error()})
		return nil
	}
	return account
}

// apiIdentityCapture runs the probes against a trusted account and stores the
// result as the baseline for that model.
func (h *Handler) apiIdentityCapture(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model     string `json:"model"`
		AccountID string `json:"accountId"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON"})
		return
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "model is required"})
		return
	}
	if !safeIdentityModelID(model) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "model id contains characters that cannot be stored safely"})
		return
	}

	account := h.identityResolveAccount(w, req.AccountID)
	if account == nil {
		return
	}

	logger.Infof("[IDENTITY] capture baseline model=%s account=%s", model, accountLabel(account))
	probes := runIdentityProbes(r.Context(), account, model, dispatchChat)
	if len(probes) == 0 {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": "No probe produced a result"})
		return
	}

	baseline := identityBaselineFrom(model, account.ID, probes)
	baseline.Note = strings.TrimSpace(req.Note)
	if err := saveIdentityBaseline(baseline); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "Save baseline: " + err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":       true,
		"model":         model,
		"accountId":     account.ID,
		"accountName":   accountLabel(account),
		"capturedAt":    baseline.CapturedAt,
		"probes":        baseline.Probes,
		"baselineSaved": true,
	})
}

// apiIdentityAudit runs the probes against a suspect account and compares the
// result with the frozen baseline.
func (h *Handler) apiIdentityAudit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model     string `json:"model"`
		AccountID string `json:"accountId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON"})
		return
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "model is required"})
		return
	}
	if !safeIdentityModelID(model) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "model id contains characters that cannot be stored safely"})
		return
	}

	baseline, err := loadIdentityBaseline(model)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "Load baseline: " + err.Error()})
		return
	}
	if baseline == nil {
		// Auditing without a baseline would spend tokens and then report nothing
		// useful, so this is refused up front with an actionable message.
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{
			"error": "No baseline captured for this model — run capture first",
		})
		return
	}

	account := h.identityResolveAccount(w, req.AccountID)
	if account == nil {
		return
	}

	logger.Infof("[IDENTITY] audit model=%s suspect=%s baseline=%s",
		model, accountLabel(account), baseline.SourceAccount)
	probes := runIdentityProbes(r.Context(), account, model, dispatchChat)
	verdict := compareIdentity(baseline, account.ID, probes)

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":         true,
		"model":           model,
		"accountId":       account.ID,
		"accountName":     accountLabel(account),
		"probes":          probes,
		"verdict":         verdict,
		"baselineAccount": baseline.SourceAccount,
		"capturedAt":      baseline.CapturedAt,
	})
}

// apiListIdentityBaselines lists the frozen baselines without running anything.
func (h *Handler) apiListIdentityBaselines(w http.ResponseWriter, r *http.Request) {
	dir := identityBaselineDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			json.NewEncoder(w).Encode(map[string]interface{}{"baselines": []interface{}{}})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		names = append(names, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(names)

	type row struct {
		Model         string             `json:"model"`
		Family        string             `json:"family"`
		SourceAccount string             `json:"sourceAccount"`
		CapturedAt    int64              `json:"capturedAt"`
		Probes        []identityProbeOut `json:"probes"`
		Note          string             `json:"note,omitempty"`
	}
	out := make([]row, 0, len(names))
	for _, model := range names {
		b, err := loadIdentityBaseline(model)
		if err != nil || b == nil {
			// A single unreadable baseline must not blank the whole list; the
			// operator needs to see the rest and notice the gap.
			logger.Warnf("[IDENTITY] skipping unreadable baseline %s: %v", model, err)
			continue
		}
		out = append(out, row{
			Model:         b.Model,
			Family:        b.Family,
			SourceAccount: b.SourceAccount,
			CapturedAt:    b.CapturedAt,
			Probes:        b.Probes,
			Note:          b.Note,
		})
	}

	json.NewEncoder(w).Encode(map[string]interface{}{"baselines": out})
}
