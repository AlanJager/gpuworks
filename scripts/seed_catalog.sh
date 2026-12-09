#!/bin/sh
# Run from the module root. "manifest" writes the canonical CI artifact for
# the inference catalog, "images" the stamped image catalog seed; builds and
# tests hold private copies of both for their entire compiler invocation.
set -eu

seed_dir=internal/server/inferencecatalog/seed
# The checked-in image catalog seed is unstamped (catalog_version
# "unstamped", no sha256); every build through this script embeds it stamped
# for the date of the newest commit that changed it (ADR 0040).
image_seed=internal/server/imagecatalog/catalog-seed.json
go=${GO:-go}

# last_change PATH VARIABLE prints the author time of the newest commit that
# touched PATH, or the value of the environment variable VARIABLE when set.
last_change() {
  path=$1
  override=$2
  eval "value=\${$override:-}"
  if [ -n "$value" ]; then
    printf '%s\n' "$value"
    return
  fi
  if ! git rev-parse --git-dir >/dev/null 2>&1; then
    if [ -e .git ]; then
      echo "cannot read Git history for $path; set $override" >&2
      return 1
    fi
    # An unpublished source archive has no commit timestamp.
    return 0
  fi
  revision=$(git log -1 --format=%H -- "$path") || return 1
  if [ -z "$revision" ]; then
    echo "no commit found for $path; set $override" >&2
    return 1
  fi
  shallow=$(git rev-parse --git-path shallow) || return 1
  if [ -s "$shallow" ] && grep -Fxq "$revision" "$shallow"; then
    echo "$path history ends at a shallow boundary; deepen the checkout or set $override" >&2
    return 1
  fi
  # Rebases and backports can change the committer date of the same edit.
  git show -s --format=%aI "$revision"
}

generate() {
  timestamp=$(last_change "$seed_dir/catalog" SEED_CATALOG_PUBLISHED_AT) || return 1
  CGO_ENABLED=0 GOOS= GOARCH= "$go" run ./cmd/gpuworks-pack-catalog seed-manifest --published-at "$timestamp"
}

images() {
  timestamp=$(last_change "$image_seed" SEED_IMAGE_CATALOG_PUBLISHED_AT) || return 1
  if [ -z "$timestamp" ]; then
    # Unpublished source archive: the binary names the seed as a development
    # catalog, and gpuworks-dist refuses to publish it.
    cat "$image_seed"
    return
  fi
  CGO_ENABLED=0 GOOS='' GOARCH='' "$go" run ./cmd/gpuworks-image-manifest -stamp "$image_seed" -date "$timestamp"
}

# stage_input LABEL GENERATOR VARIABLE TARGET copies the file VARIABLE names
# to TARGET, or runs GENERATOR when VARIABLE is unset.
stage_input() {
  label=$1
  generator=$2
  variable=$3
  target=$4
  eval "provided=\${$variable:-}"
  if [ -n "$provided" ]; then
    source_name="$variable=$provided"
    if [ ! -f "$provided" ] || [ ! -r "$provided" ]; then
      echo "$source_name must name a readable file" >&2
      exit 1
    fi
    cp "$provided" "$target"
  else
    source_name="the $label generator"
    "$generator" > "$target"
  fi
  if [ ! -s "$target" ]; then
    echo "empty $label from $source_name" >&2
    exit 1
  fi
}

case "$1" in
  manifest)
    generate
    exit
    ;;
  images)
    images
    exit
    ;;
esac

mkdir -p bin
stage=$(mktemp -d bin/seed-catalog.XXXXXX)
trap 'rm -rf "$stage"' EXIT
stage_input "seed manifest" generate SEED_CATALOG_MANIFEST "$stage/manifest.yaml"
stage_input "image catalog seed" images SEED_IMAGE_CATALOG "$stage/catalog-seed.json"
# The child may change directories. The compiler overlay itself uses paths
# relative to the module root; the substitutions below are controlled names.
export SEED_CATALOG_MANIFEST="$PWD/$stage/manifest.yaml"
export SEED_IMAGE_CATALOG="$PWD/$stage/catalog-seed.json"
case "$1" in
  build|test)
    action=$1
    shift
    printf '{"Replace":{"%s/release-manifest.yaml":"%s/manifest.yaml","%s":"%s/catalog-seed.json"}}\n' \
      "$seed_dir" "$stage" "$image_seed" "$stage" > "$stage/overlay.json"
    "$go" "$action" -overlay="$stage/overlay.json" "$@"
    ;;
  *) "$@" ;;
esac
