#!/usr/bin/env bash
# Copyright 2026 The Agent Substrate Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "${REPO_ROOT}"

is_ci() {
  [[ -n "${CI:-}" && "${CI}" != "false" && "${CI}" != "0" ]]
}

>&2 echo "verifying license headers ..."
python3 hack/verify-boilerplate.py

>&2 echo "verifying gofmt ..."
unformatted="$(gofmt -l .)"
if [[ -n "${unformatted}" ]]; then
  >&2 echo "FAIL: unformatted Go files:"
  >&2 echo "${unformatted}"
  exit 1
fi

>&2 echo "verifying go.mod ..."
go mod tidy -diff

>&2 echo "verifying go vet ..."
go vet ./...

>&2 echo "running tests ..."
go test -race -count=3 -shuffle=on ./...

>&2 echo "building linux/arm64 ..."
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...

>&2 echo "verifying shell syntax ..."
bash -n hack/*.sh

if command -v shellcheck >/dev/null 2>&1; then
  >&2 echo "verifying shellcheck ..."
  shellcheck hack/*.sh
elif is_ci; then
  >&2 echo "FAIL: shellcheck is required in CI"
  exit 1
fi

# CI runs pinned golangci-lint via golangci-lint-action in verify.yaml.
if ! is_ci && command -v golangci-lint >/dev/null 2>&1; then
  >&2 echo "verifying golangci-lint ..."
  golangci-lint run ./...
fi
