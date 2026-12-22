package tunnel

import (
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// Counter receives byte counts; prometheus.Counter satisfies it.
type Counter interface{ Add(float64) }

// Uncounted is a Counter that keeps nothing.
type Uncounted struct{}

// Add does nothing.
func (Uncounted) Add(float64) {}

// copyBuffers are small: a hub holds thousands of mostly idle streams, and
// yamux keeps a per-session buffer as large as the largest write.
var copyBuffers = &sync.Pool{New: func() any { return new(copyBuffer) }}

type copyBuffer [8 << 10]byte

// Splice copies bytes both ways between a and b until either side ends,
// then closes both. ab and ba count bytes from a to b and back.
func Splice(a, b net.Conn, ab, ba Counter) {
	cp := func(dst, src net.Conn, c Counter) {
		wait := waiter(src)
		for wait() == nil && copyOnce(dst, src, c) == nil {
		}
		abort(a)
		abort(b)
	}
	done := make(chan struct{})
	go func() { cp(b, a, ab); close(done) }()
	cp(a, b, ba)
	<-done
}

// Splicer is Splice or SpliceHalves.
type Splicer func(a, b net.Conn, ab, ba Counter)

// Splice returns how the streams of a target are copied. A kubelet's are over when either side ends;
// a pod may speak any protocol.
func (h Header) Splice() Splicer {
	if h.Target == TargetPod {
		return SpliceHalves
	}
	return Splice
}

// SpliceHalves is Splice, but the end of one side is only passed on, and the other direction goes on.
// If a connection breaks, both end with an error; but a stream has no error, only an end, so that
// one which breaks beyond the tunnel, or minutes after its own end, looks like an end.
func SpliceHalves(a, b net.Conn, ab, ba Counter) {
	cp := func(dst, src net.Conn, c Counter) {
		wait, err := waiter(src), error(nil)
		for err == nil {
			_ = wait() // the read has its error
			err = copyOnce(dst, src, c)
		}
		if err == io.EOF && !cut(src) && closeWrite(dst) == nil {
			return
		}
		Reset(a)
		Reset(b)
	}
	done := make(chan struct{})
	go func() { cp(b, a, ab); close(done) }()
	cp(a, b, ba)
	<-done
	abort(a)
	abort(b)
}

// Reset closes c and ends its pending I/O. Its client sees an error, if c is one of TCP.
func Reset(c net.Conn) {
	if t, ok := c.(interface{ SetLinger(int) error }); ok {
		_ = t.SetLinger(0)
	}
	abort(c)
}

// cut reports whether the end of a stream is that of its tunnel.
func cut(src net.Conn) bool {
	st, ok := src.(*yamux.Stream)
	return ok && st.Session().IsClosed()
}

// closeWrite tells the other side of c that nothing more comes; reading goes on.
func closeWrite(c net.Conn) error {
	if t, ok := c.(interface{ CloseWrite() error }); ok {
		return t.CloseWrite()
	}
	return c.Close() // a yamux stream can still be read for minutes
}

// abort closes c and ends its pending I/O, which a yamux stream's Close does not.
func abort(c net.Conn) {
	_ = c.SetDeadline(time.Unix(1, 0))
	_ = c.Close()
}

// waiter returns a func that blocks until src has something to read, so that an
// idle stream holds no buffer. For kinds of conn it does not know it does not wait.
func waiter(src net.Conn) func() error {
	switch s := src.(type) {
	case *yamux.Stream:
		return func() error {
			s.Shrink() // yamux keeps the largest receive buffer otherwise
			_, err := s.Read(nil)
			return err
		}
	case *net.TCPConn, *net.UnixConn:
		rc, err := s.(syscall.Conn).SyscallConn()
		if err != nil {
			break
		}
		b := make([]byte, 1)
		ready := func(fd uintptr) bool {
			_, _, err := syscall.Recvfrom(int(fd), b, syscall.MSG_PEEK)
			return err != syscall.EAGAIN
		}
		return func() error { return rc.Read(ready) }
	}
	return func() error { return nil }
}

func copyOnce(dst io.Writer, src io.Reader, c Counter) error {
	buf := copyBuffers.Get().(*copyBuffer)
	defer copyBuffers.Put(buf)
	n, rerr := src.Read(buf[:])
	if n > 0 {
		w, err := dst.Write(buf[:n])
		c.Add(float64(w))
		if err != nil {
			return err
		}
	}
	return rerr
}
