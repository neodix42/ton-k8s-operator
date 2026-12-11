package controller

import (
	"fmt"
	"regexp"
	"strings"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	chartassets "github.com/neodix/ton-k8s-operator/charts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

const (
	tonExporterInitName   = "stage-ton-exporter"
	tonBinariesInitName   = "export-ton-binaries"
	restoreBootstrapName  = "restore-node-bootstrap"
	tonExporterVolume     = "ton-exporter-script"
	tonArtifactsVolume    = "ton-artifacts"
	controllerWalletsPath = "/var/ton-work/controller/mytoncore/wallets"
	controllerTmpfsVolume = "controller-tmpfs"
	keyringTmpfsVolume    = "keyring-tmpfs"
	secretScratchVolume   = "secret-scratch"
	runtimeRunVolume      = "runtime-run"
	runtimeOwnershipName  = "prepare-runtime-ownership"
	tonArtifactsDigestEnv = "TON_ARTIFACTS_SHA256"
	tonImageRefEnv        = "TON_IMAGE_REF"
	tonArtifactsDirEnv    = "TON_ARTIFACTS_DIR"
	rootlessRuntimeEnv    = "KUBETON_ROOTLESS_RUNTIME"
	rootlessRuntimeValue  = "true"
	validatorUID          = int64(1000)

	myTonCtrlRepository          = "ghcr.io/neodix42/mytonctrl"
	tonImageRepository           = "ghcr.io/ton-blockchain/ton"
	verifiedRuntimeDigestD6C6D35 = "027891336fa812a5853dcb64f4f82032aeaa6064d008aecabd36f528b8835f3a"
	verifiedRuntimeDigestDC7F91E = "2963d207b8cf92adb28f5e9f7dbe2f288da916e86ed4ef43ad81b78c6d02c89e"

	// Keep the old claims attached so existing StatefulSets do not require an
	// immutable claim-template change. The new runtime creates compatibility
	// symlinks itself, so those claims must not cover its image paths.
	persistentLayoutScript = `
set -eu
if [ ! -s /mnt/ton-work/controller/initialized.json ] \
  && [ ! -f /mnt/ton-work/controller/.initializing ] \
  && [ ! -f /mnt/keybundle/.restore-controller-state ] \
  && [ ! -f /mnt/keybundle/.historical-plaintext-exposure ] \
  && ! { [ -s "/mnt/keybundle/${KEY_BUNDLE_FILE:-keys.bundle.enc}" ] \
    && [ -s "/mnt/keybundle/${KEY_BUNDLE_META_FILE:-keys.bundle.meta}" ]; }; then
  if [ -f /mnt/ton-work/db/mtc_done ] \
    || [ -s /mnt/mytoncore/mytoncore.db ] \
    || [ -s /mnt/ton-work/usr-local-bin-mytoncore/mytoncore.db ] \
    || { [ -s /mnt/ton-work/db/config.json ] && [ -d /mnt/ton-work/db/keyring ] \
      && [ -n "$(find /mnt/ton-work/db/keyring -mindepth 1 -print -quit)" ]; }; then
    echo "Legacy ton-docker-ctrl state detected. Stop the old node, export a native MyTonCtrl backup, and restore it with -p into a fresh TonNode work volume. Existing PVCs and keys were preserved." >&2
    exit 1
  fi
fi
mkdir -p /mnt/ton-work/controller
`

	tonExporterScript = `
set -eu
staged_script=$(mktemp /scripts/.export-ton.sh.XXXXXX)
trap 'rm -f "$staged_script"' EXIT
cp /usr/local/lib/mytonctrl/export-ton.sh "$staged_script"
chmod 444 "$staged_script"
mv -f "$staged_script" /scripts/export-ton.sh
`

	runtimeReadinessScript = `
test -s /var/ton-work/controller/initialized.json \
  && test -s /var/ton-work/controller/mytoncore/mytoncore.db \
  && test -s /var/ton-work/db/config.json \
  && test -s /var/ton-work/controller/services/validator.service \
  && test -s /var/ton-work/controller/services/mytoncore.service \
  && systemctl is-active --quiet validator mytoncore
`

	runtimeOwnershipScript = `
set -eu
/opt/mytonctrl/venv/bin/python /usr/local/lib/mytonctrl/init-volume.py
# ConfigRef can create a new config after a previous ownership migration.
if [ -d /var/ton-work/db ] && [ ! -L /var/ton-work/db ]; then
  chown -h 1000:1000 /var/ton-work/db
  if [ -f /var/ton-work/db/config.json ] && [ ! -L /var/ton-work/db/config.json ] \
    && [ "$(stat -c %u:%g /var/ton-work/db/config.json)" != 1000:1000 ]; then
    test "$(stat -c %h /var/ton-work/db/config.json)" -eq 1
    chown -h 1000:1000 /var/ton-work/db/config.json
  fi
fi
`

	runtimeMemoryOwnershipScript = `
# These RAM volumes are mounted separately so the upstream PVC migrator
# can lock and mark the underlying work volume without traversing them.
for mount in controller keys keyring tmp run; do
  path="/mnt/runtime/$mount"
  if [ "$(stat -f -c %T "$path")" != tmpfs ]; then
    echo "Expected a memory-backed runtime volume at $path" >&2
    exit 1
  fi
done
chown -hR 1000:1000 /mnt/runtime/controller /mnt/runtime/keys /mnt/runtime/keyring
install -d -m 0700 -o 1000 -g 1000 /mnt/runtime/run/mytonctrl
chmod 1777 /mnt/runtime/tmp
# Keep the checkpoint directories root-owned to prevent replacement through
# the sticky parent. Both the validator and the key agent can submit requests.
install -d -m 1770 -o 0 -g 1000 \
  /mnt/runtime/tmp/key-backup.requests /mnt/runtime/tmp/key-backup.acks
`
)

var sha256DigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func verifiedRuntimeEnabled(node *tonv1alpha1.TonNode) bool {
	for _, env := range node.Spec.Env {
		if env.Name == tonArtifactsDigestEnv {
			return true
		}
	}
	return knownVerifiedRuntimeImage(desiredImage(node))
}

func verifiedRuntimeArtifactDigest(node *tonv1alpha1.TonNode) string {
	for _, env := range node.Spec.Env {
		if env.Name == tonArtifactsDigestEnv {
			return strings.TrimPrefix(strings.TrimSpace(env.Value), "sha256:")
		}
	}
	// These were verified independently from the exact official AMD64 OCI
	// images. The exporter must match this approval, not supply its own.
	switch pinnedRepositoryDigest(desiredTonImage(node), tonImageRepository) {
	case pinnedRepositoryDigest(defaultTonImage, tonImageRepository):
		return "799ca48d534b46eba22db648fd160607248fda5195411ba4f4e42b3977035db6"
	case pinnedRepositoryDigest(chartTonImage, tonImageRepository):
		return "a5dc0bee2bd63b9c04ba876dd8aaf9f757a03b50258fd2194a955ca62dfb3a99"
	case "68e9619e0d3ed849ab5b8653c945fd04554b955a3bbfd460d36bdb880a98ea52":
		return "440afb327310789a7adf4a2a5f4ff0e81bad72609f48668e43732d7a84643106"
	}
	return ""
}

func knownVerifiedRuntimeImage(image string) bool {
	switch pinnedRepositoryDigest(image, myTonCtrlRepository) {
	case verifiedRuntimeDigestD6C6D35, verifiedRuntimeDigestDC7F91E:
		return true
	}
	return false
}

func pinnedRepositoryDigest(image, repository string) string {
	name, digest, found := strings.Cut(image, "@sha256:")
	if found && (name == repository || strings.HasPrefix(name, repository+":")) {
		return digest
	}
	return ""
}

func verifiedTonArtifactEnv(node *tonv1alpha1.TonNode) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: tonArtifactsDirEnv, Value: "/ton-artifacts"},
		{Name: tonImageRefEnv, Value: desiredTonImage(node)},
		{Name: tonArtifactsDigestEnv, Value: verifiedRuntimeArtifactDigest(node)},
	}
}

func desiredTonImage(tonNode *tonv1alpha1.TonNode) string {
	image := strings.TrimSpace(tonNode.Spec.TonImage)
	switch image {
	case "", defaultTonImageTag:
		return defaultTonImage
	case chartTonImageTag:
		return chartTonImage
	default:
		return image
	}
}

func desiredTonImagePullPolicy(tonNode *tonv1alpha1.TonNode) corev1.PullPolicy {
	if imagePinnedByDigest(desiredTonImage(tonNode)) {
		return corev1.PullIfNotPresent
	}
	return corev1.PullAlways
}

func desiredTonExporterInitContainer(tonNode *tonv1alpha1.TonNode) corev1.Container {
	return corev1.Container{
		Name:                     tonExporterInitName,
		Image:                    desiredImage(tonNode),
		ImagePullPolicy:          desiredImagePullPolicy(tonNode),
		Command:                  []string{"/bin/sh", "-ec", tonExporterScript},
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeRootHelperSecurity(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts: []corev1.VolumeMount{
			{Name: tonExporterVolume, MountPath: "/scripts"},
		},
	}
}

func desiredTonBinariesInitContainer(tonNode *tonv1alpha1.TonNode) corev1.Container {
	artifactEnv := []corev1.EnvVar{{Name: tonImageRefEnv, Value: desiredTonImage(tonNode)}}
	if verifiedRuntimeEnabled(tonNode) {
		artifactEnv = verifiedTonArtifactEnv(tonNode)
	}
	return corev1.Container{
		Name:            tonBinariesInitName,
		Image:           desiredTonImage(tonNode),
		ImagePullPolicy: desiredTonImagePullPolicy(tonNode),
		// The official TON image's init.sh must never initialize this node.
		Command:                  []string{"/bin/sh", "/scripts/export-ton.sh"},
		Env:                      artifactEnv,
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeRootHelperSecurity(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts: []corev1.VolumeMount{
			{Name: tonExporterVolume, MountPath: "/scripts", ReadOnly: true},
			{Name: tonArtifactsVolume, MountPath: "/ton-artifacts"},
		},
	}
}

func runtimeContainerSecurity(capabilities ...corev1.Capability) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  capabilities,
		},
	}
}

func runtimeRootHelperSecurity(capabilities ...corev1.Capability) *corev1.SecurityContext {
	// These helpers prepare mounts and recover keys with scoped capabilities.
	// Their permissions are independent of the image's default runtime user.
	context := runtimeContainerSecurity(capabilities...)
	context.RunAsUser = ptr.To[int64](0)
	context.RunAsGroup = ptr.To[int64](0)
	return context
}

func desiredRuntimeContainerSecurity(tonNode *tonv1alpha1.TonNode) *corev1.SecurityContext {
	if verifiedRuntimeEnabled(tonNode) {
		context := runtimeContainerSecurity()
		context.RunAsNonRoot = ptr.To(true)
		context.RunAsUser = ptr.To(validatorUID)
		context.RunAsGroup = ptr.To(validatorUID)
		return context
	}
	// MyTonCtrl initializes ownership and supervises services that run under
	// separate users. The validator-engine process drops to the validator user.
	context := runtimeContainerSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID")
	topology, message := resolveInstallationTopology(tonNode)
	if message == "" && (topology.userDynamic || (topology.user != "" && topology.user != rootInstallUser)) {
		// Non-root MyTonCtrl service users use sudo to access the root-only
		// supervisor. Retain sudo's ability to write audit records.
		context.AllowPrivilegeEscalation = ptr.To(true)
		context.Capabilities.Add = append(context.Capabilities.Add, "AUDIT_WRITE")
	}
	return context
}

func desiredRuntimeOwnershipInitContainer(node *tonv1alpha1.TonNode) corev1.Container {
	script := runtimeOwnershipScript
	mounts := []corev1.VolumeMount{{Name: tonWorkClaimName, MountPath: "/var/ton-work"}}
	if keyManagementEnabled(node) {
		script += runtimeMemoryOwnershipScript
		mounts = append(mounts,
			corev1.VolumeMount{Name: controllerTmpfsVolume, MountPath: "/mnt/runtime/controller"},
			corev1.VolumeMount{Name: walletsTmpfsVolume, MountPath: "/mnt/runtime/controller/mytoncore/wallets"},
			corev1.VolumeMount{Name: keysTmpfsVolume, MountPath: "/mnt/runtime/keys"},
			corev1.VolumeMount{Name: keyringTmpfsVolume, MountPath: "/mnt/runtime/keyring"},
			corev1.VolumeMount{Name: secretScratchVolume, MountPath: "/mnt/runtime/tmp"},
			corev1.VolumeMount{Name: runtimeRunVolume, MountPath: "/mnt/runtime/run"},
		)
	}
	return corev1.Container{
		Name:                     runtimeOwnershipName,
		Image:                    desiredImage(node),
		ImagePullPolicy:          desiredImagePullPolicy(node),
		Command:                  []string{"/bin/sh", "-ec", script},
		Resources:                desiredKeyAgentResources(node),
		SecurityContext:          runtimeRootHelperSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER"),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts:             mounts,
	}
}

func configureVerifiedRuntimeHelpers(node *tonv1alpha1.TonNode, pod *corev1.PodSpec) {
	pod.InitContainers = append(pod.InitContainers, desiredRuntimeOwnershipInitContainer(node))
	for i := range pod.InitContainers {
		init := &pod.InitContainers[i]
		if init.Name == restoreBootstrapName {
			init.VolumeMounts = append(init.VolumeMounts, corev1.VolumeMount{Name: keyBundleClaim, MountPath: keyBundleMountPath})
		}
	}
	if keyManagementEnabled(node) {
		backup := &pod.Containers[1]
		backup.Env = append(backup.Env, corev1.EnvVar{Name: rootlessRuntimeEnv, Value: rootlessRuntimeValue})
	}
}

func configureKeyBundleReadiness(node *tonv1alpha1.TonNode, pod *corev1.PodSpec) {
	check := fmt.Sprintf(
		"test -s '%s' && test -s '%s'",
		strings.ReplaceAll(keyBundleMountPath+"/"+desiredKeyBundleFileName(node), "'", "'\"'\"'"),
		strings.ReplaceAll(keyBundleMountPath+"/"+desiredKeyBundleMetaFileName(node), "'", "'\"'\"'"))
	if verifiedRuntimeEnabled(node) {
		// Pod readiness includes the root key agent. The validator does not
		// need to traverse or mount the encrypted bundle volume.
		probe := desiredRuntimeReadinessProbe()
		probe.Exec.Command[2] = check
		pod.Containers[1].ReadinessProbe = probe
		return
	}
	command := pod.Containers[0].ReadinessProbe.Exec.Command
	command[2] = strings.TrimSpace(command[2]) + " && " + check + "\n"
}

func desiredRuntimeReadinessProbe() *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-ec", runtimeReadinessScript}},
		},
		PeriodSeconds:    15,
		TimeoutSeconds:   5,
		FailureThreshold: 3,
	}
}

func desiredRestoreNodeBootstrapInitContainer(main corev1.Container) corev1.Container {
	// Recovery needs the controller image and its installation environment,
	// including the main container's resource budget for dump extraction. Keep
	// the normal entrypoint, host ports and service probes on the main container.
	source := main.DeepCopy()
	return corev1.Container{
		Name:                     restoreBootstrapName,
		Image:                    source.Image,
		ImagePullPolicy:          source.ImagePullPolicy,
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Command:                  []string{"/opt/mytonctrl/venv/bin/python", "-c", chartassets.FleetScript, "restore-bootstrap"},
		Env:                      source.Env,
		EnvFrom:                  source.EnvFrom,
		Resources:                source.Resources,
		SecurityContext:          runtimeRootHelperSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER"),
		VolumeMounts:             source.VolumeMounts,
	}
}

func validateRuntimeSpec(tonNode *tonv1alpha1.TonNode) string {
	if message := validateDMZSpec(tonNode); message != "" {
		return message
	}
	if message := validateJemallocSpec(tonNode); message != "" {
		return message
	}
	for _, env := range tonNode.Spec.Env {
		switch env.Name {
		case "AUTHOR", "REPO", "BRANCH", "NODE_REPO", "NODE_VERSION", "MYTONCTRL_VERSION", "TON_BRANCH":
			if env.Value != "" || env.ValueFrom != nil {
				return fmt.Sprintf("spec.env %s selects sources; select spec.image or spec.tonImage instead", env.Name)
			}
		}
	}
	if message := validateVerifiedRuntime(tonNode); message != "" {
		return message
	}
	return validateInstallationArgs(tonNode)
}

func validateVerifiedRuntime(node *tonv1alpha1.TonNode) string {
	if !verifiedRuntimeEnabled(node) {
		return ""
	}
	count := 0
	for _, env := range node.Spec.Env {
		if env.Name == tonArtifactsDigestEnv {
			count++
			if env.ValueFrom != nil {
				return "spec.env TON_ARTIFACTS_SHA256 must be a literal, independently approved digest"
			}
		}
	}
	if count > 1 || (count == 1 && !sha256DigestPattern.MatchString(verifiedRuntimeArtifactDigest(node))) {
		return "spec.env must define TON_ARTIFACTS_SHA256 once with a lowercase SHA-256 digest"
	}
	image := desiredImage(node)
	if !isSHA256PinnedImage(image) || image == defaultImage || image == chartImage {
		return "TON_ARTIFACTS_SHA256 requires spec.image pinned to a MyTonCtrl image that supports the unprivileged verified runtime"
	}
	if !isSHA256PinnedImage(desiredTonImage(node)) {
		return "TON_ARTIFACTS_SHA256 requires spec.tonImage pinned by SHA-256 digest"
	}
	if count == 0 && verifiedRuntimeArtifactDigest(node) == "" {
		return "no built-in artifact approval for spec.tonImage; set spec.env TON_ARTIFACTS_SHA256 to its reviewed digest"
	}
	return ""
}

func isSHA256PinnedImage(image string) bool {
	name, digest, found := strings.Cut(image, "@sha256:")
	return found && name != "" && !strings.ContainsAny(name, "@ \t\r\n") && sha256DigestPattern.MatchString(digest)
}
