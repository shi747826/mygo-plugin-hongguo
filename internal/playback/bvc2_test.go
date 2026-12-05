package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/beilunyang/openhongguo/sdk/model"
)

// Minimal unencrypted MP4 with the actual two-layer SPS prefix. No real
// media/account data is checked in; normalization is verified by the package tests.
func bvc2Fixture() []byte {
	words := func(v ...uint32) []byte {
		b := make([]byte, 4*len(v))
		for i, n := range v {
			binary.BigEndian.PutUint32(b[4*i:], n)
		}
		return b
	}
	box := func(kind string, parts ...[]byte) []byte {
		b := append(make([]byte, 4), kind...)
		for _, p := range parts {
			b = append(b, p...)
		}
		binary.BigEndian.PutUint32(b, uint32(len(b)))
		return b
	}
	var sample []byte
	for _, nal := range [][]byte{{0, 121, 0, 0x2d, 2, 105, 0}, {0, 129, 0}} {
		sample = append(sample, words(uint32(len(nal)))...)
		sample = append(sample, nal...)
	}
	entry := box("bvc2", make([]byte, 78), box("bv2C", make([]byte, 128)))
	build := func(offset uint32) []byte {
		return box("moov", box("trak", box("mdia", box("minf", box("stbl", box("stsd", words(0, 1), entry), box("stsz", words(0, 0, 1, uint32(len(sample)))), box("stsc", words(0, 1, 1, 1, 1)), box("stco", words(0, 1, offset)))))))
	}
	moov := build(0)
	moov = build(uint32(len(moov) + 8))
	return append(moov, box("mdat", sample)...)
}

func TestBVC2NeverBypassesPreparation(t *testing.T) {
	data := bvc2Fixture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	pb := &model.Playback{Streams: []model.Stream{{URL: srv.URL, Definition: "1080p", Codec: "bytevc2"}}}
	m := fakeManager(t, "")
	s, err := m.Prepare(context.Background(), pb, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.URL == srv.URL {
		t.Fatal("returned unsupported BVC2 to browser")
	}
	args, err := os.ReadFile(os.Getenv("PLAYBACK_FAKE_ARGS"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(args)
	if !strings.Contains(text, "input-vvc.mp4") || !strings.Contains(text, "libx264") || !strings.Contains(text, "avc1") {
		t.Fatalf("missing local transcode: %s", text)
	}
	if strings.Contains(text, srv.URL) {
		t.Fatal("FFmpeg read unnormalized remote media")
	}
	for _, part := range strings.Split(text, "\n") {
		if strings.HasSuffix(part, "input-vvc.mp4") {
			if _, err := os.Stat(part); !os.IsNotExist(err) {
				t.Fatal("temporary normalized input retained")
			}
		}
	}
	mobile, err := New(DisableFFmpeg)
	if err != nil {
		t.Fatal(err)
	}
	defer mobile.Close()
	if _, err = mobile.Prepare(context.Background(), pb, ""); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("mobile BVC2: %v", err)
	}
	data = []byte("invalid ByteVC2 private data")
	if _, err = m.Prepare(context.Background(), pb, ""); err == nil || bytes.Contains([]byte(err.Error()), data) {
		t.Fatalf("malformed input accepted or leaked: %v", err)
	}
}
