# Windows Builder (OpenShift Community Tools)

**Community project. Not officially supported by Red Hat.**

Standalone OpenShift Console plugin that builds **sysprepped** Windows disks for OpenShift Virtualization. Golden **DataVolumes** use the name OpenShift templates expect (`DATA_SOURCE_NAME`: `win10`, `win11`, `win2k16`, `win2k19`, `win2k22`, `win2k25`, or a custom DNS-1123 name).

- **Plugin ID:** `oct-windows-builder`
- **Version:** `1.2.1`
- **Images:** `quay.io/<org>/oct-windows-builder:1.2.1-ocp4.22` / `:1.2.1-ocp4.21` and `quay.io/<org>/oct-windows-builder-builder:1.2.0-ocp4.22` / `:1.2.0-ocp4.21` (`<semver>-ocp<major.minor>`; same digest is OK)
- **Route:** `/community-tools/compute/windows-builder` (Community Tools → **Compute**)
- **Git branch:** `main` / optional `ocp-4.22` when PF/API differ

This is **not** the Community Tools catalog; hubs live in [oct-storefront](https://github.com/openshift-community-tools/oct-storefront). Open from **Community Tools → Compute** after the storefront and this plugin are enabled.

Validated on OpenShift **4.22** (PatternFly 6). Requires **OpenShift Virtualization** (KubeVirt + CDI). No Tekton, no Argo CD, no extra operators.

## What it does

1. Live **Windows family tiles** (not a dropdown) from the Templates in the builder's template namespace (`windows10-*`, `windows11-*`, `windows2k16-*`, …). Size/workload variants are grouped. Custom DataVolume name is extra.
2. Progressive form: edition → ISO type (eval or consumer for win10/win11; eval only for servers) → optional consumer edition picker (Pro, Home, Education, Pro for Workstations, Pro Education) → Autounattend for that SKU → template (or DV only) → storage / Start build.
3. **Start build** asks the in-cluster builder to import the ISO, boot a VM, unattended install, sysprep shutdown, clone to the golden DataVolume. Ready means CDI `status.phase=Succeeded`.

### Builder pipeline

`Manager.run`: cleanup → Autounattend Secret → HTTP ISO DataVolume → El Torito EFI patch → blank install DataVolume → install VM → `waitVMI` → delete VM → clone golden DV to `openshift-virtualization-os-images` → DataSource → optional Template → Ready → delete the Secret and install disk.

### Key features

- **Consumer vs enterprise ISO support** — client SKUs (win10/win11) offer Enterprise Evaluation vs Consumer/Retail. Consumer uses WIM indexes from `CONSUMER_EDITIONS`; server SKUs stay eval-only.
- **Autounattend.xml generation** — `recommendedAutounattend(skuId, isoType, editionIndex?)` builds unattend with GPT/EFI partitions, `/IMAGE/INDEX`, WinPE virtio drivers, Win11 LabConfig/BypassNRO, and FirstLogon (virtio-gt + qemu-ga + sysprep). No ProductKey on eval XML.
- **virtio-win** — containerDisk CD on VM; WinPE `DriverPaths` for viostor/NetKVM/Balloon (skipped for win11/win2k25 due to 0x80070103); FirstLogon installs `virtio-win-gt-x64.msi` + `qemu-ga-x86_64.msi`.
- **AppX cleanup** — all client profiles (win10/win11) remove AppX packages and set `SkipAppxValidation` so sysprep succeeds with leftover Store apps.
- **VMI watcher / `sawRunning` guard** — `waitVMI` polls up to 4h; `sawRunning` must be true before treating Succeeded/NotFound as exit (prevents stale-VMI races). `evaluateGuestExit` requires qemu-ga connection.
- **Golden DV cloning** — after sysprep, clone install disk to `openshift-virtualization-os-images`; create/update DataSource and optional Template.

## Pre-flight: VM state storage

Windows 11 and other templates with a persistent TPM or EFI get a small (about 10 MiB) `persistent-state-for-<vm>` PVC, always in Filesystem mode. KubeVirt picks its class in this order: the HyperConverged `vmStateStorageClass` (`spec.vmStateStorageClass` in the v1beta1 API the plugin uses, `spec.storage.vmStateStorageClass` in v1), then the default virtualization class (`storageclass.kubevirt.io/is-default-virt-class`), then the default class. XFS cannot be formatted that small, so on an XFS class the VM stays in Scheduling (`format of disk ... failed ... data subvolume is too small`).

The page resolves the class the same way (all tied defaults are checked) and warns when it formats with XFS (`csi.storage.k8s.io/fstype: xfs`) and its StorageProfile has no `cdi.kubevirt.io/minimumSupportedPvcSize` of at least 300Mi. It offers two fixes, each with its `oc` command and, if you're allowed to make the change, a button that applies it with your own console permissions:

- **Store VM state on another class:** one that can bind a Filesystem volume and formats small volumes (ext4 first, then CephFS, then NFS; object-bucket and static local classes are never offered).
- **Keep the XFS class:** annotate its StorageProfile with `cdi.kubevirt.io/minimumSupportedPvcSize: 300Mi`, so each VM state volume is created at 300Mi. This relies on CDI's `WebhookPvcRendering` feature gate (on by default in OpenShift Virtualization); when the gate is off the fix isn't offered and an existing annotation isn't counted.
- **Create an ext4 variant of the class** (block-only clusters): the same provisioner, parameters, reclaim policy, binding mode and expansion, with `ext4` written under the fstype key the source class uses (the CSI key `csi.storage.k8s.io/fstype` when it has none), XFS-only mount options dropped, never marked default. The card shows the YAML and, if you may create StorageClasses, a button. After creating it, the card copies the source class's Filesystem claim properties onto the new StorageProfile (CDI leaves them empty for drivers it doesn't know); if that's still missing it shows the `oc patch storageprofile` command. Then the new class is offered for VM state.

A VM state class that declares no `fstype` gets an info note with the same fixes (its driver chooses the filesystem, which may be XFS), except for drivers whose default is known: Ceph RBD, KubeVirt CSI, AWS EBS, GCE PD, Azure Disk, vSphere and OpenStack Cinder (ext4), CephFS, NFS and the hostpath provisioner.

When you can't read the HyperConverged resource, the page judges from the default classes and shows a softer note without buttons. A VM that never booted and is already stuck needs its `persistent-state-for-<vm>-xxxxx` PVC deleted and a restart after the fix; don't do that on a used VM, the volume holds its TPM (BitLocker keys) and EFI variables.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md): setup, `yarn verify`, testing on your own cluster, the project rules and what maintainers do at release.

Do **not** hardcode environment-specific values (StorageClass names, ISO URLs, VLANs, cluster domains). Storage: omit `storageClassName` or pick a live class in the form. See the guide's rule ([8.6](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#86-no-environment-hardcoding)).

## Builder permissions

The builder ServiceAccount is **not** cluster-admin. It has Roles in exactly the three namespaces it works in, and one cluster-wide read:

| Namespace | API | Verbs |
| --- | --- | --- |
| `oct-windows-builder` (its own) | `datavolumes` (CDI) | get, create, patch, delete |
| | `datavolumes/source` (CDI clone check on the source namespace) | create |
| | `virtualmachines` / `virtualmachineinstances` (KubeVirt) | get, create, delete / get, delete |
| | `configmaps` (build records) | get, list, create, update, delete |
| | `secrets` (the Autounattend; never read) | create, delete |
| | `persistentvolumeclaims` | get, delete |
| | `jobs` (`batch`, ISO patch) | get, create, delete |
| | `pods`, `pods/log` | get, list (pods); get (logs) |
| `openshift-virtualization-os-images` (`GOLDEN_IMAGE_NAMESPACE`) | `datavolumes`, `datasources` (CDI) | get, create, delete (DataVolumes); get, create, update (DataSources) |
| `openshift` (`TEMPLATE_NAMESPACE`) | `templates` (`template.openshift.io`) | get, create, update |
| cluster-wide | `configmaps` named `virtio-win` | get, list |

- Builds write golden images only to `GOLDEN_IMAGE_NAMESPACE` and update Templates only in `TEMPLATE_NAMESPACE`. The wizard asks the builder for both (`GET /api/v1/config`), lists DataVolumes in the first and Templates only in the second (you only need to be able to list Templates there); an API request for another namespace is refused with a message naming the configured one.
- Both namespaces exist on every cluster with OpenShift Virtualization, which Windows Builder requires; the storefront refuses to install a bundle whose namespaces don't exist.
- To use other namespaces, change the builder Deployment's env and the two Roles and RoleBindings together. Storefront updates restore the bundle's values; only `AUTH_MODE` is kept (`communitytools.io/preserve-env`).
- The builder verifies the API server's certificate against its ServiceAccount CA.

Template/DV **reads** in the UI use the signed-in user’s console token. Building needs admin rights: when you can't create DataVolumes in the golden namespace, the page says so and **Start build** is disabled, as is **Cancel** for builds in a namespace where you can't; you still see the builds.

Do not log ISO credentials, Autounattend passwords, or API tokens. ISO URLs are logged as host/path only.

## Cleanup

The Autounattend can hold passwords, so the builder keeps it in Secret `wb-sysprep-<disk>` (namespace `oct-windows-builder`), mounted as the install VM's answer-file CD, never in a ConfigMap.

- **Successful or cancelled build:** the builder deletes the Secret, the install VM `wb-install-<disk>`, the install disk `wb-install-<disk>` (60Gi by default), the ISO patch Job `wb-noprompt-<disk>` (deleted as soon as it finished, with its pod, which would keep the ISO in use) and an ISO import that didn't finish. A finished ISO import `wb-iso-<disk>` (12Gi by default) is kept: the next build of that disk with the same ISO URL reuses it, with no new download, even after a time-limited download link (such as a Windows 11 consumer link) has expired. The golden DataVolume, DataSource and Template stay. To drop a kept ISO: `oc -n oct-windows-builder delete datavolume/wb-iso-<disk>`.
- **Failed build:** everything stays so you can look at it (the install VM may still be running). The next build of the same disk replaces it. To clean up a disk you won't rebuild:

  ```bash
  oc -n oct-windows-builder delete vm/wb-install-<disk> secret/wb-sysprep-<disk> \
    job/wb-noprompt-<disk> datavolume/wb-install-<disk> datavolume/wb-iso-<disk> --ignore-not-found
  ```

- **Upgrade:** earlier versions left the Autounattend in ConfigMap `wb-sysprep-<disk>`. The builder deletes those when it starts, once it has confirmed that disk's install VM is gone. A build that is running during an update survives the few seconds in which the builder's new Roles are applied (its status checks retry), and the builder Deployment uses the `Recreate` strategy, so two builders never drive the same build. A resumed build that names a Template outside `TEMPLATE_NAMESPACE` (possible with earlier versions) still finishes the golden disk and DataSource; its Ready message says the Template was not updated. Earlier builders also orphaned the ISO patch Job's pod when they re-created the Job, and such a pod can hold an ISO PVC (deleting the ISO stays Terminating). When no build of that disk is running: `oc delete pod -n oct-windows-builder -l job-name=wb-noprompt-<disk>`.

Removing the tool in the storefront only disables the plugin. To remove the builder completely, delete the RBAC outside its namespace first (bindings to its ServiceAccount must not outlive it), then the rest. Golden images, DataSources and Templates stay.

```bash
oc delete clusterrolebinding/oct-windows-builder clusterrole/oct-windows-builder
oc -n openshift-virtualization-os-images delete rolebinding/oct-windows-builder role/oct-windows-builder
oc -n openshift delete rolebinding/oct-windows-builder role/oct-windows-builder
oc delete consoleplugin/oct-windows-builder namespace/oct-windows-builder
```

## Build

```bash
yarn install
yarn build
cd builder && go test ./... && go build -o windows-builder .
```

## Catalog

The catalog entry lives in the storefront, in [`catalog/tools/oct-windows-builder.yaml`](https://github.com/openshift-community-tools/oct-storefront/blob/main/catalog/tools/oct-windows-builder.yaml), and each release from 1.2.1 on publishes its own install bundle, `deploy/bundle.yaml` (rendered from `deploy/install.yaml`, images pinned by digest), which the rows point at; it needs storefront 1.7.0 or later and no storefront release (AGENTS.md, "Releasing"). A release adds rows there only after **public** combined tags exist for **both** OpenShift minors, for the plugin and the builder. Never catalog a (version, OpenShift minor) row unless that exact tag is public.

## Deploy

`deploy/install.yaml` is for cluster-admin. Do not `oc apply` unless asked. Prefer storefront **Add** once the catalog tile **and** public combined tags exist.

## Still needed for a first real Windows guest

See [`docs/install-job.md`](docs/install-job.md). Typical gaps: cluster pull of the CNV **virtio-win** containerDisk, TPM/Secure Boot for Windows 11, and a retail ISO whose WIM index is not Evaluation Center’s (edit Autounattend `/IMAGE/INDEX`). Do not put a volume GVLK on SERVER_EVAL media. Do not add Cloudbase-Init.
