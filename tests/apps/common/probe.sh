#!/bin/sh
# Installs the program of images/client-*: one per node, which keeps an informer of ConfigMaps, and takes part in an election.
# A node's clients ask the program on their node.
set -eu
[ "$1" = install ] || exit 0
kubectl -n "$NS" apply -f - <<END
apiVersion: v1
kind: ServiceAccount
metadata: {name: probe}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: probe}
rules:
  - {apiGroups: [""], resources: [configmaps], verbs: [get, list, watch, create]}
  - {apiGroups: [coordination.k8s.io], resources: [leases], verbs: [get, create, update, patch]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: probe}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: probe}
subjects: [{kind: ServiceAccount, name: probe, namespace: $NS}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: gone, labels: {probe: "yes"}}
data: {value: gone}
---
apiVersion: v1
kind: Service
metadata: {name: probe}
spec: {selector: {app: probe}, ports: [{port: 8080}], internalTrafficPolicy: Local}
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: probe}
spec:
  selector: {matchLabels: {app: probe}}
  template:
    metadata: {labels: {app: probe}}
    spec:
      serviceAccountName: probe
      terminationGracePeriodSeconds: 5
      containers:
        - name: probe
          image: $IMAGES
          imagePullPolicy: Never
          env:
            - {name: NAMESPACE, value: $NS}
            - {name: POD, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
          readinessProbe: {httpGet: {path: /ping, port: 8080}, periodSeconds: 2}
          resources: {requests: {cpu: 50m, memory: 64Mi}}
END
