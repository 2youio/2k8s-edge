#!/bin/sh
# ping | write <value> | check <value>, in the client pod. The data is the certificate: that of before must serve.
set -eu
case $1 in
ping | check)
    printenv ca.crt >/tmp/ca.crt
    curl -fsS -m 4 --cacert /tmp/ca.crt -o /dev/null "https://server.$NS/healthz"
    ;;
esac
