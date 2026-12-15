#!/bin/sh
set -eu

helm version --short

chart=charts/agent-stack-k8s
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

set -- --set agentToken=test --set image=test:latest
helm lint "$chart" "$@"
helm package "$chart" --destination "$tmp"
helm template test "$tmp"/*.tgz "$@" >/dev/null
helm template test "$tmp"/*.tgz "$@" --set 'controllerEnv[0].name=EXAMPLE,controllerEnv[0].value=ok' >/dev/null

if helm template test "$tmp"/*.tgz "$@" --set 'controllerEnv[0].value=bad' 2>"$tmp/error" >/dev/null
then
  echo 'Helm accepted a controllerEnv entry without a name' >&2
  exit 1
fi
grep -Fq "'/controllerEnv/0': missing property 'name'" "$tmp/error" || {
  cat "$tmp/error" >&2
  exit 1
}
