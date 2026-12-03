#!/bin/bash
# Prints the Helm values the Open Delivery Gear kind workflow installs the chart with on
# top of hack/odg/values.yaml when it is run with CLAMAV=true: hack/odg/clamav.yaml, with
# the finding configurations of values.yaml in front of its own.
# Run through `task odg/kind/up CLAMAV=true` (or `task odg/kind/install CLAMAV=true`).
#
# Helm replaces a list by the list of a later values file. The triage policy of the two
# files is one list of finding configurations, so it is put together here, and neither
# file repeats the other.
#
# Usage: YQ=<yq binary> values-clamav.sh
set -euo pipefail

: "${YQ:?YQ must name the yq binary}"
here="$(dirname "$0")"

# "base" is a variable of the yq expression, not of the shell.
"${YQ}" eval-all "
  (select(fileIndex == 0) | .odg.triage.findings) as \$base
  | select(fileIndex == 1)
  | .odg.triage.findings = \$base + .odg.triage.findings
" "${here}/values.yaml" "${here}/clamav.yaml"
