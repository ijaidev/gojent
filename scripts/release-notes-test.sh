#!/usr/bin/env bash
# Tests for scripts/release-notes.sh. These stay dependency-free so CI can run
# them on a bare runner.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
script="$root/scripts/release-notes.sh"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

passed=0
failed=0

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    failed=$((failed + 1))
}

run_ok() {
    local name=$1 expected=$2
    shift 2
    local status=0
    "$@" >"$tmp/out" 2>"$tmp/err" || status=$?
    if [ "$status" -ne 0 ]; then
        fail "$name: exit $status, want 0"
        sed 's/^/  /' "$tmp/err" >&2
        return
    fi
    if diff -u "$expected" "$tmp/out" >&2; then
        passed=$((passed + 1))
    else
        fail "$name: output mismatch"
    fi
}

run_fail() {
    local name=$1 want_status=$2 want_message=$3
    shift 3
    local status=0
    "$@" >"$tmp/out" 2>"$tmp/err" || status=$?
    if [ "$status" -ne "$want_status" ]; then
        fail "$name: exit $status, want $want_status"
        sed 's/^/  /' "$tmp/err" >&2
        return
    fi
    if ! grep -Fq "$want_message" "$tmp/err"; then
        fail "$name: stderr missing: $want_message"
        sed 's/^/  /' "$tmp/err" >&2
        return
    fi
    passed=$((passed + 1))
}

if bash -n "$script"; then
    passed=$((passed + 1))
else
    fail "syntax check"
fi

changelog="$tmp/CHANGELOG.md"
cat >"$changelog" <<'EOF'
# Changelog

## [Unreleased]

- Pending work.

## [0.2.0] - 2026-11-01

### Added

- A new thing.

### Fixed

- A bug.

## [0.1.0] - 2026-10-30

- Initial release.

[Unreleased]: https://example.test/compare/v0.1.0...HEAD
[0.2.0]: https://example.test/releases/tag/v0.2.0
[0.1.0]: https://example.test/releases/tag/v0.1.0
EOF

cat >"$tmp/expected-0.2.0" <<'EOF'
### Added

- A new thing.

### Fixed

- A bug.
EOF

cat >"$tmp/expected-0.1.0" <<'EOF'
- Initial release.
EOF

run_ok "middle section, exact output" "$tmp/expected-0.2.0" \
    "$script" v0.2.0 "$changelog"
run_ok "last section stops before link refs" "$tmp/expected-0.1.0" \
    "$script" v0.1.0 "$changelog"

cat >"$tmp/empty.md" <<'EOF'
# Changelog

## [0.2.0] - 2026-11-01

## [0.1.0] - 2026-10-30

- Initial release.
EOF

run_fail "missing version is rejected" 1 "no section for 9.9.9" \
    "$script" v9.9.9 "$changelog"
run_fail "empty section is rejected" 1 "section for 0.2.0 is empty" \
    "$script" v0.2.0 "$tmp/empty.md"
run_fail "missing changelog is rejected" 1 "changelog not found" \
    "$script" v0.2.0 "$tmp/missing.md"
run_fail "tag without v is rejected" 1 "expected a tag like v1.2.3 or module/v1.2.3" \
    "$script" 0.2.0 "$changelog"
run_fail "bare v tag is rejected" 1 "expected a tag like v1.2.3 or module/v1.2.3" \
    "$script" v "$changelog"
run_fail "module tag without v is rejected" 1 "expected a tag like v1.2.3 or module/v1.2.3" \
    "$script" mcp/0.2.0 "$changelog"
run_fail "module bare v tag is rejected" 1 "expected a tag like v1.2.3 or module/v1.2.3" \
    "$script" mcp/v "$changelog"
run_fail "empty tag is rejected" 1 "expected a tag like v1.2.3 or module/v1.2.3" \
    "$script" "" "$changelog"
run_fail "missing argument prints usage" 2 "usage: release-notes.sh" \
    "$script"

run_ok "module tag with explicit changelog" "$tmp/expected-0.2.0" \
    "$script" mcp/v0.2.0 "$changelog"

mkdir -p "$tmp/mcp"
cp "$changelog" "$tmp/mcp/CHANGELOG.md"
run_ok "module tag defaults to its changelog" "$tmp/expected-0.2.0" \
    bash -c 'cd "$1" && "$2" "$3"' bash "$tmp" "$script" mcp/v0.2.0

mkdir -p "$tmp/providers/openai"
cp "$changelog" "$tmp/providers/openai/CHANGELOG.md"
run_ok "nested module tag defaults to its changelog" "$tmp/expected-0.2.0" \
    bash -c 'cd "$1" && "$2" "$3"' bash "$tmp" "$script" providers/openai/v0.2.0

spaced="$tmp/change log.md"
printf '# Changelog\n\n## [0.1.0] - 2026-10-30\n\n- Initial release.\n' >"$spaced"
run_ok "path containing spaces" "$tmp/expected-0.1.0" \
    "$script" v0.1.0 "$spaced"

eof="$tmp/eof.md"
printf '# Changelog\n\n## [0.2.0] - 2026-11-01\n\n### Added\n\n- Last line.' >"$eof"
printf '### Added\n\n- Last line.\n' >"$tmp/expected-eof"
run_ok "section at EOF without final newline" "$tmp/expected-eof" \
    "$script" v0.2.0 "$eof"

fenced="$tmp/fenced.md"
cat >"$fenced" <<'EOF'
# Changelog

## [0.3.0] - 2026-12-09

### Added

- Example changelog format:

```markdown
## [0.0.1] - 2026-01-01

[0.0.1]: https://example.test/releases/tag/v0.0.1
```

### Migration

- Keep this trailing section.

## [0.2.0] - 2026-11-01

- Previous release.
EOF

cat >"$tmp/expected-fenced" <<'EOF'
### Added

- Example changelog format:

```markdown
## [0.0.1] - 2026-01-01

[0.0.1]: https://example.test/releases/tag/v0.0.1
```

### Migration

- Keep this trailing section.
EOF

run_ok "fenced headings and link refs do not truncate section" "$tmp/expected-fenced" \
    "$script" v0.3.0 "$fenced"

nested_fenced="$tmp/nested-fenced.md"
cat >"$nested_fenced" <<'EOF'
# Changelog

## [0.4.0] - 2026-12-09

### Added

- Nested fence example:

````markdown
```go
fmt.Println("hi")
```
## [0.0.1] - 2026-01-01
````

### Migration

- Still inside 0.4.0.

## [0.3.0] - 2026-12-08

- Older release that must not be copied.
EOF

cat >"$tmp/expected-nested-fenced" <<'EOF'
### Added

- Nested fence example:

````markdown
```go
fmt.Println("hi")
```
## [0.0.1] - 2026-01-01
````

### Migration

- Still inside 0.4.0.
EOF

run_ok "four-backtick block containing triple-backticks stops at next section" "$tmp/expected-nested-fenced" \
    "$script" v0.4.0 "$nested_fenced"

crlf_fenced="$tmp/crlf-fenced.md"
awk '{ printf "%s\r\n", $0 }' "$nested_fenced" >"$crlf_fenced"
run_ok "CRLF fenced block stops at next section" "$tmp/expected-nested-fenced" \
    "$script" v0.4.0 "$crlf_fenced"

if [ "$failed" -ne 0 ]; then
    printf '\n%d passed, %d failed\n' "$passed" "$failed" >&2
    exit 1
fi

printf 'release-notes tests: %d passed\n' "$passed"
