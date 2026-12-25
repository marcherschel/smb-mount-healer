#!/usr/bin/env bash
# Scenario test for hack/release-plan.sh (run by the lint job):
#
#   hack/release-plan_test.sh
#
# Builds a throw-away repository with a released app (v0.1.0) and chart
# (chart-v0.1.0, a stamped release commit as release-chart.yaml makes it),
# then checks the decision for each kind of change on top of it.
set -euo pipefail

cd "$(dirname "$0")/.."
src=$PWD
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail=0

git_() { git -C "$tmp" -c user.name=test -c user.email=test@example.com -c commit.gpgSign=false -c tag.gpgSign=false "$@"; }
commit() { git_ add -A && git_ commit -qm "$1"; }

mkdir -p "$tmp/hack" "$tmp/internal/health" "$tmp/production/smb-mount-healer/templates/crds"
cp hack/release-plan.sh "$tmp/hack/"
cd "$tmp"
git init -q -b main .
cat >go.mod <<'EOF'
module example.com/healer

go 1.27

require (
	github.com/onsi/gomega v1.47.0
	k8s.io/api v0.37.1
	sigs.k8s.io/controller-runtime v0.23.0
)
EOF
echo 'package health' >internal/health/step.go
echo 'FROM scratch' >Dockerfile
cat >production/smb-mount-healer/Chart.yaml <<'EOF'
apiVersion: v2
name: smb-mount-healer
version: 0.0.0-dev
appVersion: "0.1.0"
annotations:
  artifacthub.io/prerelease: "false"
  artifacthub.io/images: |
    - name: smb-mount-healer
      image: ghcr.io/marcherschel/smb-mount-healer:0.1.0
  artifacthub.io/changes: |
    - kind: added
      description: First release.
EOF
echo 'replicas: 1' >production/smb-mount-healer/values.yaml
echo 'kind: CustomResourceDefinition' >production/smb-mount-healer/templates/crds/smbmounts.yaml
commit initial
git_ tag v0.1.0
# The chart release commit, reachable only from its tag.
git_ checkout -q --detach
yq -i '.version = "0.1.0"' production/smb-mount-healer/Chart.yaml
commit "chore(chart): release 0.1.0"
git_ tag chart-v0.1.0
git_ checkout -q main
base=$(git_ rev-parse HEAD)

# check <app> <chart> <description> <command...>: applies the change on a
# fresh main, commits it and compares the plan.
check() {
  local want_app=$1 want_chart=$2 name=$3 got
  shift 3
  git_ checkout -q -B main "$base"
  "$@"
  git_ add -A
  git_ diff --cached --quiet >/dev/null || git_ commit -qm "$name"
  got=$(hack/release-plan.sh 2>/dev/null | tr '\n' ' ')
  if [ "$got" != "app=${want_app} chart=${want_chart} " ]; then
    echo "FAIL ${name}: got ${got}, want app=${want_app} chart=${want_chart}"
    fail=1
  fi
}

nothing() { :; }
readme() { echo docs >README.md; }
unit_test() { echo 'package health' >internal/health/step_test.go; }
testdata() { mkdir -p internal/sim/testdata && echo x >internal/sim/testdata/a.golden; }
code() { echo '// fix' >>internal/health/step.go; }
dep() { sed -i 's/gomega v1.47.0/gomega v1.47.3/' go.mod; }
base_image() { echo 'FROM scratch # new digest' >Dockerfile; }
k8s_patch() { sed -i 's/k8s.io\/api v0.37.1/k8s.io\/api v0.37.2/' go.mod; }
controller_runtime() { sed -i 's/controller-runtime v0.23.0/controller-runtime v0.23.1/' go.mod; }
values() { echo 'replicas: 2' >production/smb-mount-healer/values.yaml; }
crd() { echo '# new field' >>production/smb-mount-healer/templates/crds/smbmounts.yaml; }
crd_and_code() { crd && code; }
app_version() {
  yq -i '.appVersion = "0.1.1" |
    .annotations."artifacthub.io/images" = "- name: smb-mount-healer\n  image: ghcr.io/marcherschel/smb-mount-healer:0.1.1\n"' \
    production/smb-mount-healer/Chart.yaml
}
changes_entry() {
  yq -i '.annotations."artifacthub.io/changes" += "- kind: fixed\n  description: x\n"' production/smb-mount-healer/Chart.yaml
}
chart_meta() { yq -i '.description = "new"' production/smb-mount-healer/Chart.yaml; }

check none none "no change" nothing
check none none "docs only" readme
check none none "unit test only" unit_test
check none none "testdata only" testdata
check none none "appVersion bump on main" app_version
check none none "changes entry only" changes_entry
check patch patch "code fix" code
check patch patch "test dependency in go.mod" dep
check patch patch "base image" base_image
check minor patch "k8s.io patch bump" k8s_patch
check minor patch "controller-runtime bump" controller_runtime
check none patch "chart values" values
check none patch "Chart.yaml metadata" chart_meta
check none minor "CRD only" crd
check patch minor "CRD and code" crd_and_code

if [ "$fail" -ne 0 ]; then
  exit 1
fi
cd "$src"
echo "release-plan: ok"
