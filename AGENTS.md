# AGENTS.md — Windows Builder (OCT extension)

This is **OpenShift Community Tools (OCT)**, a **community project**, not an official Red Hat supported product. Do not describe it as official Red Hat software.

This repository is the **Windows Builder** ConsolePlugin. It is **not** the OCT storefront. Catalog hubs live in `oct-storefront`.

## How this module fits OCT

This repository is an OCT extension. Build and release it as the guide says: **[Building an OCT extension](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md)** (oct-storefront `docs/extension-standard.md`). When this file and the guide disagree, the guide wins; fix this file. The exception: released identifiers (routes, proxy aliases, ports, Service and ServiceAccount names) stay as they are, even where they differ from the guide's conventions.

- **Shape:** plugin plus a backend: the builder (`builder/`, image `oct-windows-builder-builder`) behind the console proxy, with Roles in the namespaces it works in and one ClusterRole.
- **Catalog entry:** oct-storefront `catalog/tools/oct-windows-builder.yaml`. After editing it, run `python3 scripts/gen-catalog.py` there; `catalog/community.yaml` is generated from the tool files and never edited by hand.
- **Current release model: module-owned bundle, since 1.2.1.** Each release publishes a digest-pinned `deploy/bundle.yaml`, rendered from `deploy/install.yaml`, at its `v<x.y.z>` tag, and the catalog rows pin it by `deployURL` and `deploySHA256`. A release needs a catalog pull request but no storefront release ("Releasing" below). The storefront's `catalog/deploy/oct-windows-builder.yaml` is frozen at 1.2.0, which the older rows still install from: never regenerate it or bump its image.

## Identifiers

| | Value |
| --- | --- |
| Plugin ID / ConsolePlugin / `package.json` `consolePlugin.name` | **`oct-windows-builder`** |
| Image | `quay.io/<org>/oct-windows-builder:1.2.1-ocp4.22` (and `:1.2.1-ocp4.21`; `<semver>-ocp<major.minor>`) |
| Builder image | `quay.io/<org>/oct-windows-builder-builder:1.2.0-ocp4.22` (and `:1.2.0-ocp4.21`) |
| i18n | `plugin__oct-windows-builder` |
| Route | `/community-tools/compute/windows-builder` |
| Proxy | `/api/proxy/plugin/oct-windows-builder/windows-builder` |
| CSS prefix | `wb-` |

Display name is **Windows Builder**. Hub is **Compute** (`category: compute`).

**Current version:** `1.2.1` (package.json / consolePlugin.version).

## Supported Windows editions

| `DATA_SOURCE_NAME` | Display name | ISO type |
| --- | --- | --- |
| `win2k25` | Windows Server 2025 | eval only |
| `win2k22` | Windows Server 2022 | eval only |
| `win2k19` | Windows Server 2019 | eval only |
| `win2k16` | Windows Server 2016 | eval only |
| `win11` | Windows 11 | eval or consumer |
| `win10` | Windows 10 | eval or consumer |

- **Consumer editions** (win10/win11 only): `IsoType = 'eval' | 'consumer'`. Consumer uses WIM indexes from `CONSUMER_EDITIONS` (Pro=6, Home=1, Education=4, Pro for Workstations=10, Pro Education=8). Server SKUs are eval-only.
- Custom DNS-1123 name also supported.

## What this plugin owns

- List CDI DataVolumes used as Windows golden images (template `DATA_SOURCE_NAME` such as `win2k19`, plus custom names)
- Start a long-running unattended Windows install (ISO URL + Autounattend + sysprep) via the in-cluster **builder**
- Optionally update an OpenShift Template `DATA_SOURCE_NAME` or create a custom Template

**No Tekton. No Argo CD.** Kubernetes Jobs are not required; the builder Deployment drives DataVolumes, a one-shot KubeVirt VM, then a clone DV.

## Architecture

| Piece | Role |
| --- | --- |
| Console plugin (`src/`) | Form + status. Kubernetes reads via Console SDK (user token). |
| Plugin nginx (`Containerfile`, `deploy/`) | Serves webpack `dist/`. ConsolePlugin **oct-windows-builder**. |
| Builder (`builder/`) | In-cluster Go service. Uses its ServiceAccount (Roles in three namespaces, see Builder RBAC) for DVs, VMs, PVCs, the Autounattend Secret, build-record ConfigMaps, Templates, DataSources. |

Typical flow (see `docs/install-job.md`):

1. DataVolume for the Windows ISO (`source.http.url` the user supplied).
2. Blank DataVolume for the install disk.
3. Secret `wb-sysprep-<disk>` with `autounattend.xml` / `Autounattend.xml` (answer-file **CD-ROM** from a KubeVirt `secret` volume, GitOps win2k19 layout). A Secret because the Autounattend can hold passwords; never a ConfigMap. Do not publish `unattend.xml` with the install XML.
4. VM boots ISO + cluster virtio-win containerDisk + Autounattend.
5. Unattended setup → FirstLogonCommands run **sysprep /generalize /oobe /shutdown /quiet /mode:vm**.
6. Guest ACPI shutdown **after qemu-guest-agent connected** (FirstLogon installed tools, then sysprep). That is **Ready**. A ~7 minute ACPI with no guest agent is **Error** (unsealed). Clone the disk to DataVolume `win2k19` (etc.) in `openshift-virtualization-os-images`.
7. Optional Template create/update; DataSource pointing at that PVC.
8. Ready, then cleanup: delete the Autounattend Secret, install VM and install disk; keep a finished ISO import (see Cleanup).

### Autounattend.xml generation

`recommendedAutounattend(skuId, isoType, editionIndex?)` builds a full unattend from `profileForSku`: GPT/EFI partitions, `/IMAGE/INDEX`, optional WinPE virtio drivers, Win11 LabConfig/BypassNRO, specialize drivers, and FirstLogon (virtio-gt + qemu-ga + sysprep). No ProductKey on recommended eval XML. Consumer ISOs use the selected edition's WIM index instead of the profile default.

### virtio-win driver installation

- **VM:** virtio-win as a SATA `containerDisk` CD. Image from build request or cluster ConfigMap `virtio-win` (`clusterVirtioWinImage`).
- **WinPE:** `DriverPaths` for viostor/NetKVM/Balloon under D–G × SKU folders (`w10`, `w11`, `2k19`, …); skipped for win11/win2k25 (known 0x80070103).
- **FirstLogon:** installs `virtio-win-gt-x64.msi` + `qemu-ga-x86_64.msi` on letters D–G.

### AppX cleanup (client editions)

For **all client** profiles (win10/win11, regardless of `isoType`), FirstLogon runs `Get-AppxPackage -AllUsers | Remove-AppxPackage` and `Get-AppxProvisionedPackage -Online | Remove-AppxProvisionedPackage`, then sets `SkipAppxValidation` registry key so sysprep does not fail on leftover Store apps (e.g. Cortana).

### Install disk and VirtIO boot

- The install disk (`wb-install-<disk>`) is **recreated on every build**. A disk left by an earlier build holds that build's sealed Windows and, as bootOrder 1, would boot instead of Setup.
- Windows is installed onto **SATA**. When WinPE loads viostor (`PnpCustomizationsWinPE`), Setup carries it into the image as a boot driver. Win11 / Server 2025 skip WinPE drivers, so the builder attaches a 1Gi VirtIO `emptyDisk` (`virtio-storage-probe`, last disk, not bootable) when the answer file's WinPE pass has no viostor: virtio-win-gt at FirstLogon then binds viostor to a real VirtIO disk and it stays a boot driver through sysprep, so the golden image boots from SATA **or** VirtIO. The probe is never added when WinPE loads viostor (Setup would see a second disk; `DiskID 0` must stay the SATA install disk).

### Windows updates before sealing (wizard option, default on)

With the option on, FirstLogon runs `wb-update.ps1` (embedded in the builder, published on the answer-file CD). It installs software updates through the Windows Update API, reboots only when Windows requires it (startup task `oct-windows-builder-update`, at most 8 passes), cleans up the component store, then runs sysprep. If Windows is still up 3 minutes after `sysprep.exe` exits, it logs `setuperr.log`, reboots once and retries; a second failure is reported as `wb-update: ERROR: ...` and the builder fails the build (never clones an unsealed disk). The startup task is deleted before every sysprep run so it is never sealed into the golden image. Progress lines (`wb-update: ...`) go to COM1; the builder reads the install VM's `guest-console-log` sidecar (an **init container**) and shows the latest line as the build status. The builder resumes a build whose install VM is still running after a builder restart (e.g. a Windows Builder update).

### Cancel

`POST /api/v1/builds/{disk}/cancel` (wizard: Builds list, Cancel with confirmation) stops a running build at once (Cancel closes the build's stop channel, which wakes every wait loop: use `m.pause` / a `sleeper`, never a plain `time.Sleep`, in a build's waits), deletes the install VM, install disk, Autounattend Secret and ISO patch Job `wb-noprompt-<disk>`, and deletes the ISO import unless it finished (kept for the next build). The build's goroutine repeats that cleanup when it stops, for objects a step created after the cancel. Status `Cancelled` is final: later updates from the build's goroutine are ignored. Refused (409) while the golden disk is being cloned, because the previous golden disk is already replaced then. Start for a disk whose cancelled build is still stopping, or whose Cancel call is still deleting objects (`cancelling`), waits up to 15 s for it, then answers 409; a build that is really running is 409 at once. Other Start errors are 400.

### VMI watcher and `sawRunning` guard

`waitVMI` polls the VMI for up to 4h. `vmiWaitState.sawRunning` must become `true` before treating `Succeeded`/NotFound/Stopped as a real exit (avoids stale-VMI races). Stale resources are ignored via `vmCreatedAfter`. `evaluateGuestExit` requires qemu-ga connection when virtio is used — no agent = unsealed = Error.

### Golden DV cloning and DataSource

After sysprep shutdown, the builder clones the install disk to a DataVolume in `openshift-virtualization-os-images` (e.g. `win2k19`). Then creates/updates a `DataSource` pointing at that PVC, and optionally creates/updates an OpenShift Template.

Do **not** mark a DataVolume Ready unless CDI `status.phase` is `Succeeded`.

## OpenShift and extension versions

Two axes in the catalog: git tag **`v1.x.x`** (semver) and optional branch **`ocp-X.Y`** when PatternFly or APIs diverge. Image tags **always** `<semver>-ocp<major.minor>` (e.g. `1.2.1-ocp4.22`).

- Git: `main` tracks the newest supported minor (currently **4.22**).
- PatternFly 6 on 4.22; do not mix PF majors on one branch.
- **Always publish both minors:** plugin and builder images get `<semver>-ocp4.21` and `<semver>-ocp4.22` (same digest if bits match). Catalog `versions[]` lists both when those tags exist.

**Do not list catalog `versions[].image` until that exact public combined tag exists.**

## Navigation (React Router v6 via v5-compat)

This plugin **does not** register the Community Tools section or hubs. Open from the storefront **Compute** tile or `/community-tools/compute/windows-builder`. Uses `useNavigate` from `react-router-dom-v5-compat` (^6.30.0) for in-page navigation.

## No environment-specific hardcoding

Never bake in a lab StorageClass, ISO URL, VLAN, CIDR, hostname, or cluster domain. Omit PVC `storageClassName` (cluster default) or use a class the user picks from live StorageClasses. Optional: copy a class from an existing DV in `openshift-virtualization-os-images` — still no hardcoded class names. See the guide's rule ([8.6](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#86-no-environment-hardcoding)).

Allowed product identity: plugin ID/namespace `oct-windows-builder`, CNV namespaces `openshift-virtualization-os-images` and `openshift` (Templates).

## Builder RBAC (not cluster-admin)

Roles and RoleBindings in exactly the three namespaces the builder works in, plus one cluster-wide read. `builder/rbac_test.go` checks every API call the code makes against `deploy/install.yaml` (and that every granted verb is used): change both together.

| Namespace | Grants |
| --- | --- |
| `oct-windows-builder` (`POD_NAMESPACE`) | DataVolumes get/create/patch/delete; `datavolumes/source` create (CDI's clone check on the source namespace; parent `datavolumes` doesn't imply it); VirtualMachines get/create/delete; VirtualMachineInstances get/delete; ConfigMaps get/list/create/update/delete (build records, old `wb-sysprep-*` cleanup); Secrets create/delete (Autounattend, never read); PVCs get/delete; Jobs get/create/delete; pods get/list; `pods/log` get |
| `openshift-virtualization-os-images` (`GOLDEN_IMAGE_NAMESPACE`) | DataVolumes get/create/delete; DataSources get/create/update |
| `openshift` (`TEMPLATE_NAMESPACE`) | Templates get/create/update |
| cluster-wide | ConfigMaps named `virtio-win` get/list (its namespace differs between distributions) |

- Start requests for another golden-image or template namespace get a 400 (`targetError`), before any permission check: the builder writes the golden disk and Template hours later, without the caller's token. The template namespace only counts when a template is named.
- `GET /api/v1/config` (same read check as the other GETs) returns `goldenNamespace` and `templateNamespace`. The plugin watches DataVolumes and DataSources in that golden namespace and Templates only in that template namespace (no cluster-wide Template list), offers only those Templates (`templatesInNamespace`), and sends no namespace for a custom Template or the golden disk, so the builder's configured ones apply. Never hardcode them in the plugin. When `checkAccess` says the user can't create DataVolumes in the golden namespace, Start build is disabled with a one-line note (building needs admin rights); Cancel is checked in the build record's golden namespace (falling back to the configured one), as the builder does. The builds list stays.
- `GOLDEN_IMAGE_NAMESPACE` and `TEMPLATE_NAMESPACE` must match the Roles; they are not in `communitytools.io/preserve-env` (only `AUTH_MODE` is).
- Both platform namespaces exist on every cluster with OpenShift Virtualization; the storefront refuses a bundle whose namespaces don't exist.
- The ClusterRole and ClusterRoleBinding keep the name `oct-windows-builder`, so an update narrows the old broad ClusterRole in place.
- The builder doesn't delete pods (KubeVirt removes the virt-launcher pod with its VMI; the garbage collector removes the ISO patch Job's pod, deleted with background propagation) and doesn't read StorageClasses.
- Its own API client verifies the API server against the ServiceAccount CA (`ca.crt`); no `InsecureSkipVerify`.

Document RBAC changes in README. Do not log BMC passwords, ISO URL userinfo, Autounattend passwords, or kube tokens.

## Cleanup

- **Success and cancel** (one `removeBuildObjects`): delete Secret `wb-sysprep-<disk>`, VM `wb-install-<disk>`, DataVolume and PVC `wb-install-<disk>`, Job `wb-noprompt-<disk>`, and `wb-iso-<disk>` only if its import didn't finish. A finished ISO is kept for the next build of the disk (same URL: no new download, and expired consumer links still work). On success, Ready is recorded before the cleanup, so a restart during cleanup can't turn the build into an Error.
- **ISO patch Job** `wb-noprompt-<disk>`: deleted as soon as it succeeded and the ISO is annotated, and again by `removeBuildObjects` and `preflightCleanup`, always with `propagationPolicy=Background`. Its completed pod keeps the ISO PVC in use (deleting or replacing the ISO would wait for the Job's TTL), and a Job's default delete orphans the pod. Before the delete after success, the pod's log tail (capped, redacted) is copied into the builder log.
- **Error:** everything stays for inspection (the install VM may still be running). The next build of the same disk replaces it; README "Cleanup" has the `oc delete` for a disk that won't be rebuilt.
- **Start-up:** the builder deletes the `wb-sysprep-<disk>` ConfigMaps earlier versions left (the Autounattend), only after a clean 404 on that disk's install VM.
- **Upgrades:** wait loops (`getRetrying`) retry a few 403/429/5xx/no-response errors, so a running build survives the RBAC being re-applied; the builder Deployment is `Recreate` (one builder at a time); `resume` skips a Template outside `TEMPLATE_NAMESPACE` (a record from an earlier version) and says so in the Ready message.

## Companion images

The release bundle (`deploy/bundle.yaml`) references a sidecar image with its own version. When bumping either image, update its tag in `deploy/install.yaml` and this section.

| Image | Current version | Quay repo |
| --- | --- | --- |
| `oct-windows-builder-builder` | **1.2.0** | `quay.io/openshift-community-tools/oct-windows-builder-builder` |

A release that changes the builder publishes it under the plugin's version. A release that doesn't keeps the builder's published tag, which the bundle pins by digest: 1.2.1 ships builder 1.2.0 unchanged (see "Releasing").

## Catalog tile

Storefront `catalog/tools/oct-windows-builder.yaml` (run `scripts/gen-catalog.py` after editing it): `metadata.name: oct-windows-builder`, `consolePlugin: oct-windows-builder`, `spec.href: /community-tools/compute/windows-builder`, `category: compute`, `spec.icon: tiles/oct-windows-builder.svg`. **Never catalog a (version, OpenShift minor) row unless that exact combined tag is public.**

## Add must go Ready

Follow **oct-storefront** `docs/extension-standard.md`. Bundle must include plugin Deployment, builder Deployment, Services, RBAC, and ConsolePlugin proxy. Confirm **both** Deployments are Running before calling Add done.

## PatternFly 6

Import from `@patternfly/react-core` ^6. Do **not** import PatternFly CSS. Prefix new CSS `wb-`. Include `CommunityDisclaimer`.

## Releasing

From 1.2.1 on, Windows Builder is a **module-owned release**: this repository publishes its own install bundle, `deploy/bundle.yaml`, at its `v<version>` tag, and the storefront catalog rows point at that commit. **A release needs no storefront release:** no storefront version bump, image or tag, only a catalog pull request with the new rows. The steps follow the guide, [3.7](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#37-release-images-bundle-tag-catalog-pull-request); the storefront side is in its AGENTS.md ("Module-owned bundles").

- **The bundle:** `deploy/bundle.yaml` is generated by the storefront's `scripts/render-module-bundle.sh` from `deploy/install.yaml`. It pins every container image to `tag@sha256` (the lookup is anonymous, so it also proves the images are public). Never edit it by hand: change the manifests and render again at the next release. Between releases it stays at the last release, while `deploy/` on `main` may move ahead.
- **The rows** (one per OpenShift minor) keep the plain combined tag in `image` and add `gitRef: v<version>`, `deployURL` (the raw GitHub URL of `deploy/bundle.yaml` at the 40-hex commit the tag names), `deploySHA256` (the file's sha256) and `minStorefront: "1.7.0"`. Both rows share the bundle, so the `-ocp4.21` and `-ocp4.22` plugin tags must be the same build (the render script refuses otherwise).
- **The storefront's copy is frozen:** its `catalog/deploy/oct-windows-builder.yaml` stays at 1.2.0, which the older rows still install from. Never regenerate it or bump its image.
- **A published release never changes:** never move a tag and never change a published row; fix a mistake with a new version.
- **Module CI** (the `module-bundle` job in `.github/workflows/ci.yml`, the storefront's reusable `module-bundle.yml`; the guide's [4.1](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#41-without-a-cluster)): on every pull request it checks `deploy/` against `spec.security` in the storefront's `catalog/tools/oct-windows-builder.yaml` and the module rules, so a change beyond the declaration fails here, not in the catalog pull request. If the tool really needs more, widen `spec.security` in a storefront catalog pull request first, then rerun. On a `v*` tag it also checks the release bundle (committed, pinned, public, the tag's version, no drift from its sources) and puts its sha256 and the catalog rows in the job summary. Locally, from a storefront checkout: `yarn check-module --tool oct-windows-builder --module <this repository> --allow-namespace openshift-virtualization-os-images` (add `--tag v<x.y.z>` with the tag checked out). The job passes `allow-namespaces: openshift-virtualization-os-images`: the builder's Roles there are fine because the tool requires OpenShift Virtualization, which creates that namespace.

**Steps (maintainers):**

1. **Bump** the version: `package.json` in both places, the plugin image in `deploy/install.yaml`, and the `oct-windows-builder-builder` tag only when that image changes, README and this file.
2. **Publish images:** `oct-windows-builder:<version>-ocp4.22` and `-ocp4.21` on one digest, public. Never overwrite a published tag. `oct-windows-builder-builder` is published only when its code changes; a release that doesn't change it keeps its published tag (never re-push it), and the render pins that tag by digest.
3. **Render** from a clean checkout (needs git, Python 3 with PyYAML and `skopeo`; no credentials):

   ```bash
   <storefront>/scripts/render-module-bundle.sh --tool oct-windows-builder --version <x.y.z> \
     deploy/install.yaml
   ```

   It writes `deploy/bundle.yaml` and prints its sha256. It never builds, pushes, commits or tags.
4. **Commit** `deploy/bundle.yaml` alone, open a pull request and squash-merge it.
5. **Tag** `v<x.y.z>` (annotated) on the squash commit and push the tag. Never create a branch with that name. Module CI runs on the tag and must pass; its summary shows the sha256 and the rows.
6. **Render again** with the same command, with `main` checked out at that commit: it prints the two catalog rows.
7. **Catalog pull request** in the storefront, from the checkout you rendered with: add the rows at the top of `versions` in `catalog/tools/oct-windows-builder.yaml` (keep the older rows), run `python3 scripts/gen-catalog.py`, `yarn security-check --strict --local-bundles`, `scripts/validate-catalog.sh` and `yarn verify` (guide, 3.7, step 7). Then a maintainer seeds the public API; clusters on storefront 1.7.0 or later see the release within their one-hour sync.

**Limits of the storefront's apply engine** for anything in the bundle: never change an existing binding's `roleRef` or a Deployment's selector, use only kinds the storefront can apply, and put nothing in a namespace a cluster may lack. On update the bundle wins, except for the guide's preserve list ([section 5](https://github.com/openshift-community-tools/oct-storefront/blob/main/docs/extension-standard.md#5-updating-an-existing-extension)); objects a release drops stay on clusters.

## Verify

```bash
yarn install
yarn verify   # ts-check, check-i18n, check-repo, build (same as CI)
cd builder && go test ./... && go build -o windows-builder .
```

`yarn check-i18n --fix` adds missing translation keys. Contributor workflow and the maintainer-only release steps: [CONTRIBUTING.md](CONTRIBUTING.md).

Do not `oc apply` or push images unless asked.
