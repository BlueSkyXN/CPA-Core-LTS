#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
GENERATOR="$ROOT_DIR/scripts/generate-lts-release-notes.sh"

fail() {
  printf 'release notes generator test failed: %s\n' "$*" >&2
  exit 1
}

assert_contains() {
  local file="$1"
  local expected="$2"
  if ! grep -Fq -- "$expected" "$file"; then
    printf 'expected %s to contain: %s\n' "$file" "$expected" >&2
    sed -n '1,160p' "$file" >&2
    exit 1
  fi
}

assert_not_contains() {
  local file="$1"
  local unexpected="$2"
  if grep -Fq -- "$unexpected" "$file"; then
    printf 'expected %s not to contain: %s\n' "$file" "$unexpected" >&2
    sed -n '1,160p' "$file" >&2
    exit 1
  fi
}

assert_equals() {
  local file="$1"
  local expected="$2"
  local actual
  actual="$(cat "$file")"
  if [[ "$actual" != "$expected" ]]; then
    printf 'expected %s to equal %q, got %q\n' "$file" "$expected" "$actual" >&2
    exit 1
  fi
}

expect_failure() {
  local expected="$1"
  local tag="$2"
  local stdout_file="$FIXTURE_DIR/stdout"
  local stderr_file="$FIXTURE_DIR/stderr"

  if PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" \
    bash "$FIXTURE_DIR/repo/scripts/generate-lts-release-notes.sh" \
      --tag "$tag" >"$stdout_file" 2>"$stderr_file"; then
    fail "$tag unexpectedly succeeded"
  fi
  assert_contains "$stderr_file" "$expected"
}

# The generator changes directory to its own checkout. The workflow must write
# metadata into the product workspace, not the nested tooling checkout.
assert_contains "$ROOT_DIR/.github/workflows/release.yaml" '--notes-file "$GITHUB_WORKSPACE/release-notes.md"'
assert_contains "$ROOT_DIR/.github/workflows/release.yaml" '--title-file "$GITHUB_WORKSPACE/release-title.txt"'
assert_contains "$ROOT_DIR/.github/workflows/pat-provider-delivery.yml" 'update-pat-release-notes.py'
assert_contains "$ROOT_DIR/.github/release.yml" 'title: 变更记录'

FIXTURE_DIR=$(mktemp -d)
trap 'rm -rf "$FIXTURE_DIR"' EXIT
MOCK_BIN="$FIXTURE_DIR/bin"
GH_MOCK_LOG="$FIXTURE_DIR/gh.log"
mkdir -p "$FIXTURE_DIR/repo/scripts" "$MOCK_BIN"
cp "$GENERATOR" "$FIXTURE_DIR/repo/scripts/"

cat >"$MOCK_BIN/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${GH_MOCK_LOG:?}"
if [[ "${1:-}" == "api" ]]; then
  if [[ "${GH_MOCK_FAIL:-false}" == "true" ]]; then
    exit 1
  fi
  if [[ "${GH_MOCK_MODE:-single}" == "categorized" ]]; then
    cat <<'NOTES'
## What's Changed
### 新增功能
* feat(runtime): add quota check by @maintainer in https://example.invalid/pull/2
### 问题修复
* fix(runtime): keep the final behavior by @maintainer in https://example.invalid/pull/1

## New Contributors
* @contributor made their first contribution in https://example.invalid/pull/2

**Full Changelog**: https://example.invalid/compare
NOTES
    exit 0
  fi
  cat <<'NOTES'
## What's Changed
### 变更记录
* fix(runtime): keep the final behavior by @maintainer in https://example.invalid/pull/1

**Full Changelog**: https://example.invalid/compare
NOTES
  exit 0
fi
exit 1
EOF
chmod +x "$MOCK_BIN/gh"

cd "$FIXTURE_DIR/repo"
git init -q
git config user.name fixture
git config user.email fixture@example.invalid

printf 'base\n' >fixture.txt
git add fixture.txt
git commit -qm base
git tag -a v1-lts-0.0.1 \
  -m 'Core LTS: base release' \
  -m 'Companion-Panel: v1-lts-0.0.1'

printf 'upstream\n' >>fixture.txt
git commit -qam upstream
git tag -a v7.99.0 -m 'upstream v7.99.0'

printf 'release\n' >>fixture.txt
git commit -qam release
git tag -a v1-lts-0.0.2 \
  -m 'Core LTS: explicit summary survives release ordering' \
  -m 'Companion-Panel: v1-lts-0.0.2'

output_file="$FIXTURE_DIR/release-notes.md"
title_file="$FIXTURE_DIR/release-title.txt"
PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" \
  bash scripts/generate-lts-release-notes.sh \
    --tag v1-lts-0.0.2 \
    --notes-file "$output_file" \
    --title-file "$title_file"

# Release title is bare version tag; subject becomes top lead subtitle.
assert_equals "$title_file" 'v1-lts-0.0.2'
assert_contains "$output_file" '> Core LTS: explicit summary survives release ordering'
assert_not_contains "$output_file" '## 摘要'
assert_not_contains "$output_file" '## 本版要点'
assert_contains "$output_file" '| 配套 CPA-Panel-LTS | [`v1-lts-0.0.2`](https://github.com/BlueSkyXN/CPA-Panel-LTS/releases/tag/v1-lts-0.0.2) |'
assert_contains "$output_file" '| 上游 CLIProxyAPI 基线 | [`v7.99.0`](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v7.99.0) |'
assert_contains "$output_file" '| Core Docker 镜像 | `ghcr.io/blueskyxn/cpa-core-lts:v1-lts-0.0.2` |'
assert_contains "$output_file" '<!-- sky-cpa-core-lts-pat-providers:start -->'
assert_contains "$output_file" '<!-- sky-cpa-core-lts-pat-providers:end -->'
assert_contains "$output_file" '## 变更明细'
assert_contains "$output_file" '**完整变更**: https://example.invalid/compare'
assert_not_contains "$output_file" '## What'"'"'s Changed'
assert_not_contains "$output_file" '**Full Changelog**:'
# Single catch-all subheading is flattened.
assert_not_contains "$output_file" '### 变更记录'
assert_contains "$output_file" '<details>'
assert_contains "$output_file" '<summary>下载包与校验说明</summary>'
assert_contains "$output_file" 'sky-cpa-core-lts_<version>_linux_<arch>.tar.gz'
assert_contains "$output_file" 'sky-cpa-core-lts_<version>_linux_<arch>_no-plugin.tar.gz'
assert_contains "$output_file" 'checksums.txt'
assert_not_contains "$output_file" 'CLIProxyAPI_<version>_'
assert_contains "$GH_MOCK_LOG" 'previous_tag_name=v1-lts-0.0.1'
assert_not_contains "$GH_MOCK_LOG" 'previous_tag_name=v7.99.0'

# Structured annotated tag body using git-safe labels (works without --cleanup=verbatim)
# plus multi-category PR notes and explicit Upstream-Baseline override.
printf 'structured\n' >>fixture.txt
git commit -qam structured
git tag -a v1-lts-0.0.8 \
  -m '新增配额查询并移除旧模型别名' \
  -m $'升级须知：\n- 移除 legacy-alias，请客户端改选可用模型。\n\n本版变化：\n- **新增**：支持标准只读配额查询。' \
  -m $'Companion-Panel: v1-lts-0.0.8\nUpstream-Baseline: v8.1.32'

structured_file="$FIXTURE_DIR/release-notes-structured.md"
structured_title="$FIXTURE_DIR/release-title-structured.txt"
PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" GH_MOCK_MODE=categorized \
  bash scripts/generate-lts-release-notes.sh \
    --tag v1-lts-0.0.8 \
    --notes-file "$structured_file" \
    --title-file "$structured_title"

assert_equals "$structured_title" 'v1-lts-0.0.8'
assert_contains "$structured_file" '> 新增配额查询并移除旧模型别名'
assert_contains "$structured_file" '## 升级须知'
assert_contains "$structured_file" '- 移除 legacy-alias，请客户端改选可用模型。'
assert_contains "$structured_file" '## 本版变化'
assert_not_contains "$structured_file" '## 本版说明'
assert_not_contains "$structured_file" 'Companion-Panel:'
assert_not_contains "$structured_file" 'Upstream-Baseline:'
assert_contains "$structured_file" '| 上游 CLIProxyAPI 基线 | [`v8.1.32`](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.32) |'
assert_contains "$structured_file" '### 新增功能'
assert_contains "$structured_file" '### 问题修复'
assert_contains "$structured_file" '## 新贡献者'

# Markdown '#' headings created with --cleanup=verbatim are also preserved directly.
printf 'verbatim\n' >>fixture.txt
git commit -qam verbatim
git tag -a --cleanup=verbatim v1-lts-0.0.11 \
  -m '支持直接写入 Markdown 标题的标签' \
  -m $'## 升级须知\n\n- 先升级 Core 再更新插件。' \
  -m 'Companion-Panel: v1-lts-0.0.11'

verbatim_file="$FIXTURE_DIR/release-notes-verbatim.md"
PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" \
  bash scripts/generate-lts-release-notes.sh \
    --tag v1-lts-0.0.11 \
    --notes-file "$verbatim_file"

assert_contains "$verbatim_file" '## 升级须知'
assert_contains "$verbatim_file" '- 先升级 Core 再更新插件。'
assert_not_contains "$verbatim_file" '## 本版说明'

# Plain prose body paragraphs (legacy annotated tags) are preserved under ## 本版说明.
printf 'prose\n' >>fixture.txt
git commit -qam prose
git tag -a v1-lts-0.0.9 \
  -m '修复插件实例关闭后的残留转发' \
  -m $'关闭旧插件实例时等待流转发结束。\n\n其余实例不受影响。' \
  -m 'Companion-Panel: v1-lts-0.0.9'

prose_file="$FIXTURE_DIR/release-notes-prose.md"
PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" \
  bash scripts/generate-lts-release-notes.sh \
    --tag v1-lts-0.0.9 \
    --notes-file "$prose_file"

assert_contains "$prose_file" '> 修复插件实例关闭后的残留转发'
assert_contains "$prose_file" '## 本版说明'
assert_contains "$prose_file" '关闭旧插件实例时等待流转发结束。'
assert_contains "$prose_file" '其余实例不受影响。'

# Fallback when GitHub generate-notes API is unavailable.
fallback_file="$FIXTURE_DIR/release-notes-fallback.md"
PATH="$MOCK_BIN:$PATH" GH_MOCK_LOG="$GH_MOCK_LOG" GH_MOCK_FAIL=true \
  bash scripts/generate-lts-release-notes.sh \
    --tag v1-lts-0.0.2 \
    --notes-file "$fallback_file"
assert_contains "$fallback_file" '> Core LTS: explicit summary survives release ordering'
assert_contains "$fallback_file" '## 变更明细'
assert_contains "$fallback_file" '**完整变更**: https://github.com/BlueSkyXN/CPA-Core-LTS/compare/v1-lts-0.0.1...v1-lts-0.0.2'

printf 'lightweight\n' >>fixture.txt
git commit -qam lightweight
git tag v1-lts-0.0.3
expect_failure 'must be an annotated tag' v1-lts-0.0.3

printf 'placeholder\n' >>fixture.txt
git commit -qam placeholder
git tag -a v1-lts-0.0.4 \
  -m 'CPA Core LTS v1-lts-0.0.4' \
  -m 'Companion-Panel: v1-lts-0.0.4'
expect_failure 'meaningful user-facing summary' v1-lts-0.0.4

printf 'missing companion\n' >>fixture.txt
git commit -qam missing-companion
git tag -a v1-lts-0.0.5 -m 'Core LTS: missing companion fixture'
expect_failure 'exactly one Companion-Panel' v1-lts-0.0.5

printf 'invalid companion\n' >>fixture.txt
git commit -qam invalid-companion
git tag -a v1-lts-0.0.6 \
  -m 'Core LTS: invalid companion fixture' \
  -m 'Companion-Panel: panel-latest'
expect_failure 'must match v*-lts-*' v1-lts-0.0.6

printf 'duplicate companion\n' >>fixture.txt
git commit -qam duplicate-companion
git tag -a v1-lts-0.0.7 \
  -m 'Core LTS: duplicate companion fixture' \
  -m $'Companion-Panel: v1-lts-0.0.6\nCompanion-Panel: v1-lts-0.0.7'
expect_failure 'exactly one Companion-Panel' v1-lts-0.0.7

printf 'duplicate upstream\n' >>fixture.txt
git commit -qam duplicate-upstream
git tag -a v1-lts-0.0.10 \
  -m 'Core LTS: duplicate upstream fixture' \
  -m $'Companion-Panel: v1-lts-0.0.9\nUpstream-Baseline: v8.1.31\nUpstream-Baseline: v8.1.32'
expect_failure 'at most one Upstream-Baseline' v1-lts-0.0.10

printf 'release notes generator tests passed.\n'
