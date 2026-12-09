#!/usr/bin/env bash
# precheck: the static checks of make test and CI, limited to what the
# branch changed,
# in one to three minutes and without the Go test suite (the route-table
# test is its only go test). It exists so that a
# budget, import-grouping, i18n, translation-hash or route-table failure is
# found before the push instead of one CI round (15-60 min) later.
#
# The base is the merge base with the first of $PRECHECK_BASE, github/master,
# upstream/master, origin/master that exists. Only the files changed since it
# choose which checks run; scripts/check_architecture.sh and the time policy
# always run, since a budget can move without its file changing.
#
# It checks the files of the checkout it runs in, against HEAD's merge base.
# Exit 0 all passed (or skipped for a missing tool), 1 a check failed, 2
# nothing was checked (no master ref to compare with).
#
# PRECHECK_TEST_WRAPPER prefixes the one go test it runs (the route-table
# test), for machines that queue tests through a shared slot.
# PRECHECK_DRY_RUN=1 prints the checks it would run and runs none.
# scripts/githooks/pre-push runs this; `git push --no-verify` or
# GPUWORKS_SKIP_PRECHECK=1 skips it.
set -uo pipefail

root=$(git rev-parse --show-toplevel) || exit 2
cd "$root" || exit 2

base=""
for ref in ${PRECHECK_BASE:-} github/master upstream/master origin/master; do
  if git rev-parse --verify -q "$ref^{commit}" >/dev/null 2>&1; then
    base=$(git merge-base HEAD "$ref" 2>/dev/null) && [ -n "$base" ] && break
    base=""
  fi
done
if [ -z "$base" ]; then
  echo "precheck: no merge base with master (set PRECHECK_BASE); nothing checked" >&2
  exit 2
fi

changed=$(git diff --name-only --no-renames "$base" HEAD)
# A here-string, not a pipe: under pipefail grep -q closing a long pipe
# early would read as "no match" and skip the check.
has() { grep -qE "$1" <<<"$changed"; }

failed=()
# step NAME CMD...: CMD exit 0 passes, anything else fails.
# step --may-skip NAME CMD...: the same, but exit 3 is a skip (a tool this
# machine lacks; CI runs the check). Only steps marked so can skip.
step() {
  local may_skip=""
  if [ "$1" = --may-skip ]; then may_skip=1; shift; fi
  local name=$1; shift
  if [ -n "${PRECHECK_DRY_RUN:-}" ]; then
    echo "  would run $name"
    return
  fi
  local t0=$SECONDS rc=0
  "$@" >"$log" 2>&1 || rc=$?
  if [ "$rc" -eq 0 ]; then
    printf '  ok    %-22s %3ds\n' "$name" $((SECONDS - t0))
  elif [ "$rc" -eq 3 ] && [ -n "$may_skip" ]; then
    printf '  skip  %-22s %s\n' "$name" "$(head -1 "$log")"
  else
    printf '  FAIL  %-22s %3ds\n' "$name" $((SECONDS - t0))
    sed 's/^/        /' "$log" | tail -40
    failed+=("$name")
  fi
}
log=$(mktemp)
trap 'rm -f "$log"' EXIT

echo "precheck against $(git rev-parse --short "$base") ($(printf '%s\n' "$changed" | grep -c .) files changed)"

step time-policy ./scripts/check_time_policy.sh
step architecture env GPUWORKS_ARCH_BASELINE="$base" ./scripts/check_architecture.sh

go_files=$(printf '%s\n' "$changed" | grep -E '\.go$' | while read -r f; do [ -f "$f" ] && echo "$f"; done)
if [ -n "$go_files" ]; then
  # gofmt and goimports grouping (.golangci.yml local-prefixes) on the
  # changed files only; vet on their packages with the CI tags.
  gofmt_check() { out=$(gofmt -l $go_files); [ -z "$out" ] || { echo "gofmt needed:"; echo "$out"; return 1; }; }
  step gofmt gofmt_check
  goimports_check() {
    local gi
    gi=$(command -v goimports || echo "$(go env GOPATH)/bin/goimports")
    if [ ! -x "$gi" ]; then echo "goimports not installed (go install golang.org/x/tools/cmd/goimports@latest)"; return 3; fi
    out=$("$gi" -local gpuworks.ai/gpuworks -l $go_files)
    [ -z "$out" ] || { echo "goimports -local gpuworks.ai/gpuworks needed:"; echo "$out"; return 1; }
  }
  step --may-skip goimports goimports_check
  pkgs=$(printf '%s\n' $go_files | grep -vE '^(test/l[234]|build/|pkg/extapi/)' | xargs -n1 dirname | sort -u | sed 's|^|./|')
  if [ -n "$pkgs" ]; then
    step vet env CGO_ENABLED=0 go vet -tags tenantguard $pkgs
  fi
  if has '^test/l[234]/'; then
    step vet-tagged env CGO_ENABLED=0 go vet -tags 'multiproc docker' ./test/l2/... ./test/l3/...
  fi
fi

if has '^internal/server/api/'; then
  step api-conventions env CGO_ENABLED=0 go run ./scripts/apiconv
fi
if has '^(internal/server/(api|aihelper)/|docs/reference/api\.md|docs-en/reference/api\.md)'; then
  # The route table, its English page and apidocs_gen.go are derived
  # together (make api-docs); this is the test that finds them out of step.
  step route-docs env CGO_ENABLED=0 ${PRECHECK_TEST_WRAPPER:-} go test -count=1 -run '^TestRouteDoc' ./internal/server/aihelper
fi
if has '^ui/'; then
  step ui-architecture ./scripts/check_ui_architecture.sh
  step i18n node scripts/i18n-check.mjs
fi
if has '^(docs/|docs-en/|README|CONTEXT\.md|CLAUDE\.md)'; then
  step doc-links env CGO_ENABLED=0 go run ./scripts/doclinks
  step translations python3 -B docs-site/check_translations.py
fi
if has '^(\.github/|\.gitlab-ci\.yml|ci/|scripts/(check_ci_yaml|go_test_shard|ci_seed_dind_images|ci_change_scope|test_ci_|test_githooks_|githooks/))'; then
  step ci-yaml make -s check-ci-yaml
fi
step diff-check git diff --check "$base" HEAD

if [ ${#failed[@]} -gt 0 ]; then
  echo "precheck: ${#failed[@]} failed: ${failed[*]}"
  exit 1
fi
echo "precheck: ok"
