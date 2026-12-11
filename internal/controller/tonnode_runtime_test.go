package controller

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	chartassets "github.com/neodix/ton-k8s-operator/charts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func TestRuntimePodStagesOfficialTonArtifacts(t *testing.T) {
	node := &tonv1alpha1.TonNode{
		Spec: tonv1alpha1.TonNodeSpec{
			Image:    "ghcr.io/example/mytonctrl:release",
			TonImage: "ghcr.io/ton-blockchain/ton:release",
		},
	}
	pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
	wantOrder := []string{persistentLayoutInitName, tonExporterInitName, tonBinariesInitName}
	if len(pod.InitContainers) != len(wantOrder) {
		t.Fatalf("init containers = %d, want %d", len(pod.InitContainers), len(wantOrder))
	}
	for i, name := range wantOrder {
		if pod.InitContainers[i].Name != name {
			t.Fatalf("init container %d = %q, want %q", i, pod.InitContainers[i].Name, name)
		}
	}
	stage := pod.InitContainers[1]
	export := pod.InitContainers[2]
	main := pod.Containers[0]
	if stage.Image != node.Spec.Image || main.Image != node.Spec.Image {
		t.Fatalf("controller image is not shared by helper and application: helper=%q main=%q", stage.Image, main.Image)
	}
	if export.Image != node.Spec.TonImage {
		t.Fatalf("binary provider image = %q, want %q", export.Image, node.Spec.TonImage)
	}
	if !reflect.DeepEqual(export.Command, []string{"/bin/sh", "/scripts/export-ton.sh"}) {
		t.Fatalf("official TON entrypoint must be bypassed: command=%v", export.Command)
	}
	if got := envVarValueByName(export.Env, "TON_IMAGE_REF"); got != node.Spec.TonImage {
		t.Fatalf("export metadata image = %q, want %q", got, node.Spec.TonImage)
	}
	for _, check := range []struct {
		container corev1.Container
		volume    string
		path      string
		readOnly  bool
	}{
		{stage, tonExporterVolume, "/scripts", false},
		{export, tonExporterVolume, "/scripts", true},
		{export, tonArtifactsVolume, "/ton-artifacts", false},
		{main, tonArtifactsVolume, "/ton-artifacts", true},
	} {
		mount := runtimeMountByName(t, check.container, check.volume)
		if mount.MountPath != check.path || mount.ReadOnly != check.readOnly {
			t.Errorf("%s %s mount = %+v, want path %q readOnly=%t", check.container.Name, check.volume, mount, check.path, check.readOnly)
		}
	}
	for _, name := range []string{tonExporterVolume, tonArtifactsVolume} {
		found := false
		for _, volume := range pod.Volumes {
			if volume.Name == name {
				found = true
				if volume.EmptyDir == nil || volume.PersistentVolumeClaim != nil {
					t.Errorf("%s must use ephemeral artifacts, got %+v", name, volume.VolumeSource)
				}
			}
		}
		if !found {
			t.Errorf("shared volume %s missing", name)
		}
	}
	if len(main.Command) != 0 || len(main.Args) != 0 {
		t.Fatalf("empty installation args should preserve MyTonCtrl image entrypoint/CMD: command=%v args=%v", main.Command, main.Args)
	}
	for _, mount := range main.VolumeMounts {
		switch mount.MountPath {
		case "/usr/src/ton", "/usr/local/bin/mytoncore", "/usr/local/bin/mytonctrl":
			t.Errorf("mount %s hides a path created by the MyTonCtrl entrypoint", mount.MountPath)
		}
	}
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != 75 {
		t.Errorf("termination grace = %v, want 75 seconds for upstream supervisor shutdown", pod.TerminationGracePeriodSeconds)
	}
}

func TestRuntimePodSecurityContexts(t *testing.T) {
	node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
		ConfigRef:     &corev1.LocalObjectReference{Name: "node-config"},
		KeyManagement: &tonv1alpha1.TonNodeKeyManagementSpec{Enabled: true},
	}}
	pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
	if pod.SecurityContext == nil || pod.SecurityContext.SeccompProfile == nil ||
		pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod seccomp profile must use the runtime default: %+v", pod.SecurityContext)
	}
	wantCapabilities := map[string][]corev1.Capability{
		tonContainerName:         {"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID"},
		persistentLayoutInitName: {"DAC_OVERRIDE"},
		tonExporterInitName:      nil,
		tonBinariesInitName:      nil,
		"bootstrap-config":       {"DAC_OVERRIDE"},
		keyRestoreContainerName:  {"CHOWN", "DAC_OVERRIDE", "FOWNER"},
		"key-backup":             {"CHOWN", "DAC_OVERRIDE", "FOWNER"},
		restoreBootstrapName:     {"CHOWN", "DAC_OVERRIDE", "FOWNER"},
	}
	for _, container := range append(pod.InitContainers, pod.Containers...) {
		context := container.SecurityContext
		if context == nil || ptr.Deref(context.AllowPrivilegeEscalation, true) {
			t.Fatalf("%s must disable privilege escalation: %+v", container.Name, context)
		}
		capabilities, exists := wantCapabilities[container.Name]
		if !exists || context.Capabilities == nil || !reflect.DeepEqual(context.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
			!reflect.DeepEqual(context.Capabilities.Add, capabilities) {
			t.Errorf("%s has unexpected capabilities: %+v", container.Name, context.Capabilities)
		}
		if container.Name != tonContainerName && (ptr.Deref(context.RunAsUser, -1) != 0 || ptr.Deref(context.RunAsGroup, -1) != 0) {
			t.Errorf("%s must select root independently of its image default: %+v", container.Name, context)
		}
		delete(wantCapabilities, container.Name)
	}
	if len(wantCapabilities) != 0 {
		t.Errorf("missing containers: %v", wantCapabilities)
	}
}

func TestKnownRootlessImageWithNoArtifactEnv(t *testing.T) {
	for _, tag := range []string{"", ":dev"} {
		node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
			Image:    myTonCtrlRepository + tag + "@sha256:" + verifiedRuntimeDigestD6C6D35,
			TonImage: chartTonImage,
		}}
		if message := validateRuntimeSpec(node); message != "" {
			t.Fatal(message)
		}
		pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
		layout := pod.InitContainers[0]
		if layout.Name != persistentLayoutInitName || ptr.Deref(layout.SecurityContext.RunAsUser, -1) != 0 {
			t.Fatalf("layout init must be able to prepare the root-owned PVC: %+v", layout)
		}
		main := pod.Containers[0]
		if ptr.Deref(main.SecurityContext.RunAsUser, -1) != validatorUID || pod.InitContainers[len(pod.InitContainers)-1].Name != runtimeOwnershipName {
			t.Fatal("rootless main must run after ownership migration")
		}
		const chartArtifacts = "a5dc0bee2bd63b9c04ba876dd8aaf9f757a03b50258fd2194a955ca62dfb3a99"
		for _, container := range []corev1.Container{pod.InitContainers[2], main} {
			if envVarValueByName(container.Env, tonArtifactsDigestEnv) != chartArtifacts {
				t.Errorf("%s must receive the reviewed artifact digest", container.Name)
			}
		}
		node.Spec.TonImage = "example.test/ton@sha256:" + strings.Repeat("c", 64)
		if message := validateRuntimeSpec(node); !strings.Contains(message, "no built-in artifact approval") {
			t.Fatalf("custom TON image must need explicit approval: %q", message)
		}
		node.Spec.Env = []corev1.EnvVar{{Name: tonArtifactsDigestEnv, Value: strings.Repeat("d", 64)}}
		if message := validateRuntimeSpec(node); message != "" {
			t.Fatalf("explicit approval must allow a pinned custom TON provider: %s", message)
		}
		node.Spec.Image = "example.test/mytonctrl@sha256:" + verifiedRuntimeDigestD6C6D35
		node.Spec.Env = nil
		if verifiedRuntimeEnabled(node) {
			t.Fatal("a different repository must not select the built-in runtime")
		}
	}
}

func TestVerifiedRuntimePod(t *testing.T) {
	node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
		Image:         "ghcr.io/example/mytonctrl@sha256:" + strings.Repeat("a", 64),
		TonImage:      chartTonImage,
		Env:           []corev1.EnvVar{{Name: tonArtifactsDigestEnv, Value: "sha256:" + strings.Repeat("b", 64)}},
		ConfigRef:     &corev1.LocalObjectReference{Name: "node-config"},
		KeyManagement: &tonv1alpha1.TonNodeKeyManagementSpec{Enabled: true},
	}}
	if message := validateRuntimeSpec(node); message != "" {
		t.Fatal(message)
	}
	pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
	main := pod.Containers[0]
	context := main.SecurityContext
	if ptr.Deref(context.RunAsUser, -1) != validatorUID || ptr.Deref(context.RunAsGroup, -1) != validatorUID ||
		!ptr.Deref(context.RunAsNonRoot, false) || ptr.Deref(context.AllowPrivilegeEscalation, true) ||
		len(context.Capabilities.Add) != 0 || !slices.Equal(context.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		t.Fatalf("verified main container must run without root privileges: %+v", context)
	}
	if !runtimeMountByName(t, main, tonArtifactsVolume).ReadOnly {
		t.Fatal("verified TON artifacts must be mounted read-only")
	}
	for _, mount := range main.VolumeMounts {
		if mount.Name == keyBundleClaim {
			t.Fatal("verified main container must not mount the encrypted bundle PVC")
		}
	}
	ownership := pod.InitContainers[len(pod.InitContainers)-1]
	if ownership.Name != runtimeOwnershipName || runtimeMountByName(t, ownership, tonWorkClaimName).MountPath != "/var/ton-work" {
		t.Fatal("ownership init must run after restore and mount the work PVC at /var/ton-work")
	}
	for _, name := range []string{controllerTmpfsVolume, keysTmpfsVolume, walletsTmpfsVolume, keyringTmpfsVolume, secretScratchVolume, runtimeRunVolume} {
		if path := runtimeMountByName(t, ownership, name).MountPath; !strings.HasPrefix(path, "/mnt/runtime/") {
			t.Errorf("%s must not hide the work PVC during migration: %s", name, path)
		}
	}
	for _, init := range pod.InitContainers {
		if ptr.Deref(init.SecurityContext.RunAsUser, -1) != 0 || ptr.Deref(init.SecurityContext.RunAsGroup, -1) != 0 {
			t.Errorf("%s must explicitly select its helper UID/GID", init.Name)
		}
		if init.Name == tonBinariesInitName || init.Name == restoreBootstrapName {
			for _, name := range []string{tonArtifactsDigestEnv, tonImageRefEnv, tonArtifactsDirEnv} {
				if envVarValueByName(init.Env, name) != envVarValueByName(main.Env, name) {
					t.Errorf("%s and main must agree on %s", init.Name, name)
				}
			}
		}
		if init.Name == restoreBootstrapName && runtimeMountByName(t, init, keyBundleClaim).ReadOnly {
			t.Fatal("restore bootstrap needs to commit its request on the bundle PVC")
		}
	}
	backup := pod.Containers[1]
	if ptr.Deref(backup.SecurityContext.RunAsUser, -1) != 0 || envVarValueByName(backup.Env, rootlessRuntimeEnv) != rootlessRuntimeValue {
		t.Fatal("key backup must retain scoped root access and share checkpoints with UID 1000")
	}
	if backup.ReadinessProbe == nil || !strings.Contains(backup.ReadinessProbe.Exec.Command[2], keyBundleMountPath) {
		t.Fatal("verified Pod readiness must still require an encrypted key bundle")
	}
	node.Spec.Env[0].ValueFrom = &corev1.EnvVarSource{}
	if message := validateRuntimeSpec(node); !strings.Contains(message, "literal") {
		t.Errorf("dynamic artifact approvals must be rejected: %s", message)
	}
	node.Spec.Env[0].ValueFrom = nil
	node.Spec.TonImage = "ton:dev"
	if message := validateRuntimeSpec(node); !strings.Contains(message, "spec.tonImage") {
		t.Errorf("mutable TON images must be rejected: %s", message)
	}
}

func TestRuntimeEscalationPreservesCustomControllerUser(t *testing.T) {
	for _, test := range []struct {
		name       string
		env        []corev1.EnvVar
		args       []string
		escalation bool
	}{
		{name: "root default"},
		{name: "root explicit", env: []corev1.EnvVar{{Name: "MTC_USER", Value: "root"}}},
		{name: "validator environment", env: []corev1.EnvVar{{Name: "MTC_USER", Value: "validator"}}, escalation: true},
		{name: "validator arguments", env: []corev1.EnvVar{{Name: "MYTONCTRL_ARGS", Value: "--user validator"}}, escalation: true},
		{
			name: "root override",
			env:  []corev1.EnvVar{{Name: "MYTONCTRL_ARGS", Value: "--user validator"}},
			args: []string{"-u", "root"},
		},
		{
			name: "dynamic user",
			env: []corev1.EnvVar{{Name: "MTC_USER", ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "settings"},
					Key:                  "controller-user",
				},
			}}},
			escalation: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{Env: test.env, Args: test.args}}
			context := desiredRuntimeContainerSecurity(node)
			if context.AllowPrivilegeEscalation == nil || *context.AllowPrivilegeEscalation != test.escalation {
				t.Fatalf("want allowPrivilegeEscalation=%t, context=%+v", test.escalation, context)
			}
			if slices.Contains(context.Capabilities.Add, "AUDIT_WRITE") != test.escalation {
				t.Errorf("AUDIT_WRITE must be available only when sudo is used: %+v", context.Capabilities)
			}
		})
	}
}

func TestRuntimeRecoveryBootstrapFollowsIdentityAndConfig(t *testing.T) {
	for _, withConfig := range []bool{false, true} {
		t.Run(map[bool]string{false: "restored config", true: "config secret"}[withConfig], func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
				Image: "ghcr.io/example/mytonctrl@sha256:" + strings.Repeat("a", 64),
				Args:  []string{"-m", "validator", "-n", "mainnet", "-d"},
				Env: []corev1.EnvVar{
					{Name: "DUMP_EXTRACT_THREADS", Value: "2"},
					{Name: "CUSTOM_PARAMETERS", Value: "--archive-ttl 86400"},
				},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourceMemory: resource.MustParse("64Gi"),
				}},
				KeyManagement: &tonv1alpha1.TonNodeKeyManagementSpec{Enabled: true},
			}}
			if withConfig {
				node.Spec.ConfigRef = &corev1.LocalObjectReference{Name: "node-config"}
			}
			pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
			wantOrder := []string{persistentLayoutInitName, tonExporterInitName, tonBinariesInitName, keyRestoreContainerName}
			if withConfig {
				wantOrder = append(wantOrder, "bootstrap-config")
			}
			wantOrder = append(wantOrder, restoreBootstrapName)
			gotOrder := make([]string, len(pod.InitContainers))
			for index, init := range pod.InitContainers {
				gotOrder[index] = init.Name
			}
			if !reflect.DeepEqual(gotOrder, wantOrder) {
				t.Fatalf("recovery must follow identity and config restoration: got %v, want %v", gotOrder, wantOrder)
			}
			main := pod.Containers[0]
			recovery := pod.InitContainers[len(pod.InitContainers)-1]
			if recovery.Image != main.Image || recovery.ImagePullPolicy != main.ImagePullPolicy {
				t.Fatalf("recovery must use the node's own controller image and pull policy: %+v", recovery)
			}
			if !reflect.DeepEqual(recovery.Env, main.Env) || !reflect.DeepEqual(recovery.Resources, main.Resources) || !reflect.DeepEqual(recovery.VolumeMounts, main.VolumeMounts) {
				t.Fatalf("recovery must retain the node's installation environment, resources and mounts: %+v", recovery)
			}
			wantCommand := []string{"/opt/mytonctrl/venv/bin/python", "-c", chartassets.FleetScript, "restore-bootstrap"}
			if !reflect.DeepEqual(recovery.Command, wantCommand) || len(recovery.Args) != 0 {
				t.Fatal("recovery must invoke the shared fleet recovery helper without the normal entrypoint")
			}
			if len(recovery.Ports) != 0 || recovery.ReadinessProbe != nil || recovery.LivenessProbe != nil || recovery.StartupProbe != nil {
				t.Fatal("recovery must not reserve service host ports or run application probes")
			}
		})
	}
}

func TestRuntimeRecoveryBootstrapDisabledWithoutKeyManagement(t *testing.T) {
	for _, keys := range []*tonv1alpha1.TonNodeKeyManagementSpec{nil, {Enabled: false}} {
		node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
			KeyManagement: keys, ConfigRef: &corev1.LocalObjectReference{Name: "node-config"},
		}}
		pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
		for _, init := range pod.InitContainers {
			if init.Name == restoreBootstrapName {
				t.Fatal("keyless nodes must not run encrypted-bundle recovery bootstrap")
			}
		}
	}
}

func TestRuntimeRecoveryBootstrapRetainsEnvironmentSources(t *testing.T) {
	main := corev1.Container{
		Image:   "mytonctrl:testing",
		EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "node-settings"}}}},
	}
	recovery := desiredRestoreNodeBootstrapInitContainer(main)
	if !reflect.DeepEqual(recovery.EnvFrom, main.EnvFrom) {
		t.Fatal("recovery must retain environment configuration sources")
	}
}

func TestRuntimeImageDefaultsAndIndependentPullPolicies(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		name             string
		image            string
		tonImage         string
		wantImage        string
		wantTonImage     string
		controllerPolicy corev1.PullPolicy
		tonPolicy        corev1.PullPolicy
	}{
		{
			name: "API defaults", wantImage: defaultImage, wantTonImage: defaultTonImage,
			controllerPolicy: corev1.PullIfNotPresent, tonPolicy: corev1.PullIfNotPresent,
		},
		{
			name: "legacy API tags", image: defaultImageTag, tonImage: defaultTonImageTag,
			wantImage: defaultImage, wantTonImage: defaultTonImage,
			controllerPolicy: corev1.PullIfNotPresent, tonPolicy: corev1.PullIfNotPresent,
		},
		{
			name: "legacy chart tags", image: chartImageTag, tonImage: chartTonImageTag,
			wantImage: chartImage, wantTonImage: chartTonImage,
			controllerPolicy: corev1.PullIfNotPresent, tonPolicy: corev1.PullIfNotPresent,
		},
		{
			name: "only TON pinned", image: "ghcr.io/custom/mytonctrl:testing", tonImage: " ghcr.io/ton-blockchain/ton" + digest + " ",
			wantImage: "ghcr.io/custom/mytonctrl:testing", wantTonImage: "ghcr.io/ton-blockchain/ton" + digest,
			controllerPolicy: corev1.PullAlways, tonPolicy: corev1.PullIfNotPresent,
		},
		{
			name: "only controller pinned", image: "ghcr.io/custom/mytonctrl" + digest, tonImage: "ghcr.io/custom/ton:testing",
			wantImage: "ghcr.io/custom/mytonctrl" + digest, wantTonImage: "ghcr.io/custom/ton:testing",
			controllerPolicy: corev1.PullIfNotPresent, tonPolicy: corev1.PullAlways,
		},
		{
			name: "both overridden", image: "ghcr.io/custom/mytonctrl:testing", tonImage: "ghcr.io/custom/ton:testing",
			wantImage: "ghcr.io/custom/mytonctrl:testing", wantTonImage: "ghcr.io/custom/ton:testing",
			controllerPolicy: corev1.PullAlways, tonPolicy: corev1.PullAlways,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{Image: tt.image, TonImage: tt.tonImage}}
			pod := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec
			main := pod.Containers[0]
			export := pod.InitContainers[2]
			if main.Image != tt.wantImage || export.Image != tt.wantTonImage {
				t.Fatalf("images = (%q, %q), want (%q, %q)", main.Image, export.Image, tt.wantImage, tt.wantTonImage)
			}
			if main.ImagePullPolicy != tt.controllerPolicy || export.ImagePullPolicy != tt.tonPolicy {
				t.Fatalf("pull policies = (%q, %q), want (%q, %q)", main.ImagePullPolicy, export.ImagePullPolicy, tt.controllerPolicy, tt.tonPolicy)
			}
			if pod.InitContainers[1].ImagePullPolicy != main.ImagePullPolicy {
				t.Errorf("export-script helper must follow controller image pull policy")
			}
		})
	}
}

func TestRuntimeInstallationArgsRemainLiteral(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "shell-injection")
	flags := []string{"-m", "liteserver", "-n", "testnet", "-c", "/config/with spaces.json", "$(touch " + marker + "); touch " + marker}
	for _, debug := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal entrypoint", true: "hold-on-failure wrapper"}[debug], func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{
				Args: flags, Debug: tonv1alpha1.TonNodeDebugSpec{HoldOnFailure: debug},
			}}
			main := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, corev1.EnvVar{}, nil).Spec.Containers[0]
			want := append([]string{"run"}, flags...)
			if !debug {
				if len(main.Command) != 0 || !reflect.DeepEqual(main.Args, want) {
					t.Fatalf("native argv = %v command=%v, want %v", main.Args, main.Command, want)
				}
				return
			}
			if !reflect.DeepEqual(main.Command, []string{"bash", "-c"}) || len(main.Args) < 3 {
				t.Fatalf("debug shell wrapper shape = command %v args %v", main.Command, main.Args)
			}
			if !reflect.DeepEqual(main.Args[2:], want) {
				t.Fatalf("debug positional argv = %v, want %v", main.Args[2:], want)
			}
			// Replace only the fixed upstream executable with an argv recorder.
			// Execute the actual generated shell wrapper to catch quoting mistakes.
			script := strings.Replace(main.Args[0],
				"/opt/mytonctrl/venv/bin/python /usr/local/lib/mytonctrl/entrypoint.py",
				"printf '%s\\000'", 1)
			command := exec.Command(main.Command[0], main.Command[1], script, main.Args[1])
			command.Args = append(command.Args, main.Args[2:]...)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("debug argv recorder: %v\n%s", err, output)
			}
			got := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
			if !reflect.DeepEqual(got, want) {
				t.Errorf("shell changed installation values: got %q want %q", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("installation argument executed shell code: %v", err)
			}
		})
	}
}

func TestRuntimeReadinessRequiresCommittedBootstrapAndServices(t *testing.T) {
	required := []string{
		"controller/initialized.json", "controller/mytoncore/mytoncore.db", "db/config.json",
		"controller/services/validator.service", "controller/services/mytoncore.service",
	}
	for _, missing := range append([]string{"", "inactive-services"}, required...) {
		name := missing
		if name == "" {
			name = "ready"
		}
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			for _, path := range required {
				if path != missing {
					writeRuntimeFixture(t, filepath.Join(work, path), "{}")
				}
			}
			bin := t.TempDir()
			systemctl := filepath.Join(bin, "systemctl")
			writeRuntimeFixture(t, systemctl, "#!/bin/sh\n"+
				"test \"$#\" -eq 4 && test \"$1\" = is-active && test \"$2\" = --quiet && "+
				"test \"$3\" = validator && test \"$4\" = mytoncore && test -f \"$RUNTIME_TEST_ACTIVE\"\n")
			if err := os.Chmod(systemctl, 0o755); err != nil {
				t.Fatal(err)
			}
			active := filepath.Join(work, "services-active")
			if missing != "inactive-services" {
				writeRuntimeFixture(t, active, "active")
			}
			probe := desiredRuntimeReadinessProbe()
			if probe.Exec == nil || len(probe.Exec.Command) != 3 {
				t.Fatalf("readiness exec missing: %+v", probe)
			}
			script := strings.ReplaceAll(probe.Exec.Command[2], "/var/ton-work", work)
			command := exec.Command(probe.Exec.Command[0], probe.Exec.Command[1], script)
			command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "RUNTIME_TEST_ACTIVE="+active)
			output, err := command.CombinedOutput()
			if (err == nil) != (missing == "") {
				t.Fatalf("readiness result err=%v, missing=%q\n%s", err, missing, output)
			}
		})
	}
}

func TestRuntimeRejectsLegacySourceSelection(t *testing.T) {
	for _, name := range []string{"AUTHOR", "REPO", "BRANCH", "NODE_REPO", "NODE_VERSION", "MYTONCTRL_VERSION", "TON_BRANCH"} {
		for _, dynamic := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/literal", true: "/secret"}[dynamic], func(t *testing.T) {
				env := corev1.EnvVar{Name: name, Value: "master"}
				if dynamic {
					env.Value = ""
					env.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}, Key: name,
					}}
				}
				node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{Env: []corev1.EnvVar{env}}}
				if message := validateRuntimeSpec(node); !strings.Contains(message, name) || !strings.Contains(message, "image") {
					t.Fatalf("source selection rejection = %q", message)
				}
			})
		}
	}
	node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{Env: []corev1.EnvVar{{Name: "MYTONCTRL_VERSION", Value: ""}}}}
	if message := validateRuntimeSpec(node); message != "" {
		t.Errorf("empty legacy source setting is allowed by upstream, got %q", message)
	}
}

func TestRuntimePreservesOperatorWorkDirectory(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  []corev1.EnvVar
		args []string
		fail bool
	}{
		{name: "default paths"},
		{name: "explicit fixed env", env: []corev1.EnvVar{{Name: "TON_WORK_DIR", Value: "/var/ton-work"}}},
		{name: "explicit fixed short flag", args: []string{"-W", "/var/ton-work"}},
		{name: "explicit fixed attached short flag", args: []string{"-W/var/ton-work"}},
		{name: "explicit fixed long flag", args: []string{"--ton-work-dir=/var/ton-work"}},
		{name: "ordinary environment arguments", env: []corev1.EnvVar{{Name: "MYTONCTRL_ARGS", Value: "-m liteserver -n testnet -d -i"}}},
		{name: "different env", env: []corev1.EnvVar{{Name: "TON_WORK_DIR", Value: "/data"}}, fail: true},
		{name: "unknown env value", env: []corev1.EnvVar{{Name: "TON_WORK_DIR", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}}, fail: true},
		{name: "missing short value", args: []string{"-W"}, fail: true},
		{name: "different short flag", args: []string{"-W", "/data"}, fail: true},
		{name: "different long flag", args: []string{"--ton-work-dir=/data"}, fail: true},
		{name: "attached short flag", args: []string{"-W/data"}, fail: true},
		{name: "equals short flag", args: []string{"-W=/data"}, fail: true},
		{name: "work path through environment arguments", env: []corev1.EnvVar{{Name: "MYTONCTRL_ARGS", Value: "-m liteserver -W /data"}}, fail: true},
		{name: "work path through mounted environment file", args: []string{"-e", "/config/runtime.env"}, fail: true},
		{name: "work path through attached environment file", args: []string{"-e/config/runtime.env"}, fail: true},
		{name: "work path through environment file in arguments", env: []corev1.EnvVar{{Name: "MYTONCTRL_ARGS", Value: "-e /config/runtime.env"}}, fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := &tonv1alpha1.TonNode{Spec: tonv1alpha1.TonNodeSpec{Env: tt.env, Args: tt.args}}
			message := validateRuntimeSpec(node)
			if (message != "") != tt.fail {
				t.Errorf("validation = %q, want rejection=%t", message, tt.fail)
			}
		})
	}
}

func TestRuntimePersistentLayoutPreservesLegacyData(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files map[string]string
		fail  bool
	}{
		{name: "new empty work volume"},
		{name: "legacy completed marker", files: map[string]string{"ton-work/db/mtc_done": ""}, fail: true},
		{name: "legacy separate controller claim", files: map[string]string{"mytoncore/mytoncore.db": "legacy secret state"}, fail: true},
		{name: "legacy combined controller claim", files: map[string]string{"ton-work/usr-local-bin-mytoncore/mytoncore.db": "legacy secret state"}, fail: true},
		{name: "legacy node identity before controller setup", files: map[string]string{
			"ton-work/db/config.json": "retained node configuration", "ton-work/db/keyring/private-key": "retained private key",
		}, fail: true},
		{name: "interrupted new initialization", files: map[string]string{
			"ton-work/controller/.initializing": "", "ton-work/db/config.json": "retained node configuration",
		}},
		{name: "completed new initialization with unused old claim", files: map[string]string{
			"ton-work/controller/initialized.json": "{}", "mytoncore/mytoncore.db": "legacy secret state",
		}},
		{name: "explicit encrypted restore can recover lost controller state", files: map[string]string{
			"keybundle/.restore-controller-state": "requested", "ton-work/db/config.json": "retained configuration",
			"ton-work/db/keyring/private-key": "retained private key",
		}},
		{name: "verified memory migration resumes after interrupted plaintext cleanup", files: map[string]string{
			"keybundle/.historical-plaintext-exposure": "verified encrypted snapshot before cleanup",
			"keybundle/keys.bundle.enc":                "encrypted identity",
			"keybundle/keys.bundle.meta":               "wrapped key metadata",
			"ton-work/db/config.json":                  "retained configuration",
			"ton-work/db/keyring/private-key":          "remaining plaintext after cleanup interrupted",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mounts := t.TempDir()
			for _, name := range []string{"ton-work", "ton-src", "mytoncore", "mytonctrl"} {
				if err := os.Mkdir(filepath.Join(mounts, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for path, data := range tt.files {
				writeRuntimeFixture(t, filepath.Join(mounts, path), data)
			}
			script := strings.ReplaceAll(persistentLayoutScript, "/mnt/", mounts+"/")
			output, err := exec.Command("/bin/sh", "-ec", script).CombinedOutput()
			if (err != nil) != tt.fail {
				t.Fatalf("layout err=%v, want rejection=%t\n%s", err, tt.fail, output)
			}
			if tt.fail && !bytes.Contains(output, []byte("native MyTonCtrl backup")) {
				t.Errorf("legacy rejection lacks migration instructions: %s", output)
			}
			for path, want := range tt.files {
				got, err := os.ReadFile(filepath.Join(mounts, path))
				if err != nil || string(got) != want {
					t.Errorf("guard altered persisted %s: got %q err=%v", path, got, err)
				}
			}
			if !tt.fail {
				info, err := os.Stat(filepath.Join(mounts, "ton-work/controller"))
				if err != nil || !info.IsDir() {
					t.Errorf("controller directory missing after safe layout preparation: %v", err)
				}
			}
		})
	}
}

func runtimeMountByName(t *testing.T, container corev1.Container, name string) corev1.VolumeMount {
	t.Helper()
	for _, mount := range container.VolumeMounts {
		if mount.Name == name {
			return mount
		}
	}
	t.Fatalf("%s lacks volume mount %s", container.Name, name)
	return corev1.VolumeMount{}
}

func writeRuntimeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
