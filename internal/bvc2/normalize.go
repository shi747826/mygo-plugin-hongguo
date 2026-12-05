// Package bvc2 normalizes compatible ByteVC2 MP4 signaling to VVC.
package bvc2

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrUnsupported indicates a layout or codec that this narrow normalizer cannot handle.
var ErrUnsupported = errors.New("unsupported ByteVC2 MP4")

type box struct {
	start, payload, end int
	kind                string
}

func boxes(data []byte, start, end int) ([]box, error) {
	if start < 0 || end < start || end > len(data) {
		return nil, errors.New("invalid box bounds")
	}
	var out []box
	for p := start; p < end; {
		if end-p < 8 {
			return nil, errors.New("truncated MP4 box header")
		}
		n := uint64(binary.BigEndian.Uint32(data[p : p+4]))
		header := 8
		if n == 1 {
			if end-p < 16 {
				return nil, errors.New("truncated extended MP4 box header")
			}
			n = binary.BigEndian.Uint64(data[p+8 : p+16])
			header = 16
		} else if n == 0 {
			n = uint64(end - p)
		}
		if n < uint64(header) || n > uint64(end-p) {
			return nil, errors.New("invalid MP4 box size")
		}
		out = append(out, box{p, p + header, p + int(n), string(data[p+4 : p+8])})
		p += int(n)
	}
	return out, nil
}

func child(data []byte, parent box, kind string) (box, error) {
	kids, err := boxes(data, parent.payload, parent.end)
	if err != nil {
		return box{}, err
	}
	var found box
	count := 0
	for _, b := range kids {
		if b.kind == kind {
			found = b
			count++
		}
	}
	if count != 1 {
		return box{}, fmt.Errorf("%w: expected one %s box", ErrUnsupported, kind)
	}
	return found, nil
}

// Normalize returns a separate buffer with bvc2/bv2C signaling rewritten to
// vvc1/vvcC. Samples and offsets remain unchanged. Input must be decrypted and
// stripped of CENC signaling. Only nonfragmented MP4 with in-band first-sample
// VPS/SPS/PPS and four-byte NAL lengths is supported. A legacy hvc1 label with
// a definitive bv2C child is accepted as well. This does not decode the video.
func Normalize(data []byte) ([]byte, error) {
	top, err := boxes(data, 0, len(data))
	if err != nil {
		return nil, err
	}
	var moov box
	count := 0
	for _, b := range top {
		if b.kind == "moof" {
			return nil, fmt.Errorf("%w: fragmented MP4", ErrUnsupported)
		}
		if b.kind == "moov" {
			moov = b
			count++
		}
	}
	if count != 1 {
		return nil, fmt.Errorf("%w: expected one moov", ErrUnsupported)
	}
	tracks, err := boxes(data, moov.payload, moov.end)
	if err != nil {
		return nil, err
	}
	var entry, cfg, stbl box
	matches := 0
	for _, trak := range tracks {
		if trak.kind != "trak" {
			continue
		}
		table := trak
		for _, kind := range []string{"mdia", "minf", "stbl"} {
			table, err = child(data, table, kind)
			if err != nil {
				return nil, err
			}
		}
		sd, e := child(data, table, "stsd")
		if e != nil {
			return nil, e
		}
		if sd.end-sd.payload < 8 {
			return nil, errors.New("truncated stsd")
		}
		entries, e := boxes(data, sd.payload+8, sd.end)
		if e != nil {
			return nil, e
		}
		if uint64(len(entries)) != uint64(binary.BigEndian.Uint32(data[sd.payload+4:sd.payload+8])) {
			return nil, errors.New("stsd entry count mismatch")
		}
		for _, en := range entries {
			if en.kind != "bvc2" && en.kind != "hvc1" {
				continue
			}
			if en.end-en.payload < 78 {
				return nil, errors.New("truncated visual sample entry")
			}
			kids, e := boxes(data, en.payload+78, en.end)
			if e != nil {
				return nil, e
			}
			for _, c := range kids {
				if c.kind == "sinf" {
					return nil, fmt.Errorf("%w: CENC signaling remains", ErrUnsupported)
				}
				if c.kind == "bv2C" {
					entry = en
					cfg = c
					stbl = table
					matches++
				}
			}
		}
	}
	if matches != 1 {
		return nil, fmt.Errorf("%w: expected one bv2C configuration", ErrUnsupported)
	}
	sample, err := firstSample(data, stbl, entry)
	if err != nil {
		return nil, err
	}
	record, err := configuration(sample)
	if err != nil {
		return nil, err
	}
	if len(record) > cfg.end-cfg.payload {
		return nil, fmt.Errorf("%w: vvcC exceeds available space", ErrUnsupported)
	}
	out := append([]byte(nil), data...)
	copy(out[entry.start+4:entry.start+8], "vvc1")
	copy(out[cfg.start+4:cfg.start+8], "vvcC")
	clear(out[cfg.payload:cfg.end])
	copy(out[cfg.payload:cfg.end], record)
	return out, nil
}

func firstSample(data []byte, stbl, entry box) ([]byte, error) {
	sz, err := child(data, stbl, "stsz")
	if err != nil {
		return nil, err
	}
	if sz.end-sz.payload < 12 {
		return nil, errors.New("truncated stsz")
	}
	n := binary.BigEndian.Uint32(data[sz.payload+8 : sz.payload+12])
	size := binary.BigEndian.Uint32(data[sz.payload+4 : sz.payload+8])
	if n == 0 {
		return nil, errors.New("empty sample table")
	}
	if size == 0 {
		if uint64(n)*4 > uint64(sz.end-sz.payload-12) {
			return nil, errors.New("truncated sample sizes")
		}
		size = binary.BigEndian.Uint32(data[sz.payload+12 : sz.payload+16])
	}
	sc, err := child(data, stbl, "stsc")
	if err != nil {
		return nil, err
	}
	if sc.end-sc.payload < 20 {
		return nil, errors.New("truncated stsc")
	}
	chunks := binary.BigEndian.Uint32(data[sc.payload+4 : sc.payload+8])
	if chunks == 0 || uint64(chunks)*12 > uint64(sc.end-sc.payload-8) {
		return nil, errors.New("invalid stsc count")
	}
	if binary.BigEndian.Uint32(data[sc.payload+8:sc.payload+12]) != 1 || binary.BigEndian.Uint32(data[sc.payload+12:sc.payload+16]) == 0 {
		return nil, errors.New("invalid first chunk")
	}
	sd, err := child(data, stbl, "stsd")
	if err != nil {
		return nil, err
	}
	entries, err := boxes(data, sd.payload+8, sd.end)
	if err != nil {
		return nil, err
	}
	idx := binary.BigEndian.Uint32(data[sc.payload+16 : sc.payload+20])
	if idx == 0 || uint64(idx) > uint64(len(entries)) || entries[idx-1].start != entry.start {
		return nil, fmt.Errorf("%w: first sample uses another description", ErrUnsupported)
	}
	kids, err := boxes(data, stbl.payload, stbl.end)
	if err != nil {
		return nil, err
	}
	var offset uint64
	tables := 0
	for _, b := range kids {
		width := 0
		if b.kind == "stco" {
			width = 4
		}
		if b.kind == "co64" {
			width = 8
		}
		if width == 0 {
			continue
		}
		tables++
		if b.end-b.payload < 8 {
			return nil, errors.New("truncated chunk offsets")
		}
		num := binary.BigEndian.Uint32(data[b.payload+4 : b.payload+8])
		if num == 0 || uint64(num)*uint64(width) > uint64(b.end-b.payload-8) {
			return nil, errors.New("invalid chunk offset count")
		}
		if width == 4 {
			offset = uint64(binary.BigEndian.Uint32(data[b.payload+8 : b.payload+12]))
		} else {
			offset = binary.BigEndian.Uint64(data[b.payload+8 : b.payload+16])
		}
	}
	if tables != 1 || size == 0 || offset > uint64(len(data)) || uint64(size) > uint64(len(data))-offset {
		return nil, errors.New("invalid first sample bounds")
	}
	top, err := boxes(data, 0, len(data))
	if err != nil {
		return nil, err
	}
	inMdat := false
	for _, b := range top {
		if b.kind == "mdat" && offset >= uint64(b.payload) && offset+uint64(size) <= uint64(b.end) {
			inMdat = true
		}
	}
	if !inMdat {
		return nil, errors.New("first sample is outside mdat")
	}
	return data[int(offset) : int(offset)+int(size)], nil
}

// Configuration construction adapted from sunnysky123/hongguo-web, commit
// 4664a3912839f93e206845a1167361fbd60d3e69, server/src/core/mp4.js.
// See LICENSE for the original MIT permission notice.
func configuration(sample []byte) ([]byte, error) {
	sets := map[byte][]byte{}
	for p := 0; p < len(sample); {
		if len(sample)-p < 4 {
			return nil, errors.New("truncated NAL length")
		}
		n := uint64(binary.BigEndian.Uint32(sample[p : p+4]))
		p += 4
		if n < 2 || n > uint64(len(sample)-p) {
			return nil, errors.New("invalid NAL length")
		}
		nal := sample[p : p+int(n)]
		p += int(n)
		if nal[0]&0xc0 != 0 || nal[1]&7 == 0 {
			return nil, errors.New("invalid VVC NAL header")
		}
		kind := (nal[1] >> 3) & 31
		if kind >= 14 && kind <= 16 && sets[kind] == nil {
			sets[kind] = nal
		}
	}
	if sets[15] == nil || sets[16] == nil {
		return nil, fmt.Errorf("%w: first sample lacks SPS/PPS", ErrUnsupported)
	}
	var h []byte
	sps := sets[15]
	for i := 2; i < len(sps) && len(h) < 5; i++ {
		if i+2 < len(sps) && sps[i] == 0 && sps[i+1] == 0 && sps[i+2] == 3 {
			h = append(h, 0, 0)
			i += 2
		} else {
			h = append(h, sps[i])
		}
	}
	if len(h) < 5 || h[1]&1 == 0 {
		return nil, fmt.Errorf("%w: SPS profile/tier/level missing", ErrUnsupported)
	}
	// The reference reads h[1] directly, which is only valid when both leading
	// SPS ids are zero (the normal case and the real episode). Reject others
	// instead of deriving a wrong layer/chroma count.
	if h[0] != 0 {
		return nil, fmt.Errorf("%w: nonzero SPS or VPS id", ErrUnsupported)
	}
	// The SPS field is max_sublayers_minus1; vvcC stores the layer count.
	// Real ByteVC2 titles use two layers, so encode the actual count.
	maxSublayersMinus1 := (h[1] >> 5) & 7
	chroma := (h[1] >> 3) & 3
	out := []byte{0, 0, 0, 0, 0xff, 0, ((maxSublayersMinus1 + 1) << 4) | 4 | chroma, 0x1f, 1, h[2], h[3], h[4], 0}
	for _, kind := range []byte{14, 15, 16} {
		nal := sets[kind]
		if nal == nil {
			continue
		}
		if len(nal) > 65535 {
			return nil, fmt.Errorf("%w: parameter set too large", ErrUnsupported)
		}
		out[12]++
		out = append(out, 0x80|kind, 0, 1, byte(len(nal)>>8), byte(len(nal)))
		out = append(out, nal...)
	}
	return out, nil
}
