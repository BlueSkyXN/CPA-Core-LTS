import importlib.util
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "pat_notes", Path(__file__).with_name("update-pat-release-notes.py")
)
pat_notes = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pat_notes)


def write_bundle(path: Path, *, tag: str, arch: str, plugins: dict[str, str]) -> Path:
    payload = {
        "core_version": tag,
        "core_commit": "a" * 40,
        "platform": f"linux/{arch}",
        "plugins": plugins,
        "plugin_transports": {
            name: "direct_anthropic" if name == "zcode-coding-plan" else "direct_openai"
            for name in plugins
        },
        "assets": {},
    }
    path.write_text(json.dumps(payload, indent=2), encoding="utf-8")
    return path


class UpdatePatReleaseNotesTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.plugins = {
            "codebuddy": "0.2.6",
            "copilot": "0.3.5",
            "ollama-cloud": "0.1.2",
            "qoder": "0.3.5",
            "zcode-coding-plan": "0.6.4",
        }
        self.bundle_amd64 = write_bundle(
            self.root / "pat-provider-bundle-amd64.json",
            tag="v1-lts-0.2.20",
            arch="amd64",
            plugins=self.plugins,
        )
        self.bundle_arm64 = write_bundle(
            self.root / "pat-provider-bundle-arm64.json",
            tag="v1-lts-0.2.20",
            arch="arm64",
            plugins=self.plugins,
        )

    def test_replaces_placeholder_markers_in_place_and_is_idempotent(self):
        existing = (
            "> 副标题\n\n"
            "## 配套版本与镜像\n\n"
            "| 项目 | 版本 / 地址 |\n"
            "| --- | --- |\n"
            "| Core Docker 镜像 | `ghcr.io/blueskyxn/cpa-core-lts:v1-lts-0.2.20` |\n\n"
            "<!-- sky-cpa-core-lts-pat-providers:start -->\n"
            "<!-- sky-cpa-core-lts-pat-providers:end -->\n\n"
            "## 变更明细\n\n"
            "* feat: something\n"
        )
        plugins, transports, platforms, arches = pat_notes.load_bundles(
            [self.bundle_amd64, self.bundle_arm64], "v1-lts-0.2.20"
        )
        block = pat_notes.render_pat_section(
            repo="BlueSkyXN/CPA-Core-LTS",
            tag="v1-lts-0.2.20",
            image="ghcr.io/blueskyxn/cpa-core-lts",
            plugins=plugins,
            transports=transports,
            platforms=platforms,
            arches=arches,
        )
        merged = pat_notes.merge_pat_section(existing, block)

        self.assertIn("> 副标题", merged)
        self.assertIn("## 附带 PAT 插件与镜像", merged)
        self.assertIn("`ghcr.io/blueskyxn/cpa-core-lts:v1-lts-0.2.20-pat-providers`", merged)
        self.assertIn("| `cpa-provider-codebuddy` | `0.2.6` | `direct_openai` | `cpa-provider-codebuddy_0.2.6_linux_<arch>.zip` |", merged)
        self.assertIn("| `zcode-coding-plan` | `0.6.4` | `direct_anthropic` | `zcode-coding-plan_0.6.4_linux_<arch>.zip` |", merged)
        self.assertLess(merged.index("## 附带 PAT 插件与镜像"), merged.index("## 变更明细"))

        merged_again = pat_notes.merge_pat_section(merged, block)
        self.assertEqual(merged_again, merged)
        self.assertEqual(merged_again.count(pat_notes.START_MARKER), 1)

    def test_inserts_before_changes_when_legacy_release_has_no_markers(self):
        legacy = "## 摘要\n\n旧版摘要\n\n## What's Changed\n* fix: x\n"
        plugins, transports, platforms, arches = pat_notes.load_bundles(
            [self.bundle_amd64], "v1-lts-0.2.20"
        )
        block = pat_notes.render_pat_section(
            repo="BlueSkyXN/CPA-Core-LTS",
            tag="v1-lts-0.2.20",
            image="ghcr.io/blueskyxn/cpa-core-lts",
            plugins=plugins,
            transports=transports,
            platforms=platforms,
            arches=arches,
        )
        merged = pat_notes.merge_pat_section(legacy, block)
        self.assertLess(merged.index("旧版摘要"), merged.index("## 附带 PAT 插件与镜像"))
        self.assertLess(merged.index("## 附带 PAT 插件与镜像"), merged.index("## What's Changed"))

    def test_rejects_tag_and_cross_arch_mismatches(self):
        with self.assertRaisesRegex(pat_notes.ReleaseNotesError, "does not match tag"):
            pat_notes.load_bundles([self.bundle_amd64], "v1-lts-0.2.21")

        bad_arm64 = write_bundle(
            self.root / "bad-arm64.json",
            tag="v1-lts-0.2.20",
            arch="arm64",
            plugins={**self.plugins, "copilot": "0.3.4"},
        )
        with self.assertRaisesRegex(pat_notes.ReleaseNotesError, "Plugin versions differ"):
            pat_notes.load_bundles([self.bundle_amd64, bad_arm64], "v1-lts-0.2.20")

    def test_main_skips_edit_when_release_already_up_to_date(self):
        plugins, transports, platforms, arches = pat_notes.load_bundles(
            [self.bundle_amd64, self.bundle_arm64], "v1-lts-0.2.20"
        )
        block = pat_notes.render_pat_section(
            repo="BlueSkyXN/CPA-Core-LTS",
            tag="v1-lts-0.2.20",
            image="ghcr.io/blueskyxn/cpa-core-lts",
            plugins=plugins,
            transports=transports,
            platforms=platforms,
            arches=arches,
        )
        already = f"> 副标题\n\n{block}\n\n## 变更明细\n"
        argv = [
            "update-pat-release-notes.py",
            "--repo", "BlueSkyXN/CPA-Core-LTS",
            "--tag", "v1-lts-0.2.20",
            "--image", "ghcr.io/blueskyxn/cpa-core-lts",
            "--bundle", str(self.bundle_amd64),
            "--bundle", str(self.bundle_arm64),
        ]
        with patch.object(sys, "argv", argv), patch.object(
            pat_notes.subprocess,
            "run",
            return_value=subprocess.CompletedProcess([], 0, already, ""),
        ) as mock_run:
            pat_notes.main()
            self.assertEqual(mock_run.call_count, 1)
            self.assertEqual(mock_run.call_args.args[0][0:3], ["gh", "release", "view"])


if __name__ == "__main__":
    unittest.main()
