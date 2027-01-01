#!/bin/sh
# In the client pod: asks the app each second, and notes when it answered.
while :; do
    timeout 5 sh /scripts/smoke.sh ping >/tmp/ping 2>&1 && date +%s >>/state/answers
    sleep 1
done
