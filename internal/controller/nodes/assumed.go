package nodes

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Assumed holds what a controller has given to nodes and the cache may not show yet.
type Assumed[T any] struct{ m map[string]assumption[T] }

type assumption[T any] struct {
	uid types.UID
	v   T
}

// Put notes what n is being given, before the write.
func (a *Assumed[T]) Put(n *corev1.Node, v T) {
	if a.m == nil {
		a.m = map[string]assumption[T]{}
	}
	a.m[n.Name] = assumption[T]{n.UID, v}
}

// Get returns what n was given by a write that failed or is not in the cache yet.
func (a *Assumed[T]) Get(n *corev1.Node) (T, bool) {
	as, ok := a.m[n.Name]
	return as.v, ok && as.uid == n.UID
}

// Drop forgets what n was given.
func (a *Assumed[T]) Drop(n *corev1.Node) { delete(a.m, n.Name) }

// AllOthers returns what nodes other than n were given, also those that are gone.
func (a *Assumed[T]) AllOthers(n *corev1.Node) []T {
	var out []T
	for name, as := range a.m {
		if name != n.Name {
			out = append(out, as.v)
		}
	}
	return out
}

// Others returns what nodes other than n were given. It forgets nodes that are gone from all,
// and those that shown reports to have it.
func (a *Assumed[T]) Others(n *corev1.Node, all []corev1.Node, shown func(*corev1.Node, T) bool) []T {
	live := map[string]*corev1.Node{}
	for i := range all {
		if _, ok := a.m[all[i].Name]; ok {
			live[all[i].Name] = &all[i]
		}
	}
	var out []T
	for name, as := range a.m {
		if o := live[name]; o == nil || o.UID != as.uid || shown(o, as.v) {
			delete(a.m, name)
		} else if name != n.Name {
			out = append(out, as.v)
		}
	}
	return out
}
