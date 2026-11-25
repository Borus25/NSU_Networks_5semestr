package proxy

import "golang.org/x/sys/unix"

// buffer is a fixed-capacity byte queue.
//
//	data: [ consumed | pending bytes | free space ]
//	       0        start          end            cap
//
// Memory per buffer never grows: when the tail is full, pending bytes are
// moved to the front. This is what keeps memory per client bounded.
type buffer struct {
	data       []byte
	start, end int
}

func newBuffer(size int) buffer {
	return buffer{data: make([]byte, size)}
}

// Len is the number of bytes waiting to be consumed.
func (b *buffer) Len() int { return b.end - b.start }

// Free is the number of bytes that can still be appended.
func (b *buffer) Free() int { return len(b.data) - b.Len() }

// Bytes returns pending bytes without consuming them.
func (b *buffer) Bytes() []byte { return b.data[b.start:b.end] }

// Consume drops n pending bytes from the front.
func (b *buffer) Consume(n int) {
	b.start += n
	if b.start == b.end {
		b.start, b.end = 0, 0
	}
}

// Append copies p into the buffer. The caller must check Free first;
// it is used only for short SOCKS replies.
// Append adds all of p to the queue, or returns false without changing it.
func (b *buffer) Append(p []byte) bool {
	if len(p) > b.Free() {
		return false
	}
	if len(p) > len(b.data)-b.end {
		b.end = copy(b.data, b.data[b.start:b.end])
		b.start = 0
	}
	b.end += copy(b.data[b.end:], p)
	return true
}

// ReadFrom performs exactly one read(2) from fd into free space.
// It returns n > 0 on data, n == 0 && err == nil on EOF.
func (b *buffer) ReadFrom(fd int) (int, error) {
	b.compact()
	if b.end == len(b.data) {
		return 0, unix.ENOBUFS // caller must not ask for POLLIN when full
	}
	n, err := unix.Read(fd, b.data[b.end:])
	if n > 0 {
		b.end += n
		return n, nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

// WriteTo performs exactly one write(2) of pending bytes to fd.
// A partial write is normal: the rest stays in the buffer.
func (b *buffer) WriteTo(fd int) (int, error) {
	if b.Len() == 0 {
		return 0, nil
	}
	n, err := unix.Write(fd, b.Bytes())
	if n > 0 {
		b.Consume(n)
		return n, nil
	}
	return 0, err
}

func (b *buffer) compact() {
	if b.start == 0 || b.end < len(b.data) {
		return
	}
	n := copy(b.data, b.data[b.start:b.end])
	b.start, b.end = 0, n
}
