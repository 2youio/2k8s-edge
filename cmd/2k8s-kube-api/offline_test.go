package main

import (
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/2youio/2k8s-edge/internal/apitest"
)

// Only ServiceAccounts may read the issuer's keys by default.
func TestNodesMayReadTheKeys(t *testing.T) {
	want := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:service-account-issuer-discovery"}
	for _, o := range apitest.Decode(t, "../../deploy/node/rbac.yaml") {
		if b, ok := o.(*rbacv1.ClusterRoleBinding); ok && b.RoleRef == want &&
			slices.Contains(b.Subjects, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: "system:nodes"}) {
			return
		}
	}
	t.Fatalf("%s is not bound to the nodes", want.Name)
}
