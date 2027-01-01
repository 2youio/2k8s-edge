# Rules for agents

- Keep commit messages, PR descriptions and code comments short and precise.
- In a code review, report every issue found. Do not limit their number.
- This repository is public: no private names, addresses, host names or issue keys, in commit messages either.
- Build and test with the Go toolchain of `go.mod`: `go vet ./...` and `go test ./...`. The cluster tests are in [tests/cluster](tests/cluster/README.md).
