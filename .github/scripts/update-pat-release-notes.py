#!/usr/bin/env python3
"""Update the marked PAT provider section of an existing GitHub Release."""
from __future__ import annotations

import argparse
import json
import re
import subprocess
import tempfile
from pathlib import Path

START_MARKER = "<!-- sky-cpa-core-lts-pat-providers:start -->"
END_MARKER = "<!-- sky-cpa-core-lts-pat-providers:end -->"


class ReleaseNotesError(RuntimeError):
    pass


def library_stem(provider: str) -> str:
    return provider if provider == "zcode-coding-plan" else f"cpa-provider-{provider}"


def load_bundles(paths: list[Path], expected_tag: str) -> tuple[dict[str, str], dict[str, str], list[str], list[str]]:
    if not paths:
        raise ReleaseNotesError("At least one --bundle file is required")

    plugins_ref: dict[str, str] | None = None
    transports_ref: dict[str, str] | None = None
    platforms: list[str] = []
    arches: list[str] = []

    for path in paths:
        if not path.is_file():
            raise ReleaseNotesError(f"Bundle manifest not found: {path}")
        data = json.loads(path.read_text(encoding="utf-8"))
        core_version = str(data.get("core_version") or "").strip()
        if core_version != expected_tag:
            raise ReleaseNotesError(
                f"Bundle {path.name} core_version={core_version!r} does not match tag {expected_tag!r}"
            )
        plugins = data.get("plugins")
        if not isinstance(plugins, dict) or not plugins:
            raise ReleaseNotesError(f"Bundle {path.name} is missing a non-empty plugins map")
        normalized_plugins = {str(k): str(v) for k, v in plugins.items()}

        transports_raw = data.get("plugin_transports") or {}
        if not isinstance(transports_raw, dict):
            raise ReleaseNotesError(f"Bundle {path.name} has invalid plugin_transports")
        normalized_transports = {str(k): str(v) for k, v in transports_raw.items()}

        if plugins_ref is None:
            plugins_ref = normalized_plugins
            transports_ref = normalized_transports
        else:
            if normalized_plugins != plugins_ref:
                raise ReleaseNotesError(f"Plugin versions differ across bundle manifests ({path.name})")
            if normalized_transports != transports_ref:
                raise ReleaseNotesError(f"Plugin transports differ across bundle manifests ({path.name})")

        platform = str(data.get("platform") or "").strip()
        if platform and platform not in platforms:
            platforms.append(platform)
        if "/" in platform:
            arch = platform.split("/", 1)[1].strip()
            if arch and arch not in arches:
                arches.append(arch)

    assert plugins_ref is not None and transports_ref is not None
    return plugins_ref, transports_ref, sorted(platforms), sorted(arches)


def render_pat_section(
    repo: str,
    tag: str,
    image: str,
    plugins: dict[str, str],
    transports: dict[str, str],
    platforms: list[str],
    arches: list[str],
) -> str:
    platform_note = ""
    if platforms:
        platform_note = "（" + "、".join(f"`{p}`" for p in platforms) + "）"

    manifest_items = []
    for arch in arches:
        manifest_items.append(f"`pat-provider-bundle-{arch}.json`")
    for arch in arches:
        manifest_items.append(f"`provider-checksums-{arch}.txt`")

    lines = [
        START_MARKER,
        "## 附带 PAT 插件与镜像",
        "",
        f"- PAT Docker 镜像：`{image}:{tag}-pat-providers`{platform_note}",
    ]
    if manifest_items:
        lines.append("- 清单与校验：" + "、".join(manifest_items))

    lines.extend(
        [
            "",
            "| 插件 | 版本 | 传输模式 | 发行包命名 |",
            "| --- | --- | --- | --- |",
        ]
    )

    for provider in sorted(plugins):
        ver = plugins[provider]
        stem = library_stem(provider)
        transport = transports.get(provider, "-")
        transport_cell = f"`{transport}`" if transport != "-" else "-"
        lines.append(
            f"| `{stem}` | `{ver}` | {transport_cell} | `{stem}_{ver}_linux_<arch>.zip` |"
        )

    lines.extend(
        [
            "",
            f"兼容边界与升级顺序见 [`docs/lts/pat-providers.md`](https://github.com/{repo}/blob/{tag}/docs/lts/pat-providers.md)。",
            END_MARKER,
        ]
    )
    return "\n".join(lines)


def merge_pat_section(existing_body: str, pat_block: str) -> str:
    normalized = existing_body.replace("\r\n", "\n").replace("\r", "\n")
    pattern = re.compile(
        re.escape(START_MARKER) + r".*?" + re.escape(END_MARKER),
        flags=re.DOTALL,
    )
    if pattern.search(normalized):
        merged = pattern.sub(lambda _: pat_block, normalized, count=1)
        return merged.rstrip() + "\n"

    anchors = (
        "\n## 变更明细",
        "\n## What's Changed",
        "\n<!-- sky-cpa-core-lts-release-assets:start -->",
    )
    for anchor in anchors:
        idx = normalized.find(anchor)
        if idx != -1:
            before = normalized[:idx].rstrip()
            after = normalized[idx:].lstrip("\n")
            if before:
                return f"{before}\n\n{pat_block}\n\n{after}".rstrip() + "\n"
            return f"{pat_block}\n\n{after}".rstrip() + "\n"

    stripped = normalized.strip()
    if not stripped:
        return pat_block + "\n"
    return f"{stripped}\n\n{pat_block}\n"


def run_gh(*args: str) -> str:
    result = subprocess.run(["gh", *args], text=True, capture_output=True, check=False)
    if result.returncode:
        raise ReleaseNotesError(f"gh command failed ({result.returncode}): {result.stderr.strip()}")
    return result.stdout


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--image", required=True)
    parser.add_argument("--bundle", type=Path, action="append", required=True)
    parser.add_argument("--body-file", type=Path, help="Read existing Release body from file instead of GitHub")
    parser.add_argument("--dry-run", action="store_true", help="Print merged Release body without editing GitHub")
    args = parser.parse_args()

    if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", args.repo):
        raise ReleaseNotesError("Expected repository in owner/name form")
    if not re.fullmatch(r"v[^/\s]+-lts-[^/\s]+", args.tag):
        raise ReleaseNotesError("Expected v*-lts-* tag")

    plugins, transports, platforms, arches = load_bundles(args.bundle, args.tag)
    pat_block = render_pat_section(
        repo=args.repo,
        tag=args.tag,
        image=args.image,
        plugins=plugins,
        transports=transports,
        platforms=platforms,
        arches=arches,
    )

    if args.body_file is not None:
        existing_body = args.body_file.read_text(encoding="utf-8")
    else:
        existing_body = run_gh(
            "release", "view", args.tag, "--repo", args.repo, "--json", "body", "--jq", ".body"
        )

    updated_body = merge_pat_section(existing_body, pat_block)

    if args.dry_run:
        print(updated_body, end="")
        return

    if updated_body == existing_body.replace("\r\n", "\n").replace("\r", "\n").rstrip() + "\n":
        print(f"Release notes for {args.tag} already include the current PAT provider section.")
        return

    with tempfile.NamedTemporaryFile("w", encoding="utf-8", suffix=".md", delete=False) as tmp:
        tmp.write(updated_body)
        tmp_path = Path(tmp.name)
    try:
        run_gh("release", "edit", args.tag, "--repo", args.repo, "--notes-file", str(tmp_path))
    finally:
        tmp_path.unlink(missing_ok=True)
    print(f"Updated PAT provider section in release notes for {args.tag}.")


if __name__ == "__main__":
    try:
        main()
    except (ReleaseNotesError, OSError, ValueError) as exc:
        raise SystemExit(str(exc)) from exc
