package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCluster is a small in-memory Kubernetes API for driving the builder end to
// end: objects are kept by path, DataVolumes and Jobs finish at once, and a new
// VirtualMachine gets a VMI whose guest already ran (guest agent seen) and shut
// down after sysprep. Every request is recorded so tests can check what the
// builder did, and that deploy/install.yaml allows it (rbac_test.go).
type fakeCluster struct {
	mu      sync.Mutex
	objects map[string]map[string]interface{}
	calls   []apiCall
	// vmiPhase is the phase a new install VM's VMI reports (default Succeeded).
	vmiPhase string
	// failures answers the next requests for "METHOD path" with an error status.
	failures map[string]*injectedFailure
	// jobsPending: new Jobs never finish (default: they succeed at once).
	jobsPending bool
	// deleteDelay (nanoseconds) slows every DELETE down, outside the lock.
	deleteDelay atomic.Int64
}

type injectedFailure struct{ code, left int }

// failNext makes the next n requests "method path" fail with code.
func (f *fakeCluster) failNext(method, path string, code, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[method+" "+path] = &injectedFailure{code: code, left: n}
}

type apiCall struct {
	Method string
	Path   string
	Query  url.Values
	Body   map[string]interface{}
}

func newFakeCluster(t *testing.T) (*fakeCluster, *K8sClient) {
	t.Helper()
	f := &fakeCluster{objects: map[string]map[string]interface{}{}, vmiPhase: "Succeeded", failures: map[string]*injectedFailure{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	c, err := newK8sClient(srv.URL, certPEM(srv), tokenFile(t))
	if err != nil {
		t.Fatal(err)
	}
	// No 5s pause after deleting the install VM, no pause between retries, and
	// short pauses between Job checks.
	grace, retryWait, jobWait := vmReleaseGrace, pollRetryWait, jobPollWait
	vmReleaseGrace, pollRetryWait, jobPollWait = 0, 0, 10*time.Millisecond
	t.Cleanup(func() { vmReleaseGrace, pollRetryWait, jobPollWait = grace, retryWait, jobWait })
	return f, c
}

// apiRef is a request path taken apart the way the API server's authorizer sees it.
type apiRef struct {
	group, namespace, resource, name, subresource string
}

func parseAPIPath(p string) (apiRef, bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	var r apiRef
	switch {
	case len(parts) >= 2 && parts[0] == "api":
		parts = parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		r.group = parts[1]
		parts = parts[3:]
	default:
		return r, false
	}
	if len(parts) >= 3 && parts[0] == "namespaces" {
		r.namespace = parts[1]
		parts = parts[2:]
	}
	if len(parts) == 0 || len(parts) > 3 {
		return r, false
	}
	r.resource = parts[0]
	if len(parts) > 1 {
		r.name = parts[1]
	}
	if len(parts) > 2 {
		r.subresource = parts[2]
	}
	return r, true
}

func objPath(group, ns, resource, name string) string {
	prefix := "/api/v1"
	switch group {
	case "":
	case "cdi.kubevirt.io":
		prefix = "/apis/cdi.kubevirt.io/v1beta1"
	default:
		prefix = "/apis/" + group + "/v1"
	}
	return fmt.Sprintf("%s/namespaces/%s/%s/%s", prefix, ns, resource, name)
}

func (f *fakeCluster) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		time.Sleep(time.Duration(f.deleteDelay.Load()))
	}
	var body map[string]interface{}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, apiCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: body})
	ref, ok := parseAPIPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	reply := func(code int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	status := func(code int) { reply(code, map[string]interface{}{"kind": "Status", "code": code}) }
	if inj := f.failures[r.Method+" "+r.URL.Path]; inj != nil && inj.left > 0 {
		inj.left--
		status(inj.code)
		return
	}
	obj := f.objects[r.URL.Path]
	switch {
	case r.Method == http.MethodGet && ref.subresource == "log":
		_, _ = w.Write([]byte("wb-update: pass 1/8: checking for updates\n"))
	case r.Method == http.MethodGet && ref.name == "":
		reply(http.StatusOK, map[string]interface{}{"items": f.list(ref, r.URL.Query())})
	case r.Method == http.MethodGet, r.Method == http.MethodPut, r.Method == http.MethodPatch, r.Method == http.MethodDelete:
		if obj == nil {
			status(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPut:
			f.objects[r.URL.Path] = body
			obj = body
		case http.MethodPatch:
			mergePatch(obj, body)
		case http.MethodDelete:
			f.remove(r.URL.Path, ref)
		}
		reply(http.StatusOK, obj)
	case r.Method == http.MethodPost:
		key := r.URL.Path + "/" + nestedString(body, "metadata", "name")
		if f.objects[key] != nil {
			status(http.StatusConflict)
			return
		}
		nestedMap(body, "metadata")["creationTimestamp"] = nowRFC3339()
		f.objects[key] = body
		f.react(ref, body)
		reply(http.StatusCreated, body)
	default:
		status(http.StatusMethodNotAllowed)
	}
}

// list returns the objects of ref's kind (in ref's namespace, or in all of them),
// filtered by a single label selector k=v and a metadata.name field selector.
func (f *fakeCluster) list(ref apiRef, q url.Values) []interface{} {
	k, v, _ := strings.Cut(q.Get("labelSelector"), "=")
	name := strings.TrimPrefix(q.Get("fieldSelector"), "metadata.name=")
	out := []interface{}{}
	for p, obj := range f.objects {
		o, _ := parseAPIPath(p)
		if o.group != ref.group || o.resource != ref.resource || (ref.namespace != "" && o.namespace != ref.namespace) {
			continue
		}
		if k != "" && nestedString(obj, "metadata", "labels", k) != v {
			continue
		}
		if name != "" && o.name != name {
			continue
		}
		out = append(out, obj)
	}
	return out
}

// react plays the controllers: CDI imports at once (and owns a PVC of the same
// name), Jobs succeed, and a VM gets its VMI.
func (f *fakeCluster) react(ref apiRef, obj map[string]interface{}) {
	name := nestedString(obj, "metadata", "name")
	switch ref.resource {
	case "datavolumes":
		obj["status"] = map[string]interface{}{"phase": "Succeeded"}
		f.objects[objPath("", ref.namespace, "persistentvolumeclaims", name)] = map[string]interface{}{
			"metadata": map[string]interface{}{"name": name, "namespace": ref.namespace},
			"spec": map[string]interface{}{
				"volumeMode": "Filesystem",
				"resources":  map[string]interface{}{"requests": map[string]interface{}{"storage": "60Gi"}},
			},
		}
	case "jobs":
		if !f.jobsPending {
			obj["status"] = map[string]interface{}{"succeeded": 1}
		}
	case "virtualmachines":
		now := time.Now().UTC().Format(time.RFC3339)
		f.objects[objPath("kubevirt.io", ref.namespace, "virtualmachineinstances", name)] = map[string]interface{}{
			"metadata": map[string]interface{}{"name": name, "namespace": ref.namespace, "creationTimestamp": now},
			"status": map[string]interface{}{
				"phase":                     f.vmiPhase,
				"guestOSInfo":               map[string]interface{}{"id": "mswindows"},
				"phaseTransitionTimestamps": []interface{}{map[string]interface{}{"phase": "Running", "phaseTransitionTimestamp": now}},
			},
		}
	}
}

// remove deletes an object and what the cluster would garbage-collect with it.
func (f *fakeCluster) remove(p string, ref apiRef) {
	delete(f.objects, p)
	switch ref.resource {
	case "datavolumes":
		delete(f.objects, objPath("", ref.namespace, "persistentvolumeclaims", ref.name))
	case "virtualmachines":
		delete(f.objects, objPath("kubevirt.io", ref.namespace, "virtualmachineinstances", ref.name))
	}
}

func mergePatch(dst, patch map[string]interface{}) {
	for k, v := range patch {
		pm, ok := v.(map[string]interface{})
		dm, ok2 := dst[k].(map[string]interface{})
		if ok && ok2 {
			mergePatch(dm, pm)
			continue
		}
		if ok {
			dm = map[string]interface{}{}
			mergePatch(dm, pm)
			dst[k] = dm
			continue
		}
		dst[k] = v
	}
}

func (f *fakeCluster) setJobsPending(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobsPending = v
}

func (f *fakeCluster) put(p string, obj map[string]interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[p] = obj
}

func (f *fakeCluster) has(p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[p] != nil
}

func (f *fakeCluster) get(p string) map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[p]
}

func (f *fakeCluster) recorded() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiCall(nil), f.calls...)
}

// startAndWait starts a build and waits for its goroutine to end.
func startAndWait(t *testing.T, m *Manager, req StartBuildRequest) BuildRecord {
	t.Helper()
	if _, err := m.Start(req); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		m.mu.Lock()
		running := m.running[req.DiskName]
		rec := *m.builds[req.DiskName]
		m.mu.Unlock()
		if !running {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("build still running: %+v", rec)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const testWorkNS = "oct-windows-builder"

// seedBuilderPod lets builderImage read the builder's own image (POD_NAME).
func seedBuilderPod(t *testing.T, f *fakeCluster) {
	t.Setenv("BUILDER_IMAGE", "")
	t.Setenv("POD_NAME", "windows-builder-0")
	f.put(objPath("", testWorkNS, "pods", "windows-builder-0"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "windows-builder-0", "namespace": testWorkNS},
		"spec": map[string]interface{}{"containers": []interface{}{
			map[string]interface{}{"name": "windows-builder", "image": "registry.example/builder:test"},
		}},
	})
}

func buildRequest(disk string) StartBuildRequest {
	return StartBuildRequest{
		DiskName:     disk,
		ISOURL:       "https://isos.example/windows.iso",
		Autounattend: "<unattend><AdministratorPassword><Value>s3cret</Value></AdministratorPassword></unattend>",
		VirtioImage:  "registry.example/virtio-win:latest",
	}
}
