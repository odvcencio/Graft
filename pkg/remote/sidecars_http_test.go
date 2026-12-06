package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/tqindex"
)

const testSidecarBase = "/api/v1/graft/alice/repo"

type sidecarTestTransport struct{ http.Handler }

func (tr sidecarTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	w := httptest.NewRecorder()
	tr.ServeHTTP(w, req)
	return w.Result(), nil
}

func newSidecarHTTPClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	client, err := NewClientWithOptions("https://orchard.example"+testSidecarBase, ClientOptions{MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Transport = sidecarTestTransport{handler}
	return client
}

func TestHTTPSidecarRoundTrip(t *testing.T) {
	valid := newTestPackSidecar(t)
	valid.Name = "pack #café%2F.gtqv"
	source, dest := t.TempDir(), filepath.Join(t.TempDir(), "pack")
	if err := ImportPackSidecars(source, []PackSidecar{valid}); err != nil {
		t.Fatal(err)
	}
	var stored []byte
	var methods []string
	client := newSidecarHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerProtocol) != ProtocolVersion || r.Header.Get(headerCapabilities) != ClientCapabilities ||
			r.Header.Get("Authorization") != "Bearer sidecar-test-token" {
			t.Fatal("missing protocol, capability, or auth header")
		}
		w.Header().Set(headerCapabilities, CapGTQVSidecars)
		if r.URL.Path == testSidecarBase+"/refs" && r.Method == http.MethodGet {
			w.Header().Set(headerLimits, "max_payload=4,max_object=4")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		methods = append(methods, r.Method+" "+strings.TrimPrefix(r.URL.Path, testSidecarBase))
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testSidecarBase+"/sidecars":
			entries := []SidecarInfo{}
			if stored != nil {
				entries = append(entries, SidecarInfo{Name: valid.Name, Size: int64(len(stored))})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(entries)
		case r.URL.Path == testSidecarBase+"/sidecars/"+valid.Name:
			if r.URL.EscapedPath() != testSidecarBase+"/sidecars/pack%20%23caf%C3%A9%252F.gtqv" {
				t.Fatalf("escaped sidecar path = %q", r.URL.EscapedPath())
			}
			switch r.Method {
			case http.MethodPut:
				if r.Header.Get("Content-Type") != sidecarContentType || r.ContentLength != int64(len(valid.Data)) {
					t.Fatal("incorrect upload content type or length")
				}
				data, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(data, valid.Data) {
					t.Fatalf("incorrect upload body: %v", err)
				}
				stored = data
				w.WriteHeader(http.StatusNoContent)
			case http.MethodGet:
				w.Header().Set("Content-Type", sidecarContentType)
				_, _ = w.Write(stored)
			default:
				t.Fatalf("unexpected request %s %s", r.Method, r.URL)
			}
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	client.token = "sidecar-test-token"
	if _, err := client.ListRefs(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if n, err := client.PushMissingSidecars(t.Context(), source); err != nil || n != want {
			t.Fatalf("uploaded %d sidecars, error %v, want %d", n, err, want)
		}
		if n, err := client.FetchMissingSidecars(t.Context(), dest); err != nil || n != want {
			t.Fatalf("downloaded %d sidecars, error %v, want %d", n, err, want)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dest, valid.Name)); err != nil || !bytes.Equal(got, valid.Data) {
		t.Fatalf("round-tripped GTQV differs: %v", err)
	}
	want := []string{"GET /sidecars", "PUT /sidecars/" + valid.Name, "GET /sidecars", "GET /sidecars/" + valid.Name, "GET /sidecars", "GET /sidecars"}
	if !slices.Equal(methods, want) {
		t.Fatalf("requests = %v, want %v", methods, want)
	}
	otherName := "P" + valid.Name[1:]
	if err := os.Remove(filepath.Join(dest, valid.Name)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, otherName), valid.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := client.FetchMissingSidecars(t.Context(), dest); n != 0 || err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("fetch with case-colliding destination returned %d, %v", n, err)
	}
}

func TestHTTPSidecarRejectsInvalidRequestsAndResponses(t *testing.T) {
	valid := newTestPackSidecar(t)
	client := newSidecarHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testSidecarBase + "/sidecars/large.gtqv":
			w.Header().Set("Content-Type", sidecarContentType)
			w.Header().Set("Content-Length", strconv.FormatInt(maxGTQVSidecarBytes+1, 10))
			w.WriteHeader(http.StatusOK)
		case testSidecarBase + "/sidecars/missing.gtqv":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"sidecar_not_found","error":"GTQV sidecar not found"}`)
		case testSidecarBase + "/sidecars":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"name":"a.gtqv","size":100},{"name":"A.gtqv","size":100}]`)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	for _, name := range []string{"../x.gtqv", "x/y.gtqv", `x\y.gtqv`, ".hidden.gtqv", "x:bad.gtqv", "x\t.gtqv", "x\xff.gtqv", strings.Repeat("a", 251) + ".gtqv"} {
		if _, err := client.DownloadSidecar(t.Context(), name); err == nil {
			t.Errorf("download accepted invalid name %q", name)
		}
		if err := client.UploadSidecar(t.Context(), PackSidecar{Name: name, Data: valid.Data}); err == nil {
			t.Errorf("upload accepted invalid name %q", name)
		}
	}
	if err := client.UploadSidecar(t.Context(), PackSidecar{Name: valid.Name, Data: []byte("corrupt")}); err == nil {
		t.Fatal("upload accepted corrupt data")
	}
	if _, err := client.DownloadSidecar(t.Context(), "large.gtqv"); !errors.Is(err, ErrRemoteResponseTooLarge) {
		t.Fatalf("oversized download returned %v", err)
	}
	var remoteErr *RemoteError
	if _, err := client.DownloadSidecar(t.Context(), "missing.gtqv"); !errors.As(err, &remoteErr) || remoteErr.Code != "sidecar_not_found" {
		t.Fatalf("404 download returned %v", err)
	}
	if _, err := client.ListSidecars(t.Context()); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("case-colliding list returned %v", err)
	}
}

func TestHTTPSidecarFetchRejectsWholeBatch(t *testing.T) {
	valid := newTestPackSidecar(t)
	corrupt := bytes.Clone(valid.Data)
	corrupt[len(corrupt)-1] ^= 1
	other := tqindex.NewCodec(tqindex.DefaultMatryoshkaSpec, tqindex.DefaultSeed+1)
	incompatible, err := tqindex.MarshalGTQV(other, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		data []byte
		size int64
	}{
		{"corrupt", corrupt, int64(len(corrupt))},
		{"incompatible", incompatible, int64(len(incompatible))},
		{"size changed", valid.Data, int64(len(valid.Data)) + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newSidecarHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case testSidecarBase + "/refs":
					w.Header().Set(headerCapabilities, CapGTQVSidecars)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, "{}")
				case testSidecarBase + "/sidecars":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `[{"name":%q,"size":%d},{"name":"second.gtqv","size":%d}]`, valid.Name, len(valid.Data), test.size)
				case testSidecarBase + "/sidecars/" + valid.Name:
					w.Header().Set("Content-Type", sidecarContentType)
					_, _ = w.Write(valid.Data)
				case testSidecarBase + "/sidecars/second.gtqv":
					w.Header().Set("Content-Type", sidecarContentType)
					_, _ = w.Write(test.data)
				default:
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
			})
			if _, err := client.ListRefs(t.Context()); err != nil {
				t.Fatal(err)
			}
			dest := t.TempDir()
			if n, err := client.FetchMissingSidecars(t.Context(), dest); n != 0 || err == nil {
				t.Fatalf("fetch returned %d, %v for an invalid batch", n, err)
			}
			if entries, err := os.ReadDir(dest); err != nil || len(entries) != 0 {
				t.Fatalf("invalid batch left files %v, error %v", entries, err)
			}
		})
	}
}

func TestHTTPSidecarSyncSkipsUnsupportedServer(t *testing.T) {
	client := newSidecarHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testSidecarBase+"/refs" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		w.Header().Set(headerCapabilities, "pack,zstd")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	})
	for _, discover := range []bool{false, true} {
		if discover {
			if _, err := client.ListRefs(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		badDir := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(badDir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if n, err := client.FetchMissingSidecars(t.Context(), badDir); err != nil || n != 0 {
			t.Fatalf("unsupported fetch returned %d, %v", n, err)
		}
		if n, err := client.PushMissingSidecars(t.Context(), badDir); err != nil || n != 0 {
			t.Fatalf("unsupported push returned %d, %v", n, err)
		}
	}
}
