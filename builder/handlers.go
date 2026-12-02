package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

func (m *Manager) handleListBuilds(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"builds": m.List()})
}

func (m *Manager) handleStartBuild(w http.ResponseWriter, r *http.Request) {
	// Parsed once by withBuildTarget; the permission checks used this same value.
	req, ok := startRequest(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	// Templates are only written when the request names one, so that check can't
	// live in the route table (authz.go).
	if t := m.resolveTarget(req); t.templateName != "" {
		if code, msg := m.templateAccess(r, t.template); code != 0 {
			// Same shape as the kit's own refusals: error = status, message = reason.
			logf("request denied: POST /api/v1/builds: %d %s", code, msg)
			writeJSON(w, code, map[string]string{"error": http.StatusText(code), "message": msg})
			return
		}
	}
	rec, err := m.Start(req)
	if err != nil {
		code := http.StatusBadRequest
		var busy startConflict
		if errors.As(err, &busy) {
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, rec)
}

func (m *Manager) handleVirtioWin(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"image": m.clusterVirtioWinImage()})
}

// BuilderConfig is GET /api/v1/config: the namespaces the builder writes golden
// images and Templates to. Its Roles cover only these, so the plugin offers only
// Templates from templateNamespace.
type BuilderConfig struct {
	GoldenNamespace   string `json:"goldenNamespace"`
	TemplateNamespace string `json:"templateNamespace"`
}

func (m *Manager) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, BuilderConfig{GoldenNamespace: m.defaultGoldenNS, TemplateNamespace: m.defaultTemplateNS})
}

func (m *Manager) handleGetBuild(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	rec := m.builds[r.PathValue("disk")]
	m.mu.Unlock()
	if rec == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handleCancelBuild: POST /api/v1/builds/{disk}/cancel
func (m *Manager) handleCancelBuild(w http.ResponseWriter, r *http.Request) {
	rec, err := m.Cancel(r.PathValue("disk"))
	switch err {
	case nil:
		writeJSON(w, http.StatusOK, rec)
	case errNotRunning, errFinishing:
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
