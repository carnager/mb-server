package bz2

import (
	"bytes"
	"io"
	"math/rand/v2"
	"os/exec"
	"testing"
)

func compress(t *testing.T, level string, data []byte) []byte {
	t.Helper()
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 not installed")
	}
	cmd := exec.Command("bzip2", level, "-c")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sample(n int) []byte {
	rng := rand.New(rand.NewPCG(1, 2))
	b := make([]byte, n)
	for i := range b {
		b[i] = "abcdefgh\t\n0123"[rng.IntN(14)]
	}
	return b
}

func read(b []byte) ([]byte, error) {
	z := NewReader(bytes.NewReader(b), int64(len(b)))
	defer z.Close()
	return io.ReadAll(z)
}

func TestRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 5000, 3_500_000} {
		want := sample(n)
		got, err := read(compress(t, "-9", want))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("size %d: err %v, got %d bytes", n, err, len(got))
		}
	}
}

// Parallel compressors write many complete streams back to back.
func TestConcatenatedStreams(t *testing.T) {
	a, b := sample(1_200_000), sample(300_000)
	got, err := read(append(compress(t, "-1", a), compress(t, "-9", b)...))
	if err != nil || !bytes.Equal(got, append(a, b...)) {
		t.Errorf("err %v, got %d bytes", err, len(got))
	}
}

func TestDamage(t *testing.T) {
	good := compress(t, "-9", sample(2_000_000))
	bad := bytes.Clone(good)
	bad[len(bad)/2] ^= 0x10
	if _, err := read(bad); err == nil {
		t.Error("corrupted data was accepted")
	}
	if _, err := read(good[:len(good)/2]); err == nil {
		t.Error("truncated data was accepted")
	}
}

func TestCloseEarly(t *testing.T) {
	b := compress(t, "-1", sample(3_000_000))
	z := NewReader(bytes.NewReader(b), int64(len(b)))
	io.ReadFull(z, make([]byte, 10))
	z.Close()
}
