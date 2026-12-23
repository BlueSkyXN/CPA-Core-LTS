#!/usr/bin/env bash
# Generate a CPA-Core-LTS Release title and body from an authoritative annotated tag.
set -euo pipefail

DEFAULT_REPO="BlueSkyXN/CPA-Core-LTS"
COMPANION_LABEL="CPA-Panel-LTS"
DEFAULT_COMPANION_REPO="BlueSkyXN/CPA-Panel-LTS"
DEFAULT_UPSTREAM_REPO="router-for-me/CLIProxyAPI"
COMPANION_TRAILER="Companion-Panel"
UPSTREAM_TRAILER="Upstream-Baseline"

usage() {
  cat <<'EOF'
Usage: scripts/generate-lts-release-notes.sh --tag v1-lts-X.Y.Z [options]

The tag must be annotated. Release title is the bare version tag (for example
v1-lts-0.2.23). The tag subject becomes the lead subtitle at the top of the
Release body, optional body paragraphs/sections are preserved, and the tag
must contain exactly one companion trailer.

Because git tag strips lines starting with '#' unless --cleanup=verbatim is
passed, plain section labels such as "升级须知：" and "本版变化：" are converted
to Markdown "##" headings automatically:

  CodeBuddy/Qoder 标准配额查询与 Codex Luna Reserve 回退

  升级须知：
  - 移除旧模型别名，请改选可用模型。

  本版变化：
  - **新增**：支持标准只读配额查询。

  Companion-Panel: v1-lts-0.2.17

Markdown "##" headings are also supported when the tag is created with
"git tag -a --cleanup=verbatim".

Optional trailer:
  Upstream-Baseline: v8.1.32  Override auto-detected upstream CLIProxyAPI tag.

Options:
  --tag TAG                   Required. Existing annotated v*-lts-* tag.
  --repo OWNER/NAME           Override the Core repository.
  --companion-repo OWNER/NAME Override the Panel repository.
  --upstream-repo OWNER/NAME  Override the upstream CLIProxyAPI repository.
  --image IMAGE               Override the Core container image name.
  --notes-file PATH           Write notes to PATH instead of stdout.
  --title-file PATH           Write the release title to PATH.
  -h, --help                  Show this help.
EOF
}

tag=""
repo="${GH_REPO:-$DEFAULT_REPO}"
companion_repo="$DEFAULT_COMPANION_REPO"
upstream_repo="$DEFAULT_UPSTREAM_REPO"
image_name=""
notes_file=""
title_file=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --tag)
      tag="${2:-}"
      shift 2
      ;;
    --repo)
      repo="${2:-}"
      shift 2
      ;;
    --companion-repo)
      companion_repo="${2:-}"
      shift 2
      ;;
    --upstream-repo)
      upstream_repo="${2:-}"
      shift 2
      ;;
    --image)
      image_name="${2:-}"
      shift 2
      ;;
    --notes-file)
      notes_file="${2:-}"
      shift 2
      ;;
    --title-file)
      title_file="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$tag" ]]; then
  echo "--tag is required" >&2
  usage >&2
  exit 2
fi

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT"

if [[ "$tag" != v*-lts-* ]]; then
  echo "Only Core LTS release tags matching v*-lts-* are supported: $tag" >&2
  exit 1
fi

tag_ref="refs/tags/${tag}"
if ! git rev-parse -q --verify "$tag_ref" >/dev/null; then
  echo "Release tag ${tag} does not exist in this checkout." >&2
  exit 1
fi
if [[ "$(git cat-file -t "$tag_ref" 2>/dev/null || true)" != "tag" ]]; then
  echo "Release tag ${tag} must be an annotated tag." >&2
  exit 1
fi

if [[ -z "$image_name" ]]; then
  image_name="ghcr.io/$(printf '%s' "$repo" | tr '[:upper:]' '[:lower:]')"
fi

previous_lts_tag() {
  local current="$1"
  local candidate
  while IFS= read -r candidate; do
    [[ -z "$candidate" || "$candidate" == "$current" ]] && continue
    if git merge-base --is-ancestor "$candidate" "$current" 2>/dev/null; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done < <(git tag --list 'v*-lts-*' --sort=-v:refname)
  return 1
}

detected_upstream_tag() {
  local current="$1"
  local candidate
  while IFS= read -r candidate; do
    [[ -z "$candidate" ]] && continue
    case "$candidate" in
      v*-lts-*) continue ;;
    esac
    printf '%s\n' "$candidate"
    return 0
  done < <(git tag --merged "$current" --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-v:refname 2>/dev/null)
  return 1
}

previous=""
if previous="$(previous_lts_tag "$tag")"; then
  :
else
  previous=""
fi

auto_upstream=""
if auto_upstream="$(detected_upstream_tag "$tag")"; then
  :
else
  auto_upstream=""
fi

tag_file="$(mktemp)"
generated_file="$(mktemp)"
notes_tmp="$(mktemp)"
trap 'rm -f "$tag_file" "$generated_file" "$notes_tmp"' EXIT

git for-each-ref --format='%(contents)' "$tag_ref" >"$tag_file"

if command -v gh >/dev/null 2>&1; then
  generate_args=(api "repos/${repo}/releases/generate-notes" -f "tag_name=${tag}")
  if [[ -n "$previous" ]]; then
    generate_args+=(-f "previous_tag_name=${previous}")
  fi
  gh "${generate_args[@]}" --jq .body >"$generated_file" 2>/dev/null || true
fi

python3 - \
  "$tag" \
  "$repo" \
  "$COMPANION_LABEL" \
  "$companion_repo" \
  "$upstream_repo" \
  "$image_name" \
  "$COMPANION_TRAILER" \
  "$UPSTREAM_TRAILER" \
  "$previous" \
  "$auto_upstream" \
  "$tag_file" \
  "$generated_file" \
  "$notes_tmp" <<'PY'
import re
import sys
from pathlib import Path

(
    tag,
    repo,
    companion_label,
    companion_repo,
    upstream_repo,
    image_name,
    companion_trailer,
    upstream_trailer,
    previous_tag,
    auto_upstream,
    tag_file,
    generated_file,
    notes_tmp,
) = sys.argv[1:]


def strip_signature(text: str) -> str:
    lines = text.replace("\r\n", "\n").replace("\r", "\n").split("\n")
    out = []
    for line in lines:
        if re.match(r"^-----BEGIN (PGP|SSH) SIGNATURE-----$", line.strip()):
            break
        out.append(line)
    return "\n".join(out)


def is_placeholder_summary(candidate: str, current_tag: str) -> bool:
    compact = re.sub(r"[\s\W_]+", "", candidate.lower(), flags=re.UNICODE)
    tag_compact = re.sub(r"[\s\W_]+", "", current_tag.lower(), flags=re.UNICODE)
    return (
        not compact
        or compact == tag_compact
        or (len(candidate) <= 48 and tag_compact in compact)
    )


def normalize_generated_notes(raw: str, repo_name: str, prev: str, current_tag: str) -> str:
    text = raw.replace("\r\n", "\n").replace("\r", "\n").strip()
    if not text:
        if prev:
            return f"## 变更明细\n\n**完整变更**: https://github.com/{repo_name}/compare/{prev}...{current_tag}"
        return f"## 变更明细\n\n**完整变更**: https://github.com/{repo_name}/commits/{current_tag}"

    lines = text.split("\n")
    normalized = []
    for line in lines:
        stripped = line.strip()
        if stripped == "## What's Changed":
            normalized.append("## 变更明细")
        elif stripped == "## New Contributors":
            normalized.append("## 新贡献者")
        elif stripped.startswith("**Full Changelog**:"):
            normalized.append(line.replace("**Full Changelog**:", "**完整变更**:", 1))
        else:
            normalized.append(line)

    # If the changes section only contains a single catch-all subheading (for
    # example when PRs carry no labels), drop the redundant subheading.
    sec_start = None
    for idx, line in enumerate(normalized):
        if line.strip() == "## 变更明细":
            sec_start = idx
            break
    if sec_start is not None:
        sec_end = len(normalized)
        for idx in range(sec_start + 1, len(normalized)):
            s = normalized[idx].strip()
            if s.startswith("## ") or s.startswith("**完整变更**:"):
                sec_end = idx
                break
        subheadings = [
            (idx, normalized[idx].strip())
            for idx in range(sec_start + 1, sec_end)
            if normalized[idx].strip().startswith("### ")
        ]
        if len(subheadings) == 1 and subheadings[0][1] in ("### 变更记录", "### Other Changes"):
            del normalized[subheadings[0][0]]

    # Ensure a blank line after markdown headings and collapse repeated blanks.
    spaced = []
    for idx, line in enumerate(normalized):
        spaced.append(line)
        if re.match(r"^#{2,3}\s+\S", line.strip()):
            next_line = normalized[idx + 1] if idx + 1 < len(normalized) else ""
            if next_line.strip():
                spaced.append("")

    cleaned = []
    blank_run = 0
    for line in spaced:
        if line.strip() == "":
            blank_run += 1
            if blank_run <= 1:
                cleaned.append("")
        else:
            blank_run = 0
            cleaned.append(line)
    return "\n".join(cleaned).strip()


KNOWN_SECTION_LABELS = {
    "升级须知": "升级须知",
    "升级注意": "升级须知",
    "破坏性变更": "破坏性变更",
    "本版变化": "本版变化",
    "本版说明": "本版说明",
    "upgrade notes": "Upgrade Notes",
    "breaking changes": "Breaking Changes",
    "highlights": "Highlights",
    "changes": "Changes",
}


def format_tag_body(lines: list[str]) -> str:
    # Convert standalone git-safe section labels ("升级须知：" / "本版变化:") into
    # "##" headings so maintainers do not need --cleanup=verbatim to avoid git
    # stripping '#' lines.
    converted = []
    for line in lines:
        stripped = line.strip()
        m_label = re.fullmatch(r"([^#:\uff1a]+?)[：:]", stripped)
        if m_label:
            key = m_label.group(1).strip().lower()
            if key in KNOWN_SECTION_LABELS:
                if converted and converted[-1] != "":
                    converted.append("")
                converted.append(f"## {KNOWN_SECTION_LABELS[key]}")
                converted.append("")
                continue
        converted.append(line.rstrip())

    while converted and not converted[0].strip():
        converted.pop(0)
    while converted and not converted[-1].strip():
        converted.pop()

    collapsed = []
    blank_run = 0
    for line in converted:
        if not line.strip():
            blank_run += 1
            if blank_run <= 1:
                collapsed.append("")
        else:
            blank_run = 0
            collapsed.append(line)
    return "\n".join(collapsed).strip()


raw_tag = strip_signature(Path(tag_file).read_text(encoding="utf-8"))
all_lines = raw_tag.split("\n")

companion_re = re.compile(rf"^{re.escape(companion_trailer)}:\s*(.*?)\s*$")
upstream_re = re.compile(rf"^{re.escape(upstream_trailer)}:\s*(.*?)\s*$")

companion_values = []
upstream_values = []
content_lines = []
for line in all_lines:
    m_comp = companion_re.match(line)
    if m_comp:
        if m_comp.group(1):
            companion_values.append(m_comp.group(1))
        else:
            companion_values.append("")
        continue
    m_up = upstream_re.match(line)
    if m_up:
        upstream_values.append(m_up.group(1))
        continue
    content_lines.append(line)

# Extract subject (first non-empty content line) and optional body lines.
subject_idx = next((i for i, line in enumerate(content_lines) if line.strip()), None)
summary = content_lines[subject_idx].strip() if subject_idx is not None else ""
body_lines = content_lines[subject_idx + 1 :] if subject_idx is not None else []

if is_placeholder_summary(summary, tag):
    sys.stderr.write(f"Release tag {tag} must contain a meaningful user-facing summary.\n")
    raise SystemExit(1)

if len(companion_values) != 1:
    sys.stderr.write(
        f"Release tag {tag} must contain exactly one {companion_trailer}: v*-lts-* trailer.\n"
    )
    raise SystemExit(1)

companion_tag = companion_values[0]
if not re.fullmatch(r"v[^/\s]+-lts-[^/\s]+", companion_tag):
    sys.stderr.write(f"{companion_trailer} value must match v*-lts-*: {companion_tag}\n")
    raise SystemExit(1)

if len(upstream_values) > 1:
    sys.stderr.write(f"Release tag {tag} must contain at most one {upstream_trailer} trailer.\n")
    raise SystemExit(1)

if upstream_values:
    upstream_baseline = upstream_values[0].strip()
    if not upstream_baseline:
        sys.stderr.write(f"{upstream_trailer} trailer must not be empty.\n")
        raise SystemExit(1)
else:
    upstream_baseline = auto_upstream.strip()

body_text = format_tag_body(body_lines)

sections = []

# Lead subtitle directly under the bare version release title.
sections.append(f"> {summary}")

if body_text:
    first_body_line = body_text.split("\n", 1)[0].lstrip()
    if re.match(r"^#{2,3}\s+\S", first_body_line):
        sections.append(body_text)
    else:
        sections.append(f"## 本版说明\n\n{body_text}")

# Companion versions & container image table.
compat_rows = [
    f"| 配套 {companion_label} | [`{companion_tag}`](https://github.com/{companion_repo}/releases/tag/{companion_tag}) |"
]
if upstream_baseline:
    if re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:[.-][0-9A-Za-z.-]+)?", upstream_baseline):
        upstream_cell = f"[`{upstream_baseline}`](https://github.com/{upstream_repo}/releases/tag/{upstream_baseline})"
    else:
        upstream_cell = f"`{upstream_baseline}`"
    compat_rows.append(f"| 上游 CLIProxyAPI 基线 | {upstream_cell} |")
compat_rows.append(f"| Core Docker 镜像 | `{image_name}:{tag}` |")

compat_block = (
    "## 配套版本与镜像\n\n"
    "| 项目 | 版本 / 地址 |\n"
    "| --- | --- |\n"
    + "\n".join(compat_rows)
)
sections.append(compat_block)

# Placeholder filled automatically when pat-provider-delivery publishes plugin bundles.
sections.append(
    "<!-- sky-cpa-core-lts-pat-providers:start -->\n"
    "<!-- sky-cpa-core-lts-pat-providers:end -->"
)

raw_generated = Path(generated_file).read_text(encoding="utf-8") if Path(generated_file).is_file() else ""
sections.append(normalize_generated_notes(raw_generated, repo, previous_tag, tag))

assets_block = """<!-- sky-cpa-core-lts-release-assets:start -->
<details>
<summary>下载包与校验说明</summary>

Core 二进制归档统一命名为 `sky-cpa-core-lts_<version>_<os>_<arch>`（`<version>` 不含前导 `v`），内含二进制名与产品横幅均为 `sky-cpa-core-lts`。

| 平台 / 变体 | 文件名模式 | 说明 |
| --- | --- | --- |
| Linux（标准版） | `sky-cpa-core-lts_<version>_linux_<arch>.tar.gz` | 支持动态库插件，GLIBC 基线 2.17 |
| Linux（便携版） | `sky-cpa-core-lts_<version>_linux_<arch>_no-plugin.tar.gz` | 静态构建，面向 musl / OpenWrt 等环境，不支持动态库插件 |
| macOS | `sky-cpa-core-lts_<version>_darwin_<arch>.tar.gz` | `amd64` / `aarch64` |
| Windows | `sky-cpa-core-lts_<version>_windows_<arch>.zip` | `amd64` / `aarch64` |
| FreeBSD | `sky-cpa-core-lts_<version>_freebsd_<arch>[_no-plugin].tar.gz` | `amd64` 支持插件；`aarch64_no-plugin` 关闭 CGO |
| 校验文件 | `checksums.txt` | Core 归档 SHA-256 校验和 |

校验示例：`sha256sum -c checksums.txt --ignore-missing`

</details>
<!-- sky-cpa-core-lts-release-assets:end -->"""
sections.append(assets_block)

Path(notes_tmp).write_text("\n\n".join(sections) + "\n", encoding="utf-8")
PY

title="${tag}"

if [[ -n "$title_file" ]]; then
  printf '%s\n' "$title" >"$title_file"
fi
if [[ -n "$notes_file" ]]; then
  cat "$notes_tmp" >"$notes_file"
else
  cat "$notes_tmp"
fi
