// Command manifests writes the manifests of a release into dist/.
package main

import (
	"fmt"
	"os"

	"github.com/2youio/2k8s-edge/internal/manifests"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: go run ./hack/manifests <version> <image of 2k8s-hub>")
		os.Exit(2)
	}
	if err := manifests.Write("deploy", "dist", os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "manifests:", err)
		os.Exit(1)
	}
}
