package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// M-WB-3: the builder's RBAC in deploy/install.yaml is exactly what the code
// uses. The test drives every code path that calls the API (builds, a rebuild,
// cancel, resume after a restart, start-up, the virtio-win lookup and the log
// readers) against the fake API server, then checks each recorded request, the
// way the API server's RBAC authorizer would, against the Roles and ClusterRoles
// bound to the builder's ServiceAccount, plus the check CDI's clone webhook makes.
// It also fails when a granted permission is never used, and when RBAC appears
// outside the work, golden-image and template namespaces or writes cluster-wide.
//
// The kit's own calls need no rule here: access reviews use the caller's token,
// and every authenticated user may read the community-tools-policy ConfigMap
// (the storefront's community-tools-policy-reader Role).

const installYAML = "../deploy/install.yaml"

type rbacRule struct {
	APIGroups     []string `yaml:"apiGroups"`
	Resources     []string `yaml:"resources"`
	Verbs         []string `yaml:"verbs"`
	ResourceNames []string `yaml:"resourceNames"`
}

type manifestDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name        string            `yaml:"name"`
		Namespace   string            `yaml:"namespace"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Rules   []rbacRule `yaml:"rules"`
	RoleRef struct {
		Kind string `yaml:"kind"`
		Name string `yaml:"name"`
	} `yaml:"roleRef"`
	Subjects []struct {
		Kind      string `yaml:"kind"`
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"subjects"`
	Spec struct {
		Strategy struct {
			Type string `yaml:"type"`
		} `yaml:"strategy"`
		Template struct {
			Spec struct {
				ServiceAccountName string `yaml:"serviceAccountName"`
				Containers         []struct {
					Name string `yaml:"name"`
					Env  []struct {
						Name  string `yaml:"name"`
						Value string `yaml:"value"`
					} `yaml:"env"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// grant is one rule in force for the ServiceAccount: in scope (a namespace), or
// everywhere when scope is "" (ClusterRoleBinding).
type grant struct {
	scope, role string
	rule        rbacRule
}

// access is one authorization decision the API server makes.
type access struct {
	verb, group, resource, namespace, name string
}

func (a access) String() string {
	ns := a.namespace
	if ns == "" {
		ns = "(cluster)"
	}
	res := a.resource
	if a.group != "" {
		res = a.group + "/" + res
	}
	return fmt.Sprintf("%s %s in %s", a.verb, res, ns)
}

type builderRBAC struct {
	workNS, goldenNS, templateNS string
	grants                       []grant
	roleNamespaces               map[string]bool
}

func loadManifest(t *testing.T) []manifestDoc {
	t.Helper()
	f, err := os.Open(installYAML)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var docs []manifestDoc
	dec := yaml.NewDecoder(f)
	for {
		var d manifestDoc
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				return docs
			}
			t.Fatalf("%s: %v", installYAML, err)
		}
		docs = append(docs, d)
	}
}

func loadBuilderRBAC(t *testing.T) builderRBAC {
	t.Helper()
	docs := loadManifest(t)
	var rb builderRBAC
	sa := ""
	for _, d := range docs {
		if d.Kind == "Deployment" && d.Metadata.Name == "windows-builder" {
			rb.workNS, sa = d.Metadata.Namespace, d.Spec.Template.Spec.ServiceAccountName
			for _, c := range d.Spec.Template.Spec.Containers {
				for _, e := range c.Env {
					switch e.Name {
					case "GOLDEN_IMAGE_NAMESPACE":
						rb.goldenNS = e.Value
					case "TEMPLATE_NAMESPACE":
						rb.templateNS = e.Value
					}
				}
			}
		}
	}
	if rb.workNS == "" || sa == "" || rb.goldenNS == "" || rb.templateNS == "" {
		t.Fatalf("builder Deployment: namespace %q, ServiceAccount %q, GOLDEN_IMAGE_NAMESPACE %q, TEMPLATE_NAMESPACE %q", rb.workNS, sa, rb.goldenNS, rb.templateNS)
	}

	rules := func(kind, ns, name string) []rbacRule {
		for _, d := range docs {
			if d.Kind == kind && d.Metadata.Name == name && (kind == "ClusterRole" || d.Metadata.Namespace == ns) {
				return d.Rules
			}
		}
		t.Fatalf("binding refers to %s %s/%s, which is not in %s", kind, ns, name, installYAML)
		return nil
	}
	rb.roleNamespaces = map[string]bool{}
	for _, d := range docs {
		switch d.Kind {
		case "Role", "RoleBinding":
			rb.roleNamespaces[d.Metadata.Namespace] = true
		}
		if d.Kind != "RoleBinding" && d.Kind != "ClusterRoleBinding" {
			continue
		}
		bound := false
		for _, s := range d.Subjects {
			bound = bound || (s.Kind == "ServiceAccount" && s.Name == sa && s.Namespace == rb.workNS)
		}
		if !bound {
			continue
		}
		scope := d.Metadata.Namespace // "" for a ClusterRoleBinding
		for _, r := range rules(d.RoleRef.Kind, scope, d.RoleRef.Name) {
			role := d.RoleRef.Kind + " " + d.RoleRef.Name
			if scope != "" {
				role = fmt.Sprintf("%s %s/%s", d.RoleRef.Kind, scope, d.RoleRef.Name)
			}
			rb.grants = append(rb.grants, grant{scope: scope, role: role, rule: r})
		}
	}
	return rb
}

func has(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// matches is RBAC's rule match for a request (no wildcards: the structure test
// rejects them). A rule with resourceNames never matches a request without a
// name, such as a create or a list without a metadata.name field selector.
func (g grant) matches(a access) bool {
	if g.scope != "" && g.scope != a.namespace {
		return false
	}
	r := g.rule
	return has(r.APIGroups, a.group) && has(r.Resources, a.resource) && has(r.Verbs, a.verb) &&
		(len(r.ResourceNames) == 0 || (a.name != "" && has(r.ResourceNames, a.name)))
}

func (rb builderRBAC) allowed(a access) *grant {
	for i := range rb.grants {
		if rb.grants[i].matches(a) {
			return &rb.grants[i]
		}
	}
	return nil
}

// accessesFor turns a recorded request into what the API server authorizes:
// the request itself, and for a DataVolume cloned from a PVC also CDI's check
// that the creator may create datavolumes/source in the source namespace.
func accessesFor(t *testing.T, c apiCall) []access {
	ref, ok := parseAPIPath(c.Path)
	if !ok {
		t.Errorf("unexpected API path %s", c.Path)
		return nil
	}
	a := access{group: ref.group, resource: ref.resource, namespace: ref.namespace, name: ref.name}
	if ref.subresource != "" {
		a.resource += "/" + ref.subresource
	}
	switch {
	case c.Method == http.MethodGet && ref.name == "":
		a.verb = "list"
		if c.Query.Get("watch") != "" {
			a.verb = "watch"
		}
		if n, ok := strings.CutPrefix(c.Query.Get("fieldSelector"), "metadata.name="); ok {
			a.name = n
		}
	case c.Method == http.MethodGet:
		a.verb = "get"
	case c.Method == http.MethodPost:
		a.verb = "create"
		a.name = "" // RBAC never sees the name of an object being created
	case c.Method == http.MethodPut:
		a.verb = "update"
	case c.Method == http.MethodPatch:
		a.verb = "patch"
	case c.Method == http.MethodDelete && ref.name == "":
		a.verb = "deletecollection"
	case c.Method == http.MethodDelete:
		a.verb = "delete"
	default:
		t.Errorf("unexpected method %s %s", c.Method, c.Path)
		return nil
	}
	out := []access{a}
	if a.verb == "create" && a.resource == "datavolumes" {
		if src := nestedMap(c.Body, "spec", "source", "pvc"); src != nil {
			out = append(out, access{verb: "create", group: "cdi.kubevirt.io", resource: "datavolumes/source",
				namespace: nestedString(src, "namespace"), name: nestedString(src, "name")})
		}
	}
	return out
}

// driveEveryAPIPath runs each code path that calls the Kubernetes API.
func driveEveryAPIPath(t *testing.T, rb builderRBAC) []apiCall {
	t.Helper()
	f, k8s := newFakeCluster(t)
	seedBuilderPod(t, f)
	ns := rb.workNS
	// Start-up sweep: an old Autounattend ConfigMap.
	f.put(objPath("", ns, "configmaps", "wb-sysprep-old"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-sysprep-old", "labels": map[string]interface{}{"app.kubernetes.io/part-of": "oct-windows-builder"}},
	})
	// An existing Windows Template to point at the golden disk.
	f.put(objPath("template.openshift.io", rb.templateNS, "templates", "windows2k22-server-medium"), map[string]interface{}{
		"metadata":   map[string]interface{}{"name": "windows2k22-server-medium", "namespace": rb.templateNS},
		"parameters": []interface{}{map[string]interface{}{"name": "DATA_SOURCE_NAME", "value": "win2k22"}},
	})
	m := NewManager(k8s, ns, rb.goldenNS, rb.templateNS)

	// A build that updates an existing Template, then a rebuild of the same disk
	// (replaces the golden DataVolume, updates the DataSource) with a new Template.
	req := buildRequest("win2k22")
	req.TemplateName, req.TemplateNamespace = "windows2k22-server-medium", rb.templateNS
	if rec := startAndWait(t, m, req); rec.Status != StatusReady {
		t.Fatalf("build: %s %s", rec.Status, rec.Message)
	}
	req.TemplateName, req.CustomTemplate = "windows2k22-golden", true
	if rec := startAndWait(t, m, req); rec.Status != StatusReady {
		t.Fatalf("rebuild: %s %s", rec.Status, rec.Message)
	}

	// Resume after a builder restart: the install VM's guest already shut down.
	f.put(objPath("kubevirt.io", ns, "virtualmachineinstances", "wb-install-win2k19"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-install-win2k19"},
		"status": map[string]interface{}{"phase": "Succeeded", "guestOSInfo": map[string]interface{}{"id": "mswindows"},
			"phaseTransitionTimestamps": []interface{}{map[string]interface{}{"phase": "Running", "phaseTransitionTimestamp": nowRFC3339()}}},
	})
	seedDV(f, "wb-install-win2k19", "Succeeded")
	m.running["win2k19"] = true
	m.resume(BuildRecord{DiskName: "win2k19", Status: StatusSysprep, GoldenNamespace: rb.goldenNS})
	if rec := m.builds["win2k19"]; rec == nil || rec.Status != StatusReady {
		t.Fatalf("resume: %+v", rec)
	}

	// Cancel.
	m.running["win10"] = true
	m.builds["win10"] = &BuildRecord{DiskName: "win10", Status: StatusInstalling, GoldenNamespace: rb.goldenNS}
	if _, err := m.Cancel("win10"); err != nil {
		t.Fatal(err)
	}

	// virtio-win lookup: the known namespaces, then a cluster-wide list by name.
	f.put(objPath("", "some-virt-namespace", "configmaps", "virtio-win"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "virtio-win", "namespace": "some-virt-namespace"},
		"data":     map[string]interface{}{"virtio-win-image": "registry.example/virtio-win:1"},
	})
	if img := m.clusterVirtioWinImage(); img != "registry.example/virtio-win:1" {
		t.Fatalf("virtio-win image %q", img)
	}

	// Log readers: Windows update progress and a failed ISO patch Job.
	pod := func(name, k, v string) {
		f.put(objPath("", ns, "pods", name), map[string]interface{}{"metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{k: v}}})
	}
	pod("virt-launcher-wb-install-win11-x", "kubevirt.io/domain", "wb-install-win11")
	pod("wb-noprompt-win11-x", "job-name", "wb-noprompt-win11")
	if s := m.guestUpdateStatus("wb-install-win11"); s == "" {
		t.Fatal("no update status read")
	}
	if s := m.jobLogSnippet("wb-noprompt-win11"); strings.Contains(s, "unavailable") || strings.Contains(s, "no pod") {
		t.Fatalf("job log: %s", s)
	}
	return f.recorded()
}

func TestBuilderRBACAllowsEveryAPICall(t *testing.T) {
	rb := loadBuilderRBAC(t)
	calls := driveEveryAPIPath(t, rb)

	var accesses []access
	for _, c := range calls {
		for _, a := range accessesFor(t, c) {
			accesses = append(accesses, a)
			if g := rb.allowed(a); g == nil {
				t.Errorf("RBAC denies %s (%s %s)", a, c.Method, c.Path)
			}
		}
	}
	// Least privilege: every verb on every resource granted is used somewhere.
	for _, g := range rb.grants {
		for _, verb := range g.rule.Verbs {
			for _, res := range g.rule.Resources {
				hit := false
				for _, a := range accesses {
					hit = hit || (a.verb == verb && a.resource == res && g.matches(a))
				}
				if !hit {
					t.Errorf("%s grants %s %s that the builder never uses", g.role, verb, res)
				}
			}
		}
	}
	if testing.Verbose() {
		seen := map[string]bool{}
		for _, a := range accesses {
			seen[a.String()] = true
		}
		list := make([]string, 0, len(seen))
		for s := range seen {
			list = append(list, s)
		}
		sort.Strings(list)
		t.Logf("API access the builder uses (%d):\n  %s", len(list), strings.Join(list, "\n  "))
	}
}

// RBAC only in the three namespaces, nothing written cluster-wide, no wildcards.
func TestBuilderRBACScope(t *testing.T) {
	rb := loadBuilderRBAC(t)
	want := map[string]bool{rb.workNS: true, rb.goldenNS: true, rb.templateNS: true}
	for ns := range rb.roleNamespaces {
		if !want[ns] {
			t.Errorf("Role or RoleBinding in namespace %s; the builder only works in %v", ns, want)
		}
	}
	for ns := range want {
		if !rb.roleNamespaces[ns] {
			t.Errorf("no Role in namespace %s, where the builder works", ns)
		}
	}
	for _, g := range rb.grants {
		for _, list := range [][]string{g.rule.APIGroups, g.rule.Resources, g.rule.Verbs, g.rule.ResourceNames} {
			if has(list, "*") {
				t.Errorf("%s: wildcard in %+v", g.role, g.rule)
			}
		}
		if g.scope != "" {
			continue
		}
		for _, v := range g.rule.Verbs {
			if v != "get" && v != "list" {
				t.Errorf("%s grants %s cluster-wide (%v); cluster-wide access must be read-only", g.role, v, g.rule.Resources)
			}
		}
		if len(g.rule.ResourceNames) == 0 {
			t.Errorf("%s reads %v in every namespace; limit it with resourceNames", g.role, g.rule.Resources)
		}
	}

	// What the old ClusterRole allowed and the new RBAC must not.
	for _, a := range []access{
		{verb: "create", group: "cdi.kubevirt.io", resource: "datavolumes", namespace: "default"},
		{verb: "delete", group: "cdi.kubevirt.io", resource: "datavolumes", namespace: "team-images"},
		{verb: "create", group: "kubevirt.io", resource: "virtualmachines", namespace: rb.goldenNS},
		{verb: "delete", group: "", resource: "persistentvolumeclaims", namespace: rb.goldenNS},
		{verb: "get", group: "", resource: "configmaps", namespace: "kube-system", name: "extension-apiserver-authentication"},
		{verb: "list", group: "", resource: "configmaps"},
		{verb: "update", group: "template.openshift.io", resource: "templates", namespace: "team-templates"},
		{verb: "list", group: "storage.k8s.io", resource: "storageclasses"},
		{verb: "get", group: "", resource: "secrets", namespace: rb.workNS, name: "windows-builder-tls"},
		{verb: "delete", group: "", resource: "pods", namespace: rb.workNS, name: "anything"},
	} {
		if g := rb.allowed(a); g != nil {
			t.Errorf("%s is allowed by %s", a, g.role)
		}
	}
}

// Storefront updates replace a Deployment's env except the variables listed in
// communitytools.io/preserve-env. Admins may tune AUTH_MODE; the golden-image and
// template namespaces must stay the bundle's, because the Roles are tied to them.
// And only one builder pod may run at a time.
func TestBuilderDeploymentSettings(t *testing.T) {
	for _, d := range loadManifest(t) {
		if d.Kind != "Deployment" || d.Metadata.Name != "windows-builder" {
			continue
		}
		var got []string
		for _, name := range strings.Split(d.Metadata.Annotations["communitytools.io/preserve-env"], ",") {
			if name = strings.TrimSpace(name); name != "" {
				got = append(got, name)
			}
		}
		if len(got) != 1 || got[0] != "AUTH_MODE" {
			t.Errorf("windows-builder preserve-env = %q, want just AUTH_MODE", got)
		}
		// Two builder pods would both resume and drive the same builds.
		if d.Spec.Strategy.Type != "Recreate" {
			t.Errorf("windows-builder strategy %q, want Recreate (one builder at a time)", d.Spec.Strategy.Type)
		}
		return
	}
	t.Fatal("no windows-builder Deployment")
}
