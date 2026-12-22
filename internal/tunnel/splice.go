package tunnel

import (
	"io"
	"sync"
)

// Counter receives byte counts; prometheus.Counter satisfies it.
type Counter interface{ Add(float64) }

type countingWriter struct {
	w io.Writer
	c Counter
}

func (cw countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.c.Add(float64(n))
	}
	return n, err
}

// Splice copies bytes both ways between a and b until either side ends,
// then closes both. ab and ba count bytes from a to b and back; either may be nil.
func Splice(a, b io.ReadWriteCloser, ab, ba Counter) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = a.Close(); _ = b.Close() }) }
	cp := func(dst io.Writer, src io.Reader, c Counter) {
		if c != nil {
			dst = countingWriter{dst, c}
		}
		_, _ = io.Copy(dst, src)
		closeBoth()
	}
	done := make(chan struct{})
	go func() { cp(b, a, ab); close(done) }()
	cp(a, b, ba)
	<-done
}
