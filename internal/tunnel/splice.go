package tunnel

import (
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// Counter receives byte counts; prometheus.Counter satisfies it.
type Counter interface{ Add(float64) }

// copyBuffers are small: a hub holds thousands of mostly idle streams, and
// yamux keeps a per-session buffer as large as the largest write.
var copyBuffers = sync.Pool{New: func() any { return new([8 << 10]byte) }}

// Splice copies bytes both ways between a and b until either side ends,
// then closes both. ab and ba count bytes from a to b and back; either may be nil.
func Splice(a, b net.Conn, ab, ba Counter) {
	cp := func(dst, src net.Conn, c Counter) {
		copyConn(dst, src, c)
		abort(a)
		abort(b)
	}
	done := make(chan struct{})
	go func() { cp(b, a, ab); close(done) }()
	cp(a, b, ba)
	<-done
}

// abort closes c and ends its pending I/O, which a yamux stream's Close does not.
func abort(c net.Conn) {
	_ = c.SetDeadline(time.Unix(1, 0))
	_ = c.Close()
}

func copyConn(dst, src net.Conn, c Counter) {
	stream, isStream := src.(*yamux.Stream)
	for {
		// An empty read of a yamux stream waits for data: no buffer is held meanwhile.
		if isStream {
			if _, err := stream.Read(nil); err != nil {
				return
			}
		}
		if !copyOnce(dst, src, c) {
			return
		}
	}
}

func copyOnce(dst io.Writer, src io.Reader, c Counter) bool {
	buf := copyBuffers.Get().(*[8 << 10]byte)
	defer copyBuffers.Put(buf)
	n, rerr := src.Read(buf[:])
	if n > 0 {
		w, err := dst.Write(buf[:n])
		if c != nil {
			c.Add(float64(w))
		}
		if err != nil {
			return false
		}
	}
	return rerr == nil
}
