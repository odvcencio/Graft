package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	responseLimitSidecarList = 8 << 20
	maxHTTPSidecarUpload     = 64 << 20 // Orchard's PUT limit is lower than its on-disk limit.
	sidecarContentType       = "application/octet-stream"
)

// SidecarInfo describes a remote GTQV pack sidecar.
type SidecarInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

func validateHTTPSidecarName(name string) error {
	if len(name) > 255 || !utf8.ValidString(name) || !validPackSidecarName(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid GTQV sidecar name %q", name)
	}
	return nil
}

// ListSidecars returns the remote's GTQV sidecar names and sizes.
func (c *Client) ListSidecars(ctx context.Context) ([]SidecarInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint.BaseURL+"/sidecars", nil)
	if err != nil {
		return nil, err
	}
	body, err := c.doSidecarRequest(req, http.StatusOK, responseLimitSidecarList, "application/json")
	if err != nil {
		return nil, err
	}
	var sidecars []SidecarInfo
	if err := json.Unmarshal(body, &sidecars); err != nil {
		return nil, fmt.Errorf("decode GTQV sidecar list: %w", err)
	}
	if sidecars == nil {
		return nil, fmt.Errorf("expected a JSON array of GTQV sidecars")
	}
	seen := make(map[string]bool, len(sidecars))
	for _, sidecar := range sidecars {
		if err := validateHTTPSidecarName(sidecar.Name); err != nil {
			return nil, err
		}
		if sidecar.Size <= 0 || sidecar.Size > maxGTQVSidecarBytes {
			return nil, fmt.Errorf("invalid GTQV sidecar size %d for %q", sidecar.Size, sidecar.Name)
		}
		key := strings.ToLower(sidecar.Name)
		if seen[key] {
			return nil, fmt.Errorf("duplicate GTQV sidecar name %q", sidecar.Name)
		}
		seen[key] = true
	}
	return sidecars, nil
}

// DownloadSidecar downloads and verifies a single GTQV pack sidecar.
func (c *Client) DownloadSidecar(ctx context.Context, name string) (PackSidecar, error) {
	if err := validateHTTPSidecarName(name); err != nil {
		return PackSidecar{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint.BaseURL+"/sidecars/"+url.PathEscape(name), nil)
	if err != nil {
		return PackSidecar{}, err
	}
	data, err := c.doSidecarRequest(req, http.StatusOK, maxGTQVSidecarBytes, sidecarContentType)
	if err != nil {
		return PackSidecar{}, err
	}
	sidecar := PackSidecar{Name: name, Data: data}
	if err := VerifyPackSidecar(sidecar); err != nil {
		return PackSidecar{}, err
	}
	return sidecar, nil
}

// UploadSidecar verifies a GTQV pack sidecar before sending it to Orchard.
func (c *Client) UploadSidecar(ctx context.Context, sidecar PackSidecar) error {
	if err := validateHTTPSidecarName(sidecar.Name); err != nil {
		return err
	}
	if len(sidecar.Data) > maxHTTPSidecarUpload {
		return fmt.Errorf("%w: GTQV sidecar %q exceeds %d bytes", ErrRemoteLimitExceeded, sidecar.Name, maxHTTPSidecarUpload)
	}
	if err := VerifyPackSidecar(sidecar); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.endpoint.BaseURL+"/sidecars/"+url.PathEscape(sidecar.Name), bytes.NewReader(sidecar.Data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", sidecarContentType)
	_, err = c.doSidecarRequest(req, http.StatusNoContent, responseLimitDefault, "")
	return err
}

func (c *Client) doSidecarRequest(req *http.Request, status int, maxBytes int64, contentType string) ([]byte, error) {
	c.applyAuth(req)
	if contentType != "" {
		req.Header.Set("Accept", contentType)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.cacheServerMetadata(resp)
	// Sidecars have separate limits from Orchard's object transport.
	if resp.StatusCode != status {
		maxBytes = min(maxBytes, responseLimitDefault)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: limit=%d", ErrRemoteResponseTooLarge, maxBytes)
	}
	return readRemoteResponse(req, resp, status, maxBytes, contentType)
}

// FetchMissingSidecars verifies the received batch before installing any files.
// Callers discover server capabilities first, usually through ListRefs.
func (c *Client) FetchMissingSidecars(ctx context.Context, packDir string) (int, error) {
	if caps := c.ServerCapabilities(); caps == nil || !caps.Has(CapGTQVSidecars) {
		return 0, nil
	}
	listed, err := c.ListSidecars(ctx)
	if err != nil || len(listed) == 0 {
		return 0, err
	}
	present, err := localSidecarEntries(packDir)
	if err != nil {
		return 0, err
	}
	const (
		maxGTQVBatchFiles = 256
		maxGTQVBatchBytes = 512 << 20
	)
	var (
		sidecars   []PackSidecar
		totalBytes int64
	)
	for _, info := range listed {
		if entry := present[strings.ToLower(info.Name)]; entry != nil {
			if entry.Name() != info.Name {
				return 0, fmt.Errorf("GTQV sidecar %q conflicts with destination sidecar %q", info.Name, entry.Name())
			}
			if !entry.Type().IsRegular() {
				return 0, fmt.Errorf("GTQV sidecar destination %q is not a regular file", info.Name)
			}
			continue
		}
		if len(sidecars) >= maxGTQVBatchFiles {
			return 0, fmt.Errorf("%w: GTQV sidecar batch exceeds %d files", ErrRemoteLimitExceeded, maxGTQVBatchFiles)
		}
		if totalBytes+info.Size > maxGTQVBatchBytes {
			return 0, fmt.Errorf("%w: GTQV sidecar batch exceeds %d bytes", ErrRemoteLimitExceeded, maxGTQVBatchBytes)
		}
		sidecar, err := c.DownloadSidecar(ctx, info.Name)
		if err != nil {
			return 0, fmt.Errorf("download GTQV sidecar %q: %w", info.Name, err)
		}
		if int64(len(sidecar.Data)) != info.Size {
			return 0, fmt.Errorf("GTQV sidecar %q has size %d, listed as %d", info.Name, len(sidecar.Data), info.Size)
		}
		totalBytes += int64(len(sidecar.Data))
		sidecars = append(sidecars, sidecar)
	}
	if filepath.Base(packDir) == "pack" {
		// Use the same verified import as ImportPackSidecars, with the repository's primary index.
		err = importPackSidecars(packDir, filepath.Join(filepath.Dir(packDir), "vectors.gtqv"), sidecars)
	} else {
		err = ImportPackSidecars(packDir, sidecars)
	}
	if err != nil {
		return 0, err
	}
	return len(sidecars), nil
}

func localSidecarEntries(packDir string) (map[string]fs.DirEntry, error) {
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
		return nil, fmt.Errorf("list local GTQV sidecars: %w", err)
	}
	sidecars := make(map[string]fs.DirEntry)
	for _, entry := range entries {
		if name := entry.Name(); isPackSidecarFile(name) {
			key := strings.ToLower(name)
			if previous := sidecars[key]; previous != nil {
				return nil, fmt.Errorf("local GTQV sidecar %q conflicts with %q", name, previous.Name())
			}
			sidecars[key] = entry
		}
	}
	return sidecars, nil
}

// PushMissingSidecars uploads verified local sidecars absent from the remote.
// It returns the number of completed uploads, including when a later upload fails.
func (c *Client) PushMissingSidecars(ctx context.Context, packDir string) (int, error) {
	if caps := c.ServerCapabilities(); caps == nil || !caps.Has(CapGTQVSidecars) {
		return 0, nil
	}
	sidecars, err := ExportPackSidecars(packDir)
	if err != nil || len(sidecars) == 0 {
		return 0, err
	}
	listed, err := c.ListSidecars(ctx)
	if err != nil {
		return 0, err
	}
	present := make(map[string]string, len(listed))
	for _, info := range listed {
		present[strings.ToLower(info.Name)] = info.Name
	}
	uploaded := 0
	for _, sidecar := range sidecars {
		if name, ok := present[strings.ToLower(sidecar.Name)]; ok {
			if name != sidecar.Name {
				return uploaded, fmt.Errorf("GTQV sidecar %q conflicts with remote sidecar %q", sidecar.Name, name)
			}
			continue
		}
		if err := c.UploadSidecar(ctx, sidecar); err != nil {
			return uploaded, fmt.Errorf("upload GTQV sidecar %q: %w", sidecar.Name, err)
		}
		uploaded++
	}
	return uploaded, nil
}
