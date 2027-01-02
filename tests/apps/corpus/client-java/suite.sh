#!/bin/sh
# The client's tests, built in the image. They find the cluster as any program in a pod does.
set -eu
exec sh /common/maven.sh /src/e2e '' -De2e.skip=false
