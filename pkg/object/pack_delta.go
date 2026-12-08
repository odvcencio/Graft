package object

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

func encodeDeltaVarint(v uint64) []byte {
	if v == 0 {
		return []byte{0}
	}
	out := make([]byte, 0, 10)
	for v > 0 {
		b := byte(v & 0x7f)
		v >>= 7
		if v > 0 {
			b |= 0x80
		}
		out = append(out, b)
	}
	return out
}

func decodeDeltaVarint(r io.ByteReader) (uint64, error) {
	var (
		value uint64
		shift uint
	)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		value |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return value, nil
		}
		shift += 7
		if shift > 63 {
			return 0, fmt.Errorf("delta varint too large")
		}
	}
}

// encodeOfsDeltaDistance encodes a backward distance for OFS_DELTA entries.
func encodeOfsDeltaDistance(distance uint64) []byte {
	if distance == 0 {
		return []byte{0}
	}
	b := []byte{byte(distance & 0x7f)}
	for distance >>= 7; distance > 0; distance >>= 7 {
		distance--
		b = append([]byte{byte((distance & 0x7f) | 0x80)}, b...)
	}
	return b
}

func decodeOfsDeltaDistance(data []byte) (uint64, int, error) {
	if len(data) == 0 {
		return 0, 0, fmt.Errorf("ofs-delta distance truncated")
	}
	i := 0
	c := data[i]
	i++
	offset := uint64(c & 0x7f)
	for c&0x80 != 0 {
		if i >= len(data) {
			return 0, 0, fmt.Errorf("ofs-delta distance truncated")
		}
		if i >= 10 || offset > (^uint64(0)>>7)-1 {
			return 0, 0, fmt.Errorf("ofs-delta distance overflow")
		}
		c = data[i]
		i++
		offset = ((offset + 1) << 7) | uint64(c&0x7f)
	}
	return offset, i, nil
}

// buildInsertOnlyDelta returns a valid Git delta stream by encoding the target
// object as literal insert chunks. Kept for fallback and baseline tests.
func buildInsertOnlyDelta(base, target []byte) []byte {
	var out bytes.Buffer
	out.Write(encodeDeltaVarint(uint64(len(base))))
	out.Write(encodeDeltaVarint(uint64(len(target))))
	emitDeltaInserts(&out, target)
	return out.Bytes()
}

const (
	deltaMinMatchLen  = 8
	deltaHashBlockLen = 8
	deltaMaxBaseIndex = 1 << 24 // 16 MiB cap for hash-indexed copy matching
)

// buildDelta encodes target relative to base using Git-compatible COPY + INSERT
// instructions backed by an 8-byte block hash table over base. Falls back to
// literal inserts when base or target is shorter than deltaMinMatchLen.
func buildDelta(base, target []byte) []byte {
	if len(base) < deltaMinMatchLen || len(target) < deltaMinMatchLen || len(base) > deltaMaxBaseIndex {
		return buildInsertOnlyDelta(base, target)
	}

	var out bytes.Buffer
	out.Write(encodeDeltaVarint(uint64(len(base))))
	out.Write(encodeDeltaVarint(uint64(len(target))))

	// Build a compact open-addressed / direct-mapped anchor table over stride-4
	// 8-byte blocks of base (capped at 64K buckets -> 256 KB stack/heap friendly).
	const stride = 4
	numBlocks := (len(base)-deltaHashBlockLen)/stride + 1
	tableBits := 10
	for (1<<tableBits) < numBlocks && tableBits < 16 {
		tableBits++
	}
	tableMask := uint64((1 << tableBits) - 1)
	// Store base offset + 1 (0 means empty slot). Keep 2-way associative slots
	// so recent and earlier anchors both remain reachable.
	table := make([][2]uint32, 1<<tableBits)
	for pos := 0; pos+deltaHashBlockLen <= len(base); pos += stride {
		h := hashDeltaBlock8(base[pos:]) & tableMask
		slot := &table[h]
		slot[1] = slot[0]
		slot[0] = uint32(pos + 1)
	}

	encodeDeltaStream(&out, base, target, table, tableMask)
	return out.Bytes()
}

func encodeDeltaStream(out *bytes.Buffer, base, target []byte, table [][2]uint32, tableMask uint64) {
	litStart := 0
	tPos := 0
	for tPos+deltaHashBlockLen <= len(target) {
		h := hashDeltaBlock8(target[tPos:]) & tableMask
		slot := table[h]

		bestBaseOff := 0
		bestTargetStart := tPos
		bestLen := 0

		for _, candPlusOne := range slot {
			if candPlusOne == 0 {
				continue
			}
			bOff := int(candPlusOne - 1)
			if binary.LittleEndian.Uint64(base[bOff:]) != binary.LittleEndian.Uint64(target[tPos:]) {
				continue
			}
			mLen := deltaHashBlockLen
			maxRem := len(base) - bOff
			if remT := len(target) - tPos; remT < maxRem {
				maxRem = remT
			}
			for mLen < maxRem && base[bOff+mLen] == target[tPos+mLen] {
				mLen++
			}
			back := 0
			for bOff-back > 0 && tPos-back > litStart && base[bOff-back-1] == target[tPos-back-1] {
				back++
			}
			totalLen := mLen + back
			if totalLen > bestLen {
				bestBaseOff = bOff - back
				bestTargetStart = tPos - back
				bestLen = totalLen
			}
		}

		if bestLen >= deltaMinMatchLen {
			if bestTargetStart > litStart {
				emitDeltaInserts(out, target[litStart:bestTargetStart])
			}
			emitDeltaCopies(out, bestBaseOff, bestLen)
			tPos = bestTargetStart + bestLen
			litStart = tPos
			continue
		}
		tPos++
	}
	if litStart < len(target) {
		emitDeltaInserts(out, target[litStart:])
	}
}

func hashDeltaBlock8(b []byte) uint64 {
	v := binary.LittleEndian.Uint64(b)
	return (v * 0x9e3779b97f4a7c15) >> 32
}

func emitDeltaInserts(out *bytes.Buffer, data []byte) {
	for pos := 0; pos < len(data); {
		chunk := len(data) - pos
		if chunk > 127 {
			chunk = 127
		}
		out.WriteByte(byte(chunk))
		out.Write(data[pos : pos+chunk])
		pos += chunk
	}
}

func emitDeltaCopies(out *bytes.Buffer, offset, length int) {
	const maxCopyChunk = 0xffffff
	for length > 0 {
		chunk := length
		if chunk > maxCopyChunk {
			chunk = maxCopyChunk
		}
		var cmd byte = 0x80
		var args [7]byte
		nArgs := 0

		off := uint32(offset)
		if b := byte(off); b != 0 {
			cmd |= 0x01
			args[nArgs] = b
			nArgs++
		}
		if b := byte(off >> 8); b != 0 {
			cmd |= 0x02
			args[nArgs] = b
			nArgs++
		}
		if b := byte(off >> 16); b != 0 {
			cmd |= 0x04
			args[nArgs] = b
			nArgs++
		}
		if b := byte(off >> 24); b != 0 {
			cmd |= 0x08
			args[nArgs] = b
			nArgs++
		}

		// In Git's pack delta encoding, omitted size bytes decode as 0x10000.
		if chunk != 0x10000 {
			sz := uint32(chunk)
			if b := byte(sz); b != 0 {
				cmd |= 0x10
				args[nArgs] = b
				nArgs++
			}
			if b := byte(sz >> 8); b != 0 {
				cmd |= 0x20
				args[nArgs] = b
				nArgs++
			}
			if b := byte(sz >> 16); b != 0 {
				cmd |= 0x40
				args[nArgs] = b
				nArgs++
			}
		}

		out.WriteByte(cmd)
		out.Write(args[:nArgs])
		offset += chunk
		length -= chunk
	}
}

// applyDelta applies Git delta instructions to base and returns the result.
func applyDelta(base, delta []byte) ([]byte, error) {
	dr := bytes.NewReader(delta)

	baseSize, err := decodeDeltaVarint(dr)
	if err != nil {
		return nil, fmt.Errorf("read base size: %w", err)
	}
	if baseSize != uint64(len(base)) {
		return nil, fmt.Errorf("delta base size mismatch: got %d want %d", baseSize, len(base))
	}
	resultSize, err := decodeDeltaVarint(dr)
	if err != nil {
		return nil, fmt.Errorf("read result size: %w", err)
	}
	if resultSize > maxDecompressedObjectSize {
		return nil, fmt.Errorf("delta result size %d exceeds maximum (%d bytes)", resultSize, maxDecompressedObjectSize)
	}

	out := make([]byte, 0, resultSize)
	for dr.Len() > 0 {
		cmd, err := dr.ReadByte()
		if err != nil {
			return nil, err
		}
		if cmd&0x80 != 0 {
			var (
				offset int64
				size   int64
			)
			if cmd&0x01 != 0 {
				b, err := readDeltaCopyArgByte(dr, "offset byte 0")
				if err != nil {
					return nil, err
				}
				offset |= int64(b)
			}
			if cmd&0x02 != 0 {
				b, err := readDeltaCopyArgByte(dr, "offset byte 1")
				if err != nil {
					return nil, err
				}
				offset |= int64(b) << 8
			}
			if cmd&0x04 != 0 {
				b, err := readDeltaCopyArgByte(dr, "offset byte 2")
				if err != nil {
					return nil, err
				}
				offset |= int64(b) << 16
			}
			if cmd&0x08 != 0 {
				b, err := readDeltaCopyArgByte(dr, "offset byte 3")
				if err != nil {
					return nil, err
				}
				offset |= int64(b) << 24
			}
			if cmd&0x10 != 0 {
				b, err := readDeltaCopyArgByte(dr, "size byte 0")
				if err != nil {
					return nil, err
				}
				size |= int64(b)
			}
			if cmd&0x20 != 0 {
				b, err := readDeltaCopyArgByte(dr, "size byte 1")
				if err != nil {
					return nil, err
				}
				size |= int64(b) << 8
			}
			if cmd&0x40 != 0 {
				b, err := readDeltaCopyArgByte(dr, "size byte 2")
				if err != nil {
					return nil, err
				}
				size |= int64(b) << 16
			}
			if size == 0 {
				size = 0x10000
			}
			if offset < 0 || size < 0 || offset+size > int64(len(base)) {
				return nil, fmt.Errorf("delta copy out of bounds")
			}
			if uint64(len(out))+uint64(size) > resultSize {
				return nil, fmt.Errorf("delta copy exceeds declared result size %d", resultSize)
			}
			out = append(out, base[offset:offset+size]...)
			continue
		}

		if cmd == 0 {
			return nil, fmt.Errorf("invalid delta command: 0")
		}
		if uint64(len(out))+uint64(cmd) > resultSize {
			return nil, fmt.Errorf("delta insert exceeds declared result size %d", resultSize)
		}
		insert := make([]byte, int(cmd))
		if _, err := io.ReadFull(dr, insert); err != nil {
			return nil, fmt.Errorf("delta insert: %w", err)
		}
		out = append(out, insert...)
	}

	if uint64(len(out)) != resultSize {
		return nil, fmt.Errorf("delta result size mismatch: got %d expected %d", len(out), resultSize)
	}
	return out, nil
}

func readDeltaCopyArgByte(r io.ByteReader, field string) (byte, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, fmt.Errorf("delta copy %s: %w", field, err)
	}
	return b, nil
}
