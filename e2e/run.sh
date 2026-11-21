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

# With a systemd user manager, run the server in a scope with a delegated
# cgroup, so that it limits the actions. Elsewhere it runs as it is and the
# server warns that actions have no limits.
server_prefix=()
limits_expected=0
if command -v systemd-run >/dev/null 2>&1 &&
    XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" \
        systemd-run --user --scope -p Delegate=yes --expand-environment=no --quiet true >/dev/null 2>&1; then
    export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
    server_prefix=(systemd-run --user --scope -p Delegate=yes --expand-environment=no --quiet)
    limits_expected=1
fi

# start_server starts labbuild serve on the data directory, waits until it
# listens, and sets server_pid and addr. The log is truncated, so tests of a
# server only see what that server logged.
start_server() {
    "${server_prefix[@]}" "${labbuild_bin}" serve \
        --listen 127.0.0.1:0 \
        --data-dir "${data_dir}" \
        --token-file "${token_file}" \
        --verbose \
        >"${server_log}" 2>&1 &
    server_pid=$!

    addr=""
    for ((i = 0; i < 600; i++)); do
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
}

start_server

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

# Remote execution. The earlier builds did not upload their results, so the
# action cache is empty and every action has to run on the server.
remote_flags=(
    "--remote_executor=grpc://${addr}"
    "--remote_header=authorization=Bearer ${token}"
    --remote_upload_local_results=false
)

# bazel_build <log file> <targets...> builds against the server with remote
# execution and saves Bazel's output in the log file.
bazel_build() {
    local log="$1"
    shift
    (cd "${work_dir}" && "${bazel_bin}" --output_user_root="${output_user_root}" build "${remote_flags[@]}" "$@") >"${log}" 2>&1 \
        || { echo "bazel build failed:" >&2; cat "${log}" >&2; cat "${server_log}" >&2; exit 1; }
}

expect_in_file() {
    if ! grep -q -- "$1" "$2"; then
        echo "expected '$1' in $2:" >&2
        cat "$2" >&2
        cat "${server_log}" >&2
        exit 1
    fi
}

if [[ "${limits_expected}" -eq 1 ]]; then
    expect_in_file 'limiting actions with cgroups' "${server_log}"
fi

remote_log="${tmpdir}/remote.log"
remote_grpc_log="${tmpdir}/remote.grpc.log"
bazel_build "${remote_log}" --remote_cache_compression "--remote_grpc_log=${remote_grpc_log}" //:second //:third
expect_in_file '3 remote' "${remote_log}"
grep 'processes:' "${remote_log}"
if ! grep -aqE 'uploads/[^/]+/compressed-blobs/zstd/' "${remote_grpc_log}"; then
    echo "expected a compressed ByteStream write in Bazel's gRPC log" >&2
    exit 1
fi

# The third genrule writes through /tmp and prints its working directory.
expect_in_file '^hello from first$' "${work_dir}/bazel-bin/second.txt"
expect_in_file '^and second$' "${work_dir}/bazel-bin/second.txt"
expect_in_file '^tmp content$' "${work_dir}/bazel-bin/third.txt"
expect_in_file '^/work$' "${work_dir}/bazel-bin/third.txt"

# After a clean, the results come from the action cache that the executions
# filled.
(cd "${work_dir}" && "${bazel_bin}" --output_user_root="${output_user_root}" clean >/dev/null 2>&1)
cached_log="${tmpdir}/cached.log"
cached_grpc_log="${tmpdir}/cached.grpc.log"
bazel_build "${cached_log}" --remote_cache_compression "--remote_grpc_log=${cached_grpc_log}" //:second //:third
expect_in_file 'remote cache hit' "${cached_log}"
grep 'processes:' "${cached_log}"
if grep -q '[0-9] remote[,.]' "${cached_log}"; then
    echo "expected no remote executions on the second build:" >&2
    cat "${cached_log}" >&2
    exit 1
fi
expect_in_file '^/work$' "${work_dir}/bazel-bin/third.txt"

# Bazel compresses blobs above a threshold. The third output is large enough
# to exercise this, and its resource name is recorded in Bazel's gRPC log.
third_output="${work_dir}/bazel-bin/third.txt"
read -r third_hash _ < <(sha256sum "${third_output}")
third_size="$(wc -c <"${third_output}")"
if ! grep -aqF "compressed-blobs/zstd/${third_hash}/${third_size}" "${cached_grpc_log}"; then
    echo "expected a compressed ByteStream read of the third output in Bazel's gRPC log" >&2
    exit 1
fi

# The host fingerprint depends on the host, not on the server process: after a
# restart on the same data directory, the cached results are still valid.
kill -TERM "${server_pid}"
wait "${server_pid}" || true
server_pid=""
start_server
remote_flags=(
    "--remote_executor=grpc://${addr}"
    "--remote_header=authorization=Bearer ${token}"
    --remote_upload_local_results=false
)
(cd "${work_dir}" && "${bazel_bin}" --output_user_root="${output_user_root}" clean >/dev/null 2>&1)
restart_log="${tmpdir}/restart.log"
bazel_build "${restart_log}" //:second //:third
expect_in_file 'remote cache hit' "${restart_log}"
if grep -q '[0-9] remote[,.]' "${restart_log}"; then
    echo "expected no remote executions after restarting the server:" >&2
    cat "${restart_log}" >&2
    exit 1
fi

passed=1
