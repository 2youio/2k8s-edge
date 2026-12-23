package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/util/diff"
	"k8s.io/client-go/util/workqueue"
)

// compareAll asks both servers all cases, each until it is as wanted or for as long as wait, and prints how the answers differ.
func compareAll(ctx context.Context, core *cluster, edge server, offline bool, wait time.Duration, out io.Writer) error {
	if !offline { // else the node could not know them
		if err := core.apply(ctx); err != nil {
			return err
		}
	}
	tokens, err := core.tokens(ctx)
	if err != nil {
		return err
	}
	results := make([]error, len(cases))
	workqueue.ParallelizeUntil(ctx, atOnce, len(cases), func(i int) {
		results[i] = cases[i].check(ctx, &core.server, &edge, tokens[cases[i].as], offline, wait)
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failed, differ := 0, 0
	for i, c := range cases {
		if err := results[i]; err != nil {
			fmt.Fprintf(out, "FAILED %s: %s %s: %v\n", c.name, cmp.Or(c.method, http.MethodGet), c.path, err)
			failed++
		} else if want := c.wanted(offline); want != same {
			fmt.Fprintf(out, "%d %s: %s\n", want.code, c.name, want.why)
			differ++
		}
	}
	fmt.Fprintf(out, "%d requests: %d answers as the apiserver's, %d differ as they should, %d failed\n",
		len(cases), len(cases)-failed-differ, differ, failed)
	if failed > 0 {
		return fmt.Errorf("%d answers are not as they should be", failed)
	}
	return nil
}

// atOnce is how many cases run at a time: the watches take seconds.
const atOnce = 8

func (c testCase) wanted(offline bool) expected {
	if offline {
		return c.offline
	}
	return c.online
}

// check asks both until the answers are as wanted, for as long as wait: the cache may be a moment behind.
func (c testCase) check(ctx context.Context, core, edge *server, authorization string, offline bool, wait time.Duration) error {
	for end := time.Now().Add(wait); ; {
		err := c.once(ctx, core, edge, authorization, offline)
		if err == nil || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (c testCase) once(ctx context.Context, core, edge *server, authorization string, offline bool) error {
	var ours *answer
	var edgeErr error
	asked := make(chan struct{})
	go func() {
		ours, edgeErr = edge.ask(ctx, c.request, authorization)
		close(asked)
	}()
	theirs, err := core.ask(ctx, c.request, authorization)
	<-asked
	if err != nil {
		return fmt.Errorf("the apiserver: %w", err)
	}
	if edgeErr != nil {
		return fmt.Errorf("2k8s-kube-api: %w", edgeErr)
	}
	return judge(theirs, ours, c.wanted(offline))
}

// difference is of two answers that should be the same.
type difference struct{ theirs, ours *answer }

func (d difference) Error() string {
	return "the answers differ (- the apiserver, + 2k8s-kube-api):\n" + diff.Diff(d.theirs, d.ours)
}

// judge returns why ours is not as wanted.
func judge(theirs, ours *answer, want expected) error {
	if ours.Code == http.StatusServiceUnavailable && theirs.Code != ours.Code && ours.retryAfter == "" {
		return errors.New("503 without Retry-After")
	}
	differ := theirs.Code != ours.Code || theirs.ContentType != ours.ContentType || !reflect.DeepEqual(theirs.Body, ours.Body)
	switch {
	case want == same && differ:
		return difference{theirs, ours}
	case want == same:
		return nil
	case !differ && !want.may:
		return fmt.Errorf("the answers are the same, but should differ: %s", want.why)
	case differ && ours.Code != want.code:
		return fmt.Errorf("2k8s-kube-api answers %d, not %d: %v", ours.Code, want.code, ours.Body)
	}
	return nil
}
