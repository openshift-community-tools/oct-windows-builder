package main

import (
	"log/slog"

	_ "embed"
	"encoding/json"
	"fmt"
	"github.com/openshift-community-tools/oct-storefront/backend-security-kit/auth"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Manager struct {
	k8s               *K8sClient
	workNS            string
	defaultGoldenNS   string
	defaultTemplateNS string
	mu                sync.Mutex
	builds            map[string]*BuildRecord
	running           map[string]bool
	// cancelled: Cancel was called; the build's goroutine stops at its next check.
	cancelled map[string]bool
	// finishing: cloning the golden disk / updating the template; too late to cancel.
	finishing map[string]bool

	// Caller authorization (authz.go). access is nil only in tests that don't need it.
	access accessChecker
	mode   func() auth.Mode
	logger *slog.Logger
}

func NewManager(k8s *K8sClient, workNS, goldenNS, templateNS string) *Manager {
	m := &Manager{
		k8s:               k8s,
		workNS:            workNS,
		defaultGoldenNS:   goldenNS,
		defaultTemplateNS: templateNS,
		builds:            map[string]*BuildRecord{},
		running:           map[string]bool{},
		cancelled:         map[string]bool{},
		finishing:         map[string]bool{},
	}
	m.loadFromCluster()
	return m
}

func (m *Manager) List() []BuildRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]BuildRecord, 0, len(m.builds))
	for _, b := range m.builds {
		out = append(out, *b)
	}
	return out
}

func (m *Manager) Start(req StartBuildRequest) (*BuildRecord, error) {
	req.DiskName = strings.TrimSpace(req.DiskName)
	req.ISOURL = strings.TrimSpace(req.ISOURL)
	if !validDiskName(req.DiskName) {
		return nil, fmt.Errorf("diskName must be a DNS-1123 name of at most 50 characters")
	}
	if req.ISOURL == "" {
		return nil, fmt.Errorf("isoURL is required")
	}
	if !strings.HasPrefix(req.ISOURL, "http://") && !strings.HasPrefix(req.ISOURL, "https://") {
		return nil, fmt.Errorf("isoURL must be http or https")
	}
	// The permission checks ran against these exact values (authz.go resolveTarget;
	// empty means the default); reject anything that isn't a valid name rather than
	// write somewhere unexpected.
	if (req.GoldenNamespace != "" && !validNamespace(req.GoldenNamespace)) ||
		(req.TemplateNamespace != "" && !validNamespace(req.TemplateNamespace)) {
		return nil, fmt.Errorf("goldenNamespace and templateNamespace must be valid namespace names")
	}
	if req.TemplateName != "" && !validObjectName(req.TemplateName) {
		return nil, fmt.Errorf("templateName must be a valid object name")
	}
	if strings.TrimSpace(req.Autounattend) == "" {
		return nil, fmt.Errorf("autounattend XML is required")
	}
	req.VirtioImage = strings.TrimSpace(req.VirtioImage)
	if strings.HasPrefix(strings.ToLower(req.VirtioImage), "http://") || strings.HasPrefix(strings.ToLower(req.VirtioImage), "https://") {
		return nil, fmt.Errorf("virtioImage must be a containerDisk image, not an ISO URL")
	}
	if req.VirtioImage == "" {
		req.VirtioImage = m.clusterVirtioWinImage()
		if req.VirtioImage == "" {
			return nil, fmt.Errorf("virtio-win containerDisk image is required: set virtioImage or ensure ConfigMap virtio-win (data.virtio-win-image) exists in the OpenShift Virtualization namespace")
		}
	}
	if req.DiskSize == "" {
		req.DiskSize = "60Gi"
	}
	if req.ISOSize == "" {
		req.ISOSize = "12Gi"
	}
	if req.Memory == "" {
		req.Memory = "4Gi"
	}
	if req.Cores <= 0 {
		req.Cores = 2
	}
	if req.GoldenNamespace == "" {
		req.GoldenNamespace = m.defaultGoldenNS
	}
	if req.TemplateNamespace == "" {
		req.TemplateNamespace = m.defaultTemplateNS
	}

	m.mu.Lock()
	if m.running[req.DiskName] {
		m.mu.Unlock()
		return nil, fmt.Errorf("a build for %s is already running", req.DiskName)
	}
	m.running[req.DiskName] = true
	rec := &BuildRecord{
		DiskName:          req.DiskName,
		Status:            StatusPending,
		Message:           "Queued",
		ISOHostPath:       sanitizeURLForLog(req.ISOURL),
		TemplateName:      req.TemplateName,
		TemplateNamespace: req.TemplateNamespace,
		GoldenNamespace:   req.GoldenNamespace,
		VirtioImage:       req.VirtioImage,
		DiskSize:          req.DiskSize,
		StorageClassName:  req.StorageClassName,
		CustomTemplate:    req.CustomTemplate,
		StartedAt:         nowRFC3339(),
		UpdatedAt:         nowRFC3339(),
	}
	m.builds[req.DiskName] = rec
	m.mu.Unlock()

	logf("start build disk=%s iso=%s goldenNS=%s template=%s/%s virtio=%s", rec.DiskName, rec.ISOHostPath, rec.GoldenNamespace, rec.TemplateNamespace, rec.TemplateName, rec.VirtioImage)
	m.persist(rec)
	go m.run(req)
	return rec, nil
}

func (m *Manager) set(disk string, st BuildStatus, msg string) {
	m.mu.Lock()
	if m.cancelled[disk] && st != StatusCancelled {
		// The build's goroutine may still be unwinding; Cancelled stays final.
		m.mu.Unlock()
		return
	}
	rec := m.builds[disk]
	if rec == nil {
		rec = &BuildRecord{DiskName: disk}
		m.builds[disk] = rec
	}
	rec.Status = st
	rec.Message = msg
	rec.UpdatedAt = nowRFC3339()
	cp := *rec
	m.mu.Unlock()
	logf("build %s → %s: %s", disk, st, msg)
	m.persist(&cp)
}

func (m *Manager) done(disk string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.running, disk)
	delete(m.cancelled, disk)
	delete(m.finishing, disk)
}

func (m *Manager) stopped(disk string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelled[disk]
}

var (
	errNotRunning = fmt.Errorf("no build is running for this disk")
	errFinishing  = fmt.Errorf("the build is cloning the golden disk and will finish in moments; it can no longer be cancelled")
)

// Cancel stops a running build and removes its install VM and disks. A
// finished ISO import is kept for the next build. Refused once the build is
// cloning the golden disk: the previous golden disk is already replaced then.
func (m *Manager) Cancel(disk string) (*BuildRecord, error) {
	m.mu.Lock()
	switch {
	case !m.running[disk]:
		m.mu.Unlock()
		return nil, errNotRunning
	case m.finishing[disk]:
		m.mu.Unlock()
		return nil, errFinishing
	}
	m.cancelled[disk] = true
	m.mu.Unlock()
	logf("cancelling build %s", disk)

	installName := "wb-install-" + disk
	isoName := "wb-iso-" + disk
	_ = m.k8s.Delete(fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/%s", m.workNS, installName))
	_ = m.k8s.Delete(fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachineinstances/%s", m.workNS, installName))
	_ = m.k8s.Delete(m.dvPath(m.workNS, installName))
	if iso, code, err := m.k8s.Get(m.dvPath(m.workNS, isoName)); err == nil && code != http.StatusNotFound && !dvSucceeded(iso) {
		_ = m.k8s.Delete(m.dvPath(m.workNS, isoName))
	}
	m.set(disk, StatusCancelled, "Cancelled; install VM and unfinished disks removed")
	m.mu.Lock()
	rec := *m.builds[disk]
	m.mu.Unlock()
	return &rec, nil
}

func (m *Manager) persist(rec *BuildRecord) {
	if m.k8s == nil {
		return
	}
	body, _ := json.Marshal(rec)
	cm := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "wb-build-" + rec.DiskName,
			"namespace": m.workNS,
			"labels": map[string]interface{}{
				"app.kubernetes.io/part-of":  "oct-windows-builder",
				"oct-windows-builder/disk":   rec.DiskName,
				"oct-windows-builder/status": string(rec.Status),
			},
		},
		"data": map[string]interface{}{
			"record": string(body),
		},
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", m.workNS, "wb-build-"+rec.DiskName)
	existing, code, err := m.k8s.Get(path)
	if err != nil {
		logf("persist get: %v", err)
		return
	}
	if code == http.StatusNotFound {
		if _, err := m.k8s.Create(fmt.Sprintf("/api/v1/namespaces/%s/configmaps", m.workNS), cm); err != nil {
			logf("persist create: %v", err)
		}
		return
	}
	if existing != nil {
		cm["metadata"] = existing["metadata"]
		if meta, ok := cm["metadata"].(map[string]interface{}); ok {
			labels, _ := meta["labels"].(map[string]interface{})
			if labels == nil {
				labels = map[string]interface{}{}
			}
			labels["app.kubernetes.io/part-of"] = "oct-windows-builder"
			labels["oct-windows-builder/disk"] = rec.DiskName
			labels["oct-windows-builder/status"] = string(rec.Status)
			meta["labels"] = labels
		}
		cm["data"] = map[string]interface{}{"record": string(body)}
		if _, err := m.k8s.Put(path, cm); err != nil {
			logf("persist put: %v", err)
		}
	}
}

func (m *Manager) loadFromCluster() {
	if m.k8s == nil {
		return
	}
	obj, code, err := m.k8s.Get(fmt.Sprintf("/api/v1/namespaces/%s/configmaps?labelSelector=app.kubernetes.io/part-of=oct-windows-builder", m.workNS))
	if err != nil || code >= 300 || obj == nil {
		return
	}
	items, _ := obj["items"].([]interface{})
	for _, raw := range items {
		cm, _ := raw.(map[string]interface{})
		data := nestedMap(cm, "data")
		if data == nil {
			continue
		}
		s, _ := data["record"].(string)
		if s == "" {
			continue
		}
		var rec BuildRecord
		if err := json.Unmarshal([]byte(s), &rec); err != nil {
			continue
		}
		resumable := canResume(rec.Status) && m.installVMExists(rec.DiskName)
		if resumable {
			rec.Message = "Builder restarted; resuming (waiting for the install VM)"
			rec.UpdatedAt = nowRFC3339()
		} else if rec.Status == StatusInstalling || rec.Status == StatusSysprep || rec.Status == StatusPending {
			rec.Status = StatusError
			rec.Message = "Builder restarted while the install was in progress. Re-run Start build."
			rec.UpdatedAt = nowRFC3339()
		}
		r := rec
		m.builds[rec.DiskName] = &r
		m.persist(&r)
		if resumable {
			m.running[rec.DiskName] = true
			go m.resume(r)
		}
	}
}

func (m *Manager) run(req StartBuildRequest) {
	defer m.done(req.DiskName)
	if m.k8s == nil {
		m.set(req.DiskName, StatusError, "Builder has no in-cluster Kubernetes client")
		return
	}

	disk := req.DiskName
	isoName := "wb-iso-" + disk
	installName := "wb-install-" + disk
	sysprepName := "wb-sysprep-" + disk

	m.set(disk, StatusPending, "Preflight cleanup")
	m.preflightCleanup(disk)

	m.set(disk, StatusPending, "Creating Autounattend ConfigMap")
	if err := m.ensureSysprepCM(sysprepName, req.Autounattend); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}

	m.set(disk, StatusPending, "Importing Windows ISO")
	if err := m.ensureHTTPDataVolume(isoName, req.ISOURL, req.ISOSize, req.StorageClassName); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	stop := func() bool { return m.stopped(disk) }
	if _, err := waitPhaseUntil(m.k8s, m.dvPath(m.workNS, isoName), "Succeeded", 2*time.Hour, []string{"Failed"}, stop); err != nil {
		m.set(disk, StatusError, "ISO DataVolume: "+err.Error())
		return
	}

	m.set(disk, StatusPending, "Releasing install VM so the ISO can be patched")
	if err := m.deleteInstallVM(installName); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}

	m.set(disk, StatusPending, "Patching ISO for unattended EFI boot (no Press any key)")
	if err := m.patchISOForUnattendedEFI(isoName); err != nil {
		m.set(disk, StatusError, "ISO El Torito patch: "+err.Error())
		return
	}

	m.set(disk, StatusPending, "Creating blank install disk")
	if err := m.ensureBlankDataVolume(installName, req.DiskSize, req.StorageClassName); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	if m.stopped(disk) {
		return
	}
	if _, err := waitPhaseUntil(m.k8s, m.dvPath(m.workNS, installName), "Succeeded", 30*time.Minute, []string{"Failed"}, stop); err != nil {
		m.set(disk, StatusError, "Install DataVolume: "+err.Error())
		return
	}

	if m.stopped(disk) {
		return
	}
	m.set(disk, StatusPending, "Creating install VM")
	// Truncate to second so the guard matches Kubernetes creationTimestamp
	// precision. Without this, sub-second difference causes the current
	// build's own VM/VMI to be rejected as "stale."
	vmCreatedAfter := time.Now().Truncate(time.Second)
	if err := m.ensureInstallVM(installName, isoName, sysprepName, req); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	m.mu.Lock()
	if rec := m.builds[disk]; rec != nil {
		rec.VMCreatedAt = vmCreatedAfter.UTC().Format(time.RFC3339)
	}
	m.mu.Unlock()

	m.set(disk, StatusInstalling, "Windows Setup running (unattended)")
	if err := m.waitVMI(installName, vmCreatedAfter); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	if m.stopped(disk) {
		return
	}
	m.finishBuild(req)
}

// finishBuild runs after the install VM shut down sealed: clone the golden
// disk, point the DataSource at it, update the Template.
func (m *Manager) finishBuild(req StartBuildRequest) {
	disk := req.DiskName
	m.mu.Lock()
	if m.cancelled[disk] {
		m.mu.Unlock()
		return
	}
	m.finishing[disk] = true
	m.mu.Unlock()
	installName := "wb-install-" + disk
	m.set(disk, StatusPending, "Install VM shut down after sysprep; cloning golden disk")
	_ = m.k8s.Delete(fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/%s", m.workNS, installName))

	goldenPath := m.dvPath(req.GoldenNamespace, disk)
	existing, code, err := m.k8s.Get(goldenPath)
	if err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	if existing != nil && code != http.StatusNotFound {
		logf("replacing existing golden DV %s/%s", req.GoldenNamespace, disk)
		if err := m.k8s.Delete(goldenPath); err != nil {
			m.set(disk, StatusError, "delete old golden DV: "+err.Error())
			return
		}
		for i := 0; i < 60; i++ {
			_, c, _ := m.k8s.Get(goldenPath)
			if c == http.StatusNotFound {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}

	if err := m.ensureCloneDV(req.GoldenNamespace, disk, m.workNS, installName, req.DiskSize, req.StorageClassName); err != nil {
		m.set(disk, StatusError, err.Error())
		return
	}
	if _, err := waitPhase(m.k8s, goldenPath, "Succeeded", 2*time.Hour, []string{"Failed"}); err != nil {
		m.set(disk, StatusError, "golden DataVolume: "+err.Error())
		return
	}

	if err := m.ensureDataSource(req.GoldenNamespace, disk); err != nil {
		m.set(disk, StatusError, "DataSource: "+err.Error())
		return
	}

	if req.TemplateName != "" {
		m.set(disk, StatusPending, "Updating Template")
		if err := m.ensureTemplate(req); err != nil {
			m.set(disk, StatusError, "Template: "+err.Error())
			return
		}
	}

	m.set(disk, StatusReady, "DataVolume "+disk+" Succeeded")
}

// canResume: builds whose install VM was already created (Installing, or
// Sysprep / Windows updates) can continue after a builder restart. Earlier
// steps are quick and are simply re-run.
func canResume(st BuildStatus) bool {
	return st == StatusInstalling || st == StatusSysprep
}

func (m *Manager) installVMExists(disk string) bool {
	_, code, err := m.k8s.Get(fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/wb-install-%s", m.workNS, disk))
	return err == nil && code == http.StatusOK
}

// resume continues a build whose install VM outlived a builder restart (for
// example a Windows Builder update during a long Windows Update build): wait
// for the sysprep shutdown, then clone and update the template as usual.
func (m *Manager) resume(rec BuildRecord) {
	defer m.done(rec.DiskName)
	installName := "wb-install-" + rec.DiskName
	req := StartBuildRequest{
		DiskName:          rec.DiskName,
		GoldenNamespace:   rec.GoldenNamespace,
		TemplateName:      rec.TemplateName,
		TemplateNamespace: rec.TemplateNamespace,
		CustomTemplate:    rec.CustomTemplate,
		VirtioImage:       rec.VirtioImage,
		DiskSize:          rec.DiskSize,
		StorageClassName:  rec.StorageClassName,
	}
	// Records written before 1.0.18 lack size and class: use the install disk's.
	if req.DiskSize == "" || req.StorageClassName == "" {
		if pvc, _, err := m.k8s.Get(fmt.Sprintf("/api/v1/namespaces/%s/persistentvolumeclaims/%s", m.workNS, installName)); err == nil && pvc != nil {
			if req.DiskSize == "" {
				req.DiskSize = nestedString(pvc, "spec", "resources", "requests", "storage")
			}
			if req.StorageClassName == "" {
				req.StorageClassName = nestedString(pvc, "spec", "storageClassName")
			}
		}
	}
	if req.DiskSize == "" {
		m.set(rec.DiskName, StatusError, "Builder restarted and could not read the install disk size. Re-run Start build.")
		return
	}
	logf("resuming build %s after builder restart", rec.DiskName)
	if err := m.waitVMI(installName, parseK8sTime(rec.VMCreatedAt)); err != nil {
		m.set(rec.DiskName, StatusError, err.Error())
		return
	}
	if m.stopped(rec.DiskName) {
		return
	}
	m.finishBuild(req)
}

// preflightCleanup removes leftover VMs, VMIs, and virt-launcher pods from a
// prior build of the same edition. Without this, waitVMI can observe a stale
// stopped VMI from a previous run in the same instant the new VM is created and
// mistake it for the current build shutting down (the 1.0.12 race condition).
func (m *Manager) preflightCleanup(disk string) {
	installName := "wb-install-" + disk
	logf("preflight cleanup for %s", installName)

	vmPath := fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/%s", m.workNS, installName)
	vmiPath := fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachineinstances/%s", m.workNS, installName)

	_ = m.k8s.Delete(vmPath)
	_ = m.k8s.Delete(vmiPath)

	sel := url.QueryEscape("kubevirt.io/domain=" + installName)
	podsObj, _, _ := m.k8s.Get(fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=%s", m.workNS, sel))
	if podsObj != nil {
		items, _ := podsObj["items"].([]interface{})
		for _, raw := range items {
			pod, _ := raw.(map[string]interface{})
			podName := nestedString(pod, "metadata", "name")
			if podName != "" {
				_ = m.k8s.Delete(fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", m.workNS, podName))
			}
		}
	}

	cmPath := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/wb-build-%s", m.workNS, disk)
	cmObj, cmCode, _ := m.k8s.Get(cmPath)
	if cmObj != nil && cmCode != http.StatusNotFound {
		labels := nestedMap(cmObj, "metadata", "labels")
		status, _ := labels["oct-windows-builder/status"].(string)
		if status == string(StatusError) {
			_ = m.k8s.Delete(cmPath)
		}
	}

	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		_, vmCode, _ := m.k8s.Get(vmPath)
		_, vmiCode, _ := m.k8s.Get(vmiPath)
		if vmCode == http.StatusNotFound && vmiCode == http.StatusNotFound {
			return
		}
		time.Sleep(3 * time.Second)
	}
	logf("preflight cleanup: timed out waiting for stale resources for %s", installName)
}

// Unattended Setup + a *completed* sysprep /generalize often ACPI-shuts down
// after FirstLogon (qemu-ga connected, then sysprep). A ~7 minute ACPI with no
// guest agent is not proof of generalize — that cloned an unsealed disk.
const (
	minGuestUptime     = 5 * time.Minute
	minInstallDiskUsed = int64(8) << 30
)

type vmiWaitState struct {
	sawRunning   bool
	sawSucceeded bool
	sawAgent     bool
	sawGuestOS   bool
	runningSince time.Time
	notFoundN    int
}

type guestExitEvidence struct {
	Uptime       time.Duration
	SawAgent     bool
	SawGuestOS   bool
	SawSucceeded bool
	SawRunning   bool
	DiskUsed     int64
	RequireAgent bool
}

type waitAction int

const (
	waitPoll waitAction = iota
	waitExited
	waitMissing
)

func (m *Manager) waitVMI(name string, vmCreatedAfter time.Time) error {
	vmiPath := fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachineinstances/%s", m.workNS, name)
	vmPath := fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/%s", m.workNS, name)
	deadline := time.Now().Add(4 * time.Hour)
	var last, lastUpdate string
	var st vmiWaitState
	disk := strings.TrimPrefix(name, "wb-install-")
	for time.Now().Before(deadline) {
		if m.stopped(disk) {
			return errCancelled
		}
		obj, code, err := m.k8s.Get(vmiPath)
		if err != nil {
			return err
		}
		if code == http.StatusNotFound {
			st.notFoundN++
			vm, vmCode, vmErr := m.k8s.Get(vmPath)
			if vmErr != nil {
				return vmErr
			}

			// Ignore a stale VM from a prior build that hasn't been fully GC'd.
			if vm != nil && !vmCreatedAfter.IsZero() {
				vmCreated := parseK8sTime(nestedString(vm, "metadata", "creationTimestamp"))
				if !vmCreated.IsZero() && vmCreated.Before(vmCreatedAfter) {
					logf("ignoring stale VM %s (created %s, build started %s)", name, vmCreated.Format(time.RFC3339), vmCreatedAfter.Format(time.RFC3339))
					time.Sleep(5 * time.Second)
					continue
				}
			}

			printable := ""
			if vm != nil {
				printable = nestedString(vm, "status", "printableStatus")
				if st.runningSince.IsZero() {
					if t := parseK8sTime(nestedString(vm, "metadata", "creationTimestamp")); !t.IsZero() && st.sawRunning {
						st.runningSince = t
					}
				}
			}
			last = "NotFound"
			if printable != "" {
				last = "NotFound/" + printable
			}
			switch interpretVMINotFound(vmCode, printable, st) {
			case waitExited:
				if st.runningSince.IsZero() && vm != nil {
					st.runningSince = parseK8sTime(nestedString(vm, "metadata", "creationTimestamp"))
				}
				return m.finishGuestWait(name, st, last)
			case waitMissing:
				return fmt.Errorf("install VM %s was deleted before Windows shut down; the disk is not sealed, so nothing was cloned. Re-run Start build", name)
			}
			time.Sleep(8 * time.Second)
			continue
		}
		st.notFoundN = 0

		// Ignore a stale VMI from a prior build that hasn't been fully GC'd.
		vmiCreated := parseK8sTime(nestedString(obj, "metadata", "creationTimestamp"))
		if !vmCreatedAfter.IsZero() && !vmiCreated.IsZero() && vmiCreated.Before(vmCreatedAfter) {
			logf("ignoring stale VMI %s (created %s, build started %s)", name, vmiCreated.Format(time.RFC3339), vmCreatedAfter.Format(time.RFC3339))
			time.Sleep(5 * time.Second)
			continue
		}

		st.observeVMI(obj)
		phase := nestedString(obj, "status", "phase")
		last = phase
		switch phase {
		case "Succeeded":
			if !st.sawRunning {
				logf("ignoring VMI %s Succeeded before seeing Running (likely stale cached event)", name)
				time.Sleep(5 * time.Second)
				continue
			}
			st.sawSucceeded = true
			if st.runningSince.IsZero() {
				st.runningSince = parseK8sTime(nestedString(obj, "metadata", "creationTimestamp"))
			}
			return m.finishGuestWait(name, st, "VMI Succeeded")
		case "Failed", "Unknown":
			return fmt.Errorf("VMI %s: %s", phase, conditionMessage(obj))
		case "Running":
			if !st.sawRunning {
				st.sawRunning = true
				if st.runningSince.IsZero() {
					st.runningSince = time.Now()
				}
			}
			if st.sawAgent {
				m.mu.Lock()
				already := m.builds[disk] != nil && m.builds[disk].Status == StatusSysprep
				m.mu.Unlock()
				if !already {
					m.set(disk, StatusSysprep, "Guest agent connected; waiting for sysprep shutdown (Windows updates install first if selected)")
				}
				if u := m.guestUpdateStatus(name); u != "" && u != lastUpdate {
					lastUpdate = u
					if isGuestUpdateError(u) {
						// The install VM stays up for inspection; the next build's
						// preflight cleanup removes it.
						return fmt.Errorf("Windows: %s", u)
					}
					m.set(disk, StatusSysprep, "Windows updates: "+u)
				}
			}
		}
		time.Sleep(15 * time.Second)
	}
	return fmt.Errorf("timeout waiting for VMI Succeeded (last %s)", last)
}

// updateStatusPrefix marks wb-update.ps1 progress lines on the serial console.
const updateStatusPrefix = "wb-update:"

// guestUpdateStatus returns the latest wb-update.ps1 progress line from the
// install VM's serial console (KubeVirt guest-console-log container), or "".
func (m *Manager) guestUpdateStatus(vmName string) string {
	sel := url.QueryEscape("kubevirt.io/domain=" + vmName)
	podsObj, _, err := m.k8s.Get(fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=%s", m.workNS, sel))
	if err != nil || podsObj == nil {
		return ""
	}
	items, _ := podsObj["items"].([]interface{})
	for _, raw := range items {
		pod, _ := raw.(map[string]interface{})
		podName := nestedString(pod, "metadata", "name")
		if podName == "" {
			continue
		}
		b, code, err := m.k8s.GetBytes(fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?container=guest-console-log&tailLines=200", m.workNS, podName))
		if err != nil || code >= 300 {
			continue
		}
		if s := lastUpdateStatus(string(b)); s != "" {
			return s
		}
	}
	return ""
}

// isGuestUpdateError: wb-update.ps1 gave up (for example sysprep failed twice).
func isGuestUpdateError(status string) bool {
	return strings.HasPrefix(status, "ERROR:")
}

func lastUpdateStatus(consoleLog string) string {
	lines := strings.Split(consoleLog, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(strings.ReplaceAll(lines[i], "\r", ""))
		if j := strings.Index(l, updateStatusPrefix); j >= 0 {
			return truncate(strings.TrimSpace(l[j+len(updateStatusPrefix):]), 200)
		}
	}
	return ""
}

func (s *vmiWaitState) observeVMI(obj map[string]interface{}) {
	if obj == nil {
		return
	}
	if guestAgentConnected(obj) {
		s.sawAgent = true
	}
	if guestOSPresent(obj) {
		s.sawGuestOS = true
		// guestOSInfo is only reported by qemu-guest-agent. A builder that
		// resumes after the guest shut down sees it on the finished VMI.
		s.sawAgent = true
	}
	if t := vmiRunningSince(obj); !t.IsZero() {
		s.sawRunning = true
		if s.runningSince.IsZero() || t.Before(s.runningSince) {
			s.runningSince = t
		}
	}
}

func (m *Manager) finishGuestWait(name string, st vmiWaitState, why string) error {
	up := time.Duration(0)
	if !st.runningSince.IsZero() {
		up = time.Since(st.runningSince)
	}
	ev := guestExitEvidence{
		Uptime:       up,
		SawAgent:     st.sawAgent,
		SawGuestOS:   st.sawGuestOS,
		SawSucceeded: st.sawSucceeded,
		SawRunning:   st.sawRunning,
		DiskUsed:     m.installDiskUsedBytes(name),
		RequireAgent: m.buildUsesVirtio(name),
	}
	if err := evaluateGuestExit(ev); err != nil {
		return err
	}
	logf("guest exited after %s (%s); proceeding to clone", up.Round(time.Second), why)
	return nil
}

func (m *Manager) buildUsesVirtio(installName string) bool {
	disk := strings.TrimPrefix(installName, "wb-install-")
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.builds[disk]
	return rec != nil && strings.TrimSpace(rec.VirtioImage) != ""
}

func evaluateGuestExit(e guestExitEvidence) error {
	if e.RequireAgent && !e.SawAgent {
		return fmt.Errorf("guest shut down before qemu-guest-agent connected (virtio-win tools not installed; golden would be unsealed)")
	}
	if e.SawAgent {
		return nil
	}
	if e.DiskUsed >= minInstallDiskUsed {
		return nil
	}
	if e.SawGuestOS {
		return nil
	}
	// VMI Succeeded is guest ACPI shutdown. Without qemu-ga this is not
	// proof sysprep /generalize finished (7m Server Manager then power-off).
	if e.SawSucceeded {
		return nil
	}
	if e.SawRunning && e.Uptime >= minGuestUptime {
		return nil
	}
	u := e.Uptime.Round(time.Second)
	if u < 0 {
		u = 0
	}
	return fmt.Errorf("guest shut down before install finished (uptime %s)", u)
}

func interpretVMINotFound(vmCode int, printable string, st vmiWaitState) waitAction {
	if st.sawSucceeded {
		return waitExited
	}
	if vmCode == http.StatusNotFound {
		// The builder deletes the install VM only after this wait returns. A VM
		// that disappears while the guest was running was deleted by someone
		// else: its disk is not known to be sealed, so never clone it.
		if st.sawRunning {
			return waitMissing
		}
		if st.notFoundN >= 15 {
			return waitMissing
		}
		return waitPoll
	}
	switch printable {
	case "Stopped":
		if st.sawRunning {
			return waitExited
		}
		return waitPoll
	case "Starting", "Running", "WaitingForVolumeBinding", "Migrating", "Paused", "Stopping", "Provisioning":
		return waitPoll
	}
	if st.sawRunning && st.notFoundN >= 3 {
		return waitExited
	}
	return waitPoll
}

func guestOSPresent(obj map[string]interface{}) bool {
	return nestedString(obj, "status", "guestOSInfo", "name") != "" ||
		nestedString(obj, "status", "guestOSInfo", "prettyName") != "" ||
		nestedString(obj, "status", "guestOSInfo", "id") != ""
}

func vmiRunningSince(obj map[string]interface{}) time.Time {
	st, _ := obj["status"].(map[string]interface{})
	if st == nil {
		return time.Time{}
	}
	if pts, ok := st["phaseTransitionTimestamps"].([]interface{}); ok {
		for _, raw := range pts {
			m, _ := raw.(map[string]interface{})
			if m == nil {
				continue
			}
			ph, _ := m["phase"].(string)
			if ph != "Running" {
				continue
			}
			if t := parseK8sTime(fmt.Sprint(m["phaseTransitionTimestamp"])); !t.IsZero() {
				return t
			}
		}
	}
	if t := parseK8sTime(fmt.Sprint(st["startTimestamp"])); !t.IsZero() {
		return t
	}
	return time.Time{}
}

func parseK8sTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == "<nil>" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (m *Manager) installDiskUsedBytes(installName string) int64 {
	if m.k8s == nil {
		return 0
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/persistentvolumeclaims/%s", m.workNS, installName)
	obj, code, err := m.k8s.Get(path)
	if err != nil || code == http.StatusNotFound || obj == nil {
		return 0
	}
	ann := nestedMap(obj, "metadata", "annotations")
	if ann == nil {
		return 0
	}
	// Actual content size if a CSI/CDI annotation provides it. Do not use
	// status.capacity — a blank DV is already the full request (e.g. 60Gi).
	for _, k := range []string{
		"cdi.kubevirt.io/storage.allocatedSize",
		"cdi.kubevirt.io/storage.usedSize",
	} {
		raw, _ := ann[k].(string)
		if n := parseByteQuantity(raw); n >= minInstallDiskUsed {
			return n
		}
	}
	return 0
}

func parseByteQuantity(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
		return n
	}
	return 0
}

func (m *Manager) dvPath(ns, name string) string {
	return fmt.Sprintf("/apis/cdi.kubevirt.io/v1beta1/namespaces/%s/datavolumes/%s", ns, name)
}

func (m *Manager) ensureSysprepCM(name, xml string) error {
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", m.workNS, name)
	_, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if code != http.StatusNotFound {
		_ = m.k8s.Delete(path)
	}
	cm := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": m.workNS,
			"labels": map[string]interface{}{
				"app.kubernetes.io/part-of": "oct-windows-builder",
			},
		},
		"data": sysprepAnswerFiles(xml),
	}
	_, err = m.k8s.Create(fmt.Sprintf("/api/v1/namespaces/%s/configmaps", m.workNS), cm)
	return err
}

// Install Autounattend only. Do not also publish unattend.xml — sysprep
// searches removable media for that name and would re-apply generalize+shutdown
// on the golden and on every clone. GitOps win2k19 used autounattend.xml for Setup.
//
// wb-update.ps1 rides along on the same CD; the answer file only runs it when
// the build asked for Windows updates before sealing.
func sysprepAnswerFiles(xml string) map[string]interface{} {
	return map[string]interface{}{
		"autounattend.xml":   xml,
		"Autounattend.xml":   xml,
		updateScriptFileName: updateScript,
	}
}

const updateScriptFileName = "wb-update.ps1"

// updateScript installs Windows updates in the install VM, then runs sysprep.
//
//go:embed wb-update.ps1
var updateScript string

func isContainerDiskRef(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return false
	}
	return strings.Contains(s, "/")
}

func containerDiskImageFromVirtioWinCM(data map[string]interface{}) string {
	if data == nil {
		return ""
	}
	for _, k := range []string{"virtio-win-image", "virtio_win_image"} {
		s, _ := data[k].(string)
		if isContainerDiskRef(s) {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func virtioWinImageFromConfigMapList(obj map[string]interface{}) string {
	if obj == nil {
		return ""
	}
	items, _ := obj["items"].([]interface{})
	fallback := ""
	for _, raw := range items {
		cm, _ := raw.(map[string]interface{})
		if cm == nil {
			continue
		}
		img := containerDiskImageFromVirtioWinCM(nestedMap(cm, "data"))
		if img == "" {
			continue
		}
		ns := nestedString(cm, "metadata", "namespace")
		switch ns {
		case "openshift-cnv", "kubevirt-hyperconverged", "openshift-virtualization":
			return img
		}
		if fallback == "" {
			fallback = img
		}
	}
	return fallback
}

func (m *Manager) clusterVirtioWinImage() string {
	if m.k8s == nil {
		return ""
	}
	for _, ns := range []string{"openshift-cnv", "kubevirt-hyperconverged", "openshift-virtualization"} {
		obj, code, err := m.k8s.Get(fmt.Sprintf("/api/v1/namespaces/%s/configmaps/virtio-win", ns))
		if err != nil || code == http.StatusNotFound || obj == nil {
			continue
		}
		if img := containerDiskImageFromVirtioWinCM(nestedMap(obj, "data")); img != "" {
			return img
		}
	}
	obj, code, err := m.k8s.Get("/api/v1/configmaps?fieldSelector=metadata.name%3Dvirtio-win")
	if err != nil || code >= 300 || obj == nil {
		return ""
	}
	return virtioWinImageFromConfigMapList(obj)
}

func storageSpec(size, storageClass string) map[string]interface{} {
	st := map[string]interface{}{
		"accessModes": []interface{}{"ReadWriteOnce"},
		"resources": map[string]interface{}{
			"requests": map[string]interface{}{"storage": size},
		},
	}
	if strings.TrimSpace(storageClass) != "" {
		st["storageClassName"] = storageClass
	}
	return st
}

func (m *Manager) recreateDV(ns, name string, spec map[string]interface{}) error {
	path := m.dvPath(ns, name)
	_, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if code != http.StatusNotFound {
		if err := m.k8s.Delete(path); err != nil {
			return err
		}
		for i := 0; i < 60; i++ {
			_, c, _ := m.k8s.Get(path)
			if c == http.StatusNotFound {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
	dv := map[string]interface{}{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": ns,
			"labels": map[string]interface{}{
				"app.kubernetes.io/part-of": "oct-windows-builder",
			},
			"annotations": map[string]interface{}{
				"cdi.kubevirt.io/storage.bind.immediate.requested": "true",
			},
		},
		"spec": spec,
	}
	_, err = m.k8s.Create(fmt.Sprintf("/apis/cdi.kubevirt.io/v1beta1/namespaces/%s/datavolumes", ns), dv)
	return err
}

func (m *Manager) ensureHTTPDataVolume(name, isoURL, size, sc string) error {
	path := m.dvPath(m.workNS, name)
	existing, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if existing != nil && code != http.StatusNotFound && dvSucceeded(existing) && dvHTTPURL(existing) == isoURL {
		logf("reusing ISO DataVolume %s", name)
		return nil
	}
	return m.recreateDV(m.workNS, name, map[string]interface{}{
		"source": map[string]interface{}{
			"http": map[string]interface{}{"url": isoURL},
		},
		"storage": storageSpec(size, sc),
	})
}

// ensureBlankDataVolume always recreates the install disk. A disk left by an
// earlier build is not blank: it holds that build's sealed Windows, and as
// bootOrder 1 it boots instead of Setup on the ISO.
func (m *Manager) ensureBlankDataVolume(name, size, sc string) error {
	return m.recreateDV(m.workNS, name, map[string]interface{}{
		"source":  map[string]interface{}{"blank": map[string]interface{}{}},
		"storage": storageSpec(size, sc),
	})
}

func (m *Manager) ensureCloneDV(ns, name, srcNS, srcName, size, sc string) error {
	return m.recreateDV(ns, name, map[string]interface{}{
		"source": map[string]interface{}{
			"pvc": map[string]interface{}{
				"namespace": srcNS,
				"name":      srcName,
			},
		},
		"storage": storageSpec(size, sc),
	})
}

func (m *Manager) ensureInstallVM(vmName, isoName, sysprepName string, req StartBuildRequest) error {
	path := fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines/%s", m.workNS, vmName)
	_, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if code != http.StatusNotFound {
		_ = m.k8s.Delete(path)
		time.Sleep(3 * time.Second)
	}

	vm := installVMManifest(m.workNS, vmName, isoName, sysprepName, req)
	_, err = m.k8s.Create(fmt.Sprintf("/apis/kubevirt.io/v1/namespaces/%s/virtualmachines", m.workNS), vm)
	return err
}

func installVMManifest(ns, vmName, isoName, sysprepName string, req StartBuildRequest) map[string]interface{} {
	probe := needsVirtioStorageProbe(req.VirtioImage, req.Autounattend)
	disks := installVMDisks(req.VirtioImage, probe)
	volumes := []interface{}{
		map[string]interface{}{
			"name":       "rootdisk",
			"dataVolume": map[string]interface{}{"name": vmName},
		},
		map[string]interface{}{
			"name":       "installiso",
			"dataVolume": map[string]interface{}{"name": isoName},
		},
	}
	if strings.TrimSpace(req.VirtioImage) != "" {
		volumes = append(volumes, map[string]interface{}{
			"name":          "virtio",
			"containerDisk": map[string]interface{}{"image": req.VirtioImage},
		})
	}
	// GitOps win2k19: Windows ISO, virtio-win containerDisk, then Autounattend
	// ConfigMap CD. Keep that order so virtio is not the last CD (answer-file
	// used to land on E: while DriverPaths pointed at E:\viostor).
	volumes = append(volumes, map[string]interface{}{
		"name":      "sysprep",
		"configMap": map[string]interface{}{"name": sysprepName},
	})
	if probe {
		volumes = append(volumes, map[string]interface{}{
			"name":      virtioProbeName,
			"emptyDisk": map[string]interface{}{"capacity": "1Gi"},
		})
	}

	return map[string]interface{}{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata": map[string]interface{}{
			"name":      vmName,
			"namespace": ns,
			"labels": map[string]interface{}{
				"app.kubernetes.io/part-of": "oct-windows-builder",
				"app":                       "windows-install",
			},
		},
		"spec": map[string]interface{}{
			"runStrategy": "RerunOnFailure",
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"kubevirt.io/domain": vmName,
					},
				},
				"spec": map[string]interface{}{
					// RWO install PVC cannot LiveMigrate; cluster default LiveMigrate
					// produced a Migrated warning and tore the guest down mid-Setup.
					"evictionStrategy": "None",
					"domain": map[string]interface{}{
						"cpu": map[string]interface{}{"cores": req.Cores},
						"firmware": map[string]interface{}{
							"bootloader": map[string]interface{}{
								"efi": map[string]interface{}{"secureBoot": false},
							},
						},
						"features": map[string]interface{}{
							"acpi": map[string]interface{}{},
							"smm":  map[string]interface{}{"enabled": true},
						},
						"devices": map[string]interface{}{
							"disks": disks,
							"interfaces": []interface{}{
								map[string]interface{}{"name": "default", "masquerade": map[string]interface{}{}},
							},
							"inputs": []interface{}{
								map[string]interface{}{"name": "tablet", "type": "tablet", "bus": "usb"},
							},
							"tpm": map[string]interface{}{"persistent": false},
							// Serial console log (guest-console-log container) carries
							// wb-update.ps1 progress lines for the build status.
							"logSerialConsole": true,
						},
						"resources": map[string]interface{}{
							"requests": map[string]interface{}{"memory": req.Memory},
						},
					},
					"networks": []interface{}{
						map[string]interface{}{"name": "default", "pod": map[string]interface{}{}},
					},
					"terminationGracePeriodSeconds": 60,
					"volumes":                       volumes,
				},
			},
		},
	}
}

// installVMDisks: empty SATA disk bootOrder 1 (firmware skips until Setup
// writes Boot Manager — required with EFI noprompt; GitOps BIOS used ISO
// bootOrder 1 instead). ISO CD bootOrder 2. virtio/answer-file CDs are not bootable.
// Answer file is a ConfigMap CD like GitOps win2k19 (not a floppy).
//
// probe adds a small VirtIO disk last (see needsVirtioStorageProbe).
func installVMDisks(virtioImage string, probe bool) []interface{} {
	disks := []interface{}{
		map[string]interface{}{
			"name":      "rootdisk",
			"disk":      map[string]interface{}{"bus": "sata"},
			"bootOrder": 1,
		},
		map[string]interface{}{
			"name":      "installiso",
			"cdrom":     map[string]interface{}{"bus": "sata"},
			"bootOrder": 2,
		},
	}
	if strings.TrimSpace(virtioImage) != "" {
		disks = append(disks, map[string]interface{}{
			"name":  "virtio",
			"cdrom": map[string]interface{}{"bus": "sata"},
		})
	}
	disks = append(disks, map[string]interface{}{
		"name":  "sysprep",
		"cdrom": map[string]interface{}{"bus": "sata"},
	})
	if probe {
		disks = append(disks, map[string]interface{}{
			"name": virtioProbeName,
			"disk": map[string]interface{}{"bus": "virtio"},
		})
	}
	return disks
}

const virtioProbeName = "virtio-storage-probe"

// needsVirtioStorageProbe reports whether the install VM needs a small VirtIO
// disk so the golden image can boot from a VirtIO root disk.
//
// Windows is installed onto a SATA disk. When WinPE loads viostor
// (PnpCustomizationsWinPE), Setup carries it into the image as a boot driver.
// Win11 and Server 2025 skip WinPE drivers (0x80070103), so viostor only
// arrives with virtio-win-gt-x64.msi at FirstLogon, when no VirtIO disk is
// attached: the driver is staged but never set up as a boot driver, and a VM
// with a VirtIO root disk loops on a storage error. With a VirtIO disk attached,
// Windows binds viostor to it and keeps it as a boot driver through sysprep.
//
// Only added when WinPE does not load viostor: WinPE then cannot see the
// probe, so Setup's DiskID 0 is still the SATA install disk.
func needsVirtioStorageProbe(virtioImage, autounattend string) bool {
	if strings.TrimSpace(virtioImage) == "" {
		return false
	}
	return !winPELoadsViostor(autounattend)
}

func winPELoadsViostor(autounattend string) bool {
	i := strings.Index(autounattend, "Microsoft-Windows-PnpCustomizationsWinPE")
	if i < 0 {
		return false
	}
	section := autounattend[i:]
	if j := strings.Index(section, "</component>"); j >= 0 {
		section = section[:j]
	}
	return strings.Contains(strings.ToLower(section), "viostor")
}

func (m *Manager) ensureDataSource(ns, name string) error {
	path := fmt.Sprintf("/apis/cdi.kubevirt.io/v1beta1/namespaces/%s/datasources/%s", ns, name)
	ds := map[string]interface{}{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataSource",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": ns,
			"labels": map[string]interface{}{
				"app.kubernetes.io/part-of": "oct-windows-builder",
			},
		},
		"spec": map[string]interface{}{
			"source": map[string]interface{}{
				"pvc": map[string]interface{}{
					"name":      name,
					"namespace": ns,
				},
			},
		},
	}
	existing, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		_, err = m.k8s.Create(fmt.Sprintf("/apis/cdi.kubevirt.io/v1beta1/namespaces/%s/datasources", ns), ds)
		return err
	}
	if existing != nil {
		ds["metadata"] = existing["metadata"]
		ds["spec"] = map[string]interface{}{
			"source": map[string]interface{}{
				"pvc": map[string]interface{}{"name": name, "namespace": ns},
			},
		}
		_, err = m.k8s.Put(path, ds)
		return err
	}
	return nil
}

func (m *Manager) ensureTemplate(req StartBuildRequest) error {
	ns := req.TemplateNamespace
	name := req.TemplateName
	path := fmt.Sprintf("/apis/template.openshift.io/v1/namespaces/%s/templates/%s", ns, name)
	existing, code, err := m.k8s.Get(path)
	if err != nil {
		return err
	}
	if existing != nil && code != http.StatusNotFound && !req.CustomTemplate {
		applyTemplateDataSource(existing, req.DiskName, req.GoldenNamespace)
		stripTemplateSysprep(existing)
		_, err = m.k8s.Put(path, existing)
		if err != nil {
			return err
		}
		logf("updated Template %s/%s DATA_SOURCE_NAME=%s", ns, name, req.DiskName)
		return nil
	}
	tpl := windowsVMTemplate(ns, name, req.GoldenNamespace, req.DiskName, req.DiskSize)
	if existing != nil && code != http.StatusNotFound {
		tpl["metadata"] = existing["metadata"]
		_, err = m.k8s.Put(path, tpl)
		return err
	}
	_, err = m.k8s.Create(fmt.Sprintf("/apis/template.openshift.io/v1/namespaces/%s/templates", ns), tpl)
	return err
}

func applyTemplateDataSource(tpl map[string]interface{}, disk, goldenNS string) {
	params, _ := tpl["parameters"].([]interface{})
	if params == nil {
		params = []interface{}{}
	}
	foundName, foundNS := false, false
	for _, raw := range params {
		p, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := p["name"].(string)
		switch name {
		case "DATA_SOURCE_NAME":
			p["value"] = disk
			foundName = true
		case "DATA_SOURCE_NAMESPACE":
			p["value"] = goldenNS
			foundNS = true
		}
	}
	if !foundName {
		params = append(params, map[string]interface{}{
			"name":        "DATA_SOURCE_NAME",
			"description": "Name of the DataSource to clone",
			"value":       disk,
		})
	}
	if !foundNS {
		params = append(params, map[string]interface{}{
			"name":        "DATA_SOURCE_NAMESPACE",
			"description": "Namespace of the DataSource",
			"value":       goldenNS,
		})
	}
	tpl["parameters"] = params
}

func stripTemplateSysprep(tpl map[string]interface{}) {
	objects, _ := tpl["objects"].([]interface{})
	for _, raw := range objects {
		obj, _ := raw.(map[string]interface{})
		if obj == nil {
			continue
		}
		spec := nestedMap(obj, "spec", "template", "spec")
		if spec == nil {
			continue
		}
		spec["volumes"] = filterSysprepVolumes(spec["volumes"])
		if devices := nestedMap(spec, "domain", "devices"); devices != nil {
			devices["disks"] = filterSysprepDisks(devices["disks"])
		}
	}
}

func isSysprepVolume(v map[string]interface{}) bool {
	if v == nil {
		return false
	}
	name, _ := v["name"].(string)
	if strings.EqualFold(name, "sysprep") {
		return true
	}
	if _, ok := v["sysprep"]; ok {
		return true
	}
	cm := nestedMap(v, "configMap")
	if cm != nil {
		cmName, _ := cm["name"].(string)
		if strings.HasPrefix(cmName, "wb-sysprep-") {
			return true
		}
	}
	return false
}

func filterSysprepVolumes(raw interface{}) []interface{} {
	vols, _ := raw.([]interface{})
	out := make([]interface{}, 0, len(vols))
	for _, item := range vols {
		v, _ := item.(map[string]interface{})
		if isSysprepVolume(v) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func filterSysprepDisks(raw interface{}) []interface{} {
	disks, _ := raw.([]interface{})
	out := make([]interface{}, 0, len(disks))
	for _, item := range disks {
		d, _ := item.(map[string]interface{})
		if d != nil {
			name, _ := d["name"].(string)
			if strings.EqualFold(name, "sysprep") {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func windowsVMTemplate(ns, name, goldenNS, disk, size string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "template.openshift.io/v1",
		"kind":       "Template",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": ns,
			"labels": map[string]interface{}{
				"template.kubevirt.io/type":       "vm",
				"app.kubernetes.io/managed-by":    "oct-windows-builder",
				"os.template.kubevirt.io/" + disk: "true",
			},
			"annotations": map[string]interface{}{
				"openshift.io/display-name": "Windows (" + disk + ") — OCT Windows Builder",
				"description":               "Community golden image. Not officially supported by Red Hat.",
				"tags":                      "kubevirt,windows",
				"iconClass":                 "icon-windows",
			},
		},
		"objects": []interface{}{
			map[string]interface{}{
				"apiVersion": "kubevirt.io/v1",
				"kind":       "VirtualMachine",
				"metadata": map[string]interface{}{
					"name": "${NAME}",
				},
				"spec": map[string]interface{}{
					"running": false,
					"dataVolumeTemplates": []interface{}{
						map[string]interface{}{
							"metadata": map[string]interface{}{"name": "${NAME}"},
							"spec": map[string]interface{}{
								"source": map[string]interface{}{
									"pvc": map[string]interface{}{
										"namespace": goldenNS,
										"name":      disk,
									},
								},
								"storage": map[string]interface{}{
									"resources": map[string]interface{}{
										"requests": map[string]interface{}{"storage": size},
									},
								},
							},
						},
					},
					"template": map[string]interface{}{
						"metadata": map[string]interface{}{
							"labels": map[string]interface{}{"kubevirt.io/vm": "${NAME}"},
						},
						"spec": map[string]interface{}{
							"domain": map[string]interface{}{
								"cpu": map[string]interface{}{"cores": 2},
								"devices": map[string]interface{}{
									"disks": []interface{}{
										map[string]interface{}{"name": "rootdisk", "disk": map[string]interface{}{"bus": "sata"}},
									},
									"interfaces": []interface{}{
										map[string]interface{}{"name": "default", "masquerade": map[string]interface{}{}},
									},
								},
								"resources": map[string]interface{}{
									"requests": map[string]interface{}{"memory": "4Gi"},
								},
							},
							"networks": []interface{}{
								map[string]interface{}{"name": "default", "pod": map[string]interface{}{}},
							},
							"volumes": []interface{}{
								map[string]interface{}{"name": "rootdisk", "dataVolume": map[string]interface{}{"name": "${NAME}"}},
							},
						},
					},
				},
			},
		},
		"parameters": []interface{}{
			map[string]interface{}{"name": "NAME", "required": true},
		},
	}
}
