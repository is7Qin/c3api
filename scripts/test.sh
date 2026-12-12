#!/usr/bin/env bash
set -euo pipefail

# The single-database test entrypoint.
#
# Every package's PostgreSQL integration tests run against their own private
# database, cloned from one migrated template (CREATE DATABASE ... TEMPLATE).
# Tests therefore no longer share a schema, so package test binaries may run
# concurrently: the old -p 1 serialisation is gone. Parallelism is injected
# explicitly (see below) so it stays bounded.
#
# TEST_DATABASE_URL is inherited from the environment and reaches every test
# binary unchanged; its role needs CREATEDB (or superuser), checked up front.
# C3API_TEST_MAINT_DB overrides the maintenance database (default: postgres);
# C3API_TEST_TEMPLATE overrides the template name; C3API_TEST_P overrides the
# default parallelism.
#
# It also gates a repo discipline that keeps the suite deterministic: no
# t.Parallel() anywhere in the test tree (AGENTS.md).
#
# Usage: TEST_DATABASE_URL=postgres://... scripts/test.sh [extra go test flags]

# Gate: no t.Parallel() calls (AGENTS.md). Runs on Linux (CI and dev hosts),
# where grep is always present. The parens are matched as [(][)] but the match
# is still plain text, so a *_test.go comment must not quote the call either —
# prose says "不并行" and cites AGENTS.md instead.
if grep -rEn --include='*_test.go' 't\.Parallel[(][)]' .; then
	echo "scripts/test.sh: t.Parallel() is forbidden (AGENTS.md)" >&2
	exit 1
fi

# Parallelism: min(GOMAXPROCS, 8) by default, C3API_TEST_P overrides it, and a
# -p in "$@" wins because it is passed to go test after ours (Go "last wins").
default_p="$(go run ./internal/testsupport/pgtestctl p)"
p="${C3API_TEST_P:-$default_p}"

if [ -n "${TEST_DATABASE_URL:-}" ]; then
	# Fail fast if the role cannot create the template and per-test clones, and
	# drop template databases left behind by earlier schema sources.
	go run ./internal/testsupport/pgtestctl precheck
	go run ./internal/testsupport/pgtestctl sweep
fi
# A per-package timeout well above go test's 10m default: cloning a database is
# cheap on Linux CI but a few seconds each on slower hosts, and the repository
# package alone opens a clone per test. A -timeout in "$@" still wins.
#
# **必须低于 CI 那个 step 的 timeout-minutes（30）**：两者相等时 step 先被杀，
# go test 的挂死 panic 来不及打出 goroutine 栈——2026-11-16 就吃过一次，
# internal/proxy 挂死 30 分钟，日志里只剩一句 "action timed out"，不知道挂在
# 哪一行。留 10 分钟余量换一份栈。
#
# TestPerfGateToolSchemaHotPath asserts ns/op against the M record (×2.5). It lives
# behind the `perf` build tag: `go test ./...` does not even compile it, so the
# parallel pass cannot see it at all — no -skip flag, no "skip then re-run"
# convention. The explicit line below is the only place it runs (one pass).
# Allocation gates are load-independent and stay in the default run
# (TestToolSchemaAllocsGate).
go test -p "$p" -timeout 20m "$@" ./...
go test -tags perf -p 1 -timeout 20m "$@" -run '^TestPerfGateToolSchemaHotPath$' ./internal/protoconv

# internal/billing 的 `perf` 资产（X5/X18：组织倍率路径 tripwire）只被这一处
# **编译**：-run '^$' 不跑用例/基准（不付 ~17 s 的数值测量，避免机器噪声假红），但
# 让 `go test -tags perf` 的编译面进 CI。Y1 把耗时 tripwire 移出本脚本后，唯一
# 检查者只剩注释与手工 `-gcflags='-m=2'`；不编译 = 文件腐烂（引用消失符号/基准签名
# 漂移）时没有任何红灯。数值判据仍只在专项/手工跑：
#   go test -tags perf -p 1 -run '^TestO2OrgMultiplierPerfTripwire$' ./internal/billing
go test -tags perf -timeout 5m "$@" -run '^$' ./internal/billing

# TestPoolBuildPerSessionCost is the same shape for the codex session pool: the
# per-session build cost must stay K-independent (ratio <= 2) plus a 6 us/session
# magnitude tripwire. Its timing criteria, too, only run in the single pass below,
# ~10-12 s (six rounds, each testing.Benchmark self-calibrating for at least 1 s,
# plus ramp and build).
# Allocation/byte ceilings are load-independent and stay in the default run
# (TestPoolBuildAllocCeilings) -- the absolute nanosecond budget used to live
# there and produced four false-red CI runs from machine noise alone.
#
# "$@" goes BEFORE -p 1, and this line is a deliberate exception to the
# parallelism note above: the header says a -p in "$@" wins because it is passed
# to go test after ours (Go "last wins"), while this line deliberately lets -p 1
# win (and keeps that true when a caller passes its own -p). Timed criteria are
# only meaningful when this package runs alone -- do not "fix" the flag order
# back to the header convention.
go test -tags perf -timeout 20m "$@" -p 1 -run '^TestPoolBuildPerSessionCost$' ./internal/identitypool
