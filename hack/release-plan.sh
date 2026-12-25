#!/usr/bin/env bash
# Decides which releases are due (run by .github/workflows/release-weekly.yaml):
# what changed on <ref> since the latest stable app tag (vX.Y.Z) and the latest
# stable chart tag (chart-vA.B.C). Prints, in $GITHUB_OUTPUT format:
#
#   app=none|patch|minor
#   chart=none|patch|minor
#
#   hack/release-plan.sh [ref]   (default HEAD; needs the tags)
#
# app    none   nothing the image is built from changed: go.mod, go.sum,
#               Dockerfile, api/, cmd/, internal/ (tests and testdata excluded)
#        minor  a Kubernetes library moved: the k8s.io/* or
#               sigs.k8s.io/controller-runtime lines of go.mod differ
#        patch  anything else among those files
# chart  minor  the CRDs (production/smb-mount-healer/templates/crds/) changed
#        patch  the app is released in the same run, or the chart changed:
#               a file other than Chart.yaml, or Chart.yaml apart from the
#               fields a release stamps (version, appVersion,
#               artifacthub.io/prerelease, artifacthub.io/images,
#               artifacthub.io/changes; hack/stamp-chart.sh). Renovate's
#               appVersion bump on main alone is no chart change.
#        none   otherwise
#
# Without a stable tag yet, the release is due (patch). A summary of why goes
# to stderr.
set -euo pipefail

cd "$(dirname "$0")/.."

ref=${1:-HEAD}
chart=production/smb-mount-healer

latest_stable() {
  git -c versionsort.suffix=- tag -l "$1[0-9]*" --sort=-v:refname |
    grep -E "^$1[0-9]+\.[0-9]+\.[0-9]+$" | head -1 || true
}

# The Kubernetes library requirements of go.mod at a ref (module version).
k8s_modules() {
  git show "$1:go.mod" 2>/dev/null |
    sed -nE 's/^[[:space:]]*(require[[:space:]]+)?((k8s\.io\/[^[:space:]]+)|(sigs\.k8s\.io\/controller-runtime))[[:space:]]+(v[^[:space:]]+).*/\2 \5/p' |
    sort
}

# Chart.yaml at a ref without the fields a release stamps.
chart_meta() {
  git show "$1:${chart}/Chart.yaml" | yq 'del(.version) | del(.appVersion) |
    del(.annotations."artifacthub.io/prerelease") | del(.annotations."artifacthub.io/images") |
    del(.annotations."artifacthub.io/changes")'
}

# --- app ---
app_tag=$(latest_stable v)
if [ -z "$app_tag" ]; then
  app=patch
  echo "app: no stable release yet" >&2
else
  changed=$(git diff --name-only "$app_tag" "$ref" -- go.mod go.sum Dockerfile api cmd internal |
    grep -vE '(_test\.go$)|(/testdata/)' || true)
  if [ -z "$changed" ]; then
    app=none
  elif [ "$(k8s_modules "$app_tag")" != "$(k8s_modules "$ref")" ]; then
    app=minor
  else
    app=patch
  fi
  echo "app: ${app} (since ${app_tag})${changed:+; changed:}" >&2
  [ -n "$changed" ] && sed 's/^/  /' <<<"$changed" >&2
fi

# --- chart ---
chart_tag=$(latest_stable chart-v)
if [ -z "$chart_tag" ]; then
  chart_bump=patch
  echo "chart: no stable release yet" >&2
else
  changed=$(git diff --name-only "$chart_tag" "$ref" -- "$chart" ":(exclude)${chart}/Chart.yaml")
  if [ "$(chart_meta "$chart_tag")" != "$(chart_meta "$ref")" ]; then
    changed+=${changed:+$'\n'}"${chart}/Chart.yaml"
  fi
  if ! git diff --quiet "$chart_tag" "$ref" -- "${chart}/templates/crds"; then
    chart_bump=minor
  elif [ "$app" != none ] || [ -n "$changed" ]; then
    chart_bump=patch
  else
    chart_bump=none
  fi
  echo "chart: ${chart_bump} (since ${chart_tag}$([ "$app" != none ] && echo ", new app release"))${changed:+; changed:}" >&2
  [ -n "$changed" ] && sed 's/^/  /' <<<"$changed" >&2
fi

echo "app=${app}"
echo "chart=${chart_bump}"
