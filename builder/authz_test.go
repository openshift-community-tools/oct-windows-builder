package main

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/kubeclient"
)

// fakeAPI answers SelfSubjectAccessReviews from a table: token -> allowed
// "verb group/resource ns" entries. Everything else is denied.
func fakeAPI(t *testing.T, allowed map[string][]string) (*httptest.Server, *kubeclient.Client) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			http.NotFound(w, r)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		var review struct {
			Spec struct {
				ResourceAttributes kubeclient.ResourceAttributes `json:"resourceAttributes"`
			} `json:"spec"`
		}
		_ = json.NewDecoder(r.Body).Decode(&review)
		ra := review.Spec.ResourceAttributes
		key := fmt.Sprintf("%s %s/%s %s", ra.Verb, ra.Group, ra.Resource, ra.Namespace)
		ok := false
		for _, a := range allowed[token] {
			ok = ok || a == key
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"allowed": ok}})
	}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	kc, err := kubeclient.New(srv.URL, ca, "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, kc
}

const golden = "openshift-virtualization-os-images"

// writer may start/cancel builds in ns (DataVolumes + DataSources).
func writer(ns string) []string {
	return []string{
		"create cdi.kubevirt.io/datavolumes " + ns,
		"create cdi.kubevirt.io/datasources " + ns,
		"update cdi.kubevirt.io/datasources " + ns,
	}
}

func setup(t *testing.T, mode auth.Mode, allowed map[string][]string) (*Manager, http.Handler) {
	t.Helper()
	_, kc := fakeAPI(t, allowed)
	m := NewManager(nil, "oct-windows-builder", golden, "openshift")
	m.builds["custom"] = &BuildRecord{DiskName: "custom", Status: StatusPending, GoldenNamespace: "team-golden"}
	authz, err := auth.New(auth.Options{Extension: "oct-windows-builder", Mode: mode, Client: kc}, m.routes())
	if err != nil {
		t.Fatal(err)
	}
	m.access, m.mode = kc, authz.EffectiveMode
	return m, m.withBuildTarget(authz.Handler())
}

func do(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// A body that passes authorization but that Start rejects before doing anything
// (unsupported ISO URL scheme): 400 means "got past the permission checks".
func startBody(extra string) string {
	return `{"diskName":"win","isoURL":"ftp://example.invalid/x.iso","autounattend":"x"` + extra + `}`
}

// The advisory case: a user with no roles must not start, cancel or list builds.
func TestNoRolesUserIsRefused(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{})
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/v1/builds", startBody("")},
		{"POST", "/api/v1/builds/custom/cancel", ""},
		{"GET", "/api/v1/builds", ""},
		{"GET", "/api/v1/builds/custom", ""},
		{"GET", "/api/v1/virtio-win", ""},
	} {
		w := do(h, c.method, c.path, "nobody", c.body)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: got %d, want 403 (%s)", c.method, c.path, w.Code, w.Body.String())
		}
	}
	if w := do(h, "POST", "/api/v1/builds", "", startBody("")); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: got %d, want 401", w.Code)
	}
}

// The checks use the golden namespace the request asks for, resolved like Start.
func TestStartChecksRequestedGoldenNamespace(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{"team": writer("team-golden")})
	if w := do(h, "POST", "/api/v1/builds", "team", startBody(`,"goldenNamespace":"team-golden"`)); w.Code != http.StatusBadRequest {
		t.Errorf("allowed namespace: got %d, want 400 from Start (%s)", w.Code, w.Body.String())
	}
	w := do(h, "POST", "/api/v1/builds", "team", startBody("")) // defaults to the shared golden namespace
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "datavolumes") {
		t.Errorf("default namespace: got %d %s, want 403 naming datavolumes", w.Code, w.Body.String())
	}
}

// Writing a DataSource needs update too: Start replaces an existing one.
func TestStartNeedsDataSourceUpdate(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{"partial": writer(golden)[:2]})
	if w := do(h, "POST", "/api/v1/builds", "partial", startBody("")); w.Code != http.StatusForbidden {
		t.Errorf("without update datasources: got %d, want 403", w.Code)
	}
}

// Templates are checked only when the request names one, in the template namespace.
func TestTemplateCheckedOnlyWhenRequested(t *testing.T) {
	tpl := append(writer(golden), "create template.openshift.io/templates openshift", "update template.openshift.io/templates openshift")
	_, h := setup(t, auth.Enforce, map[string][]string{"imager": writer(golden), "full": tpl})
	if w := do(h, "POST", "/api/v1/builds", "imager", startBody("")); w.Code != http.StatusBadRequest {
		t.Errorf("no template requested: got %d, want 400 from Start (%s)", w.Code, w.Body.String())
	}
	w := do(h, "POST", "/api/v1/builds", "imager", startBody(`,"templateName":"windows2k22-server-medium"`))
	var body struct{ Error, Message string }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error != "Forbidden" || !strings.Contains(body.Message, "needs create templates") {
		t.Errorf("template refusal should use the kit's shape, got %s", w.Body.String())
	}
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "templates") {
		t.Errorf("template without rights: got %d %s, want 403 naming templates", w.Code, w.Body.String())
	}
	if w := do(h, "POST", "/api/v1/builds", "full", startBody(`,"templateName":"windows2k22-server-medium"`)); w.Code != http.StatusBadRequest {
		t.Errorf("template with rights: got %d, want 400 from Start (%s)", w.Code, w.Body.String())
	}
}

// Cancel is checked in the namespace the build actually writes to.
func TestCancelChecksTheBuildsNamespace(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{"team": writer("team-golden"), "shared": writer(golden)})
	if w := do(h, "POST", "/api/v1/builds/custom/cancel", "team", ""); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
		t.Errorf("owner of the build's namespace: got %d, want past the checks", w.Code)
	}
	if w := do(h, "POST", "/api/v1/builds/custom/cancel", "shared", ""); w.Code != http.StatusForbidden {
		t.Errorf("rights only in another namespace: got %d, want 403", w.Code)
	}
}

// Readers need list DataVolumes in the golden namespace, as the UI does.
func TestReadersCanList(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{"viewer": {"list cdi.kubevirt.io/datavolumes " + golden}})
	for _, p := range []string{"/api/v1/builds", "/api/v1/builds/custom", "/api/v1/virtio-win"} {
		if w := do(h, "GET", p, "viewer", ""); w.Code != http.StatusOK {
			t.Errorf("GET %s: got %d, want 200", p, w.Code)
		}
	}
	if w := do(h, "POST", "/api/v1/builds", "viewer", startBody("")); w.Code != http.StatusForbidden {
		t.Errorf("viewer starting a build: got %d, want 403", w.Code)
	}
}

// Audit mode logs instead of refusing, including the template check.
func TestAuditModeLetsRequestsThrough(t *testing.T) {
	_, h := setup(t, auth.Audit, map[string][]string{})
	if w := do(h, "POST", "/api/v1/builds", "nobody", startBody(`,"templateName":"t"`)); w.Code != http.StatusBadRequest {
		t.Errorf("audit: got %d, want 400 from Start (%s)", w.Code, w.Body.String())
	}
}

// Start rejects namespaces and template names that aren't valid names, so the
// namespace that was checked is the one that is written.
func TestStartRejectsInvalidNames(t *testing.T) {
	m := NewManager(nil, "oct-windows-builder", golden, "openshift")
	for _, req := range []StartBuildRequest{
		{DiskName: "win", ISOURL: "https://x/y.iso", Autounattend: "x", GoldenNamespace: " " + golden},
		{DiskName: "win", ISOURL: "https://x/y.iso", Autounattend: "x", TemplateNamespace: "Bad_NS"},
		{DiskName: "win", ISOURL: "https://x/y.iso", Autounattend: "x", TemplateName: "../x"},
	} {
		if _, err := m.Start(req); err == nil || !strings.Contains(err.Error(), "valid") {
			t.Errorf("%+v: got %v, want a validation error", req, err)
		}
	}
}

func TestOversizedStartBodyIsRefused(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{})
	if w := do(h, "POST", "/api/v1/builds", "nobody", `{"x":"`+strings.Repeat("a", maxStartBody)+`"}`); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("got %d, want 413", w.Code)
	}
}

// The plugin polls /healthz through the proxy: it must not need a user or a rule.
func TestHealthzIsPublic(t *testing.T) {
	_, h := setup(t, auth.Enforce, map[string][]string{})
	if w := do(h, "GET", "/healthz", "", ""); w.Code != http.StatusOK {
		t.Errorf("GET /healthz without a token: got %d, want 200", w.Code)
	}
}
