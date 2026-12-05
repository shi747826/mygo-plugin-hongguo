package cenc

import (
	"bytes"
	"testing"
)

// ByteVC2 is recorded in frma only; neutralizing the encryption boxes must
// restore that codec on the sample entry instead of leaving the encv fallback.
func TestDecryptRestoresByteVC2FromFrma(t *testing.T) {
	file, _ := fixture([]byte("0123456789abcdef"), [][]byte{[]byte("sample")})
	p := bytes.Index(file, []byte("frma")) + 4 // payload follows the type
	copy(file[p:p+4], "bvc2")

	out, err := Decrypt(file, []byte("0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	moov, err := findBox(out, 0, len(out), "moov")
	if err != nil {
		t.Fatal(err)
	}
	trak, err := findChild(out, moov, "trak")
	if err != nil {
		t.Fatal(err)
	}
	mdia, err := findChild(out, trak, "mdia")
	if err != nil {
		t.Fatal(err)
	}
	minf, err := findChild(out, mdia, "minf")
	if err != nil {
		t.Fatal(err)
	}
	stbl, err := findChild(out, minf, "stbl")
	if err != nil {
		t.Fatal(err)
	}
	stsd, err := findChild(out, stbl, "stsd")
	if err != nil {
		t.Fatal(err)
	}
	entries := parse(out, stsd.start, stsd.end)
	if len(entries) != 1 || entries[0].typ != "bvc2" {
		t.Fatalf("sample entry = %+v, want one bvc2", entries)
	}
	if bytes.Contains(out, []byte("encv")) || bytes.Contains(out, []byte("sinf")) {
		t.Fatal("encryption signaling survived")
	}
}
