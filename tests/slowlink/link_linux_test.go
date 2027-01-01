package slowlink

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The link is a TUN device: what is sent to farIP comes back from farIP to nearIP, shaped. Both ends are
// so connections of this kernel, with its real TCP, and the host needs no qdisc.
const (
	nearIP = "10.9.0.1"
	farIP  = "10.9.0.2"
	mtu    = 1500
)

// link is one direction: a rate, then a delay, behind a drop-tail queue.
type link struct {
	rate  float64 // bytes/s
	delay time.Duration
	queue int // bytes

	mu       sync.Mutex
	free     time.Time // when the last packet has left the queue
	drops    int
	maxQueue time.Duration
	out      chan packet
}

type packet struct {
	at time.Time
	b  []byte
}

func newLink(c cell) *link {
	return &link{rate: float64(c.Kbit) * 1000 / 8, delay: time.Duration(c.RTT) * time.Millisecond / 2, queue: c.Queue,
		out: make(chan packet, 1<<16)}
}

func (l *link) send(b []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	wait := max(l.free.Sub(now), 0)
	if int(wait.Seconds()*l.rate)+len(b) > l.queue {
		l.drops++
		return
	}
	l.maxQueue = max(l.maxQueue, wait)
	l.free = now.Add(wait + time.Duration(float64(len(b))/l.rate*float64(time.Second)))
	l.out <- packet{l.free.Add(l.delay), b}
}

func (l *link) deliver(tun *os.File) {
	for p := range l.out {
		time.Sleep(time.Until(p.at))
		_, _ = tun.Write(p.b)
	}
}

func run(t *testing.T, cmd string) {
	t.Helper()
	f := strings.Fields(cmd)
	if out, err := exec.Command(f[0], f[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", cmd, err, out)
	}
}

// shape makes the link of c, in this process's own network namespace.
func shape(t *testing.T, c cell) (up, down *link) {
	t.Helper()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ifr, err := unix.NewIfreq("slow0")
	if err != nil {
		t.Fatal(err)
	}
	ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		t.Fatal(err)
	}
	tun := os.NewFile(uintptr(fd), "tun")
	run(t, "ip link set lo up")
	run(t, "ip addr add "+nearIP+"/24 dev slow0")
	run(t, fmt.Sprintf("ip link set slow0 up mtu %d txqueuelen 10000", mtu))
	up, down = newLink(c), newLink(c)
	go up.deliver(tun)
	go down.deliver(tun)
	go func() {
		for {
			b := make([]byte, mtu)
			n, err := tun.Read(b)
			if err != nil {
				return
			}
			b = b[:n]
			if n < 40 || b[0]>>4 != 4 || b[9] != unix.IPPROTO_TCP {
				continue
			}
			tcp := b[int(b[0]&15)*4:]
			src, dst := [4]byte(b[12:]), [4]byte(b[16:])
			copy(b[12:], dst[:]) // swapped addresses leave the checksums as they are
			copy(b[16:], src[:])
			if int(binary.BigEndian.Uint16(tcp[2:])) == port {
				up.send(b)
			} else {
				down.send(b)
			}
		}
	}()
	return up, down
}
