#!/bin/sh
# Helm chart contract gate: the single implementation CI and a local run share.
#
# `helm lint` alone is not enough: a `required` that cannot be resolved is only
# downgraded to an INFO log (helm v3.16.3 measured), so lint still exits 0. This
# script lints the chart and *also* renders it for real, then asserts the
# contracts the chart owes its operators:
#
#   a) default values render the migration Job, args are exactly `-migrate up`,
#      and it never passes `-allow-contract`
#   b) `migrations.job.enabled=false` drops the Job and its args
#   c) readinessProbe=/readyz, livenessProbe=/healthz, maxUnavailable=0
#   d) default values render no HTTPRoute
#   e) `httpRoute.enabled=true` without parentRefs fails rendering, naming the key
#   f) `httpRoute.enabled=true` without hostnames fails rendering, naming the key
#   g) a complete httpRoute renders exactly one HTTPRoute with the configured
#      parentRef, hostnames and rules; a rule without backendRefs gets the
#      chart's own Service
#   h) rules are rendered verbatim: multiple rules stay separate, `filters` pass
#      through untouched, an own backendRefs is kept, an empty one is filled in
#   i) `httpRoute.annotations` land in metadata.annotations
#   j) `ingress` and `httpRoute` can be enabled at the same time
#   k) an undeclared key below `httpRoute` fails both lint and rendering, naming
#      the key (the guard is the values schema, not the template)
#   l) the migration Job ceiling covers the biggest migration this repo ships:
#      0016_money_unit_scale is a single-transaction full-table UPDATE and takes
#      545-1105 s on 1e6 `usage_logs` rows (measured), so the default must be
#      well above the old 600 s — a ceiling below the real runtime kills the Job
#      mid-migration and rolls back (window stays down)
#
# Idempotent and read-only: it only runs helm/grep/awk and writes nothing but the
# mktemp directory below. It must pass when the checkout is mounted read-only —
# that is exactly how the local gate runs it.
#
# The chart path, the release name and the Service port are fixed on purpose and
# spelled exactly once below: `deploy/helm` is the chart, and the assertions
# expect the chart's own Service to be reachable as `<release>:<service_port>`.
#
# Usage (from the repository root): scripts/verify-helm-render.sh
set -eu
set -f # --set values contain `?`: split on spaces only, never glob

chart=deploy/helm
# Release name fixed: it is the fullname every assertion below expects.
release=c3api
# The chart's Service port, taken from `service.port` in deploy/helm/values.yaml.
# It appears here once so that no assertion invents a number of its own.
service_port=18080

# values.yaml deliberately leaves these empty (`required` in the templates forces
# the caller to supply them). The assertions only need the chart to render, so
# these are **placeholders, not real credentials**. They are spelled here and
# nowhere else, and no caller-supplied -f / --set is inherited: a local run
# cannot accidentally print a real Secret, and CI has no second copy to drift.
set_args='--set-string externalDatabase.dsn=postgres://ci:placeholder@db:5432/c3api?sslmode=disable --set-string externalRedis.addr=redis:6379 --set-string secrets.jwtSecret=ci-placeholder'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

fail() {
	echo "::error::$1"
	echo '--- rendered manifest ---'
	cat "$2"
	exit 1
}

# The HTTPRoute document of a render: helm prefixes every document with
# `# Source: <chart>/templates/<file>, so that marker is the reliable separator
# (a plain `grep -A` window would straddle neighbouring documents).
httproute_doc() { # $1 = rendered manifest, $2 = destination file
	awk '/^# Source: / { p = ($0 ~ /templates\/httproute\.yaml$/); next } p' "$1" >"$2"
}

# block FILE KEY — the body of the `  KEY:` block. parentRefs/hostnames/rules/
# annotations all sit one level below `spec:`/`metadata:` in the rendered
# HTTPRoute, so their entries are indented by four spaces and the block ends at
# the first line that is not.
block() { # $1 = document, $2 = key
	awk -v key="  $2:" '
		$0 == key { p = 1; print; next }
		p && ($0 !~ /^    /) { exit }
		p
	' "$1"
}

echo '==> helm lint (default values)'
helm lint "$chart" $set_args || {
	echo '::error::helm lint failed on the default values'
	exit 1
}

echo '==> helm lint (httpRoute.enabled=true)'
helm lint "$chart" $set_args \
	--set httpRoute.enabled=true \
	--set httpRoute.parentRefs[0].name=traefik-gateway \
	--set httpRoute.hostnames[0]=gw.example.com || {
	echo '::error::helm lint failed with httpRoute.enabled=true'
	exit 1
}

echo '==> render the chart with the default values'
helm template "$release" "$chart" $set_args >"$work/default.yaml"

echo '==> a) default values render the migration Job, args are exactly -migrate up'
grep -q '^kind: Job$' "$work/default.yaml" ||
	fail 'a) no Job rendered: templates/job-migrate.yaml produced nothing' "$work/default.yaml"
grep -A1 -e '- "-migrate"' "$work/default.yaml" | grep -q -e '- "up"' ||
	fail 'a) migration Job args are not "-migrate up"' "$work/default.yaml"
if grep -q 'allow-contract' "$work/default.yaml"; then
	fail 'a) migration Job must never pass -allow-contract' "$work/default.yaml"
fi

echo '==> b) migrations.job.enabled=false drops the Job'
helm template "$release" "$chart" $set_args \
	--set migrations.job.enabled=false >"$work/no-migrate.yaml"
if grep -q '^kind: Job$' "$work/no-migrate.yaml"; then
	fail 'b) Job is still rendered with migrations.job.enabled=false' "$work/no-migrate.yaml"
fi
if grep -q -e '- "-migrate"' "$work/no-migrate.yaml"; then
	fail 'b) migration args are still rendered with migrations.job.enabled=false' "$work/no-migrate.yaml"
fi

echo '==> c) Deployment: readiness=/readyz, liveness=/healthz, maxUnavailable=0'
grep -A3 'readinessProbe:' "$work/default.yaml" | grep -q 'path: /readyz' ||
	fail 'c) readinessProbe does not point at /readyz' "$work/default.yaml"
grep -A3 'livenessProbe:' "$work/default.yaml" | grep -q 'path: /healthz' ||
	fail 'c) livenessProbe does not point at /healthz' "$work/default.yaml"
grep -A1 'rollingUpdate:' "$work/default.yaml" | grep -qE '^[[:space:]]*maxUnavailable: 0$' ||
	fail 'c) strategy.rollingUpdate.maxUnavailable is not 0' "$work/default.yaml"

echo '==> d) default values render no HTTPRoute'
if grep -q '^kind: HTTPRoute$' "$work/default.yaml"; then
	fail 'd) an HTTPRoute is rendered although httpRoute.enabled defaults to false' "$work/default.yaml"
fi

echo '==> e) httpRoute.enabled=true without parentRefs fails rendering'
if helm template "$release" "$chart" $set_args \
	--set httpRoute.enabled=true >"$work/no-parentrefs.txt" 2>&1; then
	fail 'e) rendering succeeded although httpRoute.enabled=true carries no parentRefs' "$work/no-parentrefs.txt"
fi
grep -q 'httpRoute.parentRefs' "$work/no-parentrefs.txt" ||
	fail 'e) the failure does not name httpRoute.parentRefs' "$work/no-parentrefs.txt"

echo '==> f) httpRoute.enabled=true without hostnames fails rendering'
if helm template "$release" "$chart" $set_args \
	--set httpRoute.enabled=true \
	--set httpRoute.parentRefs[0].name=traefik-gateway >"$work/no-hostnames.txt" 2>&1; then
	fail 'f) rendering succeeded although httpRoute.enabled=true carries no hostnames' "$work/no-hostnames.txt"
fi
grep -q 'httpRoute.hostnames' "$work/no-hostnames.txt" ||
	fail 'f) the failure does not name httpRoute.hostnames' "$work/no-hostnames.txt"

echo '==> g) a complete httpRoute renders one HTTPRoute with its parentRef, hostnames and rules'
helm template "$release" "$chart" $set_args \
	--set httpRoute.enabled=true \
	--set httpRoute.parentRefs[0].name=traefik-gateway \
	--set httpRoute.parentRefs[0].namespace=infra \
	--set httpRoute.parentRefs[0].sectionName=websecure \
	--set httpRoute.parentRefs[0].port=443 \
	--set httpRoute.hostnames[0]=gw.example.com \
	--set httpRoute.hostnames[1]=api.example.com >"$work/route.yaml"
httproute_doc "$work/route.yaml" "$work/route.httproute.yaml"
[ -s "$work/route.httproute.yaml" ] ||
	fail 'g) httpRoute.enabled=true rendered no HTTPRoute document at all' "$work/route.yaml"
[ "$(grep -c '^kind: HTTPRoute$' "$work/route.yaml" || true)" -eq 1 ] ||
	fail 'g) expected exactly one HTTPRoute, the render contains none or several' "$work/route.yaml"
grep -q '^apiVersion: gateway.networking.k8s.io/v1$' "$work/route.httproute.yaml" ||
	fail 'g) HTTPRoute apiVersion is not gateway.networking.k8s.io/v1' "$work/route.httproute.yaml"
# metadata is part of the contract too: a document with the right spec but no
# name / no chart labels is still not the object this chart promises (`kubectl`
# would reject an empty name, and the labels are how the release is tracked).
[ "$(grep -cx "  name: $release" "$work/route.httproute.yaml" || true)" -eq 1 ] ||
	fail 'g) metadata.name is not the release fullname' "$work/route.httproute.yaml"
block "$work/route.httproute.yaml" labels >"$work/route.labels.yaml"
grep -qE '^    helm\.sh/chart: ' "$work/route.labels.yaml" ||
	fail 'g) metadata.labels does not carry helm.sh/chart' "$work/route.labels.yaml"
grep -qE "^    app\\.kubernetes\\.io/instance: $release$" "$work/route.labels.yaml" ||
	fail 'g) metadata.labels does not carry app.kubernetes.io/instance' "$work/route.labels.yaml"
block "$work/route.httproute.yaml" parentRefs >"$work/route.parentrefs.yaml"
grep -q 'name: traefik-gateway' "$work/route.parentrefs.yaml" ||
	fail 'g) spec.parentRefs does not carry the configured name' "$work/route.parentrefs.yaml"
grep -q 'namespace: infra' "$work/route.parentrefs.yaml" ||
	fail 'g) spec.parentRefs drops the namespace' "$work/route.parentrefs.yaml"
grep -q 'sectionName: websecure' "$work/route.parentrefs.yaml" ||
	fail 'g) spec.parentRefs drops the sectionName' "$work/route.parentrefs.yaml"
grep -q 'port: 443' "$work/route.parentrefs.yaml" ||
	fail 'g) spec.parentRefs drops the port' "$work/route.parentrefs.yaml"
block "$work/route.httproute.yaml" hostnames >"$work/route.hostnames.yaml"
grep -q -e '- gw.example.com' "$work/route.hostnames.yaml" ||
	fail 'g) spec.hostnames loses the first configured hostname' "$work/route.hostnames.yaml"
grep -q -e '- api.example.com' "$work/route.hostnames.yaml" ||
	fail 'g) spec.hostnames loses the second configured hostname' "$work/route.hostnames.yaml"
block "$work/route.httproute.yaml" rules >"$work/route.rules.yaml"
grep -q '^    - ' "$work/route.rules.yaml" ||
	fail 'g) spec.rules is not a list of rules' "$work/route.rules.yaml"
# The g) fixture has a single rule, so the only backendRefs in it is the first
# one's. Values come from the release name and service.port above — not from a
# number invented here.
grep -A1 'backendRefs:$' "$work/route.rules.yaml" | grep -q "name: $release" ||
	fail 'g) the rule backendRefs does not default to the chart Service name' "$work/route.rules.yaml"
grep -A2 'backendRefs:$' "$work/route.rules.yaml" | grep -q "port: $service_port" ||
	fail 'g) the rule backendRefs does not default to service.port' "$work/route.rules.yaml"

echo '==> h) rules render verbatim: no merging, filters kept, backendRefs defaults per rule'
cat >"$work/two-rules.values.yaml" <<'YAML'
httpRoute:
  enabled: true
  parentRefs:
    - name: traefik-gateway
  hostnames:
    - gw.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /
      filters:
        - type: ExtensionRef
          extensionRef:
            group: traefik.io
            kind: Middleware
            name: strip-prefix
    - matches:
        - path:
            type: PathPrefix
            value: /api
YAML
helm template "$release" "$chart" $set_args \
	-f "$work/two-rules.values.yaml" >"$work/two-rules.yaml"
httproute_doc "$work/two-rules.yaml" "$work/two-rules.httproute.yaml"
block "$work/two-rules.httproute.yaml" rules >"$work/two-rules.rules.yaml"
[ "$(grep -c '^    - ' "$work/two-rules.rules.yaml" || true)" -eq 2 ] ||
	fail 'h) the two rules were merged into one list item' "$work/two-rules.rules.yaml"
grep -q 'group: traefik.io' "$work/two-rules.rules.yaml" ||
	fail 'h) the ExtensionRef filter lost its group' "$work/two-rules.rules.yaml"
grep -q 'kind: Middleware' "$work/two-rules.rules.yaml" ||
	fail 'h) the ExtensionRef filter lost its kind' "$work/two-rules.rules.yaml"
grep -q 'name: strip-prefix' "$work/two-rules.rules.yaml" ||
	fail 'h) the ExtensionRef filter lost its name' "$work/two-rules.rules.yaml"
grep -q 'type: ExtensionRef' "$work/two-rules.rules.yaml" ||
	fail 'h) the ExtensionRef filter lost its type' "$work/two-rules.rules.yaml"
# The rule body itself must survive, not just its backendRefs. Both counts are
# anchored to the end of the line because `value: /` is a prefix of `value: /api`
# — an unanchored grep would be satisfied by the longer match alone.
[ "$(grep -cxE '[[:space:]]*value: /$' "$work/two-rules.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) the first rule no longer renders its `PathPrefix /` match' "$work/two-rules.rules.yaml"
[ "$(grep -cxE '[[:space:]]*value: /api$' "$work/two-rules.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) the second rule no longer renders its `PathPrefix /api` match' "$work/two-rules.rules.yaml"
[ "$(grep -c 'backendRefs:$' "$work/two-rules.rules.yaml" || true)" -eq 2 ] ||
	fail 'h) a rule that omits backendRefs did not get the chart Service' "$work/two-rules.rules.yaml"

echo '==> h) an own backendRefs is kept, an explicit empty one is filled in'
cat >"$work/own-backendrefs.values.yaml" <<'YAML'
httpRoute:
  enabled: true
  parentRefs:
    - name: traefik-gateway
  hostnames:
    - gw.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /own
      backendRefs:
        - name: other-service
          port: 8080
    - matches:
        - path:
            type: PathPrefix
            value: /empty
      backendRefs: []
YAML
helm template "$release" "$chart" $set_args \
	-f "$work/own-backendrefs.values.yaml" >"$work/own-backendrefs.yaml"
httproute_doc "$work/own-backendrefs.yaml" "$work/own-backendrefs.httproute.yaml"
block "$work/own-backendrefs.httproute.yaml" rules >"$work/own-backendrefs.rules.yaml"
[ "$(grep -c 'name: other-service' "$work/own-backendrefs.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) a rule that carries its own backendRefs lost it' "$work/own-backendrefs.rules.yaml"
[ "$(grep -c 'port: 8080' "$work/own-backendrefs.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) a rule that carries its own backendRefs had its port rewritten' "$work/own-backendrefs.rules.yaml"
[ "$(grep -c 'backendRefs:$' "$work/own-backendrefs.rules.yaml" || true)" -eq 2 ] ||
	fail 'h) an explicit empty backendRefs list was not filled in' "$work/own-backendrefs.rules.yaml"
[ "$(grep -c "name: $release" "$work/own-backendrefs.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) the chart Service was filled into exactly the rule with an empty backendRefs' "$work/own-backendrefs.rules.yaml"
[ "$(grep -c "port: $service_port" "$work/own-backendrefs.rules.yaml" || true)" -eq 1 ] ||
	fail 'h) the filled backendRefs does not use service.port' "$work/own-backendrefs.rules.yaml"

echo '==> i) httpRoute.annotations land in metadata.annotations'
cat >"$work/annotations.values.yaml" <<'YAML'
httpRoute:
  enabled: true
  annotations:
    example.com/owned-by: helm
  parentRefs:
    - name: traefik-gateway
  hostnames:
    - gw.example.com
YAML
helm template "$release" "$chart" $set_args \
	-f "$work/annotations.values.yaml" >"$work/annotations.yaml"
httproute_doc "$work/annotations.yaml" "$work/annotations.httproute.yaml"
block "$work/annotations.httproute.yaml" annotations >"$work/annotations.block.yaml"
grep -q 'example.com/owned-by: helm' "$work/annotations.block.yaml" ||
	fail 'i) httpRoute.annotations are missing from metadata.annotations' "$work/annotations.httproute.yaml"

echo '==> j) ingress.enabled=true and httpRoute.enabled=true render both kinds'
helm template "$release" "$chart" $set_args \
	--set ingress.enabled=true \
	--set httpRoute.enabled=true \
	--set httpRoute.parentRefs[0].name=traefik-gateway \
	--set httpRoute.hostnames[0]=gw.example.com >"$work/both.yaml"
grep -q '^kind: Ingress$' "$work/both.yaml" ||
	fail 'j) the Ingress disappeared when httpRoute.enabled=true' "$work/both.yaml"
grep -q '^kind: HTTPRoute$' "$work/both.yaml" ||
	fail 'j) no HTTPRoute rendered although httpRoute.enabled=true' "$work/both.yaml"

echo '==> k) an undeclared key below httpRoute fails lint and rendering, naming the key'
# Without this guard both cases exited 0: `rule` (a letter short of `rules`)
# silently fell back to the default catch-all rule, so the operator's path was
# dropped and everything stayed exposed; `enable` (misspelled `enabled`)
# short-circuits the template `if` and rendered no HTTPRoute at all. The guard is
# in values.schema.json — `additionalProperties: false` on the httpRoute object —
# and it stops both commands before anything is rendered.
if helm lint "$chart" $set_args --set httpRoute.rule=x >"$work/rule-lint.txt" 2>&1; then
	fail 'k) helm lint accepted the undeclared key httpRoute.rule' "$work/rule-lint.txt"
fi
grep -q 'Additional property' "$work/rule-lint.txt" ||
	fail 'k) helm lint on httpRoute.rule does not report an additional property' "$work/rule-lint.txt"
grep -q 'Additional property rule is not allowed' "$work/rule-lint.txt" ||
	fail 'k) helm lint on httpRoute.rule does not name the key' "$work/rule-lint.txt"

if helm template "$release" "$chart" $set_args --set httpRoute.rule=x >"$work/rule-template.txt" 2>&1; then
	fail 'k) helm template accepted the undeclared key httpRoute.rule' "$work/rule-template.txt"
fi
grep -q 'Additional property' "$work/rule-template.txt" ||
	fail 'k) helm template on httpRoute.rule does not report an additional property' "$work/rule-template.txt"
grep -q 'Additional property rule is not allowed' "$work/rule-template.txt" ||
	fail 'k) helm template on httpRoute.rule does not name the key' "$work/rule-template.txt"

if helm lint "$chart" $set_args --set httpRoute.enable=true >"$work/enable-lint.txt" 2>&1; then
	fail 'k) helm lint accepted the undeclared key httpRoute.enable' "$work/enable-lint.txt"
fi
grep -q 'Additional property' "$work/enable-lint.txt" ||
	fail 'k) helm lint on httpRoute.enable does not report an additional property' "$work/enable-lint.txt"
grep -q 'Additional property enable is not allowed' "$work/enable-lint.txt" ||
	fail 'k) helm lint on httpRoute.enable does not name the key' "$work/enable-lint.txt"

if helm template "$release" "$chart" $set_args --set httpRoute.enable=true >"$work/enable-template.txt" 2>&1; then
	fail 'k) helm template accepted the undeclared key httpRoute.enable' "$work/enable-template.txt"
fi
grep -q 'Additional property' "$work/enable-template.txt" ||
	fail 'k) helm template on httpRoute.enable does not report an additional property' "$work/enable-template.txt"
grep -q 'Additional property enable is not allowed' "$work/enable-template.txt" ||
	fail 'k) helm template on httpRoute.enable does not name the key' "$work/enable-template.txt"

echo '==> l) the migration Job ceiling clears the biggest shipped migration'
# 0016_money_unit_scale measured 545-1105 s on 1e6 usage_logs rows (real
# PostgreSQL; 545 s idle, 1105 s while the instance was still chewing the
# previous runs' dead tuples): a lower default kills the Job mid-migration,
# which rolls the whole transaction back and leaves the pre-upgrade window down.
# Assert a floor, not the exact number — raising the default is fine, dropping
# below the measurement is not.
deadline=$(awk '/^[[:space:]]*activeDeadlineSeconds:[[:space:]]*[0-9]+/ {print $2; exit}' "$work/default.yaml")
[ -n "${deadline:-}" ] ||
	fail 'l) no numeric activeDeadlineSeconds in the rendered migration Job' "$work/default.yaml"
[ "$deadline" -ge 3600 ] ||
	fail "l) migrations.job.activeDeadlineSeconds=$deadline is below the measured need (1e6 usage_logs rows = 545-1105 s; floor 3600)" "$work/default.yaml"

echo '==> all chart contracts hold'
