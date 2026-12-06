package remote

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/odvcencio/graft/pkg/tqindex"
)

// CapabilityGTQVSidecars identifies support for transferring GTQV pack sidecars.
const CapabilityGTQVSidecars = "gtqv-sidecars"

const (
	gtqvExtension       = ".gtqv"
	maxGTQVSidecarBytes = 512 << 20 // Match the pack-sidecar loader's size limit.
)

// PackSidecar is a GTQV payload named by its basename, including the .gtqv suffix.
type PackSidecar struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

func validPackSidecarName(name string) bool {
	return filepath.IsLocal(name) && isPackSidecarFile(name) && !strings.ContainsAny(name, "/\\:<>\"|?*\x00\r\n")
}

func isPackSidecarFile(name string) bool {
	return strings.HasSuffix(name, gtqvExtension) && !strings.HasPrefix(name, ".")
}

// VerifyPackSidecar checks the filename and the GTQV checksum, bounds, and records.
func VerifyPackSidecar(sidecar PackSidecar) error {
	_, err := decodePackSidecar(sidecar)
	return err
}

func decodePackSidecar(sidecar PackSidecar) (*tqindex.Codec, error) {
	if !validPackSidecarName(sidecar.Name) {
		return nil, fmt.Errorf("invalid GTQV sidecar name %q", sidecar.Name)
	}
	if len(sidecar.Data) > maxGTQVSidecarBytes {
		return nil, fmt.Errorf("GTQV sidecar %q exceeds %d bytes", sidecar.Name, maxGTQVSidecarBytes)
	}
	codec, _, err := tqindex.UnmarshalGTQV(sidecar.Data)
	if err != nil {
		return nil, fmt.Errorf("verify GTQV sidecar %q: %w", sidecar.Name, err)
	}
	return codec, nil
}

// ExportPackSidecars reads and verifies the visible .gtqv files in packDir.
// A repository without a pack directory has no sidecars to export.
func ExportPackSidecars(packDir string) ([]PackSidecar, error) {
	sidecars, err := readPackSidecars(packDir)
	if err != nil {
		return nil, err
	}
	if _, _, err := verifyPackSidecarBatch(sidecars); err != nil {
		return nil, err
	}
	return sidecars, nil
}

func readPackSidecars(packDir string) ([]PackSidecar, error) {
	root, err := openPackSidecarDir(packDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("list GTQV sidecars: %w", err)
	}
	var sidecars []PackSidecar
	for _, entry := range entries {
		name := entry.Name()
		if !isPackSidecarFile(name) {
			continue
		}
		if !validPackSidecarName(name) || !entry.Type().IsRegular() {
			return nil, fmt.Errorf("invalid GTQV sidecar file %q", name)
		}
		data, err := readPackSidecar(root, name)
		if err != nil {
			return nil, fmt.Errorf("read GTQV sidecar %q: %w", name, err)
		}
		sidecars = append(sidecars, PackSidecar{Name: name, Data: data})
	}
	return sidecars, nil
}

func readPackSidecar(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxGTQVSidecarBytes {
		return nil, fmt.Errorf("expected a regular file of at most %d bytes", maxGTQVSidecarBytes)
	}
	return io.ReadAll(io.LimitReader(f, maxGTQVSidecarBytes+1))
}

// ImportPackSidecars verifies the entire batch before writing any payload.
// Each verified file is installed atomically in packDir.
func ImportPackSidecars(packDir string, sidecars []PackSidecar) error {
	return importPackSidecars(packDir, "", sidecars)
}

func importPackSidecars(packDir, vectorsPath string, sidecars []PackSidecar) error {
	if len(sidecars) == 0 {
		return nil
	}
	codec, installed, err := verifyPackSidecarBatch(sidecars)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		return fmt.Errorf("create GTQV pack directory: %w", err)
	}
	root, err := openPackSidecarDir(packDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := verifyDestinationSidecarCodec(root, vectorsPath, codec, installed); err != nil {
		return err
	}
	for _, sidecar := range sidecars {
		if err := writePackSidecar(root, sidecar); err != nil {
			return fmt.Errorf("install GTQV sidecar %q: %w", sidecar.Name, err)
		}
	}
	return nil
}

func verifyPackSidecarBatch(sidecars []PackSidecar) (*tqindex.Codec, map[string]string, error) {
	var codec *tqindex.Codec
	names := make(map[string]string, len(sidecars))
	for _, sidecar := range sidecars {
		current, err := decodePackSidecar(sidecar)
		if err != nil {
			return nil, nil, err
		}
		name := strings.ToLower(sidecar.Name)
		if _, ok := names[name]; ok {
			return nil, nil, fmt.Errorf("duplicate GTQV sidecar name %q", sidecar.Name)
		}
		if codec != nil && !compatibleSidecarCodec(codec, current) {
			return nil, nil, fmt.Errorf("GTQV sidecar %q has an incompatible codec", sidecar.Name)
		}
		codec = current
		names[name] = sidecar.Name
	}
	return codec, names, nil
}

func verifyDestinationSidecarCodec(root *os.Root, vectorsPath string, codec *tqindex.Codec, installed map[string]string) error {
	if vectorsPath != "" {
		if _, err := os.Stat(vectorsPath); err == nil {
			idx, err := tqindex.Open(vectorsPath)
			if err != nil {
				return err
			}
			if !compatibleSidecarCodec(codec, idx.Codec()) {
				return fmt.Errorf("GTQV sidecar codec is incompatible with the destination vector index")
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if installed[strings.ToLower(name)] == name || !isPackSidecarFile(name) || !entry.Type().IsRegular() {
			continue
		}
		data, err := readPackSidecar(root, name)
		if err != nil {
			return fmt.Errorf("read destination GTQV sidecar %q: %w", name, err)
		}
		current, _, err := tqindex.UnmarshalGTQV(data)
		if err != nil {
			return fmt.Errorf("verify destination GTQV sidecar %q: %w", name, err)
		}
		if !compatibleSidecarCodec(codec, current) {
			return fmt.Errorf("GTQV sidecar codec is incompatible with destination sidecar %q", name)
		}
	}
	return nil
}

func compatibleSidecarCodec(a, b *tqindex.Codec) bool {
	return a.Seed == b.Seed && a.Dim() == b.Dim() && slices.Equal(a.Spec.BandDims, b.Spec.BandDims) &&
		slices.Equal(a.Spec.BandBits, b.Spec.BandBits)
}

func openPackSidecarDir(packDir string) (*os.Root, error) {
	info, err := os.Lstat(packDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("GTQV pack directory %q is not a directory", packDir)
	}
	return os.OpenRoot(packDir)
}

func writePackSidecar(root *os.Root, sidecar PackSidecar) error {
	tempName := ".tmp-sidecar-" + rand.Text()
	f, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	if _, err = f.Write(sidecar.Data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tempName, sidecar.Name)
}
