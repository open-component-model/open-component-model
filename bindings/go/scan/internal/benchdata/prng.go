package benchdata

import "encoding/binary"

// prng is the splitmix64 generator. Fixtures need a sequence that is the same on every
// run and every platform, not randomness.
type prng struct {
	state uint64
}

func newPRNG(seed uint64) *prng {
	return &prng{state: seed}
}

func (p *prng) next() uint64 {
	p.state += 0x9e3779b97f4a7c15
	z := p.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// intN returns a number in [0, n). n must be positive and at most 1<<31.
func (p *prng) intN(n int) int {
	// The upper 31 bits always fit an int.
	return int(p.next()>>33) % n
}

// Read fills b. It never fails.
func (p *prng) Read(b []byte) (int, error) {
	n := len(b)
	for len(b) >= 8 {
		binary.LittleEndian.PutUint64(b, p.next())
		b = b[8:]
	}
	if len(b) > 0 {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], p.next())
		copy(b, tail[:])
	}
	return n, nil
}
