package controller

import (
	"os/exec"
	"testing"

	tonv1alpha1 "github.com/neodix/ton-k8s-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestDMZRuntimeConfiguresPodTemplate(t *testing.T) {
	node := &tonv1alpha1.TonNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: "tonnode",
			Annotations: map[string]string{
				dmzPublicIPAnnotation: "203.0.113.9",
				dmzPortsAnnotation:    "contiguous",
			},
		},
		Spec: tonv1alpha1.TonNodeSpec{Replicas: ptr.To[int32](3)},
	}
	if message := validateRuntimeSpec(node); message != "" {
		t.Fatal(message)
	}
	template := (&TonNodeReconciler{}).desiredPodTemplate(node, nil, hostIPPublicEnvVar(), nil)
	if template.Annotations[dmzPublicIPAnnotation] != "203.0.113.9" {
		t.Fatalf("DMZ pod template annotations = %v", template.Annotations)
	}
	main := template.Spec.Containers[0]
	if len(main.Command) != 3 || main.Command[2] != dmzEntrypointScript {
		t.Fatal("ton-node does not prepare DMZ endpoints before launch")
	}
	for _, port := range main.Ports {
		if port.Protocol == corev1.ProtocolUDP && port.HostPort != 0 {
			t.Fatalf("UDP host port remains allocated in DMZ mode: %v", port)
		}
		if port.Name == "liteserver-tcp" && port.HostPort != defaultLiteServerPort {
			t.Fatalf("lite-server host port changed: %v", port)
		}
	}
	node.Spec.Network.QuicPort = defaultValidatorPort + 1
	if message := validateRuntimeSpec(node); message == "" {
		t.Fatal("overlapping UDP port ranges were accepted")
	}
}

func TestDMZRuntimePreservesPersistedNodeState(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required")
	}
	cmd := exec.Command(python, "-c", `
import ipaddress
import json
import runpy
import stat
import sys
from pathlib import Path

prepare = runpy.run_path("dmz-entrypoint.py")["configure_persisted_endpoints"]
work = Path(sys.argv[1])
config = work / "db/config.json"
pending = work / "controller/.initializing"
config.parent.mkdir()
pending.parent.mkdir()
ip = ipaddress.IPv4Address("203.0.113.9")
settings = prepare(work, ip, 30003, 31003)
assert not config.exists()
assert settings == {"PUBLIC_IP": str(ip), "VALIDATOR_PORT": "30003", "QUIC_PORT": "31003"}

saved = {
    "addrs": [
        {"@type": "engine.addr", "ip": 123, "port": 30001, "categories": [0, 1, 2], "priority_categories": []},
        {"@type": "engine.quicAddr", "ip": 123, "port": 31001, "categories": [2], "priority_categories": []},
    ],
    "dht": [{"id": "persistent identity"}],
    "control": [{"port": 30002}],
}
config.write_text(json.dumps(saved))
config.chmod(0o640)
metadata = config.stat()
pending.write_text(json.dumps({"version": 1, "installer_environment": {"DUMP": "true", "PUBLIC_IP": "10.0.0.5"}}))
prepare(work, ip, 30003, 31003)
actual = json.loads(config.read_text())
expected_ip = int(ip) - 2**32
saved["addrs"][0].update(ip=expected_ip, port=30003)
saved["addrs"][1].update(ip=expected_ip, port=31003)
assert actual == saved
assert json.loads(pending.read_text())["installer_environment"] == {"DUMP": "true", **settings}
assert stat.S_IMODE(config.stat().st_mode) == 0o640
assert (config.stat().st_uid, config.stat().st_gid) == (metadata.st_uid, metadata.st_gid)
committed = config.stat()
prepare(work, ip, 30003, 31003)
assert config.stat().st_ino == committed.st_ino
`, t.TempDir())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DMZ entrypoint fixture: %v\n%s", err, output)
	}
}
