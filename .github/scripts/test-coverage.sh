#!/usr/bin/env bash
# Check the coverage handoff without deliberately failing the hosted Go job.
set -euo pipefail

workflow=.github/workflows/test.yml
collect='.jobs.test.steps[] | select(.id == "node_coverage")'
verify='.jobs.sonarqube.steps[] | select(.id == "verify_coverage")'
[[ $(yq -er "$collect | .if" "$workflow") == '${{ !cancelled() }}' ]]
[[ $(yq -er "$verify | .if" "$workflow") == "needs.test.result == 'success'" ]]
reports=$(yq -er '.jobs.test.steps[] | select(.with.name == "coverage-report") | .with.path' "$workflow")
grep -Fxq 'coverage.out' <<< "$reports"
grep -Fxq 'coverage.lcov' <<< "$reports"
grep -Fxq 'sonar.javascript.lcov.reportPaths=coverage.lcov' sonar-project.properties
sed -n 's/^sonar.coverage.exclusions=//p' sonar-project.properties |
  tr ',' '\n' | grep -Fxq '.github/scripts/*.test.cjs'

# Execute the real verifier against isolated fixtures, away from CI reports.
fixtures=$(mktemp -d "$RUNNER_TEMP/coverage.XXXXXXXX")
yq -er "$verify | .run" "$workflow" > "$fixtures/verify.sh"
cd "$fixtures"
expect_rejection() {
  if bash -eo pipefail verify.sh; then
    echo "Expected the verifier to reject $1" >&2
    exit 1
  fi
}

echo 'SF:.github/scripts/coderabbit-review.cjs' > coverage.lcov
expect_rejection 'a missing Go profile'
touch coverage.out
expect_rejection 'an empty Go profile'
echo 'mode: atomic' > coverage.out
bash -eo pipefail verify.sh
echo 'SF:other.js' > coverage.lcov
expect_rejection 'an unrelated LCOV report'
: > coverage.lcov
expect_rejection 'an empty LCOV report'
