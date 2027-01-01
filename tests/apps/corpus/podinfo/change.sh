#!/bin/sh
# A change of the Deployment, which its new pod must show.
set -eu
kubectl -n "$NS" set env deploy/podinfo PODINFO_UI_MESSAGE=changed
kubectl -n "$NS" rollout status deploy/podinfo --timeout 5m
kubectl -n "$NS" exec deploy/podinfo -c podinfo -- curl -fsS http://localhost:9898 | grep '"message": "changed"'
