#!/bin/bash
set -euo pipefail

# Unit test suite for src/entrypoint.sh provider-mode detection and registration flows.

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENTRYPOINT="${REPO_ROOT}/src/entrypoint.sh"

TEST_TMP="$(mktemp -d)"
cleanup_test() {
	rm -rf "${TEST_TMP}"
}
trap cleanup_test EXIT

MOCK_BIN="${TEST_TMP}/bin"
mkdir -p "${MOCK_BIN}"

# Create mock act_runner
cat << 'EOF' > "${MOCK_BIN}/act_runner"
#!/usr/bin/env bash
echo "$@" >> "${MOCK_LOG_ACT_RUNNER:-/tmp/mock_act_runner.log}"
if [ "${1:-}" = "generate-config" ]; then
    echo "runner: dummy_gitea_config"
    exit 0
fi
if [ "${1:-}" = "daemon" ] || [ "${3:-}" = "daemon" ]; then
    exit 0
fi
exit 0
EOF
chmod +x "${MOCK_BIN}/act_runner"

# Create mock forgejo-runner
cat << 'EOF' > "${MOCK_BIN}/forgejo-runner"
#!/usr/bin/env bash
echo "$@" >> "${MOCK_LOG_FORGEJO_RUNNER:-/tmp/mock_forgejo_runner.log}"
if [ "${1:-}" = "generate-config" ]; then
    echo "runner: dummy_forgejo_config"
    exit 0
fi
if [ "${1:-}" = "daemon" ] || [ "${3:-}" = "daemon" ]; then
    exit 0
fi
exit 0
EOF
chmod +x "${MOCK_BIN}/forgejo-runner"

# Create mock config.sh and run.sh for GitHub mode
cat << 'EOF' > "${MOCK_BIN}/config.sh"
#!/usr/bin/env bash
echo "$@" >> "${MOCK_LOG_GH_CONFIG:-/tmp/mock_gh_config.log}"
exit 0
EOF
chmod +x "${MOCK_BIN}/config.sh"

cat << 'EOF' > "${MOCK_BIN}/run.sh"
#!/usr/bin/env bash
echo "run.sh executed" >> "${MOCK_LOG_GH_RUN:-/tmp/mock_gh_run.log}"
exit 0
EOF
chmod +x "${MOCK_BIN}/run.sh"

# Mock sudo for the docker-socket block (RUN-162): the block must never touch
# the real host during unit tests. This one records and fails, so the block
# takes its warn-and-continue path and existing provider tests are unaffected
# even on hosts where /var/run/docker.sock exists.
cat << 'EOF' > "${MOCK_BIN}/sudo"
#!/usr/bin/env bash
echo "sudo $*" >> "${MOCK_LOG_SUDO:-/tmp/mock_sudo.log}"
exit 1
EOF
chmod +x "${MOCK_BIN}/sudo"

export PATH="${MOCK_BIN}:${PATH}"

echo "Running entrypoint unit tests..."

# ------------------------------------------------------------------------------
# Test 1: GitHub Mode Detection and Registration
# ------------------------------------------------------------------------------
echo -n "Test 1: GitHub provider mode... "
WORK_DIR="${TEST_TMP}/work_github"
mkdir -p "${WORK_DIR}"
cp "${MOCK_BIN}/config.sh" "${WORK_DIR}/config.sh"
cp "${MOCK_BIN}/run.sh" "${WORK_DIR}/run.sh"

export MOCK_LOG_GH_CONFIG="${TEST_TMP}/gh_config.log"
export MOCK_LOG_GH_RUN="${TEST_TMP}/gh_run.log"

(
	cd "${WORK_DIR}"
	env -i PATH="${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_GH_CONFIG="${MOCK_LOG_GH_CONFIG}" \
		MOCK_LOG_GH_RUN="${MOCK_LOG_GH_RUN}" \
		GITHUB_REPOSITORY_URL="https://github.com/my-org/my-repo" \
		RUNNER_TOKEN="gh_token_123" \
		RUNNER_NAME="test-runnero" \
		RUNNER_LABELS="github-label" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if grep -q -- "--url https://github.com/my-org/my-repo" "${MOCK_LOG_GH_CONFIG}" && \
   grep -q -- "--token gh_token_123" "${MOCK_LOG_GH_CONFIG}" && \
   grep -q -- "--ephemeral" "${MOCK_LOG_GH_CONFIG}"; then
	echo "PASSED"
else
	echo "FAILED: config.sh was not called with expected arguments"
	cat "${MOCK_LOG_GH_CONFIG}"
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 2: Gitea Mode Detection and Registration
# ------------------------------------------------------------------------------
echo -n "Test 2: Gitea provider mode... "
WORK_DIR_GITEA="${TEST_TMP}/work_gitea"
mkdir -p "${WORK_DIR_GITEA}"
export MOCK_LOG_ACT_RUNNER="${TEST_TMP}/act_runner.log"

(
	cd "${WORK_DIR_GITEA}"
	env -i PATH="${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_ACT_RUNNER="${MOCK_LOG_ACT_RUNNER}" \
		RUNNER_PROVIDER="gitea" \
		GITEA_INSTANCE_URL="https://gitea.example.com" \
		RUNNER_TOKEN="gitea_token_456" \
		RUNNER_NAME="test-gitea-runner" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if grep -q -- "register" "${MOCK_LOG_ACT_RUNNER}" && \
   grep -q -- "--instance https://gitea.example.com" "${MOCK_LOG_ACT_RUNNER}" && \
   grep -q -- "--token gitea_token_456" "${MOCK_LOG_ACT_RUNNER}"; then
	echo "PASSED"
else
	echo "FAILED: act_runner was not called with expected arguments"
	cat "${MOCK_LOG_ACT_RUNNER}"
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 3: Forgejo Mode Detection and Registration
# ------------------------------------------------------------------------------
echo -n "Test 3: Forgejo provider mode... "
WORK_DIR_FORGEJO="${TEST_TMP}/work_forgejo"
mkdir -p "${WORK_DIR_FORGEJO}"
export MOCK_LOG_FORGEJO_RUNNER="${TEST_TMP}/forgejo_runner.log"

(
	cd "${WORK_DIR_FORGEJO}"
	env -i PATH="${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_FORGEJO_RUNNER="${MOCK_LOG_FORGEJO_RUNNER}" \
		FORGEJO_INSTANCE_URL="https://forgejo.example.com" \
		RUNNER_TOKEN="forgejo_token_789" \
		RUNNER_NAME="test-forgejo-runner" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if grep -q -- "register" "${MOCK_LOG_FORGEJO_RUNNER}" && \
   grep -q -- "--instance https://forgejo.example.com" "${MOCK_LOG_FORGEJO_RUNNER}" && \
   grep -q -- "--token forgejo_token_789" "${MOCK_LOG_FORGEJO_RUNNER}"; then
	echo "PASSED"
else
	echo "FAILED: forgejo-runner was not called with expected arguments"
	cat "${MOCK_LOG_FORGEJO_RUNNER}"
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 4: Missing RUNNER_TOKEN Exits with Error
# ------------------------------------------------------------------------------
echo -n "Test 4: Missing RUNNER_TOKEN fails... "
set +e
ERR_OUT=$(env -i PATH="${PATH}" RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" GITHUB_REPOSITORY_URL="https://github.com/o/r" bash "${ENTRYPOINT}" 2>&1)
EXIT_CODE=$?
set -e

if [ "${EXIT_CODE}" -ne 0 ] && echo "${ERR_OUT}" | grep -q "RUNNER_TOKEN environment variable is not defined"; then
	echo "PASSED"
else
	echo "FAILED: expected non-zero exit and error message, got exit=${EXIT_CODE}, output=${ERR_OUT}"
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 5: Missing URL Exits with Error
# ------------------------------------------------------------------------------
echo -n "Test 5: Missing Provider URL fails... "
set +e
ERR_OUT=$(env -i PATH="${PATH}" RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" RUNNER_PROVIDER="gitea" RUNNER_TOKEN="tok" bash "${ENTRYPOINT}" 2>&1)
EXIT_CODE=$?
set -e

if [ "${EXIT_CODE}" -ne 0 ] && echo "${ERR_OUT}" | grep -q "GITEA_INSTANCE_URL"; then
	echo "PASSED"
else
	echo "FAILED: expected non-zero exit for missing Gitea URL, got exit=${EXIT_CODE}, output=${ERR_OUT}"
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 6: GitHub Interrupt Trap Triggers De-Registration
# ------------------------------------------------------------------------------
echo -n "Test 6: GitHub interrupt trap triggers de-registration... "
WORK_DIR_GH_TRAP="${TEST_TMP}/work_github_trap"
mkdir -p "${WORK_DIR_GH_TRAP}"

cat << 'EOF' > "${WORK_DIR_GH_TRAP}/run.sh"
#!/usr/bin/env bash
trap 'exit 0' SIGTERM SIGINT
sleep 30 &
wait $!
EOF
chmod +x "${WORK_DIR_GH_TRAP}/run.sh"
cp "${MOCK_BIN}/config.sh" "${WORK_DIR_GH_TRAP}/config.sh"

LOG_GH_TRAP="${TEST_TMP}/gh_trap.log"

(
	cd "${WORK_DIR_GH_TRAP}" && \
	exec env -i PATH="${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_GH_CONFIG="${LOG_GH_TRAP}" \
		GITHUB_REPOSITORY_URL="https://github.com/my-org/my-repo" \
		RUNNER_TOKEN="gh_trap_token" \
		RUNNER_NAME="trap-runnero" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
) &
ENTRYPOINT_PID=$!

for _ in {1..50}; do
	if grep -q -- "--url https://github.com/my-org/my-repo" "${LOG_GH_TRAP}" 2>/dev/null; then
		break
	fi
	sleep 0.05
done

kill -TERM "${ENTRYPOINT_PID}" 2>/dev/null || true
wait "${ENTRYPOINT_PID}" 2>/dev/null || true

if grep -q -- "remove --token gh_trap_token" "${LOG_GH_TRAP}"; then
	echo "PASSED"
else
	echo "FAILED: GitHub runner de-registration was not triggered on interrupt"
	cat "${LOG_GH_TRAP}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 7: Gitea Interrupt Trap Triggers De-Registration
# ------------------------------------------------------------------------------
echo -n "Test 7: Gitea interrupt trap triggers de-registration... "
WORK_DIR_GITEA_TRAP="${TEST_TMP}/work_gitea_trap"
mkdir -p "${WORK_DIR_GITEA_TRAP}"
LOG_GITEA_TRAP="${TEST_TMP}/gitea_trap.log"

MOCK_BIN_GITEA_TRAP="${TEST_TMP}/bin_gitea_trap"
mkdir -p "${MOCK_BIN_GITEA_TRAP}"
cat << 'EOF' > "${MOCK_BIN_GITEA_TRAP}/act_runner"
#!/usr/bin/env bash
trap 'exit 0' SIGTERM SIGINT
echo "$@" >> "${MOCK_LOG_ACT_RUNNER:-/tmp/mock_act_runner.log}"
if [ "${1:-}" = "generate-config" ]; then
    echo "runner: dummy_config"
    exit 0
fi
if [ "${3:-}" = "daemon" ] || [ "${1:-}" = "daemon" ]; then
    sleep 30 &
    wait $!
    exit 0
fi
exit 0
EOF
chmod +x "${MOCK_BIN_GITEA_TRAP}/act_runner"

(
	cd "${WORK_DIR_GITEA_TRAP}" && \
	exec env -i PATH="${MOCK_BIN_GITEA_TRAP}:${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_ACT_RUNNER="${LOG_GITEA_TRAP}" \
		RUNNER_PROVIDER="gitea" \
		GITEA_INSTANCE_URL="https://gitea.example.com" \
		RUNNER_TOKEN="gitea_trap_token" \
		RUNNER_NAME="trap-gitea-runner" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
) &
ENTRYPOINT_PID=$!

for _ in {1..50}; do
	if grep -q -- "register" "${LOG_GITEA_TRAP}" 2>/dev/null; then
		break
	fi
	sleep 0.05
done

kill -TERM "${ENTRYPOINT_PID}" 2>/dev/null || true
wait "${ENTRYPOINT_PID}" 2>/dev/null || true

if grep -q -- "unregister" "${LOG_GITEA_TRAP}"; then
	echo "PASSED"
else
	echo "FAILED: Gitea act_runner unregister was not triggered on interrupt"
	cat "${LOG_GITEA_TRAP}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 8: Forgejo Interrupt Trap Triggers De-Registration
# ------------------------------------------------------------------------------
echo -n "Test 8: Forgejo interrupt trap triggers de-registration... "
WORK_DIR_FORGEJO_TRAP="${TEST_TMP}/work_forgejo_trap"
mkdir -p "${WORK_DIR_FORGEJO_TRAP}"
LOG_FORGEJO_TRAP="${TEST_TMP}/forgejo_trap.log"

MOCK_BIN_FORGEJO_TRAP="${TEST_TMP}/bin_forgejo_trap"
mkdir -p "${MOCK_BIN_FORGEJO_TRAP}"
cat << 'EOF' > "${MOCK_BIN_FORGEJO_TRAP}/forgejo-runner"
#!/usr/bin/env bash
trap 'exit 0' SIGTERM SIGINT
echo "$@" >> "${MOCK_LOG_FORGEJO_RUNNER:-/tmp/mock_forgejo_runner.log}"
if [ "${1:-}" = "generate-config" ]; then
    echo "runner: dummy_config"
    exit 0
fi
if [ "${3:-}" = "daemon" ] || [ "${1:-}" = "daemon" ]; then
    sleep 30 &
    wait $!
    exit 0
fi
exit 0
EOF
chmod +x "${MOCK_BIN_FORGEJO_TRAP}/forgejo-runner"

(
	cd "${WORK_DIR_FORGEJO_TRAP}" && \
	exec env -i PATH="${MOCK_BIN_FORGEJO_TRAP}:${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		MOCK_LOG_FORGEJO_RUNNER="${LOG_FORGEJO_TRAP}" \
		FORGEJO_INSTANCE_URL="https://forgejo.example.com" \
		RUNNER_TOKEN="forgejo_trap_token" \
		RUNNER_NAME="trap-forgejo-runner" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
) &
ENTRYPOINT_PID=$!

for _ in {1..50}; do
	if grep -q -- "register" "${LOG_FORGEJO_TRAP}" 2>/dev/null; then
		break
	fi
	sleep 0.05
done

kill -TERM "${ENTRYPOINT_PID}" 2>/dev/null || true
wait "${ENTRYPOINT_PID}" 2>/dev/null || true

if grep -q -- "unregister" "${LOG_FORGEJO_TRAP}"; then
	echo "PASSED"
else
	echo "FAILED: Forgejo runner unregister was not triggered on interrupt"
	cat "${LOG_FORGEJO_TRAP}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 8: Docker Socket Group Bootstrap (RUN-162, docs/18 §3.7)
# ------------------------------------------------------------------------------
echo -n "Test 8: docker.sock group bootstrap and re-exec... "
MOCK_BIN_SOCK="${TEST_TMP}/bin_sock"
mkdir -p "${MOCK_BIN_SOCK}"
cp "${MOCK_BIN}/config.sh" "${MOCK_BIN}/run.sh" "${MOCK_BIN_SOCK}/"

# Real AF_UNIX socket so the entrypoint's [ -S ] check passes without a host
# docker socket; everything else (stat/getent/sudo) is mocked below.
SOCK_PATH="${TEST_TMP}/docker.sock"
python3 -c "import socket, sys; s = socket.socket(socket.AF_UNIX); s.bind(sys.argv[1])" "${SOCK_PATH}"

cat << 'EOF' > "${MOCK_BIN_SOCK}/stat"
#!/usr/bin/env bash
echo "999"
EOF
chmod +x "${MOCK_BIN_SOCK}/stat"

# getent resolves the socket GID only after the groupadd marker exists.
cat << 'EOF' > "${MOCK_BIN_SOCK}/getent"
#!/usr/bin/env bash
if [ "$1" = "group" ] && [ -f "${SOCK_GROUP_MARKER:-/nonexistent}" ]; then
	echo "docker-sock:x:999:"
	exit 0
fi
if [ "$1" = "passwd" ] && [ "$2" = "runner" ]; then
	echo "runner:x:1001:1001::/home/runner:/bin/bash"
	exit 0
fi
exit 2
EOF
chmod +x "${MOCK_BIN_SOCK}/getent"

cat << 'EOF' > "${MOCK_BIN_SOCK}/sudo"
#!/usr/bin/env bash
echo "sudo $*" >> "${SOCK_SUDO_LOG}"
case "$*" in
	*groupadd*) touch "${SOCK_GROUP_MARKER}" ;;
esac
exit 0
EOF
chmod +x "${MOCK_BIN_SOCK}/sudo"

SOCK_SUDO_LOG="${TEST_TMP}/sock_sudo.log"
SOCK_GROUP_MARKER="${TEST_TMP}/sock_group_created"
rm -f "${SOCK_SUDO_LOG}" "${SOCK_GROUP_MARKER}"

WORK_DIR_SOCK="${TEST_TMP}/work_sock"
mkdir -p "${WORK_DIR_SOCK}"
cp "${MOCK_BIN}/config.sh" "${MOCK_BIN}/run.sh" "${WORK_DIR_SOCK}/"

(
	cd "${WORK_DIR_SOCK}"
	env -i PATH="${MOCK_BIN_SOCK}:${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		SOCK_SUDO_LOG="${SOCK_SUDO_LOG}" \
		SOCK_GROUP_MARKER="${SOCK_GROUP_MARKER}" \
		RUNNER_DOCKER_SOCK="${SOCK_PATH}" \
		GITHUB_REPOSITORY_URL="https://github.com/o/r" \
		RUNNER_TOKEN="tok" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if grep -q -- "groupadd -g 999 docker-sock" "${SOCK_SUDO_LOG}" && \
   grep -q -- "sudo -n -- ${ENTRYPOINT}" "${SOCK_SUDO_LOG}" && \
   ! grep -q -- "usermod" "${SOCK_SUDO_LOG}"; then
	echo "PASSED"
else
	echo "FAILED: expected groupadd + root re-entry in sudo log, got:"
	cat "${SOCK_SUDO_LOG}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 9: Socket Block Guarded by RUNNER_SOCK_GROUPS_SYNCED (RUN-162)
# ------------------------------------------------------------------------------
echo -n "Test 9: RUNNER_SOCK_GROUPS_SYNCED skips the socket block... "
SOCK_SUDO_LOG="${TEST_TMP}/sock_sudo_guard.log"
MOCK_LOG_GH_CONFIG_GUARD="${TEST_TMP}/gh_config_guard.log"
rm -f "${SOCK_SUDO_LOG}"

(
	cd "${WORK_DIR_SOCK}"
	env -i PATH="${MOCK_BIN_SOCK}:${PATH}" \
		RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
		SOCK_SUDO_LOG="${SOCK_SUDO_LOG}" \
		SOCK_GROUP_MARKER="${SOCK_GROUP_MARKER}" \
		RUNNER_DOCKER_SOCK="${SOCK_PATH}" \
		RUNNER_SOCK_GROUPS_SYNCED=1 \
		MOCK_LOG_GH_CONFIG="${MOCK_LOG_GH_CONFIG_GUARD}" \
		GITHUB_REPOSITORY_URL="https://github.com/o/r" \
		RUNNER_TOKEN="tok" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if [ ! -s "${SOCK_SUDO_LOG}" ] && grep -q -- "--ephemeral" "${MOCK_LOG_GH_CONFIG_GUARD}"; then
	echo "PASSED"
else
	echo "FAILED: guard var must skip the socket block and proceed to registration"
	cat "${SOCK_SUDO_LOG}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Test 10: Root Stage Applies Membership and Drops via setpriv (RUN-162)
# ------------------------------------------------------------------------------
echo -n "Test 10: root stage usermod + setpriv drop... "
MOCK_BIN_ROOT="${TEST_TMP}/bin_root"
mkdir -p "${MOCK_BIN_ROOT}"
cp "${MOCK_BIN_SOCK}/stat" "${MOCK_BIN_SOCK}/getent" "${MOCK_BIN_ROOT}/"

cat << 'EOF' > "${MOCK_BIN_ROOT}/id"
#!/usr/bin/env bash
echo "0"
EOF
chmod +x "${MOCK_BIN_ROOT}/id"

cat << 'EOF' > "${MOCK_BIN_ROOT}/usermod"
#!/usr/bin/env bash
echo "usermod $*" >> "${ROOT_LOG}"
exit 0
EOF
chmod +x "${MOCK_BIN_ROOT}/usermod"

cat << 'EOF' > "${MOCK_BIN_ROOT}/setpriv"
#!/usr/bin/env bash
echo "setpriv $* SYNCED=${RUNNER_SOCK_GROUPS_SYNCED:-unset} HOME=${HOME:-unset} USER=${USER:-unset}" >> "${ROOT_LOG}"
exit 0
EOF
chmod +x "${MOCK_BIN_ROOT}/setpriv"

# The group marker already exists from Test 8, so the root stage resolves the
# group via the getent mock and never needs sudo here.
ROOT_LOG="${TEST_TMP}/root_stage.log"
rm -f "${ROOT_LOG}"

(
	cd "${WORK_DIR_SOCK}"
	env -i PATH="${MOCK_BIN_ROOT}:${PATH}" \
		SOCK_GROUP_MARKER="${SOCK_GROUP_MARKER}" \
		ROOT_LOG="${ROOT_LOG}" \
		RUNNER_DOCKER_SOCK="${SOCK_PATH}" \
		GITHUB_REPOSITORY_URL="https://github.com/o/r" \
		RUNNER_TOKEN="tok" \
		bash "${ENTRYPOINT}" > /dev/null 2>&1
)

if grep -q -- "usermod -aG docker-sock runner" "${ROOT_LOG}" && \
   grep -q -- "setpriv --reuid=1001 --regid=1001 --init-groups -- ${ENTRYPOINT} SYNCED=1 HOME=/home/runner USER=runner" "${ROOT_LOG}"; then
	echo "PASSED"
else
	echo "FAILED: root stage must apply membership and drop via setpriv, got:"
	cat "${ROOT_LOG}" 2>/dev/null || true
	exit 1
fi

# ------------------------------------------------------------------------------
# Tests 11-13: Graceful stop of the GitHub agent (RUN-306)
# ------------------------------------------------------------------------------
# run_gh_stop_case DIR REMOVE_CMD [ENV=VAL...]: runs the entrypoint against a
# mock run.sh that, like the real one under RUNNER_MANUALLY_TRAP_SIG=1, takes
# ~1s to stop after TERM, then sends the entrypoint TERM. Leaves the elapsed
# whole seconds in STOP_ELAPSED and the logs in DIR.
run_gh_stop_case() {
	local dir="$1" remove_cmd="$2"
	shift 2
	mkdir -p "${dir}"
	cat <<'MOCK' >"${dir}/run.sh"
#!/usr/bin/env bash
echo "manual_trap=${RUNNER_MANUALLY_TRAP_SIG:-unset}" >>"${AGENT_LOG}"
# A background job of a non-interactive shell starts with SIGINT ignored,
# which would swallow the listener's graceful-stop signal.
if [ $((0x$(awk '/^SigIgn/ {print $2}' /proc/$$/status) & 2)) -ne 0 ]; then
	echo "sigint=ignored" >>"${AGENT_LOG}"
fi
trap 'sleep 1; echo "agent stopped" >>"${AGENT_LOG}"; exit 0' SIGTERM SIGINT
while :; do sleep 0.1; done
MOCK
	chmod +x "${dir}/run.sh"
	printf '#!/usr/bin/env bash\necho "$@" >>"${MOCK_LOG_GH_CONFIG}"\n%s\n' "${remove_cmd}" >"${dir}/config.sh"
	chmod +x "${dir}/config.sh"

	# Job control keeps SIGINT at its default for the entrypoint, as under
	# docker (a plain `&` job would start with it ignored).
	set -m
	(
		cd "${dir}" &&
			exec env -i PATH="${PATH}" \
				RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
				AGENT_LOG="${dir}/agent.log" \
				MOCK_LOG_GH_CONFIG="${dir}/config.log" \
				GITHUB_REPOSITORY_URL="https://github.com/my-org/my-repo" \
				RUNNER_TOKEN="stop_token" \
				RUNNER_REMOVE_TIMEOUT=1 \
				"$@" \
				bash "${ENTRYPOINT}" >"${dir}/out.log" 2>&1
	) &
	local pid=$!
	set +m
	for _ in {1..100}; do
		grep -q "manual_trap" "${dir}/agent.log" 2>/dev/null && break
		sleep 0.05
	done
	local start=$SECONDS
	kill -TERM "${pid}" 2>/dev/null || true
	wait "${pid}" 2>/dev/null || true
	STOP_ELAPSED=$((SECONDS - start))
}

echo -n "Test 11: shutdown waits for the agent and enables run.sh signal forwarding... "
run_gh_stop_case "${TEST_TMP}/work_stop_wait" "exit 0"
if grep -q "manual_trap=1" "${TEST_TMP}/work_stop_wait/agent.log" &&
	! grep -q "sigint=ignored" "${TEST_TMP}/work_stop_wait/agent.log" &&
	grep -q "agent stopped" "${TEST_TMP}/work_stop_wait/agent.log" &&
	grep -q "Runner de-registration complete." "${TEST_TMP}/work_stop_wait/out.log"; then
	echo "PASSED"
else
	echo "FAILED: agent must be started with RUNNER_MANUALLY_TRAP_SIG=1 and be gone before cleanup completes"
	cat "${TEST_TMP}/work_stop_wait/agent.log" "${TEST_TMP}/work_stop_wait/out.log" 2>/dev/null || true
	exit 1
fi

echo -n "Test 12: supervised runner skips config.sh remove... "
run_gh_stop_case "${TEST_TMP}/work_stop_supervised" "exit 0" RUNNER_SUPERVISED=1
if ! grep -q "remove" "${TEST_TMP}/work_stop_supervised/config.log" &&
	grep -q "agent stopped" "${TEST_TMP}/work_stop_supervised/agent.log"; then
	echo "PASSED"
else
	echo "FAILED: RUNNER_SUPERVISED=1 must skip config.sh remove"
	cat "${TEST_TMP}/work_stop_supervised/config.log" 2>/dev/null || true
	exit 1
fi

echo -n "Test 13: standalone config.sh remove is time-bounded... "
run_gh_stop_case "${TEST_TMP}/work_stop_hang" 'if [ "${1:-}" = "remove" ]; then sleep 30; fi'
if grep -q "remove --token stop_token" "${TEST_TMP}/work_stop_hang/config.log" && [ "${STOP_ELAPSED}" -le 6 ]; then
	echo "PASSED"
else
	echo "FAILED: hung removal must be cut off (elapsed=${STOP_ELAPSED}s)"
	exit 1
fi

echo -n "Test 14: non-numeric timeout values fall back to defaults... "
run_gh_stop_case "${TEST_TMP}/work_stop_badtimeout" "exit 0" RUNNER_STOP_WAIT=1.5 RUNNER_REMOVE_TIMEOUT=3s
if grep -q "agent stopped" "${TEST_TMP}/work_stop_badtimeout/agent.log" &&
	grep -q "remove --token stop_token" "${TEST_TMP}/work_stop_badtimeout/config.log" &&
	grep -q "Runner de-registration complete." "${TEST_TMP}/work_stop_badtimeout/out.log"; then
	echo "PASSED"
else
	echo "FAILED: invalid timeouts must not abort cleanup"
	cat "${TEST_TMP}/work_stop_badtimeout/out.log" 2>/dev/null || true
	exit 1
fi

echo -n "Test 15: leading-zero timeout values are read as decimal... "
run_gh_stop_case "${TEST_TMP}/work_stop_octal" "exit 0" RUNNER_STOP_WAIT=08 RUNNER_REMOVE_TIMEOUT=02
if grep -q "agent stopped" "${TEST_TMP}/work_stop_octal/agent.log" &&
	grep -q "remove --token stop_token" "${TEST_TMP}/work_stop_octal/config.log" &&
	grep -q "Runner de-registration complete." "${TEST_TMP}/work_stop_octal/out.log"; then
	echo "PASSED"
else
	echo "FAILED: 08 must not be parsed as octal"
	cat "${TEST_TMP}/work_stop_octal/out.log" 2>/dev/null || true
	exit 1
fi


# ------------------------------------------------------------------------------
# Tests 16-20: Stopping a runner that has a job (RUN-319)
# ------------------------------------------------------------------------------
# run_job_case DIR WORKER_SECONDS SIGNALS [ENV=VAL...]: like run_gh_stop_case,
# with a mock agent that runs a mock Runner.Worker and needs WORKER_SECONDS to
# cancel after the stop signal ("never": it does not exit; "idle:N": no worker,
# exit after N seconds). SIGNALS are sent to the entrypoint 1s apart; "group:SIG"
# goes to its whole process group, as Ctrl-C does.
run_job_case() {
	local dir="$1" duration="$2" signals="$3"
	shift 3
	mkdir -p "${dir}"
	# pgrep matches the executed file's name, so the mock worker is bash itself
	# under that name.
	ln -s "$(command -v bash)" "${dir}/Runner.Worker"
	cat <<'MOCK' >"${dir}/worker.sh"
trap '' SIGINT SIGTERM
while [ ! -e "$1" ]; do sleep 0.1; done
MOCK
	cat <<'MOCK' >"${dir}/run.sh"
#!/usr/bin/env bash
duration="${JOB_DURATION}"
stop() {
	# Like the real run.sh, drop the trap: a repeated signal would kill it.
	trap - SIGINT SIGTERM
	if [ "${duration}" = "never" ]; then
		while :; do sleep 0.1; done
	fi
	sleep "${duration#idle:}"
	touch worker.done
	wait
	echo "agent stopped" >>agent.log
	exit 0
}
trap stop SIGTERM SIGINT
case "${duration}" in
idle:*) ;;
# As under the real run.sh, the worker is not a direct child of the agent.
*) bash -c '"$@" & wait' _ ./Runner.Worker worker.sh "${PWD}/worker.done" & ;;
esac
echo "started" >>agent.log
while :; do sleep 0.1; done
MOCK
	printf '#!/usr/bin/env bash\nexit 0\n' >"${dir}/config.sh"
	chmod +x "${dir}/run.sh" "${dir}/config.sh"

	set -m
	(
		cd "${dir}" &&
			exec env -i PATH="${PATH}" \
				RUNNER_DOCKER_SOCK="${TEST_TMP}/no-docker-sock" \
				JOB_DURATION="${duration}" \
				GITHUB_REPOSITORY_URL="https://github.com/my-org/my-repo" \
				RUNNER_TOKEN="stop_token" \
				RUNNER_SUPERVISED=1 \
				"$@" \
				bash "${ENTRYPOINT}" >out.log 2>&1
	) &
	local pid=$! signal
	set +m
	for _ in {1..100}; do
		grep -q "started" "${dir}/agent.log" 2>/dev/null && break
		sleep 0.05
	done
	sleep 0.2
	local start=${EPOCHREALTIME/./}
	for signal in ${signals}; do
		case "${signal}" in
		group:*) kill -"${signal#group:}" -- "-${pid}" 2>/dev/null || true ;;
		*) kill -"${signal}" "${pid}" 2>/dev/null || true ;;
		esac
		sleep 1
	done
	wait "${pid}" 2>/dev/null || true
	STOP_MS=$(((${EPOCHREALTIME/./} - start) / 1000))
	# Release a worker the entrypoint gave up on, and the mock agent with it.
	touch "${dir}/worker.done"
	pkill -KILL -s 0 -f "worker\.sh ${dir}/" 2>/dev/null || true
}

# expect_job_case NAME DIR STOPPED MIN_MS MAX_MS
expect_job_case() {
	local dir="$2" stopped="no"
	grep -q "agent stopped" "${dir}/agent.log" && stopped="yes"
	if [ "${stopped}" = "$3" ] && [ "${STOP_MS}" -ge "$4" ] && [ "${STOP_MS}" -le "$5" ]; then
		echo "PASSED"
	else
		echo "FAILED: $1 (agent stopped=${stopped}, elapsed=${STOP_MS}ms)"
		cat "${dir}/out.log" 2>/dev/null || true
		exit 1
	fi
}

echo -n "Test 16: a runner with a job is waited for past the idle limit... "
run_job_case "${TEST_TMP}/job_slow" 3 TERM RUNNER_STOP_WAIT=1 RUNNER_JOB_STOP_WAIT=10
expect_job_case "a slow cancel must be waited for" "${TEST_TMP}/job_slow" yes 2900 7000

echo -n "Test 17: an agent that never exits is cut off at the job limit... "
run_job_case "${TEST_TMP}/job_hang" never TERM RUNNER_STOP_WAIT=1 RUNNER_JOB_STOP_WAIT=3
expect_job_case "the job wait must be bounded" "${TEST_TMP}/job_hang" no 2000 6000

echo -n "Test 18: an idle runner keeps the short limit... "
run_job_case "${TEST_TMP}/job_idle_hang" idle:30 TERM RUNNER_STOP_WAIT=1 RUNNER_JOB_STOP_WAIT=20
expect_job_case "the idle wait must be bounded" "${TEST_TMP}/job_idle_hang" no 0 4000

echo -n "Test 19: an idle runner exits as soon as the agent does... "
run_job_case "${TEST_TMP}/job_idle" idle:0 TERM
expect_job_case "an idle stop must be immediate" "${TEST_TMP}/job_idle" yes 0 2500

echo -n "Test 20: repeated signals during the wait do no harm... "
run_job_case "${TEST_TMP}/job_repeat" 4 "TERM TERM INT" RUNNER_JOB_STOP_WAIT=10
expect_job_case "a second signal must not cut the wait short" "${TEST_TMP}/job_repeat" yes 3900 8000

echo -n "Test 21: an unrelated Runner.Worker does not make a runner busy... "
# CI runs these tests inside a job, next to a real Runner.Worker.
mkdir -p "${TEST_TMP}/foreign"
ln -s "$(command -v bash)" "${TEST_TMP}/foreign/Runner.Worker"
"${TEST_TMP}/foreign/Runner.Worker" -c 'for _ in {1..600}; do sleep 0.1; done' &
FOREIGN_PID=$!
run_job_case "${TEST_TMP}/job_foreign" idle:30 TERM RUNNER_STOP_WAIT=1 RUNNER_JOB_STOP_WAIT=20
kill "${FOREIGN_PID}" 2>/dev/null || true
expect_job_case "only the agent's own worker counts" "${TEST_TMP}/job_foreign" no 0 4000

echo -n "Test 22: removal runs with stop signals not ignored... "
# An ignored signal is inherited, and some timeout builds (Ubuntu's) pass it on,
# so a hung removal could not be cut off. Read what timeout is started with.
mkdir -p "${TEST_TMP}/bin_sig"
cat <<'MOCK' >"${TEST_TMP}/bin_sig/timeout"
#!/usr/bin/env bash
awk '/^SigIgn/ {print $2}' "/proc/$$/status" >>"${SIGIGN_LOG}"
exec "${REAL_TIMEOUT}" "$@"
MOCK
chmod +x "${TEST_TMP}/bin_sig/timeout"
run_gh_stop_case "${TEST_TMP}/work_stop_sig" "exit 0" PATH="${TEST_TMP}/bin_sig:${PATH}" \
	REAL_TIMEOUT="$(command -v timeout)" SIGIGN_LOG="${TEST_TMP}/sigign.log"
SIGIGN="$(head -n1 "${TEST_TMP}/sigign.log" 2>/dev/null || true)"
# SIGINT is bit 0x2, SIGTERM bit 0x4000.
if [ -n "${SIGIGN}" ] && [ $((0x${SIGIGN} & 0x4002)) -eq 0 ]; then
	echo "PASSED"
else
	echo "FAILED: INT and TERM must not be ignored during removal (SigIgn=${SIGIGN:-none})"
	exit 1
fi

# A group signal also hits whatever command the wait is running.
n=23
for sig in TERM INT; do
	echo -n "Test ${n}: SIG${sig} to the process group does not end the wait... "
	run_job_case "${TEST_TMP}/job_group_${sig}" 4 "TERM group:${sig} group:${sig}" RUNNER_JOB_STOP_WAIT=10
	expect_job_case "the wait must survive the signal" "${TEST_TMP}/job_group_${sig}" yes 3900 8000
	n=$((n + 1))
done

echo "All entrypoint unit tests passed successfully!"
