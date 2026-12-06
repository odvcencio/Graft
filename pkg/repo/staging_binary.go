package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/odvcencio/graft/pkg/object"
)

var stagingBinaryMagic = [4]byte{'G', 'I', 'D', 'X'}

const (
	stagingBinaryVersion    uint16 = 2
	stagingBinaryHeaderSize        = 4 + 2 + 4

	stgFlagHasEntityListHash uint16 = 1 << 0
	stgFlagConflict          uint16 = 1 << 1
	stgFlagHasBaseBlob       uint16 = 1 << 2
	stgFlagHasOursBlob       uint16 = 1 << 3
	stgFlagHasTheirsBlob     uint16 = 1 << 4
	stgFlagHasChangeTime     uint16 = 1 << 5
	stgFlagHasFileID         uint16 = 1 << 6
	stgFlagHasDiagnostics    uint16 = 1 << 7
	stgFlagRawBlobString     uint16 = 1 << 8 // fallback when BlobHash is empty or non-64-hex

	stgModeShift uint16 = 9
	stgModeMask  uint16 = 0x7 << stgModeShift
	stgModeEmpty uint16 = 0 << stgModeShift
	stgModeFile  uint16 = 1 << stgModeShift
	stgModeExec  uint16 = 2 << stgModeShift
	stgModeMod   uint16 = 3 << stgModeShift
	stgModeOther uint16 = 7 << stgModeShift
)

func isStagingBinary(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], stagingBinaryMagic[:])
}

// MarshalStagingBinary encodes s into the deterministic, checksummed GIDX v2
// binary staging format.
func MarshalStagingBinary(s *Staging) ([]byte, error) {
	paths := make([]string, 0, len(s.Entries))
	for p, e := range s.Entries {
		if e != nil {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	var buf bytes.Buffer
	buf.Grow(stagingBinaryHeaderSize + len(paths)*112 + sha256.Size)
	buf.Write(stagingBinaryMagic[:])
	_ = binary.Write(&buf, binary.BigEndian, stagingBinaryVersion)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(paths)))

	var raw32 [32]byte
	for _, p := range paths {
		e := s.Entries[p]
		if len(p) > 0xffff {
			return nil, fmt.Errorf("staging path too long (%d bytes): %q", len(p), p)
		}

		var flags uint16
		blobIsRaw32 := decodeHex32(string(e.BlobHash), &raw32)
		if !blobIsRaw32 {
			flags |= stgFlagRawBlobString
		}
		if e.EntityListHash != "" {
			flags |= stgFlagHasEntityListHash
		}
		if e.Conflict {
			flags |= stgFlagConflict
		}
		if e.BaseBlobHash != "" {
			flags |= stgFlagHasBaseBlob
		}
		if e.OursBlobHash != "" {
			flags |= stgFlagHasOursBlob
		}
		if e.TheirsBlobHash != "" {
			flags |= stgFlagHasTheirsBlob
		}
		if e.HasChangeTime {
			flags |= stgFlagHasChangeTime
		}
		if e.HasFileID {
			flags |= stgFlagHasFileID
		}
		if len(e.ExtractionDiagnostics) > 0 {
			flags |= stgFlagHasDiagnostics
		}

		switch e.Mode {
		case "":
			flags |= stgModeEmpty
		case object.TreeModeFile:
			flags |= stgModeFile
		case object.TreeModeExecutable:
			flags |= stgModeExec
		case object.TreeModeModule:
			flags |= stgModeMod
		default:
			flags |= stgModeOther
		}

		var hdr [4]byte
		binary.BigEndian.PutUint16(hdr[0:2], flags)
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(p)))
		buf.Write(hdr[:])
		buf.WriteString(p)

		if flags&stgModeMask == stgModeOther {
			writeLenPrefixedString(&buf, e.Mode)
		}

		if blobIsRaw32 {
			buf.Write(raw32[:])
		} else {
			writeLenPrefixedString(&buf, string(e.BlobHash))
		}

		var statBuf [16]byte
		binary.BigEndian.PutUint64(statBuf[0:8], uint64(e.ModTime))
		binary.BigEndian.PutUint64(statBuf[8:16], uint64(e.Size))
		buf.Write(statBuf[:])

		if flags&stgFlagHasEntityListHash != 0 {
			writeHashCompact(&buf, e.EntityListHash)
		}
		if flags&stgFlagHasBaseBlob != 0 {
			writeHashCompact(&buf, e.BaseBlobHash)
		}
		if flags&stgFlagHasOursBlob != 0 {
			writeHashCompact(&buf, e.OursBlobHash)
		}
		if flags&stgFlagHasTheirsBlob != 0 {
			writeHashCompact(&buf, e.TheirsBlobHash)
		}
		if flags&stgFlagHasChangeTime != 0 {
			var ct [8]byte
			binary.BigEndian.PutUint64(ct[:], uint64(e.ChangeTimeNano))
			buf.Write(ct[:])
		}
		if flags&stgFlagHasFileID != 0 {
			var fid [16]byte
			binary.BigEndian.PutUint64(fid[0:8], e.Device)
			binary.BigEndian.PutUint64(fid[8:16], e.Inode)
			buf.Write(fid[:])
		}
		if flags&stgFlagHasDiagnostics != 0 {
			if len(e.ExtractionDiagnostics) > 0xffff {
				return nil, fmt.Errorf("binary index %q: too many diagnostics (%d)", p, len(e.ExtractionDiagnostics))
			}
			var dc [2]byte
			binary.BigEndian.PutUint16(dc[:], uint16(len(e.ExtractionDiagnostics)))
			buf.Write(dc[:])
			for _, d := range e.ExtractionDiagnostics {
				writeLenPrefixedString(&buf, d.Severity)
				writeLenPrefixedString(&buf, d.Code)
				writeLenPrefixedString(&buf, d.Message)
			}
		}
	}

	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes(), nil
}

// UnmarshalStagingBinary parses a GIDX v2 binary staging file with slab-allocated
// entries and string arenas to minimize heap allocations during status/add.
func UnmarshalStagingBinary(data []byte) (*Staging, error) {
	if len(data) < stagingBinaryHeaderSize+sha256.Size {
		return nil, fmt.Errorf("binary index too short (%d bytes)", len(data))
	}
	if !isStagingBinary(data) {
		return nil, fmt.Errorf("invalid binary index magic %q", data[:4])
	}

	body := data[:len(data)-sha256.Size]
	wantSum := data[len(data)-sha256.Size:]
	gotSum := sha256.Sum256(body)
	if !bytes.Equal(gotSum[:], wantSum) {
		return nil, fmt.Errorf("binary index checksum mismatch")
	}

	ver := binary.BigEndian.Uint16(body[4:6])
	if ver != stagingBinaryVersion {
		return nil, fmt.Errorf("unsupported binary index version %d", ver)
	}

	rawCount := binary.BigEndian.Uint32(body[6:10])
	// Each encoded entry requires at least 2B pathLen + 1B flags + 1B mode + 1B blobTag + 1B elTag + 24B stat = 30 bytes.
	const minEncodedEntryBytes = 30
	if uint64(rawCount) > uint64(len(body)-stagingBinaryHeaderSize)/minEncodedEntryBytes {
		return nil, fmt.Errorf("binary index entry count %d exceeds payload capacity (%d bytes)", rawCount, len(body)-stagingBinaryHeaderSize)
	}
	count := int(rawCount)
	entriesMap := make(map[string]*StagingEntry, count)
	if count == 0 {
		return &Staging{Entries: entriesMap}, nil
	}

	// Single contiguous backing slice for all StagingEntry structs + single string view of body!
	slab := make([]StagingEntry, count)
	bodyStr := string(body)

	// Build hexBytes across all compact 32B hashes, then convert string(hexArenaBytes)
	// ONCE (1 allocation total for all hashes in the index!).
	hexArenaBytes := make([]byte, 0, count*128)
	type hashPatch struct {
		entryIdx int
		field    uint8 // 0=Blob, 1=EntityList, 2=Base, 3=Ours, 4=Theirs
		arenaOff int
	}
	patches := make([]hashPatch, 0, count*2)

	recordCompactHash := func(off *int, entryIdx int, field uint8) (object.Hash, error) {
		if *off >= len(body) {
			return "", fmt.Errorf("binary index truncated compact hash tag")
		}
		tag := body[*off]
		*off++
		if tag == 1 {
			if *off+32 > len(body) {
				return "", fmt.Errorf("binary index truncated 32B hash")
			}
			arenaOff := len(hexArenaBytes)
			hexArenaBytes = append(hexArenaBytes, make([]byte, 64)...)
			hex.Encode(hexArenaBytes[arenaOff:arenaOff+64], body[*off:*off+32])
			*off += 32
			patches = append(patches, hashPatch{entryIdx: entryIdx, field: field, arenaOff: arenaOff})
			return "", nil
		}
		s, err := readLenPrefixedStringFromBody(body, bodyStr, off)
		return object.Hash(s), err
	}

	off := stagingBinaryHeaderSize
	for i := 0; i < count; i++ {
		if off+4 > len(body) {
			return nil, fmt.Errorf("binary index entry %d header truncated", i)
		}
		flags := binary.BigEndian.Uint16(body[off : off+2])
		pathLen := int(binary.BigEndian.Uint16(body[off+2 : off+4]))
		off += 4
		if off+pathLen > len(body) {
			return nil, fmt.Errorf("binary index entry %d path truncated", i)
		}
		path := bodyStr[off : off+pathLen]
		off += pathLen

		ent := &slab[i]
		ent.Path = path
		ent.Conflict = flags&stgFlagConflict != 0

		switch flags & stgModeMask {
		case stgModeEmpty:
			ent.Mode = ""
		case stgModeFile:
			ent.Mode = object.TreeModeFile
		case stgModeExec:
			ent.Mode = object.TreeModeExecutable
		case stgModeMod:
			ent.Mode = object.TreeModeModule
		case stgModeOther:
			m, err := readLenPrefixedStringFromBody(body, bodyStr, &off)
			if err != nil {
				return nil, err
			}
			ent.Mode = m
		default:
			return nil, fmt.Errorf("binary index entry %d unknown mode bits", i)
		}

		if flags&stgFlagRawBlobString == 0 {
			if off+32 > len(body) {
				return nil, fmt.Errorf("binary index entry %d blob hash truncated", i)
			}
			arenaOff := len(hexArenaBytes)
			hexArenaBytes = append(hexArenaBytes, make([]byte, 64)...)
			hex.Encode(hexArenaBytes[arenaOff:arenaOff+64], body[off:off+32])
			off += 32
			patches = append(patches, hashPatch{entryIdx: i, field: 0, arenaOff: arenaOff})
		} else {
			bhStr, err := readLenPrefixedStringFromBody(body, bodyStr, &off)
			if err != nil {
				return nil, err
			}
			ent.BlobHash = object.Hash(bhStr)
		}

		if off+16 > len(body) {
			return nil, fmt.Errorf("binary index entry %d stat truncated", i)
		}
		ent.ModTime = int64(binary.BigEndian.Uint64(body[off : off+8]))
		ent.Size = int64(binary.BigEndian.Uint64(body[off+8 : off+16]))
		off += 16

		if flags&stgFlagHasEntityListHash != 0 {
			h, err := recordCompactHash(&off, i, 1)
			if err != nil {
				return nil, err
			}
			ent.EntityListHash = h
		}
		if flags&stgFlagHasBaseBlob != 0 {
			h, err := recordCompactHash(&off, i, 2)
			if err != nil {
				return nil, err
			}
			ent.BaseBlobHash = h
		}
		if flags&stgFlagHasOursBlob != 0 {
			h, err := recordCompactHash(&off, i, 3)
			if err != nil {
				return nil, err
			}
			ent.OursBlobHash = h
		}
		if flags&stgFlagHasTheirsBlob != 0 {
			h, err := recordCompactHash(&off, i, 4)
			if err != nil {
				return nil, err
			}
			ent.TheirsBlobHash = h
		}
		if flags&stgFlagHasChangeTime != 0 {
			if off+8 > len(body) {
				return nil, fmt.Errorf("binary index entry %d ctime truncated", i)
			}
			ent.HasChangeTime = true
			ent.ChangeTimeNano = int64(binary.BigEndian.Uint64(body[off : off+8]))
			off += 8
		}
		if flags&stgFlagHasFileID != 0 {
			if off+16 > len(body) {
				return nil, fmt.Errorf("binary index entry %d fileid truncated", i)
			}
			ent.HasFileID = true
			ent.Device = binary.BigEndian.Uint64(body[off : off+8])
			ent.Inode = binary.BigEndian.Uint64(body[off+8 : off+16])
			off += 16
		}
		if flags&stgFlagHasDiagnostics != 0 {
			if off+2 > len(body) {
				return nil, fmt.Errorf("binary index entry %d diag count truncated", i)
			}
			dCount := int(binary.BigEndian.Uint16(body[off : off+2]))
			off += 2
			ent.ExtractionDiagnostics = make([]object.EntityExtractionDiagnostic, dCount)
			for dIdx := 0; dIdx < dCount; dIdx++ {
				sev, err := readLenPrefixedStringFromBody(body, bodyStr, &off)
				if err != nil {
					return nil, err
				}
				code, err := readLenPrefixedStringFromBody(body, bodyStr, &off)
				if err != nil {
					return nil, err
				}
				msg, err := readLenPrefixedStringFromBody(body, bodyStr, &off)
				if err != nil {
					return nil, err
				}
				ent.ExtractionDiagnostics[dIdx] = object.EntityExtractionDiagnostic{
					Severity: sev,
					Code:     code,
					Message:  msg,
				}
			}
		}

		entriesMap[path] = ent
	}

	if off != len(body) {
		return nil, fmt.Errorf("binary index has %d trailing bytes", len(body)-off)
	}

	// Single string conversion for every 64-char hex hash across the entire index!
	hexArenaStr := string(hexArenaBytes)
	for _, p := range patches {
		h := object.Hash(hexArenaStr[p.arenaOff : p.arenaOff+64])
		ent := &slab[p.entryIdx]
		switch p.field {
		case 0:
			ent.BlobHash = h
		case 1:
			ent.EntityListHash = h
		case 2:
			ent.BaseBlobHash = h
		case 3:
			ent.OursBlobHash = h
		case 4:
			ent.TheirsBlobHash = h
		}
	}

	return &Staging{Entries: entriesMap}, nil
}

func decodeHex32(s string, dst *[32]byte) bool {
	if len(s) != 64 {
		return false
	}
	n, err := hex.Decode(dst[:], []byte(s))
	return err == nil && n == 32
}

func writeHashCompact(buf *bytes.Buffer, h object.Hash) {
	var raw [32]byte
	if decodeHex32(string(h), &raw) {
		buf.WriteByte(1)
		buf.Write(raw[:])
		return
	}
	buf.WriteByte(0)
	writeLenPrefixedString(buf, string(h))
}

func writeLenPrefixedString(buf *bytes.Buffer, s string) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(s)))
	buf.Write(hdr[:])
	buf.WriteString(s)
}

func readLenPrefixedStringFromBody(body []byte, bodyStr string, off *int) (string, error) {
	if len(body)-*off < 4 {
		return "", fmt.Errorf("binary index string length truncated")
	}
	rawLen := binary.BigEndian.Uint32(body[*off : *off+4])
	*off += 4
	if uint64(rawLen) > uint64(len(body)-*off) {
		return "", fmt.Errorf("binary index string payload truncated")
	}
	n := int(rawLen)
	s := bodyStr[*off : *off+n]
	*off += n
	return s, nil
}
