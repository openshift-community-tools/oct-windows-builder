package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The objects a build of disk leaves in the work namespace.
func buildObjects(disk string) map[string]string {
	return map[string]string{
		"Autounattend Secret": objPath("", testWorkNS, "secrets", "wb-sysprep-"+disk),
		"install VM":          objPath("kubevirt.io", testWorkNS, "virtualmachines", "wb-install-"+disk),
		"install DataVolume":  objPath("cdi.kubevirt.io", testWorkNS, "datavolumes", "wb-install-"+disk),
		"install PVC":         objPath("", testWorkNS, "persistentvolumeclaims", "wb-install-"+disk),
		"ISO DataVolume":      objPath("cdi.kubevirt.io", testWorkNS, "datavolumes", "wb-iso-"+disk),
		"ISO PVC":             objPath("", testWorkNS, "persistentvolumeclaims", "wb-iso-"+disk),
	}
}

// isoObjects are kept after a finished import, for the next build of the disk.
var isoObjects = map[string]bool{"ISO DataVolume": true, "ISO PVC": true}

// M-WB-5: the Autounattend goes into a Secret the install VM mounts, never into a
// ConfigMap, and a successful build deletes it with the install VM and disk. The
// finished ISO import stays, and a rebuild with the same URL reuses it.
func TestSuccessfulBuildRemovesAutounattendAndDisks(t *testing.T) {
	f, k8s := newFakeCluster(t)
	seedBuilderPod(t, f)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	req := buildRequest("win2k22")

	if rec := startAndWait(t, m, req); rec.Status != StatusReady {
		t.Fatalf("build ended %s: %s", rec.Status, rec.Message)
	}

	var secretCreated, vmUsesSecret bool
	for _, c := range f.recorded() {
		raw, _ := json.Marshal(c.Body)
		if strings.Contains(c.Path, "/configmaps") && strings.Contains(string(raw), "s3cret") {
			t.Errorf("%s %s wrote the Autounattend into a ConfigMap", c.Method, c.Path)
		}
		if c.Method == "POST" && c.Path == "/api/v1/namespaces/"+testWorkNS+"/secrets" {
			data := nestedMap(c.Body, "stringData")
			secretCreated = nestedString(c.Body, "metadata", "name") == "wb-sysprep-win2k22" &&
				data["autounattend.xml"] == req.Autounattend && data["Autounattend.xml"] == req.Autounattend
		}
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/virtualmachines") {
			vols, _ := nestedMap(c.Body, "spec", "template", "spec")["volumes"].([]interface{})
			for _, v := range vols {
				vm, _ := v.(map[string]interface{})
				if vm["name"] == "sysprep" {
					vmUsesSecret = nestedString(vm, "secret", "secretName") == "wb-sysprep-win2k22" && vm["configMap"] == nil
				}
			}
		}
	}
	if !secretCreated {
		t.Error("the answer files were not stored in Secret wb-sysprep-win2k22")
	}
	if !vmUsesSecret {
		t.Error("the install VM's sysprep CD must come from the Secret")
	}
	for what, p := range buildObjects("win2k22") {
		if f.has(p) != isoObjects[what] {
			t.Errorf("%s: present = %v after a successful build, want %v (%s)", what, f.has(p), isoObjects[what], p)
		}
	}
	assertPatchJobGone(t, f, "win2k22")
	for _, p := range []string{
		objPath("cdi.kubevirt.io", golden, "datavolumes", "win2k22"),
		objPath("cdi.kubevirt.io", golden, "datasources", "win2k22"),
	} {
		if !f.has(p) {
			t.Errorf("%s missing: the golden disk must stay", p)
		}
	}

	// Ready is recorded before the cleanup: a restart during it keeps the build Ready.
	readyAt, cleanupAt := -1, -1
	for i, c := range f.recorded() {
		if c.Method == "PUT" && strings.HasSuffix(c.Path, "/configmaps/wb-build-win2k22") &&
			nestedString(c.Body, "metadata", "labels", "oct-windows-builder/status") == string(StatusReady) && readyAt < 0 {
			readyAt = i
		}
		if c.Method == "DELETE" && strings.HasSuffix(c.Path, "/secrets/wb-sysprep-win2k22") {
			cleanupAt = i
		}
	}
	if readyAt < 0 || cleanupAt < readyAt {
		t.Errorf("Ready recorded at call %d, final cleanup at call %d: Ready must come first", readyAt, cleanupAt)
	}

	// A rebuild with the same ISO URL reuses the import: no second download.
	if rec := startAndWait(t, m, req); rec.Status != StatusReady {
		t.Fatalf("rebuild ended %s: %s", rec.Status, rec.Message)
	}
	isoCreates := 0
	for _, c := range f.recorded() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/datavolumes") && nestedString(c.Body, "metadata", "name") == "wb-iso-win2k22" {
			isoCreates++
		}
	}
	if isoCreates != 1 {
		t.Errorf("ISO imported %d times over two builds, want once", isoCreates)
	}
}

// A build resumed from an earlier version's record may name a Template outside
// the template namespace (no RBAC there): finish the golden disk and DataSource,
// leave the Template alone and say so.
func TestResumeSkipsTemplateOutsideTheTemplateNamespace(t *testing.T) {
	f, k8s := newFakeCluster(t)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	f.put(objPath("kubevirt.io", testWorkNS, "virtualmachineinstances", "wb-install-win2k22"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-install-win2k22"},
		"status": map[string]interface{}{"phase": "Succeeded", "guestOSInfo": map[string]interface{}{"id": "mswindows"},
			"phaseTransitionTimestamps": []interface{}{map[string]interface{}{"phase": "Running", "phaseTransitionTimestamp": nowRFC3339()}}},
	})
	seedDV(f, "wb-install-win2k22", "Succeeded")
	m.running["win2k22"] = true

	m.resume(BuildRecord{DiskName: "win2k22", Status: StatusSysprep, GoldenNamespace: golden,
		TemplateName: "windows2k22-server-medium", TemplateNamespace: "team-templates"})
	rec := m.builds["win2k22"]
	if rec == nil || rec.Status != StatusReady || !strings.Contains(rec.Message, "team-templates/windows2k22-server-medium not updated") {
		t.Fatalf("got %+v, want Ready saying the Template was not updated", rec)
	}
	if !f.has(objPath("cdi.kubevirt.io", golden, "datasources", "win2k22")) {
		t.Error("the DataSource must still be written")
	}
	for _, c := range f.recorded() {
		if strings.Contains(c.Path, "/templates") {
			t.Errorf("%s %s: the Template outside the template namespace must not be touched", c.Method, c.Path)
		}
	}
}

// A long build survives a few refused or failed polls (the storefront re-applying
// the builder's Roles during an update, an API server restart), but not many.
func TestWaitLoopsRetryTransientErrors(t *testing.T) {
	f, k8s := newFakeCluster(t)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	dv := objPath("cdi.kubevirt.io", testWorkNS, "datavolumes", "wb-iso-win10")
	seedDV(f, "wb-iso-win10", "Succeeded")
	vmi := objPath("kubevirt.io", testWorkNS, "virtualmachineinstances", "wb-install-win10")
	f.put(vmi, map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-install-win10"},
		"status": map[string]interface{}{"phase": "Succeeded", "guestOSInfo": map[string]interface{}{"id": "mswindows"},
			"phaseTransitionTimestamps": []interface{}{map[string]interface{}{"phase": "Running", "phaseTransitionTimestamp": nowRFC3339()}}},
	})
	job := "/apis/batch/v1/namespaces/" + testWorkNS + "/jobs/wb-noprompt-win10"
	f.put(job, map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-noprompt-win10"}, "status": map[string]interface{}{"succeeded": 1}})

	for _, code := range []int{403, 503} {
		f.failNext("GET", dv, code, pollRetries)
		if _, err := waitPhase(k8s, dv, "Succeeded", time.Minute, []string{"Failed"}); err != nil {
			t.Errorf("DataVolume wait after %d x %d: %v", pollRetries, code, err)
		}
	}
	f.failNext("GET", vmi, 500, 2)
	if err := m.waitVMI("wb-install-win10", time.Time{}); err != nil {
		t.Errorf("VMI wait after 2 x 500: %v", err)
	}
	f.failNext("GET", job, 403, 3)
	if err := m.waitJob("wb-noprompt-win10", time.Minute, nil); err != nil {
		t.Errorf("Job wait after 3 x 403: %v", err)
	}

	f.failNext("GET", dv, 403, pollRetries+1)
	if _, err := waitPhase(k8s, dv, "Succeeded", time.Minute, []string{"Failed"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a lasting 403 must fail the wait, got %v", err)
	}
	f.failNext("GET", dv, 400, 1)
	if _, err := waitPhase(k8s, dv, "Succeeded", time.Minute, []string{"Failed"}); err == nil {
		t.Error("a 400 is not transient and must not be retried")
	}
	if !transientGetError(0) || transientGetError(404) || transientGetError(200) {
		t.Error("no response is transient; 404 and a bad body are not")
	}
}

// A failed build keeps its objects for inspection; the next build replaces them.
func TestFailedBuildKeepsItsObjects(t *testing.T) {
	f, k8s := newFakeCluster(t)
	seedBuilderPod(t, f)
	f.vmiPhase = "Failed"
	m := NewManager(k8s, testWorkNS, golden, "openshift")

	if rec := startAndWait(t, m, buildRequest("win11")); rec.Status != StatusError {
		t.Fatalf("build ended %s, want Error", rec.Status)
	}
	for what, p := range buildObjects("win11") {
		if !f.has(p) {
			t.Errorf("%s removed after a failed build; keep it for inspection (%s)", what, p)
		}
	}
	// The ISO patch Job is deleted as soon as it succeeded, not by a cleanup.
	assertPatchJobGone(t, f, "win11")
}

// The finished ISO patch Job's pod keeps the ISO PVC in use: the Job must be gone,
// deleted with its pod (background propagation; a Job's default orphans it).
func assertPatchJobGone(t *testing.T, f *fakeCluster, disk string) {
	t.Helper()
	job := objPath("batch", testWorkNS, "jobs", "wb-noprompt-"+disk)
	if f.has(job) {
		t.Errorf("ISO patch Job left behind (%s)", job)
	}
	deleted := false
	for _, c := range f.recorded() {
		if c.Method == "DELETE" && c.Path == job {
			deleted = true
			if c.Query.Get("propagationPolicy") != "Background" {
				t.Errorf("ISO patch Job deleted with propagationPolicy %q, want Background (its pod holds the ISO)", c.Query.Get("propagationPolicy"))
			}
		}
	}
	if !deleted {
		t.Errorf("ISO patch Job %s never deleted", job)
	}
}

func seedDV(f *fakeCluster, name, phase string) {
	f.put(objPath("cdi.kubevirt.io", testWorkNS, "datavolumes", name), map[string]interface{}{
		"metadata": map[string]interface{}{"name": name},
		"status":   map[string]interface{}{"phase": phase},
	})
	f.put(objPath("", testWorkNS, "persistentvolumeclaims", name), map[string]interface{}{
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"resources": map[string]interface{}{"requests": map[string]interface{}{"storage": "60Gi"}}},
	})
}

// Cancel deletes the Autounattend Secret, the install VM and disk, the ISO patch
// Job, and an unfinished ISO import; a finished ISO is kept for the next build of
// the disk.
func TestCancelRemovesAutounattend(t *testing.T) {
	for _, isoPhase := range []string{"Succeeded", "ImportInProgress"} {
		f, k8s := newFakeCluster(t)
		m := NewManager(k8s, testWorkNS, golden, "openshift")
		objs := buildObjects("win10")
		f.put(objs["Autounattend Secret"], map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-sysprep-win10"}})
		f.put(objs["install VM"], map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-install-win10"}})
		legacy := objPath("", testWorkNS, "configmaps", "wb-sysprep-win10")
		f.put(legacy, map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-sysprep-win10"}})
		seedDV(f, "wb-install-win10", "Succeeded")
		seedDV(f, "wb-iso-win10", isoPhase)
		f.put(objPath("batch", testWorkNS, "jobs", "wb-noprompt-win10"), map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-noprompt-win10"}})
		m.running["win10"] = true
		m.builds["win10"] = &BuildRecord{DiskName: "win10", Status: StatusInstalling}

		if _, err := m.Cancel("win10"); err != nil {
			t.Fatal(err)
		}
		for _, what := range []string{"Autounattend Secret", "install VM", "install DataVolume", "install PVC"} {
			if f.has(objs[what]) {
				t.Errorf("ISO %s: %s left behind after cancel", isoPhase, what)
			}
		}
		if f.has(legacy) {
			t.Errorf("ISO %s: old Autounattend ConfigMap left behind after cancel", isoPhase)
		}
		assertPatchJobGone(t, f, "win10")
		kept := f.has(objs["ISO DataVolume"]) && f.has(objs["ISO PVC"])
		if want := isoPhase == "Succeeded"; kept != want {
			t.Errorf("ISO %s: ISO kept = %v, want %v", isoPhase, kept, want)
		}
	}
}

// A cancel that lands while a step is still creating objects is cleaned up when
// the build's goroutine stops.
func TestCancelledBuildCleansUpOnExit(t *testing.T) {
	f, k8s := newFakeCluster(t)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	objs := buildObjects("win2k19")
	f.put(objs["Autounattend Secret"], map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-sysprep-win2k19"}})
	seedDV(f, "wb-install-win2k19", "Succeeded")
	m.running["win2k19"] = true
	m.cancelled["win2k19"] = true

	m.cleanupIfCancelled("win2k19")
	for _, what := range []string{"Autounattend Secret", "install DataVolume", "install PVC"} {
		if f.has(objs[what]) {
			t.Errorf("%s created after the cancel was left behind", what)
		}
	}
}

// Earlier versions left the Autounattend in ConfigMap wb-sysprep-<disk>. The
// builder deletes those at start, except while the disk's install VM exists.
func TestStartupDeletesOldAutounattendConfigMaps(t *testing.T) {
	f, k8s := newFakeCluster(t)
	cm := func(disk string) string { return objPath("", testWorkNS, "configmaps", "wb-sysprep-"+disk) }
	for _, disk := range []string{"win2k16", "win11"} {
		f.put(cm(disk), map[string]interface{}{
			"metadata": map[string]interface{}{"name": "wb-sysprep-" + disk, "labels": map[string]interface{}{"app.kubernetes.io/part-of": "oct-windows-builder"}},
			"data":     map[string]interface{}{"autounattend.xml": "<unattend/>"},
		})
	}
	f.put(objPath("kubevirt.io", testWorkNS, "virtualmachines", "wb-install-win11"), map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-install-win11"}})
	// win10's install VM can't be read: not a clean 404, so keep its ConfigMap.
	f.put(cm("win10"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-sysprep-win10", "labels": map[string]interface{}{"app.kubernetes.io/part-of": "oct-windows-builder"}},
	})
	f.failNext("GET", objPath("kubevirt.io", testWorkNS, "virtualmachines", "wb-install-win10"), 500, 1)

	NewManager(k8s, testWorkNS, golden, "openshift")
	if f.has(cm("win2k16")) {
		t.Error("old Autounattend ConfigMap of a finished build must be deleted at start")
	}
	if !f.has(cm("win11")) {
		t.Error("keep the old ConfigMap while the install VM that may mount it exists")
	}
	if !f.has(cm("win10")) {
		t.Error("keep the old ConfigMap when the install VM couldn't be checked")
	}
}

// M-WB-6: preflight cleanup deletes the old install VM and VMI and leaves the
// virt-launcher pod to KubeVirt; the builder has no RBAC to delete pods (the old
// pod delete always failed with 403, silently).
func TestPreflightCleanupDeletesNoPods(t *testing.T) {
	f, k8s := newFakeCluster(t)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	f.put(objPath("kubevirt.io", testWorkNS, "virtualmachines", "wb-install-win2k25"), map[string]interface{}{"metadata": map[string]interface{}{"name": "wb-install-win2k25"}})
	f.put(objPath("", testWorkNS, "pods", "virt-launcher-wb-install-win2k25-abcde"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "virt-launcher-wb-install-win2k25-abcde", "labels": map[string]interface{}{"kubevirt.io/domain": "wb-install-win2k25"}},
	})

	m.preflightCleanup("win2k25")
	if f.has(objPath("kubevirt.io", testWorkNS, "virtualmachines", "wb-install-win2k25")) {
		t.Error("old install VM not deleted")
	}
	for _, c := range f.recorded() {
		if ref, _ := parseAPIPath(c.Path); ref.resource == "pods" && c.Method != "GET" {
			t.Errorf("preflight cleanup made %s %s; pods are KubeVirt's to delete", c.Method, c.Path)
		}
	}
}

// startUntilPatchJob starts a build of disk whose ISO patch Job never finishes,
// and returns once the Job exists.
func startUntilPatchJob(t *testing.T, f *fakeCluster, m *Manager, disk string) string {
	t.Helper()
	f.setJobsPending(true)
	if _, err := m.Start(buildRequest(disk)); err != nil {
		t.Fatal(err)
	}
	job := objPath("batch", testWorkNS, "jobs", "wb-noprompt-"+disk)
	for deadline := time.Now().Add(10 * time.Second); !f.has(job); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the ISO patch Job was never created")
		}
	}
	return job
}

// A cancel during the ISO patch step wakes the build's wait at once (the Job
// checks are a minute apart here), so the same disk can be started again right
// after Cancel returns.
func TestCancelDuringISOPatchEndsTheBuild(t *testing.T) {
	f, k8s := newFakeCluster(t)
	seedBuilderPod(t, f)
	jobPollWait = time.Minute // restored by newFakeCluster's cleanup
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	startUntilPatchJob(t, f, m, "win2k22")
	rec, err := m.Cancel("win2k22")
	if err != nil || rec.Status != StatusCancelled {
		t.Fatalf("cancel: %v %+v", err, rec)
	}
	f.setJobsPending(false)
	began := time.Now()
	if rec := startAndWait(t, m, buildRequest("win2k22")); rec.Status != StatusReady {
		t.Fatalf("build right after the cancel ended %s: %s", rec.Status, rec.Message)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("restart took %s: the cancelled build's wait didn't wake on the cancel", d)
	}
}

// An unfinished ISO patch Job that disappears without a cancel fails the build
// at once instead of waiting out the Job timeout.
func TestDeletedPatchJobFailsTheBuild(t *testing.T) {
	f, k8s := newFakeCluster(t)
	seedBuilderPod(t, f)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	job := startUntilPatchJob(t, f, m, "win2k19")
	f.mu.Lock()
	delete(f.objects, job)
	f.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		m.mu.Lock()
		running, rec := m.running["win2k19"], *m.builds["win2k19"]
		m.mu.Unlock()
		if !running {
			if rec.Status != StatusError || !strings.Contains(rec.Message, "ISO patch Job was deleted") {
				t.Errorf("got %s %q, want Error saying the ISO patch Job was deleted", rec.Status, rec.Message)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("build still running after its ISO patch Job was deleted")
		}
	}
}

// The preflight cleanup deletes a patch Job a failed build left: its pod holds the
// ISO, which this build may replace.
func TestPreflightCleanupDeletesLeftoverPatchJob(t *testing.T) {
	f, k8s := newFakeCluster(t)
	m := NewManager(k8s, testWorkNS, golden, "openshift")
	f.put(objPath("batch", testWorkNS, "jobs", "wb-noprompt-win2k19"), map[string]interface{}{
		"metadata": map[string]interface{}{"name": "wb-noprompt-win2k19"},
		"status":   map[string]interface{}{"failed": 2},
	})
	m.preflightCleanup("win2k19")
	assertPatchJobGone(t, f, "win2k19")
}

// A Start that comes in while a slow Cancel is still deleting the old build's
// objects waits for it: the Cancel never deletes the new build's objects or marks
// it Cancelled, and its response describes the old build. A second Cancel of the
// same build returns at once and does nothing (it would outlast the first).
func TestStartDuringSlowCancel(t *testing.T) {
	for _, cancels := range []int{1, 2} {
		f, k8s := newFakeCluster(t)
		seedBuilderPod(t, f)
		m := NewManager(k8s, testWorkNS, golden, "openshift")
		startUntilPatchJob(t, f, m, "win2k22") // ISO URL .../windows.iso; Jobs stay unfinished
		f.deleteDelay.Store(int64(100 * time.Millisecond))

		results := make(chan BuildRecord, cancels)
		for i := 0; i < cancels; i++ {
			if i > 0 {
				// The second Cancel comes well into the first one's deletes, so if it
				// also did the work it would outlast the first.
				time.Sleep(300 * time.Millisecond)
			}
			go func() {
				rec, err := m.Cancel("win2k22")
				if err != nil {
					t.Error(err)
					rec = &BuildRecord{}
				}
				results <- *rec
			}()
			for deadline := time.Now().Add(5 * time.Second); !m.stopped("win2k22"); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("cancel never started")
				}
			}
		}
		// Let the last Cancel get past its first critical section (it takes
		// microseconds; each slowed DELETE takes 100 ms), so it is about the old
		// build, not a cancel of the new one.
		time.Sleep(20 * time.Millisecond)
		next := buildRequest("win2k22")
		next.ISOURL = "https://isos.example/other.iso"
		if _, err := m.Start(next); err != nil {
			t.Fatalf("%d cancels: start during the cancel: %v", cancels, err)
		}
		for i := 0; i < cancels; i++ {
			select {
			case rec := <-results:
				if !strings.HasSuffix(rec.ISOHostPath, "/windows.iso") {
					t.Errorf("%d cancels: cancel response %s %s, want the old build", cancels, rec.ISOHostPath, rec.Status)
				}
			default:
				t.Errorf("%d cancels: Start returned before every Cancel finished", cancels)
			}
		}
		f.deleteDelay.Store(0)
		checkNewBuildRuns(t, f, m)
	}
}

// checkNewBuildRuns: the build of win2k22 with ISO .../other.iso runs on (its
// ISO patch Job never finishes) and was never cancelled; then it is stopped.
func checkNewBuildRuns(t *testing.T, f *fakeCluster, m *Manager) {
	t.Helper()
	job := objPath("batch", testWorkNS, "jobs", "wb-noprompt-win2k22")
	for deadline := time.Now().Add(10 * time.Second); !f.has(job); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new build never created its ISO patch Job")
		}
	}
	time.Sleep(50 * time.Millisecond) // a stray Cancelled write would land by now
	m.mu.Lock()
	running, rec := m.running["win2k22"], *m.builds["win2k22"]
	m.mu.Unlock()
	if !running || rec.Status == StatusCancelled || !strings.HasSuffix(rec.ISOHostPath, "/other.iso") {
		t.Errorf("new build: running %v, %s %s", running, rec.Status, rec.ISOHostPath)
	}
	for _, c := range f.recorded() {
		if c.Method == "PUT" && strings.HasSuffix(c.Path, "/configmaps/wb-build-win2k22") &&
			nestedString(c.Body, "metadata", "labels", "oct-windows-builder/status") == string(StatusCancelled) &&
			strings.Contains(nestedString(c.Body, "data", "record"), "other.iso") {
			t.Error("the new build was persisted as Cancelled")
		}
	}

	// Stop the new build so its goroutine doesn't outlive the test.
	if _, err := m.Cancel("win2k22"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		m.mu.Lock()
		running := m.running["win2k22"]
		m.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("new build still running after its cancel")
		}
	}
}
