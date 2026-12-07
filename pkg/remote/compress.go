package remote

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// maxZstdDecodedBytes caps zstd decompression output to prevent zip-bomb OOMs.
	maxZstdDecodedBytes = 128 << 20 // 128 MiB
	maxZstdWindowBytes  = 32 << 20  // 32 MiB
)

var zstdEncoderPool = sync.Pool{
	New: func() interface{} {
		enc, _ := zstd.NewWriter(nil)
		return enc
	},
}

var zstdDecoderPool = sync.Pool{
	New: func() interface{} {
		dec, _ := zstd.NewReader(nil,
			zstd.WithDecoderMaxMemory(maxZstdDecodedBytes),
			zstd.WithDecoderMaxWindow(maxZstdWindowBytes),
		)
		return dec
	},
}

// compressZstd compresses data using zstd.
func compressZstd(data []byte) ([]byte, error) {
	enc := zstdEncoderPool.Get().(*zstd.Encoder)
	defer zstdEncoderPool.Put(enc)
	return enc.EncodeAll(data, nil), nil
}

// decompressZstd decompresses zstd-compressed data with a bounded output cap.
func decompressZstd(data []byte) ([]byte, error) {
	dec := zstdDecoderPool.Get().(*zstd.Decoder)
	defer zstdDecoderPool.Put(dec)
	result, err := dec.DecodeAll(data, nil)
	if err != nil {
		return nil, fmt.Errorf("zstd decompress: %w", err)
	}
	if len(result) > maxZstdDecodedBytes {
		return nil, fmt.Errorf("zstd decompress: output exceeds limit (%d bytes)", maxZstdDecodedBytes)
	}
	return result, nil
}

// compressZstdStream compresses from src to dst using streaming zstd.
func compressZstdStream(dst io.Writer, src io.Reader) error {
	enc, err := zstd.NewWriter(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(enc, src); err != nil {
		enc.Close()
		return err
	}
	return enc.Close()
}

// decompressZstdStream decompresses from src to dst using streaming zstd with a bounded output cap.
func decompressZstdStream(dst io.Writer, src io.Reader) error {
	dec, err := zstd.NewReader(src,
		zstd.WithDecoderMaxMemory(maxZstdDecodedBytes),
		zstd.WithDecoderMaxWindow(maxZstdWindowBytes),
	)
	if err != nil {
		return err
	}
	defer dec.Close()
	n, err := io.Copy(dst, io.LimitReader(dec, maxZstdDecodedBytes+1))
	if err != nil {
		return err
	}
	if n > maxZstdDecodedBytes {
		return fmt.Errorf("zstd decompress: stream exceeds limit (%d bytes)", maxZstdDecodedBytes)
	}
	return nil
}

// newZstdReader wraps an io.Reader with bounded zstd decompression.
func newZstdReader(r io.Reader) (io.ReadCloser, error) {
	dec, err := zstd.NewReader(r,
		zstd.WithDecoderMaxMemory(maxZstdDecodedBytes),
		zstd.WithDecoderMaxWindow(maxZstdWindowBytes),
	)
	if err != nil {
		return nil, err
	}
	return &zstdReadCloser{dec: dec, remaining: maxZstdDecodedBytes}, nil
}

type zstdReadCloser struct {
	dec       *zstd.Decoder
	remaining int64
}

func (z *zstdReadCloser) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		var extra [1]byte
		n, err := z.dec.Read(extra[:])
		if n > 0 {
			return 0, fmt.Errorf("zstd decompress: stream exceeds limit (%d bytes)", maxZstdDecodedBytes)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > z.remaining {
		p = p[:z.remaining]
	}
	n, err := z.dec.Read(p)
	z.remaining -= int64(n)
	return n, err
}

func (z *zstdReadCloser) Close() error {
	z.dec.Close()
	return nil
}

// isZstdEncoded checks if the content encoding includes zstd.
func isZstdEncoded(contentEncoding string) bool {
	return strings.Contains(contentEncoding, "zstd")
}
