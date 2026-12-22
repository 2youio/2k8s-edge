package cache

import "net/http"

// Caller is an authenticated client, for Config.NonResource to answer or to ask
// the apiserver for.
type Caller interface {
	// Identity is the client's; trust it only after Vouch or an answer to Send.
	Identity() Identity
	// Send sends the GET r, of a path on the apiserver, with the client's own
	// credentials. An error means that the apiserver could not be reached in time;
	// in the background, or with nothing else to answer, that is a longer time.
	Send(r *http.Request, background bool) (*http.Response, error)
	// Refused forgets the client's credentials, after a 401 of the apiserver's own.
	Refused()
	// Vouch returns nil if the client may be given what is stored for its identity,
	// else the error to answer.
	Vouch() error
	// Passthrough sends r to the apiserver as it is; offline the client gets an error.
	Passthrough(w http.ResponseWriter, r *http.Request)
	// Fail answers err as a Status; an error that is no API error is a 503.
	Fail(w http.ResponseWriter, r *http.Request, err error)
}

type caller struct {
	c  *Cache
	cl *client
}

// Caller returns id with the accepted credentials it used last, nil if there are none.
func (c *Cache) Caller(id Identity) Caller {
	if cl := c.credential(id); cl != nil {
		return caller{c, cl}
	}
	return nil
}

func (a caller) Identity() Identity { return a.cl.id }

func (a caller) Send(r *http.Request, background bool) (*http.Response, error) {
	return a.c.get(r.Context(), a.cl, r.URL.EscapedPath(), r.URL.Query(), r.Header.Clone(), background)
}

func (a caller) Refused() { a.c.refused(a.cl) }

func (a caller) Vouch() error {
	if !a.cl.known {
		return a.c.unavailable()
	}
	return nil
}

func (a caller) Passthrough(w http.ResponseWriter, r *http.Request) { a.c.passthrough(w, r, a.cl) }

func (a caller) Fail(w http.ResponseWriter, r *http.Request, err error) {
	if !isStatus(err) {
		err = a.c.unavailable()
	}
	writeStatus(w, r, err)
}
