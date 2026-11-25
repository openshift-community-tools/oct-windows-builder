package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/kubeclient"
)

// The builder acts with its own ServiceAccount, which can write golden images,
// DataSources and Templates. Every API call is therefore checked against the
// caller's own RBAC (backend-security-kit, SelfSubjectAccessReview with the user
// token the console proxy forwards): a user may only have the builder do what they
// could do themselves with oc.
//
// Rule per route:
//   - start a build: create and delete DataVolumes (a rebuild deletes and
//     recreates the golden DataVolume), and create and update DataSources, in the
//     golden-image namespace the build writes to (from the request body, parsed
//     once and strictly, as Start resolves it); when a template is requested, also
//     create and update Templates in the template namespace (checked in the
//     handler, see templateAccess). Everything else the build writes is in the
//     builder's own namespace;
//   - cancel a build: the same rights in that build's golden namespace (cancel
//     only removes the build's own objects in the builder's namespace, but whoever
//     may cancel a build should be someone who could have started it);
//   - list or read builds, read the virtio-win image: list DataVolumes in the
//     default golden-image namespace (what the UI needs to show the builder at all).
//     OpenShift Virtualization grants that to every authenticated user (the
//     os-images view role), so reads are effectively open to logged-in users; build
//     records only hold names, status and the ISO host and path (no credentials,
//     query strings or Autounattend content), so that is acceptable;
//   - GET /healthz is public: the plugin polls it through the proxy to show whether
//     the builder is reachable, and it reveals nothing beyond liveness.

type buildReqKey struct{}

// buildNS is the target of a start request, resolved exactly as Manager.Start does.
type buildNS struct {
	golden, template, templateName string
}

// maxStartBody bounds the request body read for the permission checks. The server
// limits bodies as well; this keeps the parse itself cheap.
const maxStartBody = 1 << 20

// withBuildTarget parses the body of POST /api/v1/builds exactly once, strictly
// (unknown fields and trailing data are errors), so the permission checks, the
// template check and Start all see the same request: there is no second decode
// that could read a different namespace than the one that was checked. Any parse
// error is answered with 400 before a permission check runs. Other requests pass
// through untouched.
func (m *Manager) withBuildTarget(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/builds" {
			req, code, msg := decodeStartRequest(r.Body)
			_ = r.Body.Close()
			if code != 0 {
				writeJSON(w, code, map[string]string{"error": http.StatusText(code), "message": msg})
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), buildReqKey{}, req))
			r.Body = http.NoBody
		}
		next.ServeHTTP(w, r)
	})
}

// decodeStartRequest reads one JSON object and nothing else (whitespace aside).
func decodeStartRequest(body io.Reader) (StartBuildRequest, int, string) {
	var req StartBuildRequest
	lr := &io.LimitedReader{R: body, N: maxStartBody + 1}
	dec := json.NewDecoder(lr)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if lr.N <= 0 {
			return req, http.StatusRequestEntityTooLarge, "request too large"
		}
		return req, http.StatusBadRequest, "invalid JSON: " + err.Error()
	}
	if _, err := dec.Token(); err != io.EOF {
		if lr.N <= 0 {
			return req, http.StatusRequestEntityTooLarge, "request too large"
		}
		return req, http.StatusBadRequest, "invalid JSON: unexpected data after the request object"
	}
	return req, 0, ""
}

// startRequest is the request parsed by withBuildTarget.
func startRequest(r *http.Request) (StartBuildRequest, bool) {
	req, ok := r.Context().Value(buildReqKey{}).(StartBuildRequest)
	return req, ok
}

// resolveTarget applies the same defaults as Start.
func (m *Manager) resolveTarget(req StartBuildRequest) buildNS {
	t := buildNS{golden: req.GoldenNamespace, template: req.TemplateNamespace, templateName: req.TemplateName}
	if t.golden == "" {
		t.golden = m.defaultGoldenNS
	}
	if t.template == "" {
		t.template = m.defaultTemplateNS
	}
	return t
}

// startGoldenNS is the golden namespace of a start request. Without a parsed
// request (impossible behind withBuildTarget) the check uses the default.
func (m *Manager) startGoldenNS(r *http.Request) string {
	if req, ok := startRequest(r); ok {
		return m.resolveTarget(req).golden
	}
	return m.defaultGoldenNS
}

// recordGoldenNS is the golden namespace of an existing build (cancel, get). An
// unknown build falls back to the default; its handler answers 404 or 409 anyway.
func (m *Manager) recordGoldenNS(r *http.Request) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.builds[r.PathValue("disk")]; rec != nil && rec.GoldenNamespace != "" {
		return rec.GoldenNamespace
	}
	return m.defaultGoldenNS
}

func (m *Manager) defaultGolden(*http.Request) string { return m.defaultGoldenNS }

// routes is the permission table. Handlers and checks share one pattern each.
func (m *Manager) routes() []auth.Route {
	dv := func(verb string, ns auth.Extractor) auth.Check {
		return auth.Check{Verb: verb, Group: "cdi.kubevirt.io", Resource: "datavolumes", Namespace: ns}
	}
	ds := func(verb string, ns auth.Extractor) auth.Check {
		return auth.Check{Verb: verb, Group: "cdi.kubevirt.io", Resource: "datasources", Namespace: ns}
	}
	// A build creates the golden DataVolume, or deletes and recreates it when the
	// disk name already exists (a rebuild), then creates or replaces the DataSource.
	write := func(ns auth.Extractor) []auth.Check {
		return []auth.Check{dv("create", ns), dv("delete", ns), ds("create", ns), ds("update", ns)}
	}
	read := []auth.Check{dv("list", m.defaultGolden)}
	return []auth.Route{
		{Pattern: "GET /api/v1/builds", Checks: read, Handler: http.HandlerFunc(m.handleListBuilds)},
		{Pattern: "POST /api/v1/builds", Checks: write(m.startGoldenNS), Handler: http.HandlerFunc(m.handleStartBuild)},
		{Pattern: "GET /api/v1/builds/{disk}", Checks: read, Handler: http.HandlerFunc(m.handleGetBuild)},
		{Pattern: "POST /api/v1/builds/{disk}/cancel", Checks: write(m.recordGoldenNS), Handler: http.HandlerFunc(m.handleCancelBuild)},
		{Pattern: "GET /api/v1/virtio-win", Checks: read, Handler: http.HandlerFunc(m.handleVirtioWin)},
		{Pattern: "GET /healthz", Public: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})},
	}
}

// accessChecker is the part of the kit the template check needs (an interface so
// it can be tested without an API server).
type accessChecker interface {
	SelfSubjectAccessReview(ctx context.Context, userToken string, ra kubeclient.ResourceAttributes) (bool, string, error)
}

// templateAccess checks, as the caller, that they may create and update Templates
// in ns. The route table can't express "only when the body names a template", so
// this runs in the start handler and follows the kit's effective mode: enforce
// answers the error, audit logs a would-be denial and lets the request through.
// It returns 0 when the request may continue, else the HTTP status and message.
func (m *Manager) templateAccess(r *http.Request, ns string) (int, string) {
	mode := auth.Enforce
	if m.mode != nil {
		mode = m.mode()
	}
	if mode == auth.Off || m.access == nil {
		return 0, ""
	}
	deny := func(code int, msg string) (int, string) {
		if mode == auth.Audit {
			m.log().Warn("would be denied (audit mode)", "route", "POST /api/v1/builds", "reason", msg)
			return 0, ""
		}
		return code, msg
	}
	token := auth.UserToken(r.Context())
	if token == "" {
		return deny(http.StatusUnauthorized, "no user token: the request must come through the console")
	}
	for _, verb := range []string{"create", "update"} {
		ok, _, err := m.access.SelfSubjectAccessReview(r.Context(), token, kubeclient.ResourceAttributes{
			Namespace: ns, Verb: verb, Group: "template.openshift.io", Resource: "templates",
		})
		if err != nil {
			return deny(http.StatusServiceUnavailable, "could not check permissions: "+err.Error())
		}
		if !ok {
			return deny(http.StatusForbidden, fmt.Sprintf("needs %s templates (template.openshift.io) in %s", verb, ns))
		}
	}
	return 0, ""
}

func (m *Manager) log() *slog.Logger {
	if m.logger != nil {
		return m.logger
	}
	return slog.Default()
}
