package controller

import (
	"fmt"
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
)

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
		SecurityContext:          runtimeContainerSecurity(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts: []corev1.VolumeMount{
			{Name: tonExporterVolume, MountPath: "/scripts"},
		},
	}
}

func desiredTonBinariesInitContainer(tonNode *tonv1alpha1.TonNode) corev1.Container {
	return corev1.Container{
		Name:            tonBinariesInitName,
		Image:           desiredTonImage(tonNode),
		ImagePullPolicy: desiredTonImagePullPolicy(tonNode),
		// The official TON image's init.sh must never initialize this node.
		Command:                  []string{"/bin/sh", "/scripts/export-ton.sh"},
		Env:                      []corev1.EnvVar{{Name: "TON_IMAGE_REF", Value: desiredTonImage(tonNode)}},
		Resources:                desiredKeyAgentResources(tonNode),
		SecurityContext:          runtimeContainerSecurity(),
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

func desiredRuntimeContainerSecurity(tonNode *tonv1alpha1.TonNode) *corev1.SecurityContext {
	// MyTonCtrl initializes ownership and supervises services that run under
	// separate users. The validator-engine process drops to the validator user.
	context := runtimeContainerSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID")
	topology, message := resolveInstallationTopology(tonNode)
	if message == "" && (topology.userDynamic || (topology.user != "" && topology.user != "root")) {
		// Non-root MyTonCtrl service users use sudo to access the root-only
		// supervisor. Retain sudo's ability to write audit records.
		context.AllowPrivilegeEscalation = ptr.To(true)
		context.Capabilities.Add = append(context.Capabilities.Add, "AUDIT_WRITE")
	}
	return context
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
		SecurityContext:          runtimeContainerSecurity("CHOWN", "DAC_OVERRIDE", "FOWNER"),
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
	return validateInstallationArgs(tonNode)
}
