#!/bin/sh
# A new certificate: the operator works again.
set -eu
kubectl apply -n "$NS" -f - <<'EOF'
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: after
spec:
  secretName: after
  dnsNames: [after.cert-manager]
  issuerRef:
    name: self-signed
EOF
kubectl wait -n "$NS" --for=condition=Ready --timeout=5m certificate/after
