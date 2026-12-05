package bvc2

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func testBox(kind string, pieces ...[]byte) []byte {
	b := make([]byte, 8)
	copy(b[4:], kind)
	for _, p := range pieces {
		b = append(b, p...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}
func words(v ...uint32) []byte {
	b := make([]byte, 4*len(v))
	for i, n := range v {
		binary.BigEndian.PutUint32(b[i*4:], n)
	}
	return b
}
func fixture(kind string, wide bool) ([]byte, []byte) {
	sample := []byte{}
	for _, nal := range [][]byte{{0, 113, 0}, {0, 121, 0, 9, 2, 105, 0}, {0, 129, 0}} {
		sample = append(sample, words(uint32(len(nal)))...)
		sample = append(sample, nal...)
	}
	entry := testBox(kind, make([]byte, 78), testBox("bv2C", make([]byte, 128)))
	offset := func(n uint64) []byte {
		if wide {
			b := make([]byte, 8)
			binary.BigEndian.PutUint64(b, n)
			return testBox("co64", words(0, 1), b)
		}
		return testBox("stco", words(0, 1, uint32(n)))
	}
	build := func(n uint64) []byte {
		return testBox("moov", testBox("trak", testBox("mdia", testBox("minf", testBox("stbl", testBox("stsd", words(0, 1), entry), testBox("stsz", words(0, 0, 1, uint32(len(sample)))), testBox("stsc", words(0, 1, 1, 1, 1)), offset(n))))))
	}
	moov := build(0)
	moov = build(uint64(len(moov) + 8))
	return append(moov, testBox("mdat", sample)...), sample
}
func TestNormalize(t *testing.T) {
	for _, kind := range []string{"bvc2", "hvc1"} {
		for _, wide := range []bool{false, true} {
			input, sample := fixture(kind, wide)
			before := append([]byte(nil), input...)
			out, err := Normalize(input)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(input, before) {
				t.Fatal("mutated input")
			}
			if len(out) != len(input) {
				t.Fatal("changed file size")
			}
			if !bytes.Equal(out[len(out)-len(sample):], sample) {
				t.Fatal("changed samples")
			}
			if bytes.Contains(out, []byte("bv2C")) || !bytes.Contains(out, []byte("vvc1")) {
				t.Fatal("incorrect tags")
			}
			p := bytes.Index(out, []byte("vvcC")) + 4
			expected := []byte{0, 0, 0, 0, 255, 0, 21, 31, 1, 2, 105, 0, 3, 142, 0, 1, 0, 3, 0, 113, 0, 143, 0, 1, 0, 7, 0, 121, 0, 9, 2, 105, 0, 144, 0, 1, 0, 3, 0, 129, 0}
			if !bytes.Equal(out[p:p+len(expected)], expected) {
				t.Fatalf("configuration %x", out[p:p+len(expected)])
			}
		}
	}
}

// The real episode's initial SPS RBSP is 00 2d 02 69 00: two temporal
// sublayers, 4:2:0, profile 1, level 105. Keep this case separate from the
// single-layer synthetic fixture so the original rejection cannot recur.
func TestNormalizeEpisodeTwoSublayers(t *testing.T) {
	input, sample := fixture("bvc2", false)
	sps := []byte{0, 121, 0, 9, 2, 105, 0}
	p := bytes.Index(input, sps)
	if p < 0 {
		t.Fatal("missing fixture SPS")
	}
	input[p+3] = 0x2d
	before := append([]byte(nil), input...)
	out, err := Normalize(input)
	if err != nil {
		t.Fatal(err)
	}
	p = bytes.Index(out, []byte("vvcC")) + 4
	want := []byte{0, 0, 0, 0, 0xff, 0, 0x25, 0x1f, 1, 2, 105, 0, 3}
	if !bytes.Equal(out[p:p+len(want)], want) {
		t.Fatalf("two-layer configuration header = %x, want %x", out[p:p+len(want)], want)
	}
	if !bytes.Equal(input, before) || !bytes.Equal(out[len(out)-len(sample):], before[len(before)-len(sample):]) {
		t.Fatal("input or samples changed")
	}
	if !bytes.Contains(out[p:p+128], []byte{0, 121, 0, 0x2d, 2, 105, 0}) {
		t.Fatal("original SPS not retained in vvcC")
	}
}

func TestMalformed(t *testing.T) {
	input, _ := fixture("bvc2", false)
	for i := 0; i < len(input); i++ {
		if _, err := Normalize(input[:i]); err == nil {
			t.Fatalf("accepted truncated file at %d", i)
		}
	}
	bad := append([]byte(nil), input...)
	p := bytes.Index(bad, []byte("stco"))
	binary.BigEndian.PutUint32(bad[p+12:p+16], 1)
	if _, err := Normalize(bad); err == nil {
		t.Fatal("accepted sample outside mdat")
	}
	bad = append([]byte(nil), input...)
	p = bytes.Index(bad, []byte("mdat")) + 4
	binary.BigEndian.PutUint32(bad[p:p+4], 0xffffffff)
	if _, err := Normalize(bad); err == nil {
		t.Fatal("accepted invalid NAL")
	}
}
func TestConfigurationRejectsUnsupported(t *testing.T) {
	for _, sample := range [][]byte{{}, append(words(3), 0, 129, 0), append(words(7), 0, 121, 0, 0, 2, 105, 0)} {
		if _, err := configuration(sample); err == nil {
			t.Fatal("accepted incomplete parameter sets")
		}
	}
	sps := []byte{0, 121, 0x10, 0x2d, 2, 105, 0} // leading ids shift h[1]
	pps := []byte{0, 129, 0}
	sample := append(words(uint32(len(sps))), sps...)
	sample = append(sample, words(uint32(len(pps)))...)
	sample = append(sample, pps...)
	if _, err := configuration(sample); err == nil {
		t.Fatal("accepted nonzero SPS/VPS id")
	}
}
func FuzzNormalize(f *testing.F) {
	b, _ := fixture("bvc2", false)
	f.Add(b)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		before := append([]byte(nil), data...)
		_, _ = Normalize(data)
		if !bytes.Equal(data, before) {
			t.Fatal("input changed")
		}
	})
}
