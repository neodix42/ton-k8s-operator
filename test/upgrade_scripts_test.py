#!/usr/bin/env python3
"""Run release helpers against isolated copies; never install or publish anything."""

import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[1]
CHART = "charts/ton-k8s-operator/"
VALUES = CHART + "values.yaml"
TON_VALUES = CHART + "tonnode-values.yaml"
SCRIPTS = (
    "upgrade-ton-operator.sh",
    "upgrade-mytonctrl-only.sh",
    "upgrade-ton-image-only.sh",
)
FILES = SCRIPTS + (
    CHART + "Chart.yaml", VALUES, CHART + "operator-values.yaml", TON_VALUES,
    "Dockerfile", "config/manager/kustomization.yaml", "dist/install.yaml",
    "README.md", "install.sh", "config/samples/ton_v1alpha1_tonnode.yaml",
    "api/v1alpha1/tonnode_types.go", "internal/controller/tonnode_controller.go",
    "config/crd/bases/ton.ton.org_tonnodes.yaml",
    CHART + "crds/ton.ton.org_tonnodes.yaml",
)
IMAGE_HELPERS = (
    ("upgrade-mytonctrl-only.sh", "image", "ghcr.io/neodix42/mytonctrl", "v9.8.7-rc.1"),
    ("upgrade-ton-image-only.sh", "tonImage", "ghcr.io/ton-blockchain/ton", "v2027.01-amd64"),
)
DIGEST = "sha256:" + "a" * 64


class UpgradeScriptsTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="upgrade-scripts-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "repository with spaces"
        self.root.mkdir()
        self.bin = Path(self.temp.name) / "bin"
        self.bin.mkdir()
        docker = self.bin / "docker"
        docker.write_text(f"#!/usr/bin/env bash\nprintf '%s' '{DIGEST}'\n")
        docker.chmod(0o755)
        for name in FILES:
            target = self.root / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(REPO / name, target)

    def read(self, name):
        return (self.root / name).read_text()

    def write(self, name, text):
        (self.root / name).write_text(text)

    def snapshot(self):
        return {name: (self.root / name).read_bytes() for name in FILES if (self.root / name).exists()}

    def run_helper(self, script, *args, success=True):
        # Call from outside the copied repository to exercise script-relative paths.
        result = subprocess.run(
            ["bash", str(self.root / script), *args], cwd=self.temp.name,
            env={**os.environ, "PATH": f"{self.bin}{os.pathsep}{os.environ['PATH']}"},
            capture_output=True, text=True, timeout=15,
        )
        if success:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def ton_field(self, name, field):
        section = re.search(r"(?ms)^tonNode:\n(.*?)(?=^\S|\Z)", self.read(name))
        self.assertIsNotNone(section)
        value = re.search(rf"(?m)^  {field}: (.+)$", section[1])
        self.assertIsNotNone(value)
        return value[1]

    def test_operator_repairs_mixed_readme_versions_and_is_idempotent(self):
        # Each stale reference can differ from Chart.yaml's previous version.
        readme = self.read("README.md")
        readme += '''
```bash
wget -qO- "https://github.com/neodix42/ton-k8s-operator/releases/download/0.1.2/install.sh" | bash
cd ./ton-k8s-operator-0.2.3
cd ton-k8s-operator-0.3.4-rc.1
```
'''
        self.write("README.md", readme)
        before = self.snapshot()
        runtime = {(name, field): self.ton_field(name, field)
                   for name in (VALUES, TON_VALUES) for field in ("image", "tonImage")}
        for argument in ("0.9.42", "v0.9.43-rc.2"):
            with self.subTest(argument=argument):
                version = argument.removeprefix("v")
                self.run_helper(SCRIPTS[0], argument)
                self.assertIn(f"version: {version}\n", self.read(CHART + "Chart.yaml"))
                self.assertIn(f'appVersion: "{version}"\n', self.read(CHART + "Chart.yaml"))
                for name in (VALUES, CHART + "operator-values.yaml"):
                    self.assertIn(f"  tag: {version}\n", self.read(name))
                self.assertIn(f"ARG VERSION={version}\n", self.read("Dockerfile"))
                self.assertIn(f"  newTag: {version}\n", self.read("config/manager/kustomization.yaml"))
                operator_images = re.findall(
                    r"image: ghcr\.io/neodix42/ton-k8s-operator:([^\s]+)", self.read("dist/install.yaml"))
                self.assertTrue(operator_images)
                self.assertEqual(set(operator_images), {version})
                self.assertIn(f"value: ghcr.io/neodix42/ton-k8s-operator:{version}\n", self.read("dist/install.yaml"))
                self.assertIn(f'CHART_VERSION="{version}"\n', self.read("install.sh"))
                result_readme = self.read("README.md")
                urls = re.findall(r"releases/download/([^/]+)/install\.sh", result_readme)
                concrete_urls = [value for value in urls if not value.startswith("<")]
                self.assertGreaterEqual(len(concrete_urls), 5)
                self.assertEqual(set(concrete_urls), {version})
                directories = re.findall(r"(?m)^cd (?:\./)?ton-k8s-operator-([^\s]+)$", result_readme)
                self.assertGreaterEqual(len(directories), 6)
                self.assertEqual(set(directories), {version})
                self.assertIn(f"./upgrade-ton-operator.sh {version}\n", result_readme)
                self.assertIn(f'git commit -m "release: {version}"', result_readme)
                self.assertIn("releases/download/<chart-version>/install.sh", result_readme)
                for historical in ("If `0.5.5`", "With kubeton 0.5.10", "fleet-tools-0.3.4"):
                    self.assertIn(historical, result_readme)
                for (name, field), value in runtime.items():
                    self.assertEqual(self.ton_field(name, field), value)
                for name in (TON_VALUES, "config/samples/ton_v1alpha1_tonnode.yaml",
                             "api/v1alpha1/tonnode_types.go", "internal/controller/tonnode_controller.go",
                             "config/crd/bases/ton.ton.org_tonnodes.yaml",
                             CHART + "crds/ton.ton.org_tonnodes.yaml"):
                    self.assertEqual((self.root / name).read_bytes(), before[name])
                updated = self.snapshot()
                self.run_helper(SCRIPTS[0], argument)
                self.assertEqual(self.snapshot(), updated)

    def test_invalid_arguments_do_not_modify_files(self):
        before = self.snapshot()
        for script in SCRIPTS:
            for args in ((), ("bad/tag",), ("one", "two")):
                with self.subTest(script=script, args=args):
                    self.run_helper(script, *args, success=False)
                    self.assertEqual(self.snapshot(), before)

    def test_missing_required_file_is_rejected_before_any_updates(self):
        (self.root / "install.sh").unlink()
        before = self.snapshot()
        result = self.run_helper(SCRIPTS[0], "0.9.42", success=False)
        self.assertIn("install.sh", result.stderr)
        self.assertEqual(self.snapshot(), before)

    def test_missing_operator_image_tag_is_rejected_before_any_updates(self):
        name = CHART + "operator-values.yaml"
        self.write(name, re.sub(r"(?m)^  tag:.*\n", "", self.read(name))
                   + "\nunrelated:\n  tag: keep-this-tag\n")
        before = self.snapshot()
        result = self.run_helper(SCRIPTS[0], "0.9.42", success=False)
        self.assertIn("operator-values.yaml", result.stderr)
        self.assertEqual(self.snapshot(), before)

    def test_operator_updates_only_its_own_image_tag(self):
        for name in (VALUES, CHART + "operator-values.yaml"):
            self.write(name, "beforeImage:\n  tag: keep-before\n\n" + self.read(name)
                       + "\nafterImage:\n  tag: keep-after\n")
        self.run_helper(SCRIPTS[0], "0.9.42")
        for name in (VALUES, CHART + "operator-values.yaml"):
            content = self.read(name)
            self.assertIn("beforeImage:\n  tag: keep-before\n", content)
            self.assertIn("afterImage:\n  tag: keep-after\n", content)
            section = re.search(r"(?ms)^image:\n(.*?)(?=^\S|\Z)", content)
            self.assertIsNotNone(section)
            self.assertIn("  tag: 0.9.42\n", section[1])

    def test_operator_accepts_indented_readme_commands_and_single_quoted_commit(self):
        readme = re.sub(r"(?m)^\./upgrade-ton-operator\.sh .*$",
                        "    ./upgrade-ton-operator.sh 0.1.2", self.read("README.md"))
        readme = re.sub(r'''(?m)^git commit -m ["']release: .*?["']$''',
                        "  git commit -m 'release: 0.3.4'", readme)
        self.write("README.md", readme)
        self.run_helper(SCRIPTS[0], "0.9.42-rc.2")
        self.assertIn("    ./upgrade-ton-operator.sh 0.9.42-rc.2\n", self.read("README.md"))
        self.assertIn("  git commit -m 'release: 0.9.42-rc.2'\n", self.read("README.md"))
        updated = self.snapshot()
        self.run_helper(SCRIPTS[0], "0.9.42-rc.2")
        self.assertEqual(self.snapshot(), updated)

    def test_image_helpers_update_both_values_and_preserve_everything_else(self):
        for script, field, repository, tag in IMAGE_HELPERS:
            with self.subTest(script=script):
                before = self.snapshot()
                other = "tonImage" if field == "image" else "image"
                untouched_images = {name: self.ton_field(name, other) for name in (VALUES, TON_VALUES)}
                self.run_helper(script, tag)
                for name in (VALUES, TON_VALUES):
                    self.assertEqual(self.ton_field(name, field), f"{repository}:{tag}@{DIGEST}")
                    self.assertEqual(self.ton_field(name, other), untouched_images[name])
                after = self.snapshot()
                self.assertEqual({name for name in before if before[name] != after[name]}, {VALUES, TON_VALUES})
                self.run_helper(script, f"{tag}@{DIGEST}")
                self.assertEqual(self.snapshot(), after)

    def test_image_helpers_accept_quotes_and_preserve_comments_and_other_sections(self):
        for script, field, repository, tag in IMAGE_HELPERS:
            with self.subTest(script=script):
                for name, quote in ((VALUES, '"'), (TON_VALUES, "'")):
                    current = self.ton_field(name, field)
                    existing = current if name == VALUES else f"{repository}@{DIGEST}"
                    content = self.read(name).replace(
                        f"  {field}: {current}\n", f"  {field}: {quote}{existing}{quote} # keep this comment\n", 1)
                    content += f"\nunrelated:\n  {field}: {repository}:do-not-change\n"
                    self.write(name, content)
                self.run_helper(script, f"{tag}@{DIGEST}")
                for name in (VALUES, TON_VALUES):
                    value = self.ton_field(name, field)
                    self.assertIn(f"{repository}:{tag}@{DIGEST}", value)
                    self.assertIn("# keep this comment", value)
                    self.assertIn(f"unrelated:\n  {field}: {repository}:do-not-change\n", self.read(name))

    def test_image_helpers_preflight_second_file_before_changing_first(self):
        original = self.read(TON_VALUES)
        for script, field, repository, tag in IMAGE_HELPERS:
            for malformed in ("missing", "duplicate"):
                with self.subTest(script=script, malformed=malformed):
                    self.write(TON_VALUES, original)
                    current = self.ton_field(TON_VALUES, field)
                    line = f"  {field}: {current}\n"
                    self.write(TON_VALUES, original.replace(line, "" if malformed == "missing" else line * 2, 1))
                    before = self.snapshot()
                    result = self.run_helper(script, tag, success=False)
                    self.assertIn("tonnode-values.yaml", result.stderr)
                    self.assertEqual(self.snapshot(), before)
        self.write(TON_VALUES, original)

    def test_invalid_registry_digest_leaves_values_unchanged(self):
        (self.bin / "docker").write_text("#!/usr/bin/env bash\nprintf 'not-a-digest'\n")
        for script, _, _, tag in IMAGE_HELPERS:
            with self.subTest(script=script):
                before = self.snapshot()
                result = self.run_helper(script, tag, success=False)
                self.assertIn("could not resolve the OCI manifest digest", result.stderr)
                self.assertEqual(self.snapshot(), before)


if __name__ == "__main__":
    unittest.main()
