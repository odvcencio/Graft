package remote

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAudit_LFSAuthNotLeakedCrossOrigin(t *testing.T) {
	t.Setenv("GRAFT_TOKEN", "super-secret-token")

	var externalAuth atomic.Value
	externalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("lfs-payload"))
	}))
	defer externalSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer originSrv.Close()

	client, err := NewClient(originSrv.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	lfs := NewLFSClient(client)

	rc, err := lfs.Download(context.Background(), LFSAction{Href: externalSrv.URL + "/blob/123"})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(data) != "lfs-payload" {
		t.Fatalf("unexpected payload %q", string(data))
	}
	if got, _ := externalAuth.Load().(string); got != "" {
		t.Fatalf("LFS Download leaked Authorization header %q to cross-origin server", got)
	}
}

func TestAudit_RetryPreservesFinalBodyAndHonorsContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := retryDo(srv.Client(), req, 1)
	if err != nil {
		t.Fatalf("retryDo: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll final retryable body: %v", err)
	}
	if !strings.Contains(string(body), "overloaded") {
		t.Fatalf("final retryable body lost: got %q", string(body))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retryDo(srv.Client(), req2, 3); err == nil {
		t.Fatal("expected canceled context to abort retryDo immediately")
	}
}

func TestAudit_ListRefsRejectsTraversalRefNames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"refs":{"heads/../../evil":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`))
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListRefs(context.Background()); err == nil {
		t.Fatal("expected ListRefs to reject traversal ref name")
	}
}
