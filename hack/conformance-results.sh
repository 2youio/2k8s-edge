#!/bin/sh
# Packs what is worth keeping of a conformance run's artifacts, without the logs of the nodes.
# Usage: hack/conformance-results.sh <directory with the artifacts> <name>, which makes <name>.tar.gz
set -eu

from=$1 name=$2
mkdir "$name"
for dir in "$from"/*/conformance/*/; do # <artifact>/conformance/<run>
	job=${dir#"$from"/}
	mkdir "$name/${job%%/*}"
	for file in report.md junit_01.xml e2e.log run.json; do
		cp "$dir$file" "$name/${job%%/*}/"
	done
done
tar -czf "$name.tar.gz" "$name"
