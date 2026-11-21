#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd -- "${script_dir}/.." && pwd)"

if command -v bazel >/dev/null 2>&1; then
    bazel_bin="bazel"
elif command -v bazelisk >/dev/null 2>&1; then
    bazel_bin="bazelisk"
else
    echo "FAIL: neither bazel nor bazelisk found in PATH" >&2
    exit 1
fi

passed=0
server_pid=""
bazel_started=0
tmpdir="$(mktemp -d)"
output_user_root="${tmpdir}/bazel-root"
work_dir="${tmpdir}/workspace"
data_dir="${tmpdir}/data"
server_log="${tmpdir}/server.log"

cleanup() {
    local rc=$?
    set +e
    if [[ "${bazel_started}" -eq 1 && -d "${work_dir}" ]]; then
        (cd "${work_dir}" && "${bazel_bin}" --output_user_root="${output_user_root}" shutdown >/dev/null 2>&1)
    fi
    if [[ -n "${server_pid}" ]]; then
        kill -TERM "${server_pid}" >/dev/null 2>&1
        wait "${server_pid}" >/dev/null 2>&1
    fi
    rm -rf "${tmpdir}"
    if [[ "${passed}" -eq 1 && "${rc}" -eq 0 ]]; then
        echo "PASS: labbuild serve end-to-end test succeeded"
    else
        echo "FAIL: labbuild serve end-to-end test failed"
    fi
}
trap cleanup EXIT

labbuild_bin="${tmpdir}/labbuild"
(cd "${repo_root}" && go build -o "${labbuild_bin}" ./cmd/labbuild)

token="e2e-test-token-$$"
token_file="${tmpdir}/token"
(umask 077 && printf '%s\n' "${token}" > "${token_file}")

"${labbuild_bin}" serve \
    --listen 127.0.0.1:0 \
    --data-dir "${data_dir}" \
    --token-file "${token_file}" \
    --verbose \
    >"${server_log}" 2>&1 &
server_pid=$!

addr=""
for ((i = 0; i < 100; i++)); do
    if ! kill -0 "${server_pid}" 2>/dev/null; then
        echo "labbuild serve exited unexpectedly:" >&2
        cat "${server_log}" >&2
        exit 1
    fi
    if line="$(grep -m1 'msg=listening' "${server_log}" 2>/dev/null)"; then
        if [[ "${line}" =~ addr=([^[:space:]]+) ]]; then
            addr="${BASH_REMATCH[1]}"
            break
        fi
    fi
    sleep 0.05
done

if [[ -z "${addr}" ]]; then
    echo "timed out waiting for labbuild serve to listen:" >&2
    cat "${server_log}" >&2
    exit 1
fi

cp -R "${script_dir}/workspace" "${work_dir}"
bazel_started=1

(
    cd "${work_dir}" &&
        "${bazel_bin}" --output_user_root="${output_user_root}" build \
            "--remote_cache=grpc://${addr}" \
            "--remote_header=authorization=Bearer ${token}" \
            --remote_upload_local_results=false \
            //:second
)

if ! grep -q 'GetCapabilities' "${server_log}"; then
    echo "expected GetCapabilities in server log:" >&2
    cat "${server_log}" >&2
    exit 1
fi

if ! grep -q 'GetActionResult' "${server_log}"; then
    echo "expected GetActionResult in server log:" >&2
    cat "${server_log}" >&2
    exit 1
fi

bad_log="${tmpdir}/bad-auth.log"
(
    cd "${work_dir}" &&
        "${bazel_bin}" --output_user_root="${output_user_root}" clean >/dev/null 2>&1
)
set +e
(
    cd "${work_dir}" &&
        "${bazel_bin}" --output_user_root="${output_user_root}" build \
            "--remote_cache=grpc://${addr}" \
            "--remote_header=authorization=Bearer wrong-token" \
            --remote_upload_local_results=false \
            //:second
) >"${bad_log}" 2>&1
bad_rc=$?
set -e

if [[ "${bad_rc}" -eq 0 ]]; then
    echo "expected build with wrong token to fail, but it succeeded:" >&2
    cat "${bad_log}" >&2
    cat "${server_log}" >&2
    exit 1
fi

if ! grep -qi 'unauthenticated' "${bad_log}"; then
    echo "expected authentication error in bazel output:" >&2
    cat "${bad_log}" >&2
    exit 1
fi

if ! grep -q 'code=Unauthenticated' "${server_log}"; then
    echo "expected Unauthenticated in server log:" >&2
    cat "${server_log}" >&2
    exit 1
fi

passed=1
