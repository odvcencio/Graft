package object

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// packIndexCacheEntry holds a cached parsed pack index along with the
// filesystem mod-time at the time it was loaded, so stale entries can be
// detected and re-read after a new GC cycle writes a replacement idx file.
type packIndexCacheEntry struct {
	idx     *PackIndex
	modTime int64 // UnixNano of the idx file when cached
}

const maxPackIdxCacheEntries = 64

// Store is a content-addressed object store with a 2-character fan-out
// directory layout: objects/ab/cdef0123...
type Store struct {
	root string

	// packIdxMu guards packIdxCache and packIdxOrder.
	packIdxMu sync.Mutex
	// packIdxCache maps absolute idx file path → cached parsed index.
	packIdxCache map[string]packIndexCacheEntry
	// packIdxOrder tracks insertion order for cache eviction.
	packIdxOrder []string

	// chunkBlobsMu guards the deduplicated chunk-backed blob manifest
	// (BlobHash -> EntityListHash) used in RepositoryFormatVersion >= 2.
	chunkBlobsMu         sync.Mutex
	chunkBlobs           map[Hash]Hash
	chunkBlobsPendingAdd map[Hash]Hash
	chunkBlobsPendingDel map[Hash]struct{}
	chunkBlobsModTime    int64
	chunkBlobsLoaded     bool
	chunkBlobsDirty      bool
	chunkBlobBatchDepth  int
}

// NewStore creates a Store rooted at the given directory. The objects/
// subdirectory is created lazily on first write.
func NewStore(root string) *Store {
	return &Store{root: root}
}

// objectPath returns the filesystem path for a given hash.
func (s *Store) objectPath(h Hash) string {
	return filepath.Join(s.root, "objects", string(h[:2]), string(h[2:]))
}

// Has reports whether the store contains an object with the given hash
// (either directly as a loose/packed object or as a chunk-backed blob).
func (s *Store) Has(h Hash) bool {
	if ValidateHash(string(h)) != nil {
		return false
	}
	if _, err := os.Stat(s.objectPath(h)); err == nil {
		return true
	}
	if s.hasInPacks(h) {
		return true
	}
	return s.HasChunkBackedBlob(h)
}

// Write stores an object and returns its content hash. The on-disk format
// is zlib("type len\0content"). Writes are atomic: data is written to a
// temp file and then renamed into place.
func (s *Store) Write(objType ObjectType, data []byte) (Hash, error) {
	envelope := fmt.Sprintf("%s %d\x00", objType, len(data))
	raw := append([]byte(envelope), data...)
	compressed, err := compressObject(raw)
	if err != nil {
		return "", fmt.Errorf("object write compress: %w", err)
	}

	h := HashObject(objType, data)

	// Fast path: already exists physically (or as a chunk-backed blob when writing TypeBlob).
	if s.hasStoredObject(h) || (objType == TypeBlob && s.HasChunkBackedBlob(h)) {
		return h, nil
	}

	dir := filepath.Join(s.root, "objects", string(h[:2]))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("object write mkdir: %w", err)
	}

	// Atomic write via temp + rename.
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("object write tmpfile: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(compressed); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("object write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("object write: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("object write close: %w", err)
	}

	dest := s.objectPath(h)
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("object write rename: %w", err)
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}

	return h, nil
}

// Read retrieves an object by hash, returning its type and raw content.
// For deduplicated v2 repositories, blobs backed by an EntityListObj are
// reconstructed deterministically and SHA-256 verified on demand.
func (s *Store) Read(h Hash) (ObjectType, []byte, error) {
	if err := ValidateHash(string(h)); err != nil {
		return "", nil, fmt.Errorf("object read: %w", err)
	}
	objType, content, err := s.readLoose(h)
	if err == nil {
		return objType, content, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}

	objType, content, packErr := s.readFromPacks(h)
	if packErr == nil {
		return objType, content, nil
	}
	if elHash, ok := s.LookupChunkBackedBlob(h); ok {
		reconstructed, recErr := s.reconstructBlobFromEntityList(h, elHash)
		if recErr != nil {
			return "", nil, recErr
		}
		return TypeBlob, reconstructed, nil
	}
	return "", nil, packErr
}

func (s *Store) readLoose(h Hash) (ObjectType, []byte, error) {
	if err := ValidateHash(string(h)); err != nil {
		return "", nil, fmt.Errorf("object read: %w", err)
	}
	onDisk, err := os.ReadFile(s.objectPath(h))
	if err != nil {
		return "", nil, fmt.Errorf("object read %s: %w", h, err)
	}

	// Backward compatibility: support legacy uncompressed objects.
	if objType, content, err := parseObjectEnvelope(onDisk, h); err == nil {
		if computed := HashObject(objType, content); computed != h {
			return "", nil, fmt.Errorf("object %s: integrity check failed (computed %s)", h, computed)
		}
		return objType, content, nil
	}

	raw, err := decompressObject(onDisk)
	if err != nil {
		return "", nil, fmt.Errorf("object read %s: decompress: %w", h, err)
	}
	objType, content, err := parseObjectEnvelope(raw, h)
	if err != nil {
		return "", nil, err
	}
	if computed := HashObject(objType, content); computed != h {
		return "", nil, fmt.Errorf("object %s: integrity check failed (computed %s)", h, computed)
	}
	return objType, content, nil
}

func parseObjectEnvelope(raw []byte, h Hash) (ObjectType, []byte, error) {
	// Parse envelope: "type len\0content"
	nulIdx := bytes.IndexByte(raw, 0)
	if nulIdx < 0 {
		return "", nil, fmt.Errorf("object read %s: invalid format (no NUL)", h)
	}
	header := string(raw[:nulIdx])
	content := raw[nulIdx+1:]

	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 {
		return "", nil, fmt.Errorf("object read %s: invalid header %q", h, header)
	}
	objType := ObjectType(parts[0])
	length, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", nil, fmt.Errorf("object read %s: invalid length %q: %w", h, parts[1], err)
	}
	if len(content) != length {
		return "", nil, fmt.Errorf("object read %s: length mismatch (header=%d, actual=%d)", h, length, len(content))
	}

	return objType, content, nil
}

func compressObject(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const maxDecompressedObjectSize = 256 << 20 // 256MB

func decompressObject(compressed []byte) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	lr := io.LimitReader(zr, maxDecompressedObjectSize+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxDecompressedObjectSize {
		return nil, fmt.Errorf("decompressed object exceeds maximum size (%d bytes)", maxDecompressedObjectSize)
	}
	return data, nil
}

// ---------------------------------------------------------------------------
// Typed convenience methods
// ---------------------------------------------------------------------------

// WriteBlob serializes and stores a Blob.
func (s *Store) WriteBlob(b *Blob) (Hash, error) {
	return s.Write(TypeBlob, MarshalBlob(b))
}

// ReadBlob reads and deserializes a Blob.
func (s *Store) ReadBlob(h Hash) (*Blob, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeBlob {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeBlob)
	}
	// Read returns a fresh content buffer for each call, so we can borrow it
	// directly and avoid a second full-size blob allocation.
	return UnmarshalBlobNoCopy(data)
}

// WriteTag serializes and stores a TagObj.
func (s *Store) WriteTag(t *TagObj) (Hash, error) {
	return s.Write(TypeTag, MarshalTag(t))
}

// ReadTag reads and deserializes a TagObj.
func (s *Store) ReadTag(h Hash) (*TagObj, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeTag {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeTag)
	}
	return UnmarshalTag(data)
}

// WriteEntity serializes and stores an EntityObj.
func (s *Store) WriteEntity(e *EntityObj) (Hash, error) {
	return s.Write(TypeEntity, MarshalEntity(e))
}

// ReadEntity reads and deserializes an EntityObj.
func (s *Store) ReadEntity(h Hash) (*EntityObj, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeEntity {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeEntity)
	}
	return UnmarshalEntity(data)
}

// WriteEntityList serializes and stores an EntityListObj. When el.BlobHash is
// set, it also registers the chunk-backed blob mapping in chunk_blobs.idx.
func (s *Store) WriteEntityList(el *EntityListObj) (Hash, error) {
	h, err := s.Write(TypeEntityList, MarshalEntityList(el))
	if err != nil {
		return "", err
	}
	if el.BlobHash != "" {
		if regErr := s.RegisterChunkBlob(el.BlobHash, h); regErr != nil {
			return "", regErr
		}
	}
	return h, nil
}

// ReadEntityList reads and deserializes an EntityListObj.
func (s *Store) ReadEntityList(h Hash) (*EntityListObj, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeEntityList {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeEntityList)
	}
	return UnmarshalEntityList(data)
}

// WriteTree serializes and stores a TreeObj.
func (s *Store) WriteTree(tr *TreeObj) (Hash, error) {
	return s.Write(TypeTree, MarshalTree(tr))
}

// ReadTree reads and deserializes a TreeObj.
func (s *Store) ReadTree(h Hash) (*TreeObj, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeTree {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeTree)
	}
	return UnmarshalTree(data)
}

// WriteCommit serializes and stores a CommitObj.
func (s *Store) WriteCommit(c *CommitObj) (Hash, error) {
	return s.Write(TypeCommit, MarshalCommit(c))
}

// ReadCommit reads and deserializes a CommitObj.
func (s *Store) ReadCommit(h Hash) (*CommitObj, error) {
	objType, data, err := s.Read(h)
	if err != nil {
		return nil, err
	}
	if objType != TypeCommit {
		return nil, fmt.Errorf("object %s: type mismatch: got %q, want %q", h, objType, TypeCommit)
	}
	return UnmarshalCommit(data)
}
