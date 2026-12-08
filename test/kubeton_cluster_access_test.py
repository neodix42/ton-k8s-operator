#!/usr/bin/env python3
"""Exercise cluster access using temporary credentials and mocked clients only."""

import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest


REPOSITORY = Path(__file__).resolve().parents[1]
KUBETON = REPOSITORY / "charts/ton-k8s-operator/kubeton"
SECRET = "SYNTHETIC_CLUSTER_ACCESS_TEST_TOKEN"
CONFIG = f"""apiVersion: v1
kind: Config
current-context: fixture-production
clusters:
- name: fixture
  cluster:
    server: https://192.0.2.10:6443
contexts:
- name: fixture-production
  context:
    cluster: fixture
    user: fixture
users:
- name: fixture
  user:
    token: {SECRET}
"""

CLIENT = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys

tool = Path(sys.argv[0]).name
arguments = sys.argv[1:]
with open(os.environ["FAKE_ACCESS_LOG"], "a") as log:
    log.write(json.dumps({"tool": tool, "arguments": arguments,
                          "config": os.environ.get("KUBECONFIG")}) + "\n")
if tool == "sudo":
    if arguments != ["--", "/bin/cat", "--", os.environ["KUBETON_K3S_KUBECONFIG"]]:
        print("unexpected privileged command: " + repr(arguments), file=sys.stderr)
        sys.exit(92)
    if os.environ.get("FAKE_SUDO_FAIL") == "true":
        print("fixture sudo authorization failed", file=sys.stderr)
        sys.exit(1)
    print(os.environ["FAKE_REFERENCE_CONFIG"], end="")
    sys.exit(0)
if tool == "helm":
    sys.exit(0)

selected = os.environ.get("KUBECONFIG", "")
for index, argument in enumerate(arguments):
    if argument == "--kubeconfig":
        selected = arguments[index + 1]
        del arguments[index:index + 2]
        break
    if argument.startswith("--kubeconfig="):
        selected = argument.split("=", 1)[1]
        del arguments[index]
        break

if arguments[:2] == ["config", "view"]:
    if os.environ.get("FAKE_VIEW_FAIL") == "true":
        print(os.environ["FAKE_REFERENCE_CONFIG"])
        print("fixture flatten failed", file=sys.stderr)
        sys.exit(1)
    if "--minify" in arguments:
        for line in Path(selected).read_text().splitlines():
            if line.strip().startswith("server:"):
                print(line.strip().partition(":")[2].strip(), end="")
                break
        sys.exit(0)
    print(Path(selected).read_text(), end="")
    sys.exit(0)
if arguments[:2] == ["config", "current-context"]:
    if selected:
        paths = [Path(value) for value in selected.split(os.pathsep) if value]
        existing = [path for path in paths if path.is_file()]
        if not existing:
            print("fixture kubeconfig not found: " + selected, file=sys.stderr)
            sys.exit(1)
        if "apiVersion: v1" not in existing[0].read_text():
            print("fixture invalid kubeconfig", file=sys.stderr)
            sys.exit(1)
    print(os.environ.get("FAKE_CONTEXT", "fixture-production"))
    sys.exit(0)
if arguments and arguments[0] == "get" and any(value.startswith("--raw") for value in arguments):
    if os.environ.get("FAKE_API_FAIL") == "true":
        print('{"gitVersion":"v1.37.3+k3s1"}')
        print("fixture Kubernetes API unreachable", file=sys.stderr)
        sys.exit(1)
    if os.environ.get("FAKE_BAD_VERSION") == "true":
        print("not version JSON")
    else:
        print(json.dumps({"gitVersion": os.environ.get("FAKE_SERVER_VERSION", "v1.37.3+k3s1")}))
    sys.exit(0)
if arguments[:2] == ["get", "nodes"]:
    if os.environ.get("FAKE_NODES_FAIL") == "true":
        print("fixture cannot read nodes", file=sys.stderr)
        sys.exit(1)
    if "providerID" in " ".join(arguments):
        print(os.environ.get("FAKE_PROVIDER_IDS", ""), end="")
    else:
        print("devnet-worker\ndevnet-control-plane")
    sys.exit(0)
if arguments[:2] == ["get", "pods"]:
    sys.exit(0)
print("unexpected mocked kubectl call: " + repr(arguments), file=sys.stderr)
sys.exit(90)
'''


class ClusterAccessTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="kubeton-cluster-access-")
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name) / "fixture with spaces"
        self.binary = self.root / "bin"
        self.binary.mkdir(parents=True)
        self.log = self.root / "client calls.jsonl"
        self.standard = self.root / "standard.yaml"
        self.local_k3s = self.root / "local k3s.yaml"
        self.managed_directory = self.root / "private" / "kubeton"
        self.managed = self.managed_directory / "config"
        self.write_config(self.standard)
        for tool in ("kubectl", "helm", "sudo"):
            destination = self.binary / tool
            destination.write_text(CLIENT)
            destination.chmod(0o755)
        self.environment = dict(os.environ)
        for key in ("KUBECONFIG", "KUBETON_KUBECONFIG", "KUBETON_CONFIG_DIR",
                    "KUBETON_DEFAULT_KUBECONFIG", "KUBETON_K3S_KUBECONFIG"):
            self.environment.pop(key, None)
        self.environment.update(
            PATH=str(self.binary) + os.pathsep + os.environ["PATH"],
            FAKE_ACCESS_LOG=str(self.log),
            FAKE_REFERENCE_CONFIG=CONFIG,
            KUBETON_CONFIG_DIR=str(self.managed_directory),
            KUBETON_DEFAULT_KUBECONFIG=str(self.standard),
            KUBETON_K3S_KUBECONFIG=str(self.local_k3s),
            KUBETON_LAUNCH_LOGS_ENABLED="false",
        )

    @staticmethod
    def write_config(path, contents=CONFIG):
        path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        path.write_text(contents)
        path.chmod(0o600)

    def calls(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()] if self.log.exists() else []

    def clear_calls(self):
        self.log.unlink(missing_ok=True)

    def run_cli(self, *arguments, success=True, **environment):
        result = subprocess.run(["bash", str(KUBETON), *arguments],
                                env=dict(self.environment, **environment),
                                capture_output=True, text=True, timeout=15)
        if success:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn(SECRET, result.stdout + result.stderr)
        return result

    def shell(self, program, **environment):
        return subprocess.run(["bash", "-euo", "pipefail", "-c", 'source "$1"\n' + program,
                               "_", str(KUBETON)], env=dict(self.environment, **environment),
                              capture_output=True, text=True, timeout=15)

    def test_reports_live_k3s_or_kubernetes_not_client_distribution(self):
        for version, distribution in (("v1.37.3+k3s1", "k3s"), ("v1.37.3", "Kubernetes")):
            with self.subTest(version=version):
                self.clear_calls()
                result = self.run_cli("cluster-info", FAKE_SERVER_VERSION=version)
                self.assertIn("Distribution: " + distribution, result.stdout)
                self.assertIn(version, result.stdout)
                self.assertIn("fixture-production", result.stdout)
                self.assertIn(str(self.standard), result.stdout)
                self.assertTrue(any(any(argument.startswith("--raw") for argument in call["arguments"])
                                    for call in self.calls()))

    def test_k3d_is_reported_as_local_development_not_plain_k3s(self):
        result = self.run_cli("cluster-info", FAKE_CONTEXT="k3d-fixture")
        self.assertIn("k3d", result.stdout.lower())
        self.assertIn("k3s", result.stdout.lower())

    def test_failed_version_query_cannot_report_a_healthy_detected_cluster(self):
        result = self.run_cli("cluster-info", success=False, FAKE_API_FAIL="true")
        self.assertIn("fixture Kubernetes API unreachable", result.stderr)
        self.assertNotIn("Distribution: k3s\n", result.stdout)
        result = self.run_cli("cluster-info", success=False, FAKE_BAD_VERSION="true")
        self.assertNotIn("Distribution: Kubernetes\n", result.stdout)

    def test_help_and_sourcing_do_not_query_or_create_configuration(self):
        self.standard.unlink()
        self.run_cli("help", KUBETON_KUBECONFIG=str(self.managed))
        result = self.shell("true")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls(), [])
        self.assertFalse(self.managed_directory.exists())

    def test_clients_share_selected_config_and_explicit_configuration_wins(self):
        external = self.root / "external.yaml"
        second = self.root / "second.yaml"
        self.write_config(external)
        self.write_config(second)
        self.write_config(self.managed)
        program = '''
run_with_launch_session() { shift; "$@"; }
run_install() { kubectl config current-context; helm list; }
main install
'''
        cases = (
            (dict(KUBECONFIG=str(external) + os.pathsep + str(second)), str(external) + os.pathsep + str(second)),
            (dict(KUBECONFIG=str(external), KUBETON_KUBECONFIG=str(self.root / "missing.yaml")), str(external)),
            ({}, str(self.managed)),
            (dict(KUBETON_KUBECONFIG=str(external)), str(external)),
        )
        for overrides, expected in cases:
            with self.subTest(expected=expected):
                self.clear_calls()
                result = self.shell(program, **overrides)
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = self.calls()
                self.assertEqual({call["tool"] for call in calls}, {"kubectl", "helm"})
                self.assertEqual({call["config"] for call in calls}, {expected})
        self.managed.unlink()
        self.clear_calls()
        result = self.shell(program)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual({call["config"] for call in self.calls()}, {str(self.standard)})
        self.standard.unlink()
        self.write_config(self.local_k3s)
        self.clear_calls()
        result = self.shell(program)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual({call["config"] for call in self.calls()}, {str(self.local_k3s)})
        self.standard.mkdir()
        self.clear_calls()
        result = self.run_cli("status", success=False)
        self.assertIn(str(self.standard), result.stderr)
        self.assertEqual(self.calls(), [])

    def test_explicit_managed_configuration_must_exist(self):
        result = self.run_cli("status", success=False, KUBETON_KUBECONFIG=str(self.managed))
        self.assertIn(str(self.managed), result.stderr)
        self.assertEqual(self.calls(), [])

    def test_setup_k3s_creates_private_config_selected_by_later_invocations(self):
        self.write_config(self.local_k3s)
        self.run_cli("setup-kubeconfig", "--k3s")
        self.assertEqual(self.managed.read_text(), CONFIG)
        self.assertEqual(stat.S_IMODE(self.managed.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(self.managed_directory.stat().st_mode), 0o700)
        self.assertEqual(self.local_k3s.read_text(), CONFIG)
        self.assertNotIn("sudo", {call["tool"] for call in self.calls()})
        self.assertTrue(any("--flatten" in call["arguments"] for call in self.calls()))
        self.clear_calls()
        self.run_cli("status")
        self.assertEqual({call["config"] for call in self.calls()}, {str(self.managed)})

    def test_setup_from_file_preserves_explicit_remote_selection(self):
        self.write_config(self.local_k3s)
        self.run_cli("setup-kubeconfig", "--from", str(self.local_k3s), KUBECONFIG=str(self.standard))
        self.assertEqual(self.managed.read_text(), CONFIG)
        self.clear_calls()
        self.run_cli("cluster-info", KUBECONFIG=str(self.standard))
        self.assertEqual({call["config"] for call in self.calls()}, {str(self.standard)})

    def test_setup_requires_explicit_force_and_rejects_symbolic_links(self):
        self.write_config(self.local_k3s)
        self.write_config(self.managed, CONFIG.replace("fixture-production", "saved-context"))
        original = self.managed.read_bytes()
        self.run_cli("setup-kubeconfig", "--k3s", success=False)
        self.assertEqual(self.managed.read_bytes(), original)
        self.run_cli("setup-kubeconfig", "--k3s", "--force")
        self.assertEqual(self.managed.read_text(), CONFIG)
        self.managed.unlink()
        victim = self.root / "victim.yaml"
        self.write_config(victim, CONFIG.replace("fixture-production", "victim-context"))
        original = victim.read_bytes()
        self.managed.symlink_to(victim)
        self.run_cli("setup-kubeconfig", "--k3s", "--force", success=False)
        self.assertEqual(victim.read_bytes(), original)
        self.managed.unlink()
        self.managed_directory.rmdir()
        external_directory = self.root / "external-directory"
        external_directory.mkdir()
        self.managed_directory.symlink_to(external_directory, target_is_directory=True)
        self.run_cli("setup-kubeconfig", "--k3s", success=False)
        self.assertEqual(list(external_directory.iterdir()), [])

    def test_failed_flatten_or_validation_leaves_no_config_or_temporary_credentials(self):
        self.write_config(self.local_k3s)
        self.run_cli("setup-kubeconfig", "--k3s", success=False, FAKE_VIEW_FAIL="true")
        self.assertFalse(self.managed.exists())
        if self.managed_directory.exists():
            self.assertEqual(list(self.managed_directory.iterdir()), [])
        self.write_config(self.local_k3s, "invalid configuration\n")
        self.run_cli("setup-kubeconfig", "--from", str(self.local_k3s), success=False)
        self.assertFalse(self.managed.exists())
        self.assertEqual(list(self.managed_directory.iterdir()), [])

    def test_setup_cannot_save_credentials_in_a_chart_and_preserves_old_config_on_failure(self):
        self.write_config(self.local_k3s)
        chart = self.root / "chart"
        chart.mkdir()
        destination = chart / "private" / "config"
        self.run_cli("setup-kubeconfig", "--k3s", success=False,
                     CHART_DIR=str(chart), KUBETON_KUBECONFIG=str(destination))
        self.assertFalse(destination.exists())
        self.write_config(self.managed, CONFIG.replace("fixture-production", "saved-context"))
        before = self.managed.read_bytes()
        self.run_cli("setup-kubeconfig", "--k3s", "--force", success=False, FAKE_VIEW_FAIL="true")
        self.assertEqual(self.managed.read_bytes(), before)
        self.assertEqual(list(self.managed_directory.iterdir()), [self.managed])
        self.write_config(self.local_k3s, CONFIG.replace("https://192.0.2.10:6443", ""))
        result = self.run_cli("setup-kubeconfig", "--k3s", "--force", success=False)
        self.assertIn("valid current context and server", result.stderr)
        self.assertEqual(self.managed.read_bytes(), before)
        self.assertEqual(list(self.managed_directory.iterdir()), [self.managed])

    @unittest.skipIf(os.geteuid() == 0, "root bypasses Unix source-file read permissions")
    def test_sudo_is_used_only_by_explicit_k3s_setup_for_unreadable_source(self):
        self.standard.unlink()
        self.write_config(self.local_k3s)
        self.local_k3s.chmod(0)
        self.run_cli("cluster-info", success=False, FAKE_API_FAIL="true")
        self.assertNotIn("sudo", {call["tool"] for call in self.calls()})
        self.clear_calls()
        self.run_cli("setup-kubeconfig", "--from", str(self.local_k3s), success=False)
        self.assertNotIn("sudo", {call["tool"] for call in self.calls()})
        self.clear_calls()
        self.run_cli("setup-kubeconfig", "--k3s", success=False, FAKE_SUDO_FAIL="true")
        self.assertFalse(self.managed.exists())
        self.assertEqual(list(self.managed_directory.iterdir()), [])
        self.clear_calls()
        self.run_cli("setup-kubeconfig", "--k3s")
        self.assertEqual(self.managed.read_text(), CONFIG)
        self.assertEqual([call["arguments"] for call in self.calls() if call["tool"] == "sudo"],
                         [["--", "/bin/cat", "--", str(self.local_k3s)]])
        self.run_cli("status")
        self.assertEqual(sum(call["tool"] == "sudo" for call in self.calls()), 1)

    def test_k3s_provider_ids_are_bare_metal_but_cloud_and_failed_queries_are_not(self):
        program = '''
if cluster_is_baremetal; then printf baremetal; else printf external; fi
'''
        for providers, expected in (("\n\n", "baremetal"),
                                    ("k3s://devnet-02\nk3s://devnet-24\n", "baremetal"),
                                    ("\nk3s://devnet-02\n", "baremetal"),
                                    ("gce://project/zone/node\n", "external"),
                                    ("k3s://devnet-02\naws:///zone/node\n", "external")):
            with self.subTest(providers=providers):
                result = self.shell(program, FAKE_PROVIDER_IDS=providers)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, expected)
        result = self.shell(program, FAKE_NODES_FAIL="true")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "external")
        result = self.shell('''
should_bootstrap_baremetal
if cluster_is_k3d; then exit 91; fi
''', FAKE_PROVIDER_IDS="k3s://devnet-02\n")
        self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
