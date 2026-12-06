package object

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var chunkBlobIndexMagic = [4]byte{'G', 'C', 'B', 'I'}

const (
	chunkBlobIndexVersion    uint16 = 1
	chunkBlobIndexHeaderSize        = 4 + 2 + 4
	chunkBlobEntrySize              = 32 + 32

	chunkBlobLockRetryInterval = 5 * time.Millisecond
	chunkBlobLockTimeout       = 5 * time.Second
	chunkBlobLockStaleAge      = 30 * time.Second
)

func (s *Store) chunkBlobIndexPath() string {
	return filepath.Join(s.root, "objects", "chunk_blobs.idx")
}

// BeginChunkBlobBatch defers flushing chunk_blobs.idx until EndChunkBlobBatch
// so bulk staging/migration writes the index once instead of per file.
func (s *Store) BeginChunkBlobBatch() {
	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()
	_ = s.ensureChunkBlobsLoadedLocked()
	s.chunkBlobBatchDepth++
}

// EndChunkBlobBatch flushes any dirty chunk-blob mappings accumulated during a batch.
func (s *Store) EndChunkBlobBatch() error {
	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()
	if s.chunkBlobBatchDepth > 0 {
		s.chunkBlobBatchDepth--
	}
	if s.chunkBlobBatchDepth == 0 && s.chunkBlobsDirty {
		return s.flushChunkBlobsLocked()
	}
	return nil
}

// RegisterChunkBlob records that blobHash can be losslessly reconstructed by
// concatenating the entities referenced in entityListHash.
func (s *Store) RegisterChunkBlob(blobHash, entityListHash Hash) error {
	if err := ValidateHash(string(blobHash)); err != nil {
		return fmt.Errorf("register chunk blob: %w", err)
	}
	if err := ValidateHash(string(entityListHash)); err != nil {
		return fmt.Errorf("register chunk entitylist: %w", err)
	}

	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()

	if err := s.ensureChunkBlobsLoadedLocked(); err != nil {
		return fmt.Errorf("register chunk blob: %w", err)
	}
	if existing, ok := s.chunkBlobs[blobHash]; ok && existing == entityListHash {
		return nil
	}
	s.chunkBlobs[blobHash] = entityListHash
	if s.chunkBlobsPendingAdd == nil {
		s.chunkBlobsPendingAdd = make(map[Hash]Hash)
	}
	s.chunkBlobsPendingAdd[blobHash] = entityListHash
	delete(s.chunkBlobsPendingDel, blobHash)
	if s.chunkBlobBatchDepth > 0 {
		s.chunkBlobsDirty = true
		return nil
	}
	return s.flushChunkBlobsLocked()
}

// RegisterChunkBlobs batch-registers multiple blobHash -> entityListHash mappings.
func (s *Store) RegisterChunkBlobs(mappings map[Hash]Hash) error {
	if len(mappings) == 0 {
		return nil
	}
	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()

	if err := s.ensureChunkBlobsLoadedLocked(); err != nil {
		return fmt.Errorf("register chunk blobs: %w", err)
	}
	changed := false
	for bh, elh := range mappings {
		if ValidateHash(string(bh)) != nil || ValidateHash(string(elh)) != nil {
			continue
		}
		if existing, ok := s.chunkBlobs[bh]; !ok || existing != elh {
			s.chunkBlobs[bh] = elh
			if s.chunkBlobsPendingAdd == nil {
				s.chunkBlobsPendingAdd = make(map[Hash]Hash)
			}
			s.chunkBlobsPendingAdd[bh] = elh
			delete(s.chunkBlobsPendingDel, bh)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if s.chunkBlobBatchDepth > 0 {
		s.chunkBlobsDirty = true
		return nil
	}
	return s.flushChunkBlobsLocked()
}

// LookupChunkBackedBlob returns the EntityListHash backing blobHash, if registered.
func (s *Store) LookupChunkBackedBlob(blobHash Hash) (Hash, bool) {
	s.chunkBlobsMu.Lock()
	err := s.ensureChunkBlobsLoadedLocked()
	if err != nil {
		s.chunkBlobsMu.Unlock()
		return "", false
	}
	elh, ok := s.chunkBlobs[blobHash]
	s.chunkBlobsMu.Unlock()
	if !ok || elh == "" {
		return "", false
	}
	return elh, true
}

// HasChunkBackedBlob reports whether blobHash is backed by a present
// EntityListObj and every referenced EntityObj chunk is stored locally.
func (s *Store) HasChunkBackedBlob(blobHash Hash) bool {
	elh, ok := s.LookupChunkBackedBlob(blobHash)
	if !ok {
		return false
	}
	if !s.hasStoredObject(elh) {
		return false
	}
	el, err := s.ReadEntityList(elh)
	if err != nil || len(el.EntityRefs) == 0 {
		return false
	}
	for _, ref := range el.EntityRefs {
		if !s.hasStoredObject(ref) {
			return false
		}
	}
	return true
}

// TryRegisterChunkBlob verifies that entityListHash is a stored EntityListObj
// whose EntityRefs are all stored locally and losslessly reconstruct blobHash.
// When verified, it registers (blobHash -> entityListHash) in chunk_blobs.idx
// and returns (true, nil). If entityListHash or any referenced chunk is missing
// or reconstruction does not match blobHash, it returns (false, nil). A non-nil
// error is returned only when persisting chunk_blobs.idx fails.
func (s *Store) TryRegisterChunkBlob(blobHash, entityListHash Hash) (bool, error) {
	if blobHash == "" || entityListHash == "" {
		return false, nil
	}
	if ValidateHash(string(blobHash)) != nil || ValidateHash(string(entityListHash)) != nil {
		return false, nil
	}
	if existing, ok := s.LookupChunkBackedBlob(blobHash); ok && existing == entityListHash && s.HasChunkBackedBlob(blobHash) {
		return true, nil
	}
	if !s.hasStoredObject(entityListHash) {
		return false, nil
	}
	el, err := s.ReadEntityList(entityListHash)
	if err != nil || len(el.EntityRefs) == 0 {
		return false, nil
	}
	if el.BlobHash != "" && el.BlobHash != blobHash {
		return false, nil
	}
	var buf bytes.Buffer
	for _, ref := range el.EntityRefs {
		if !s.hasStoredObject(ref) {
			return false, nil
		}
		ent, err := s.ReadEntity(ref)
		if err != nil {
			return false, nil
		}
		buf.Write(ent.Body)
	}
	if HashObject(TypeBlob, buf.Bytes()) != blobHash {
		return false, nil
	}
	if err := s.RegisterChunkBlob(blobHash, entityListHash); err != nil {
		return false, err
	}
	return true, nil
}

// ChunkBackedBlobCount returns the number of registered chunk-backed blobs.
func (s *Store) ChunkBackedBlobCount() int {
	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()
	if err := s.ensureChunkBlobsLoadedLocked(); err != nil {
		return 0
	}
	return len(s.chunkBlobs)
}

func (s *Store) hasStoredObject(h Hash) bool {
	if len(h) < 2 {
		return false
	}
	if _, err := os.Stat(s.objectPath(h)); err == nil {
		return true
	}
	return s.hasInPacks(h)
}

// reconstructBlobFromEntityList reconstructs raw file bytes from entityListHash
// and verifies SHA-256(TypeBlob, bytes) == expectedBlobHash.
func (s *Store) reconstructBlobFromEntityList(expectedBlobHash, entityListHash Hash) ([]byte, error) {
	el, err := s.ReadEntityList(entityListHash)
	if err != nil {
		return nil, fmt.Errorf("read chunk-backed entitylist %s for blob %s: %w", entityListHash, expectedBlobHash, err)
	}
	var buf bytes.Buffer
	for _, ref := range el.EntityRefs {
		ent, err := s.ReadEntity(ref)
		if err != nil {
			return nil, fmt.Errorf("read chunk %s in entitylist %s: %w", ref, entityListHash, err)
		}
		buf.Write(ent.Body)
	}
	out := buf.Bytes()
	if computed := HashObject(TypeBlob, out); computed != expectedBlobHash {
		return nil, fmt.Errorf("chunk-backed blob %s: integrity check failed (reconstructed %s from entitylist %s)",
			expectedBlobHash, computed, entityListHash)
	}
	return out, nil
}

// pruneChunkBackedBlobs removes mappings whose EntityListHash is no longer present.
func (s *Store) pruneChunkBackedBlobs() error {
	s.chunkBlobsMu.Lock()
	defer s.chunkBlobsMu.Unlock()
	if err := s.ensureChunkBlobsLoadedLocked(); err != nil {
		return fmt.Errorf("prune chunk-backed blobs: %w", err)
	}
	if len(s.chunkBlobs) == 0 {
		return nil
	}
	changed := false
	for bh, elh := range s.chunkBlobs {
		if !s.hasStoredObject(elh) {
			delete(s.chunkBlobs, bh)
			delete(s.chunkBlobsPendingAdd, bh)
			if s.chunkBlobsPendingDel == nil {
				s.chunkBlobsPendingDel = make(map[Hash]struct{})
			}
			s.chunkBlobsPendingDel[bh] = struct{}{}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.flushChunkBlobsLocked()
}

func (s *Store) verifyChunkBackedBlobs() (int, error) {
	s.chunkBlobsMu.Lock()
	err := s.ensureChunkBlobsLoadedLocked()
	if err != nil {
		s.chunkBlobsMu.Unlock()
		return 0, fmt.Errorf("verify chunk_blobs.idx: %w", err)
	}
	snapshot := make(map[Hash]Hash, len(s.chunkBlobs))
	for k, v := range s.chunkBlobs {
		snapshot[k] = v
	}
	s.chunkBlobsMu.Unlock()

	for bh, elh := range snapshot {
		if _, err := s.reconstructBlobFromEntityList(bh, elh); err != nil {
			return 0, fmt.Errorf("verify chunk-backed blob %s: %w", bh, err)
		}
	}
	return len(snapshot), nil
}

// ensureChunkBlobsLoadedLocked loads chunk_blobs.idx if needed. It fails closed
// when the file exists on disk but cannot be read or fails checksum validation,
// and never discards dirty/batched in-memory updates on external mtime changes.
func (s *Store) ensureChunkBlobsLoadedLocked() error {
	if s.chunkBlobsDirty || s.chunkBlobBatchDepth > 0 {
		if s.chunkBlobs == nil {
			s.chunkBlobs = make(map[Hash]Hash)
		}
		return nil
	}

	idxPath := s.chunkBlobIndexPath()
	info, err := os.Stat(idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !s.chunkBlobsLoaded {
				s.chunkBlobs = make(map[Hash]Hash)
				s.chunkBlobsLoaded = true
			} else {
				s.chunkBlobs = make(map[Hash]Hash)
				s.chunkBlobsModTime = 0
			}
			return nil
		}
		return fmt.Errorf("stat chunk_blobs.idx: %w", err)
	}
	modTime := info.ModTime().UnixNano()
	if s.chunkBlobsLoaded && modTime == s.chunkBlobsModTime {
		return nil
	}
	data, err := os.ReadFile(idxPath)
	if err != nil {
		return fmt.Errorf("read chunk_blobs.idx: %w", err)
	}
	parsed, err := unmarshalChunkBlobIndex(data)
	if err != nil {
		return fmt.Errorf("parse chunk_blobs.idx: %w", err)
	}
	s.chunkBlobs = parsed
	s.chunkBlobsModTime = modTime
	s.chunkBlobsLoaded = true
	return nil
}

func acquireChunkBlobFileLock(lockPath string) (*os.File, error) {
	deadline := time.Now().Add(chunkBlobLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("chunk blob index lock: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > chunkBlobLockStaleAge {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("chunk blob index lock timeout: %s", lockPath)
		}
		time.Sleep(chunkBlobLockRetryInterval)
	}
}

func (s *Store) flushChunkBlobsLocked() error {
	idxPath := s.chunkBlobIndexPath()
	dir := filepath.Dir(idxPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("chunk blob index mkdir: %w", err)
	}

	lockPath := idxPath + ".lock"
	lockFile, err := acquireChunkBlobFileLock(lockPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = lockFile.Close()
		_ = os.Remove(lockPath)
	}()

	// Re-read on-disk index under the file lock and merge pending additions/prunes
	// so concurrent processes or Store instances never clobber each other's mappings.
	merged := make(map[Hash]Hash, len(s.chunkBlobs))
	if onDisk, readErr := os.ReadFile(idxPath); readErr == nil {
		parsed, parseErr := unmarshalChunkBlobIndex(onDisk)
		if parseErr != nil {
			return fmt.Errorf("refusing to overwrite corrupt chunk_blobs.idx: %w", parseErr)
		}
		for k, v := range parsed {
			merged[k] = v
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read chunk_blobs.idx under lock: %w", readErr)
	}
	for k := range s.chunkBlobsPendingDel {
		delete(merged, k)
	}
	for k, v := range s.chunkBlobsPendingAdd {
		merged[k] = v
	}

	raw, err := marshalChunkBlobIndex(merged)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-chunk-blobs-*")
	if err != nil {
		return fmt.Errorf("chunk blob index tmp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chunk blob index write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chunk blob index sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chunk blob index close: %w", err)
	}
	if err := os.Rename(tmpName, idxPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chunk blob index rename: %w", err)
	}
	if dirF, dErr := os.Open(dir); dErr == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}

	s.chunkBlobs = merged
	s.chunkBlobsPendingAdd = nil
	s.chunkBlobsPendingDel = nil
	if info, statErr := os.Stat(idxPath); statErr == nil {
		s.chunkBlobsModTime = info.ModTime().UnixNano()
	}
	s.chunkBlobsDirty = false
	s.chunkBlobsLoaded = true
	return nil
}

func marshalChunkBlobIndex(m map[Hash]Hash) ([]byte, error) {
	keys := make([]Hash, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	var buf bytes.Buffer
	buf.Grow(chunkBlobIndexHeaderSize + len(keys)*chunkBlobEntrySize + sha256.Size)
	buf.Write(chunkBlobIndexMagic[:])
	_ = binary.Write(&buf, binary.BigEndian, chunkBlobIndexVersion)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(keys)))

	for _, bh := range keys {
		elh := m[bh]
		bRaw, err := hex.DecodeString(string(bh))
		if err != nil || len(bRaw) != 32 {
			return nil, fmt.Errorf("invalid blob hash %q", bh)
		}
		eRaw, err := hex.DecodeString(string(elh))
		if err != nil || len(eRaw) != 32 {
			return nil, fmt.Errorf("invalid entitylist hash %q", elh)
		}
		buf.Write(bRaw)
		buf.Write(eRaw)
	}
	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes(), nil
}

func unmarshalChunkBlobIndex(data []byte) (map[Hash]Hash, error) {
	if len(data) < chunkBlobIndexHeaderSize+sha256.Size {
		return nil, fmt.Errorf("chunk blob index too short: %d", len(data))
	}
	if !bytes.Equal(data[:4], chunkBlobIndexMagic[:]) {
		return nil, fmt.Errorf("invalid chunk blob index magic %q", data[:4])
	}
	body := data[:len(data)-sha256.Size]
	wantSum := data[len(data)-sha256.Size:]
	gotSum := sha256.Sum256(body)
	if !bytes.Equal(gotSum[:], wantSum) {
		return nil, fmt.Errorf("chunk blob index checksum mismatch")
	}
	ver := binary.BigEndian.Uint16(body[4:6])
	if ver != chunkBlobIndexVersion {
		return nil, fmt.Errorf("unsupported chunk blob index version %d", ver)
	}
	count := uint64(binary.BigEndian.Uint32(body[6:10]))
	bodyPayload := uint64(len(body) - chunkBlobIndexHeaderSize)
	if bodyPayload%chunkBlobEntrySize != 0 || bodyPayload/chunkBlobEntrySize != count {
		return nil, fmt.Errorf("chunk blob index length mismatch")
	}
	out := make(map[Hash]Hash, int(count))
	off := chunkBlobIndexHeaderSize
	for i := uint64(0); i < count; i++ {
		bh := Hash(hex.EncodeToString(body[off : off+32]))
		elh := Hash(hex.EncodeToString(body[off+32 : off+64]))
		out[bh] = elh
		off += chunkBlobEntrySize
	}
	return out, nil
}
