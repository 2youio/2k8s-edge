// Package joinenv has what deploy/node/join.sh takes for its values, for those that come from ConfigMaps.
package joinenv

import (
	"errors"
	"regexp"
	"strings"
)

// Keys of ConfigMaps, and their variables in join.sh and node.env.
const (
	HubURLKey      = "hub-url"
	PodSignerKey   = "pod-signer"
	ReleasesURLKey = "releases-url"

	HubURL      = "HUB_URL"
	PodSigner   = "POD_SIGNER"
	ReleasesURL = "RELEASES_URL"
)

var valueRE = regexp.MustCompile(`^[][A-Za-z0-9._:/,=@%+~-]*$`)

// CheckValue refuses what systemd would not read as it is.
func CheckValue(s string) error {
	if !valueRE.MatchString(s) {
		return errors.New("has a character that is not allowed")
	}
	return nil
}

// CheckHubURL checks the start of a hub's address.
func CheckHubURL(s string) error {
	if host, ok := strings.CutPrefix(s, "wss://"); !ok || host == "" {
		return errors.New("must start with wss://")
	}
	return nil
}
