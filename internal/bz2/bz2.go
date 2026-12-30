// Package bz2 decompresses bzip2 files on all cores.
//
// bzip2 data is a run of independent blocks, each starting with a 48-bit
// marker at an arbitrary bit offset. We find the markers, wrap every block
// into a tiny bzip2 stream of its own, and let compress/bzip2 decode those in
// parallel. Block checksums are still verified.
package bz2

import (
	"bytes"
	"compress/bzip2"
	"fmt"
	"io"
	"runtime"
)

const (
	blockMagic = 0x314159265359
	endMagic   = 0x177245385090
	magicMask  = 1<<48 - 1
	scanChunk  = 4 << 20
)

type marker struct {
	bit   int64
	block bool // false for an end-of-stream marker
	err   error
}

// candidates[b] has bit k set when b can be the second byte of a window in
// which a marker starts k bits into the first byte.
var candidates = func() (t [256]uint8) {
	for k := range 8 {
		for _, m := range []uint64{blockMagic, endMagic} {
			t[byte(m>>(32+k))] |= 1 << k
		}
	}
	return
}()

// scan sends the position of every marker, then one at the end of the file.
func scan(r io.ReaderAt, size int64, out chan<- marker, stop <-chan struct{}) {
	defer close(out)
	send := func(m marker) bool {
		select {
		case out <- m:
			return true
		case <-stop:
			return false
		}
	}
	buf := make([]byte, scanChunk+6)
	for base := int64(0); base < size; base += scanChunk {
		n, err := r.ReadAt(buf, base)
		if err != nil && err != io.EOF {
			send(marker{err: err})
			return
		}
		b := buf[:n]
		for i := 0; i < scanChunk && i+1 < len(b); i++ {
			ks := candidates[b[i+1]]
			if ks == 0 {
				continue
			}
			var w uint64
			for j := range 7 { // bytes past the end count as zero
				w <<= 8
				if i+j < len(b) {
					w |= uint64(b[i+j])
				}
			}
			for k := range 8 {
				if ks&(1<<k) == 0 {
					continue
				}
				if v := w >> (8 - k) & magicMask; v == blockMagic || v == endMagic {
					if !send(marker{bit: (base+int64(i))*8 + int64(k), block: v == blockMagic}) {
						return
					}
				}
			}
		}
	}
	send(marker{bit: size * 8})
}

// decode decompresses the single block stored in bits [from, to).
func decode(r io.ReaderAt, from, to int64) ([]byte, error) {
	if to-from < 80 {
		return nil, fmt.Errorf("bz2: truncated block at bit %d", from)
	}
	raw := make([]byte, (to+7)/8-from/8+1) // one spare zero byte for shifting
	if _, err := r.ReadAt(raw[:len(raw)-1], from/8); err != nil && err != io.EOF {
		return nil, err
	}
	shift := uint(from % 8)
	if shift > 0 {
		for i := range len(raw) - 1 {
			raw[i] = raw[i]<<shift | raw[i+1]>>(8-shift)
		}
	}
	bits := to - from
	crc := raw[6:10] // the stream checksum of a single block is the block's own

	var in bytes.Buffer
	in.Grow(len(raw) + 24)
	in.WriteString("BZh9")
	in.Write(raw[:bits/8])
	rest := uint(bits % 8)
	acc := uint64(0)
	if rest > 0 {
		acc = uint64(raw[bits/8] >> (8 - rest))
	}
	var tail [10]byte
	for i := range 6 {
		tail[i] = byte(uint64(endMagic) >> (40 - 8*i))
	}
	copy(tail[6:], crc)
	for _, b := range tail {
		acc = acc<<8 | uint64(b)
		in.WriteByte(byte(acc >> rest))
	}
	if rest > 0 {
		in.WriteByte(byte(acc << (8 - rest)))
	}

	out := bytes.NewBuffer(make([]byte, 0, 1<<20))
	if _, err := out.ReadFrom(bzip2.NewReader(&in)); err != nil {
		return nil, fmt.Errorf("bz2: block at bit %d: %w", from, err)
	}
	return out.Bytes(), nil
}

type segment struct {
	from, to int64
	block    bool
	data     chan []byte
	err      error // set before data is sent
}

type reader struct {
	src  io.ReaderAt
	segs chan *segment
	stop chan struct{}
	cur  []byte
	err  error
}

// NewReader returns a stream of the decompressed contents of r. Close must be
// called to release its goroutines.
func NewReader(r io.ReaderAt, size int64) io.ReadCloser {
	workers := runtime.GOMAXPROCS(0)
	z := &reader{src: r, segs: make(chan *segment, workers*2), stop: make(chan struct{})}
	markers := make(chan marker, workers)
	jobs := make(chan *segment)
	go scan(r, size, markers, z.stop)
	for range workers {
		go func() {
			for s := range jobs {
				var data []byte
				data, s.err = decode(r, s.from, s.to)
				s.data <- data
			}
		}()
	}
	go func() {
		defer close(z.segs)
		defer close(jobs)
		var prev *marker
		for m := range markers {
			if m.err != nil {
				s := &segment{block: true, err: m.err, data: make(chan []byte, 1)}
				s.data <- nil
				select {
				case z.segs <- s:
				case <-z.stop:
				}
				return
			}
			if prev != nil {
				s := &segment{from: prev.bit, to: m.bit, block: prev.block, data: make(chan []byte, 1)}
				select {
				case z.segs <- s:
				case <-z.stop:
					return
				}
				if s.block {
					jobs <- s
				}
			}
			prev = &m
		}
	}()
	return z
}

func (z *reader) Read(p []byte) (int, error) {
	for len(z.cur) == 0 {
		if z.err != nil {
			return 0, z.err
		}
		s, ok := <-z.segs
		if !ok {
			z.err = io.EOF
			continue
		}
		if !s.block {
			continue
		}
		z.cur = <-s.data
		if s.err == nil {
			continue
		}
		// Compressed data can contain a marker by chance (about once per
		// 30 TB). The block then really extends past the next marker.
		z.cur, z.err = nil, s.err
		for range 2 {
			next, ok := <-z.segs
			if !ok {
				break
			}
			if data, err := decode(z.src, s.from, next.to); err == nil {
				z.cur, z.err = data, nil
				break
			}
		}
	}
	n := copy(p, z.cur)
	z.cur = z.cur[n:]
	return n, nil
}

func (z *reader) Close() error {
	close(z.stop)
	for range z.segs { // let the dispatcher finish
	}
	return nil
}
