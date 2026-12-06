package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/coordd"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/stretchr/testify/require"
)

// --- Framed JSON-RPC test harness helpers ---

type mcpIncomingFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

func writeFramedRPC(w io.Writer, msg any) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(payload))
	if _, err := io.WriteString(w, header); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

type mcpPipeHarness struct {
	t       *testing.T
	server  *mcpServer
	inW     *io.PipeWriter
	outR    *io.PipeReader
	runDone chan error

	mu            sync.Mutex
	responses     map[string]mcpIncomingFrame
	notifications []mcpIncomingFrame
	frameErrs     []error
	notifyCh      chan mcpIncomingFrame
	respCh        chan mcpIncomingFrame
	readerDone    chan struct{}
}

func startMCPPipeHarness(t *testing.T, repoDir string, watch bool) *mcpPipeHarness {
	t.Helper()
	return startConfiguredMCPPipeHarness(t, repoDir, watch, nil)
}

func startConfiguredMCPPipeHarness(t *testing.T, repoDir string, watch bool, configure func(*mcpServer)) *mcpPipeHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var logBuf bytes.Buffer

	srv := newMCPServer(inR, outW, &logBuf)
	srv.watch = watch
	srv.ensureLiveController().setRepoDir(repoDir)
	srv.ensureLiveController().defaultPollMs = 20
	if configure != nil {
		configure(srv)
	}

	h := &mcpPipeHarness{
		t:          t,
		server:     srv,
		inW:        inW,
		outR:       outR,
		runDone:    make(chan error, 1),
		responses:  make(map[string]mcpIncomingFrame),
		notifyCh:   make(chan mcpIncomingFrame, 128),
		respCh:     make(chan mcpIncomingFrame, 128),
		readerDone: make(chan struct{}),
	}

	go func() {
		err := srv.run()
		_ = outW.Close()
		h.runDone <- err
	}()

	go func() {
		defer close(h.readerDone)
		br := bufio.NewReader(outR)
		for {
			payload, err := mcpReadFramedMessage(br)
			if err != nil {
				if err != io.EOF {
					h.mu.Lock()
					h.frameErrs = append(h.frameErrs, err)
					h.mu.Unlock()
				}
				return
			}
			var frame mcpIncomingFrame
			if err := json.Unmarshal(payload, &frame); err != nil {
				h.mu.Lock()
				h.frameErrs = append(h.frameErrs, fmt.Errorf("malformed JSON frame %q: %w", string(payload), err))
				h.mu.Unlock()
				continue
			}
			if len(bytes.TrimSpace(frame.ID)) == 0 && frame.Method != "" {
				h.mu.Lock()
				h.notifications = append(h.notifications, frame)
				h.mu.Unlock()
				select {
				case h.notifyCh <- frame:
				default:
				}
			} else {
				idKey := string(bytes.TrimSpace(frame.ID))
				h.mu.Lock()
				h.responses[idKey] = frame
				h.mu.Unlock()
				select {
				case h.respCh <- frame:
				default:
				}
			}
		}
	}()

	return h
}

func (h *mcpPipeHarness) callTool(id int, name string, args map[string]any) mcpToolCallResult {
	h.t.Helper()
	params, err := json.Marshal(map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		h.t.Fatalf("marshal tool params: %v", err)
	}
	req := mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(fmt.Sprintf("%d", id)),
		Method:  "tools/call",
		Params:  params,
	}
	if err := writeFramedRPC(h.inW, req); err != nil {
		h.t.Fatalf("writeFramedRPC(%s): %v", name, err)
	}

	frame := h.waitForResponse(fmt.Sprintf("%d", id), 5*time.Second)
	if frame.Error != nil {
		h.t.Fatalf("tool %s returned RPC error: %+v", name, frame.Error)
	}
	var res mcpToolCallResult
	if err := json.Unmarshal(frame.Result, &res); err != nil {
		h.t.Fatalf("unmarshal tool result for %s: %v (raw=%s)", name, err, string(frame.Result))
	}
	return res
}

func (h *mcpPipeHarness) waitForResponse(idKey string, timeout time.Duration) mcpIncomingFrame {
	h.t.Helper()
	deadline := time.After(timeout)
	for {
		h.mu.Lock()
		if frame, ok := h.responses[idKey]; ok {
			h.mu.Unlock()
			return frame
		}
		h.mu.Unlock()
		select {
		case <-h.respCh:
		case <-deadline:
			h.t.Fatalf("timed out waiting for response id=%s", idKey)
		}
	}
}

func (h *mcpPipeHarness) waitForNotification(method string, timeout time.Duration, match func(mcpIncomingFrame) bool) mcpIncomingFrame {
	h.t.Helper()
	deadline := time.After(timeout)
	for {
		h.mu.Lock()
		for _, n := range h.notifications {
			if n.Method == method && (match == nil || match(n)) {
				h.mu.Unlock()
				return n
			}
		}
		h.mu.Unlock()
		select {
		case <-h.notifyCh:
		case <-deadline:
			h.mu.Lock()
			gotMethods := make([]string, 0, len(h.notifications))
			for _, n := range h.notifications {
				gotMethods = append(gotMethods, n.Method)
			}
			h.mu.Unlock()
			h.t.Fatalf("timed out waiting for notification %q (received: %v)", method, gotMethods)
		}
	}
}

func (h *mcpPipeHarness) notificationCount(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, n := range h.notifications {
		if method == "" || n.Method == method {
			count++
		}
	}
	return count
}

func (h *mcpPipeHarness) closeAndAssertClean() {
	h.t.Helper()
	_ = h.inW.Close()
	select {
	case err := <-h.runDone:
		if err != nil {
			h.t.Fatalf("server.run() returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for server.run() to exit after EOF")
	}
	select {
	case <-h.readerDone:
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for pipe reader to finish")
	}
	h.mu.Lock()
	errs := append([]error(nil), h.frameErrs...)
	h.mu.Unlock()
	if len(errs) > 0 {
		h.t.Fatalf("framing/JSON errors during session: %v", errs)
	}
}

func initLiveTestRepo(t *testing.T, files map[string]string) (*repo.Repo, string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	if err := coordd.SaveGuardConfig(r.GraftDir, &coordd.GuardConfig{
		Mode:             "enforce",
		PreferredBackend: "container",
	}); err != nil {
		t.Fatalf("SaveGuardConfig: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(r.GraftDir, "coord"), 0o755); err != nil {
		t.Fatalf("MkdirAll coord: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.GraftDir, "coord", "agent-id"), []byte("agent-coordinator"), 0o644); err != nil {
		t.Fatalf("write agent-id: %v", err)
	}

	var paths []string
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if len(paths) > 0 {
		if err := r.Add(paths); err != nil {
			t.Fatalf("repo.Add: %v", err)
		}
		if _, err := r.Commit("initial commit", "Tester <test@example.com>"); err != nil {
			t.Fatalf("repo.Commit: %v", err)
		}
	}
	return r, dir
}

// --- Tests ---

func TestMCPReadFramedMessageLimits(t *testing.T) {
	const shortHeader = "X-Test: a\r\n"
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"content_length", fmt.Sprintf("Content-Length: %d\r\n\r\n", mcpMaxFrameBytes+1), "Content-Length"},
		{"header_line", "X-Test: " + strings.Repeat("a", mcpMaxHeaderBytes), "MCP headers"},
		{"header_total", strings.Repeat(shortHeader, mcpMaxHeaderBytes/len(shortHeader)+1) + "Content-Length: 0\r\n\r\n", "MCP headers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := mcpReadFramedMessage(bufio.NewReader(strings.NewReader(tc.input)))
			if payload != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("payload length = %d, error = %v, want %q error", len(payload), err, tc.want)
			}
		})
	}

	// A header can span several reader buffers and still fit the protocol limit.
	input := "X-Test: " + strings.Repeat("a", 8192) + "\r\nContent-Length: 2\r\n\r\n{}"
	payload, err := mcpReadFramedMessage(bufio.NewReader(strings.NewReader(input)))
	if err != nil || string(payload) != "{}" {
		t.Fatalf("payload = %q, error = %v, want {}", payload, err)
	}
}

func TestMCPLive_RejectInvalidOverlayID(t *testing.T) {
	graftDir := t.TempDir()
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a..b"} {
		_, err := mcpToolCoorddSyncOverlayDraft(nil, map[string]any{"agent_id": "agent", "overlay_id": id})
		if err == nil || !strings.Contains(err.Error(), "invalid overlay_id") {
			t.Errorf("sync with overlay_id %q returned %v, want invalid overlay_id", id, err)
		}
		_, err = coordd.LoadSpawnRecord(graftDir, id)
		if err == nil || !strings.Contains(err.Error(), "invalid spawn record ID") {
			t.Errorf("LoadSpawnRecord with ID %q returned %v, want invalid ID", id, err)
		}
	}
}

func TestMCPLive_RejectSymlinkedOverlayUpper(t *testing.T) {
	r, _ := initLiveTestRepo(t, nil)
	agentDir := t.TempDir()
	upperDir := filepath.Join(agentDir, "upper")
	if err := os.Symlink(t.TempDir(), upperDir); err != nil {
		t.Fatal(err)
	}
	const agentID, overlayID = "test-agent", "test-overlay"
	if _, _, err := resolveOverlaySandboxForSync(r, agentID, "", agentDir, nil); err == nil || !strings.Contains(err.Error(), "non-symlink directory") {
		t.Fatalf("ad-hoc sandbox resolution returned %v, want symlink rejection", err)
	}
	if err := coordd.SaveSpawnRecord(r.GraftDir, &coordd.SpawnRecord{
		ID: overlayID, ChildAgentID: agentID, OverlaySandboxPath: agentDir,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		overlayID   string
		sandboxRoot string
		want        string
	}{
		{"record_id", overlayID, "", "non-symlink directory"},
		{"record_root", "", agentDir, "non-symlink directory"},
		{"auto_discovery", "", "", "no overlay sandbox found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := resolveOverlaySandboxForSync(r, agentID, tc.overlayID, tc.sandboxRoot, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("sandbox resolution returned %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMCPLive_ScanFeedTipsSkipsNonRegularAndOversizedFiles(t *testing.T) {
	r, _ := initLiveTestRepo(t, nil)
	feedsDir := filepath.Join(r.GraftDir, "refs", "coord", "feeds")
	if err := os.MkdirAll(feedsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	regular := filepath.Join(feedsDir, "regular")
	if err := os.WriteFile(regular, []byte(hash+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(regular, filepath.Join(feedsDir, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(feedsDir, "oversized"), []byte(hash+strings.Repeat(" ", 257)), 0o644); err != nil {
		t.Fatal(err)
	}
	tips := scanFeedTips(r)
	if len(tips) != 1 || string(tips["refs/coord/feeds/regular"]) != hash {
		t.Fatalf("feed tips = %v, want only the regular file", tips)
	}
}

func TestMCPLive_ConcurrentSubscribeAndShutdown(t *testing.T) {
	_, dir := initLiveTestRepo(t, nil)
	srv := newMCPServer(strings.NewReader(""), io.Discard, io.Discard)
	ctrl := srv.ensureLiveController()
	ctrl.setRepoDir(dir)
	topics := []string{mcpTopicSpeculativeCollision}
	if _, err := srv.configureLiveSubscription(true, time.Hour, topics, ""); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		srv.stopLiveWatcher()
	})
	for range 16 {
		wg.Go(func() {
			<-start
			if _, err := srv.configureLiveSubscription(true, time.Hour, topics, ""); err != nil && !strings.Contains(err.Error(), "closed") {
				t.Errorf("subscribe during shutdown: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	if _, err := srv.configureLiveSubscription(true, time.Hour, topics, ""); err == nil || !strings.Contains(err.Error(), "closed") {
		srv.stopLiveWatcher()
		t.Fatalf("subscribe after shutdown returned %v, want closed error", err)
	}
	ctrl.watcherMu.Lock()
	defer ctrl.watcherMu.Unlock()
	if ctrl.watcher != nil {
		t.Error("watcher still installed after shutdown")
	}
}

func TestMCPLive_ToolRegistrationAndWatchFlagDefault(t *testing.T) {
	cmd := newMCPServeCmd()
	watchFlag := cmd.Flags().Lookup("watch")
	if watchFlag == nil {
		t.Fatal("graft mcp serve missing --watch flag")
	}
	if watchFlag.DefValue != "false" {
		t.Fatalf("--watch default = %q, want false", watchFlag.DefValue)
	}
	for _, name := range []string{"relay-url", "relay-token-env"} {
		flag := cmd.Flags().Lookup(name)
		require.NotNil(t, flag, "missing --%s flag", name)
		require.Empty(t, flag.DefValue, "--%s default", name)
	}

	srv := newMCPServer(bytes.NewReader(nil), &bytes.Buffer{}, &bytes.Buffer{})
	res, rpcErr := srv.handleRequest(mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if rpcErr != nil {
		t.Fatalf("tools/list rpcErr: %+v", rpcErr)
	}
	listRes, ok := res.(mcpToolsListResult)
	if !ok {
		t.Fatalf("tools/list result type = %T, want mcpToolsListResult", res)
	}
	seen := make(map[string]bool)
	for _, tool := range listRes.Tools {
		seen[tool.Name] = true
		if tool.Name == "graft_coord_subscribe" {
			props := tool.InputSchema["properties"].(map[string]any)
			require.Equal(t, "string", props["relay_url"].(map[string]any)["type"])
		}
	}
	for _, required := range []string{
		"graft_coord_subscribe",
		"graft_coordd_speculative_status",
		"graft_coordd_sync_overlay_draft",
		"graft_coordd_integration_queue",
	} {
		if !seen[required] {
			t.Fatalf("tool %q missing from tools/list", required)
		}
	}
}

type mcpRelayTransport func(*http.Request) (*http.Response, error)

func (fn mcpRelayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type mcpRelayTestStream struct {
	data   *strings.Reader
	ctx    context.Context
	closed chan struct{}
}

func (s *mcpRelayTestStream) Read(p []byte) (int, error) {
	n, err := s.data.Read(p)
	if err == io.EOF {
		<-s.ctx.Done()
		return 0, s.ctx.Err()
	}
	return n, err
}

func (s *mcpRelayTestStream) Close() error {
	close(s.closed)
	return nil
}

func TestMCPLive_OrchardRelayNotificationsAndShutdown(t *testing.T) {
	const defaultURL = "https://orchard.example/api/v1/repos/team/graft/events"
	const overrideURL = "https://preview.example/api/v1/repos/team/graft/events"
	const occurredAt = "2026-12-06T20:15:00Z"
	type connection struct {
		url, auth string
		closed    <-chan struct{}
	}
	connections := make(chan connection, 4)
	transport := mcpRelayTransport(func(req *http.Request) (*http.Response, error) {
		url := req.URL.String()
		eventType, repoID, payload := coord.RelayFeedUpdated, 17, `{"agent_id":"worker","ref":"refs/coord/feeds/worker","commit":"tip"}`
		if url == overrideURL {
			eventType, repoID, payload = coord.RelayIntegrationUpdated, 23, `{"target":"release/v2","ref":"refs/coord/integration/release/v2","commit":"merge"}`
		}
		frame := fmt.Sprintf(": connected\n\nevent: %s\ndata: {\"type\":%q,\"repo_id\":%d,\"occurred_at\":%q,\"payload\":%s}\n\n",
			eventType, eventType, repoID, occurredAt, payload)
		body := &mcpRelayTestStream{data: strings.NewReader(frame), ctx: req.Context(), closed: make(chan struct{})}
		connections <- connection{url: url, auth: req.Header.Get("Authorization"), closed: body.closed}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
	})
	h := startConfiguredMCPPipeHarness(t, t.TempDir(), false, func(s *mcpServer) {
		s.relayURL = defaultURL
		s.relayToken = "relay-test-token"
		s.relayHTTP = &http.Client{Transport: transport}
	})
	t.Cleanup(func() {
		_ = h.inW.Close()
		_ = h.outR.Close()
	})
	awaitConnection := func(url, auth string) connection {
		t.Helper()
		select {
		case conn := <-connections:
			require.Equal(t, url, conn.url)
			require.Equal(t, auth, conn.auth)
			return conn
		case <-time.After(3 * time.Second):
			t.Fatalf("no connection to %s", url)
			return connection{}
		}
	}
	assertClosed := func(conn connection) {
		t.Helper()
		select {
		case <-conn.closed:
		default:
			t.Fatalf("relay response from %s was still open", conn.url)
		}
	}
	assertEvent := func(eventType string, repoID int64, key, value string) {
		t.Helper()
		frame := h.waitForNotification(mcpMethodFeedEvent, 3*time.Second, func(f mcpIncomingFrame) bool {
			var params mcpRelayEventNotification
			return json.Unmarshal(f.Params, &params) == nil && params.Event.Type == eventType
		})
		var params mcpRelayEventNotification
		require.NoError(t, json.Unmarshal(frame.Params, &params))
		require.Equal(t, JSONSchemaVersion, params.SchemaVersion)
		require.Equal(t, mcpTopicFeedEvent, params.Topic)
		require.Equal(t, repoID, params.Event.RepoID)
		require.Equal(t, occurredAt, params.Event.OccurredAt.Format(time.RFC3339))
		require.JSONEq(t, value, string(params.Event.Payload[key]))
	}

	startup := awaitConnection(defaultURL, "Bearer relay-test-token")
	assertEvent(coord.RelayFeedUpdated, 17, "agent_id", `"worker"`)

	sub := h.callTool(1, "graft_coord_subscribe", map[string]any{"enable": true, "relay_url": overrideURL, "topics": []string{mcpTopicFeedEvent}})
	require.False(t, sub.IsError, "%+v", sub)
	assertClosed(startup)
	override := awaitConnection(overrideURL, "")
	assertEvent(coord.RelayIntegrationUpdated, 23, "target", `"release/v2"`)

	sub = h.callTool(2, "graft_coord_subscribe", map[string]any{"enable": false})
	require.False(t, sub.IsError, "%+v", sub)
	assertClosed(override)

	sub = h.callTool(3, "graft_coord_subscribe", map[string]any{"enable": true})
	require.False(t, sub.IsError, "%+v", sub)
	restarted := awaitConnection(defaultURL, "Bearer relay-test-token")
	h.closeAndAssertClean()
	assertClosed(restarted)
}

func TestMCPIntegrationQueue(t *testing.T) {
	r, dir := initLiveTestRepo(t, map[string]string{"readme.txt": "base\n"})
	head, err := r.ResolveRef("HEAD")
	require.NoError(t, err)
	base, err := r.Store.ReadCommit(head)
	require.NoError(t, err)
	require.NoError(t, r.UpdateRef("refs/heads/release/current", head))
	matrix := coordd.NewSpeculativeMergeMatrix(r, nil)
	matrix.SetBaseTree(base.TreeHash)
	for _, agent := range []string{"alpha", "bravo"} {
		tree, err := r.Store.ReadTree(base.TreeHash)
		require.NoError(t, err)
		blob, err := r.Store.WriteBlob(&object.Blob{Data: []byte(agent)})
		require.NoError(t, err)
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: agent + ".txt", BlobHash: blob, Mode: object.TreeModeFile})
		draftTree, err := r.Store.WriteTree(tree)
		require.NoError(t, err)
		draft, err := r.Store.WriteCommit(&object.CommitObj{TreeHash: draftTree, Parents: []object.Hash{head}, Message: agent})
		require.NoError(t, err)
		require.NoError(t, r.UpdateRef("refs/coord/drafts/"+agent, draft))
		_, err = matrix.UpdateAgentDraft(agent, draftTree)
		require.NoError(t, err)
	}

	h := startMCPPipeHarness(t, dir, false)
	const tool = "graft_coordd_integration_queue"
	const target = "release/current"
	bad := h.callTool(1, tool, map[string]any{"action": "run", "target_ref": target, "dry_run": "true"})
	require.True(t, bad.IsError)
	previewResult := h.callTool(2, tool, map[string]any{"action": "run", "target_ref": target, "dry_run": true, "agents": []string{"bravo"}})
	require.False(t, previewResult.IsError, "%+v", previewResult)
	var preview coordd.IntegrationReceipt
	require.NoError(t, json.Unmarshal([]byte(previewResult.Content[0].Text), &preview))
	require.Equal(t, "dry_run", preview.Status)
	require.Equal(t, []string{"bravo"}, preview.IncludedAgents)
	_, err = r.ResolveRef(preview.IntegrationRef)
	require.ErrorIs(t, err, os.ErrNotExist)

	h.server.ensureLiveController().attachMatrix(matrix)
	runResult := h.callTool(3, tool, map[string]any{"action": "run", "target_ref": "refs/heads/" + target, "agents": []string{"bravo"}})
	require.False(t, runResult.IsError, "%+v", runResult)
	var receipt coordd.IntegrationReceipt
	require.NoError(t, json.Unmarshal([]byte(runResult.Content[0].Text), &receipt))
	require.Equal(t, "integrated", receipt.Status)
	require.Equal(t, []string{"bravo.txt"}, receipt.TouchedPaths)

	statusResult := h.callTool(4, tool, map[string]any{"action": "status", "target_ref": receipt.IntegrationRef})
	require.False(t, statusResult.IsError, "%+v", statusResult)
	var status coordd.IntegrationQueueStatus
	require.NoError(t, json.Unmarshal([]byte(statusResult.Content[0].Text), &status))
	require.Equal(t, "refs/coord/integration/"+target, status.IntegrationRef)
	require.Equal(t, receipt.ResultingCommit, status.Tip)
	require.Equal(t, []coordd.IntegrationReceipt{receipt}, status.Receipts)
}

func TestMCPLive_ShardedFeedNotificationsInterleavedWithConcurrentRequests(t *testing.T) {
	r, dir := initLiveTestRepo(t, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	})
	restore := chdirForTest(t, dir)
	defer restore()

	c := coord.New(r, coord.DefaultConfig)

	// Append a pre-existing feed event before subscribing; it must NOT be replayed.
	if err := c.AppendFeed(coord.FeedEvent{
		Event:     "pre_existing",
		AgentID:   "agent-alpha",
		AgentName: "alpha",
	}); err != nil {
		t.Fatalf("AppendFeed pre-existing: %v", err)
	}

	h := startMCPPipeHarness(t, dir, false)

	// Without subscribing, appending a feed event must emit zero notifications.
	if err := c.AppendFeed(coord.FeedEvent{
		Event:     "before_subscribe",
		AgentID:   "agent-alpha",
		AgentName: "alpha",
	}); err != nil {
		t.Fatalf("AppendFeed before_subscribe: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := h.notificationCount(""); got != 0 {
		t.Fatalf("received %d unsolicited notifications before subscribe, want 0", got)
	}

	// Enable subscription via graft_coord_subscribe.
	subRes := h.callTool(1, "graft_coord_subscribe", map[string]any{
		"enable":           true,
		"poll_interval_ms": 20,
		"topics":           []any{"feed_event"},
	})
	if subRes.IsError {
		t.Fatalf("graft_coord_subscribe failed: %+v", subRes)
	}
	var subOut JSONMCPSubscribeOutput
	if err := json.Unmarshal([]byte(subRes.Content[0].Text), &subOut); err != nil {
		t.Fatalf("unmarshal subscribe output: %v", err)
	}
	if !subOut.Subscribed || subOut.PollIntervalMs != 20 || len(subOut.Topics) != 1 || subOut.Topics[0] != "feed_event" {
		t.Fatalf("unexpected subscribe output: %+v", subOut)
	}

	// Concurrently write sharded feed events from two agents while issuing tool calls
	// over the same JSON-RPC pipe to prove s.outMu prevents frame interleaving under -race.
	var writeWg sync.WaitGroup
	writeWg.Add(1)
	go func() {
		defer writeWg.Done()
		for i := 0; i < 4; i++ {
			_ = c.AppendFeed(coord.FeedEvent{
				Event:     fmt.Sprintf("alpha_ev_%d", i),
				AgentID:   "agent-alpha",
				AgentName: "alpha",
				Detail:    map[string]any{"seq": i},
			})
			_ = c.AppendFeed(coord.FeedEvent{
				Event:     fmt.Sprintf("beta_ev_%d", i),
				AgentID:   "agent-beta",
				AgentName: "beta",
				Detail:    map[string]any{"seq": i},
			})
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// Interleave rapid tool requests over stdin while notifications stream out.
	for reqID := 10; reqID < 22; reqID++ {
		res := h.callTool(reqID, "graft_coord_status", map[string]any{})
		if res.IsError {
			t.Fatalf("concurrent graft_coord_status req %d failed: %+v", reqID, res)
		}
	}
	writeWg.Wait()

	// Wait until the final event from both shards has been pushed.
	h.waitForNotification(mcpMethodFeedEvent, 3*time.Second, func(f mcpIncomingFrame) bool {
		var p mcpFeedEventNotification
		return json.Unmarshal(f.Params, &p) == nil && p.Event.Event == "alpha_ev_3"
	})
	h.waitForNotification(mcpMethodFeedEvent, 3*time.Second, func(f mcpIncomingFrame) bool {
		var p mcpFeedEventNotification
		return json.Unmarshal(f.Params, &p) == nil && p.Event.Event == "beta_ev_3"
	})

	// Wait a couple extra poll intervals and verify every event was emitted ONCE
	// and pre-existing events were never emitted.
	time.Sleep(60 * time.Millisecond)
	h.mu.Lock()
	seenEvents := make(map[string]int)
	for _, n := range h.notifications {
		if n.Method != mcpMethodFeedEvent {
			continue
		}
		var p mcpFeedEventNotification
		if err := json.Unmarshal(n.Params, &p); err != nil {
			h.mu.Unlock()
			t.Fatalf("unmarshal feed notification: %v", err)
		}
		if p.Shard == "" || !strings.HasPrefix(p.Ref, "refs/coord/feeds/") || p.FeedHash == "" {
			h.mu.Unlock()
			t.Fatalf("incomplete feed notification metadata: %+v", p)
		}
		seenEvents[p.Event.Event]++
	}
	h.mu.Unlock()

	if seenEvents["pre_existing"] != 0 || seenEvents["before_subscribe"] != 0 {
		t.Fatalf("historical events should not be emitted on subscribe, got: %+v", seenEvents)
	}
	for i := 0; i < 4; i++ {
		for _, prefix := range []string{"alpha_ev_", "beta_ev_"} {
			name := fmt.Sprintf("%s%d", prefix, i)
			if seenEvents[name] != 1 {
				t.Fatalf("event %q emitted %d times, want 1 (all=%+v)", name, seenEvents[name], seenEvents)
			}
		}
	}

	h.closeAndAssertClean()
}

func TestMCPLive_SpeculativeCollisionNotificationAndResolution(t *testing.T) {
	baseSvc := `package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 2
}
`
	r, dir := initLiveTestRepo(t, map[string]string{
		"pkg/svc/service.go": baseSvc,
	})
	restore := chdirForTest(t, dir)
	defer restore()

	h := startMCPPipeHarness(t, dir, false)

	// Subscribe to speculative_collision notifications.
	subRes := h.callTool(1, "graft_coord_subscribe", map[string]any{
		"enable":           true,
		"poll_interval_ms": 20,
		"topics":           []any{"speculative_collision"},
	})
	if subRes.IsError {
		t.Fatalf("subscribe failed: %+v", subRes)
	}

	// Spawn two overlay sandboxes for agent-a and agent-b.
	spawnA := h.callTool(2, "graft_spawn", map[string]any{
		"name":                "agent-a",
		"command":             "printf",
		"args":                []any{"a"},
		"runtime":             "detached",
		"launch":              "lease",
		"use_overlay_sandbox": true,
		"leased_paths":        []any{"pkg/svc"},
		"use_kernel_overlay":  false,
	})
	if spawnA.IsError {
		t.Fatalf("spawnA failed: %+v", spawnA)
	}
	var spawnAOut JSONCoorddSpawnOutput
	if err := json.Unmarshal([]byte(spawnA.Content[0].Text), &spawnAOut); err != nil {
		t.Fatalf("decode spawnA: %v", err)
	}
	defer func() { _, _ = coordd.FinishSpawn(r.GraftDir, spawnAOut.Record.ID, "completed", "") }()

	spawnB := h.callTool(3, "graft_spawn", map[string]any{
		"name":                "agent-b",
		"command":             "printf",
		"args":                []any{"b"},
		"runtime":             "detached",
		"launch":              "lease",
		"use_overlay_sandbox": true,
		"leased_paths":        []any{"pkg/svc"},
		"use_kernel_overlay":  false,
	})
	if spawnB.IsError {
		t.Fatalf("spawnB failed: %+v", spawnB)
	}
	var spawnBOut JSONCoorddSpawnOutput
	if err := json.Unmarshal([]byte(spawnB.Content[0].Text), &spawnBOut); err != nil {
		t.Fatalf("decode spawnB: %v", err)
	}
	defer func() { _, _ = coordd.FinishSpawn(r.GraftDir, spawnBOut.Record.ID, "completed", "") }()

	// Both agents edit Alpha incompatibly -> triggers KindConflict!
	if err := os.WriteFile(filepath.Join(spawnAOut.OverlaySandboxPath, "upper", "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 100
}

func Beta(y int) int {
	return y * 2
}
`), 0o644); err != nil {
		t.Fatalf("write agent-a edit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(spawnBOut.OverlaySandboxPath, "upper", "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 999
}

func Beta(y int) int {
	return y * 2
}
`), 0o644); err != nil {
		t.Fatalf("write agent-b edit: %v", err)
	}

	syncA := h.callTool(4, "graft_coordd_sync_overlay_draft", map[string]any{
		"agent_id":   "agent-a",
		"overlay_id": spawnAOut.Record.ID,
	})
	if syncA.IsError {
		t.Fatalf("syncA failed: %+v", syncA)
	}
	syncB := h.callTool(5, "graft_coordd_sync_overlay_draft", map[string]any{
		"agent_id":   "agent-b",
		"overlay_id": spawnBOut.Record.ID,
	})
	if syncB.IsError {
		t.Fatalf("syncB failed: %+v", syncB)
	}

	// Wait for the pushed speculative_collision notification.
	notif := h.waitForNotification(mcpMethodSpeculativeCollision, 3*time.Second, func(f mcpIncomingFrame) bool {
		var p mcpSpeculativeCollisionNotification
		return json.Unmarshal(f.Params, &p) == nil && p.Status == coordd.CellStatusConflict
	})

	var colNotif mcpSpeculativeCollisionNotification
	if err := json.Unmarshal(notif.Params, &colNotif); err != nil {
		t.Fatalf("unmarshal collision notification: %v", err)
	}
	if colNotif.AgentA != "agent-a" || colNotif.AgentB != "agent-b" {
		t.Fatalf("unexpected pair in notification: %s vs %s", colNotif.AgentA, colNotif.AgentB)
	}
	if len(colNotif.Collisions) == 0 || colNotif.Collisions[0].Kind != coordd.KindConflict {
		t.Fatalf("expected conflict collision in notification, got: %+v", colNotif.Collisions)
	}

	// Verify zero feed_event notifications were emitted because only speculative_collision was subscribed.
	if got := h.notificationCount(mcpMethodFeedEvent); got != 0 {
		t.Fatalf("expected 0 feed_event notifications when only speculative_collision subscribed, got %d", got)
	}

	// Verify no duplicate collision notification fires on subsequent idle ticks.
	countBefore := h.notificationCount(mcpMethodSpeculativeCollision)
	time.Sleep(60 * time.Millisecond)
	if countAfter := h.notificationCount(mcpMethodSpeculativeCollision); countAfter != countBefore {
		t.Fatalf("speculative collision notification duplicated while state unchanged: %d -> %d", countBefore, countAfter)
	}

	h.closeAndAssertClean()
}

func TestMCPLive_DisableSubscriptionAndEOFStopWatcherWithoutLeaks(t *testing.T) {
	r, dir := initLiveTestRepo(t, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	})
	restore := chdirForTest(t, dir)
	defer restore()

	c := coord.New(r, coord.DefaultConfig)

	// Measure baseline goroutines after GC/settle.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	// Part 1: Enable then disable via graft_coord_subscribe(enable: false).
	h := startMCPPipeHarness(t, dir, false)

	subOn := h.callTool(1, "graft_coord_subscribe", map[string]any{
		"enable":           true,
		"poll_interval_ms": 15,
		"topics":           []any{"feed_event"},
	})
	if subOn.IsError {
		t.Fatalf("enable subscribe failed: %+v", subOn)
	}

	if err := c.AppendFeed(coord.FeedEvent{Event: "while_enabled", AgentID: "agent-1", AgentName: "one"}); err != nil {
		t.Fatalf("AppendFeed while_enabled: %v", err)
	}
	h.waitForNotification(mcpMethodFeedEvent, 2*time.Second, func(f mcpIncomingFrame) bool {
		var p mcpFeedEventNotification
		return json.Unmarshal(f.Params, &p) == nil && p.Event.Event == "while_enabled"
	})

	subOff := h.callTool(2, "graft_coord_subscribe", map[string]any{
		"enable": false,
	})
	if subOff.IsError {
		t.Fatalf("disable subscribe failed: %+v", subOff)
	}
	var offOut JSONMCPSubscribeOutput
	if err := json.Unmarshal([]byte(subOff.Content[0].Text), &offOut); err != nil {
		t.Fatalf("unmarshal disable output: %v", err)
	}
	if offOut.Subscribed {
		t.Fatalf("expected subscribed=false after disable, got %+v", offOut)
	}

	// Appending feed events after disabling must produce zero new notifications.
	countAfterDisable := h.notificationCount(mcpMethodFeedEvent)
	if err := c.AppendFeed(coord.FeedEvent{Event: "after_disabled", AgentID: "agent-1", AgentName: "one"}); err != nil {
		t.Fatalf("AppendFeed after_disabled: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if got := h.notificationCount(mcpMethodFeedEvent); got != countAfterDisable {
		t.Fatalf("received notification after unsubscribe: before=%d after=%d", countAfterDisable, got)
	}

	// Re-enable subscription, then close stdin (EOF) without unsubscribing first.
	subOn2 := h.callTool(3, "graft_coord_subscribe", map[string]any{
		"enable":           true,
		"poll_interval_ms": 15,
	})
	if subOn2.IsError {
		t.Fatalf("re-enable subscribe failed: %+v", subOn2)
	}
	h.closeAndAssertClean()

	// Also verify --watch startup mode stops cleanly on EOF.
	hWatch := startMCPPipeHarness(t, dir, true)
	if err := c.AppendFeed(coord.FeedEvent{Event: "watch_mode_ev", AgentID: "agent-w", AgentName: "watcher"}); err != nil {
		t.Fatalf("AppendFeed watch_mode_ev: %v", err)
	}
	hWatch.waitForNotification(mcpMethodFeedEvent, 2*time.Second, func(f mcpIncomingFrame) bool {
		var p mcpFeedEventNotification
		return json.Unmarshal(f.Params, &p) == nil && p.Event.Event == "watch_mode_ev"
	})
	hWatch.closeAndAssertClean()

	// Confirm no leaked watcher goroutines remain.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("possible goroutine leak: baseline=%d final=%d", baseGoroutines, runtime.NumGoroutine())
}

func TestMCPLive_CoorddSpeculativeStatusAndSyncOverlayDraftContracts(t *testing.T) {
	baseSvc := `package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 2
}
`
	r, dir := initLiveTestRepo(t, map[string]string{
		"pkg/svc/service.go": baseSvc,
		"README.md":          "# demo\n",
	})
	restore := chdirForTest(t, dir)
	defer restore()

	// 1. Validation error contracts.
	t.Run("validation_errors", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
			want string
		}{
			{name: "missing_agent_id", args: map[string]any{}, want: "agent_id is required"},
			{name: "blank_agent_id", args: map[string]any{"agent_id": "   "}, want: "agent_id is required"},
			{name: "traversal_agent_id", args: map[string]any{"agent_id": "../evil"}, want: "invalid agent_id"},
			{name: "slash_agent_id", args: map[string]any{"agent_id": "a/b"}, want: "invalid agent_id"},
			{name: "unknown_overlay_id", args: map[string]any{"agent_id": "agent-x", "overlay_id": "does-not-exist"}, want: "not found"},
			{name: "missing_sandbox", args: map[string]any{"agent_id": "agent-missing"}, want: "no overlay sandbox found"},
			{name: "overlapping_sandbox_root", args: map[string]any{"agent_id": "agent-x", "sandbox_root": dir}, want: "must not overlap"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := mcpDispatchAll(false, "graft_coordd_sync_overlay_draft", tc.args)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want substring %q", err, tc.want)
				}
			})
		}

		// Subscribe validation errors.
		srv := newMCPServer(bytes.NewReader(nil), &bytes.Buffer{}, &bytes.Buffer{})
		defer srv.stopLiveWatcher()
		for _, tc := range []struct {
			name string
			args map[string]any
			want string
		}{
			{name: "missing_enable", args: map[string]any{}, want: "enable is required"},
			{name: "non_positive_poll", args: map[string]any{"enable": true, "poll_interval_ms": 0}, want: "poll_interval_ms must be positive"},
			{name: "invalid_topic", args: map[string]any{"enable": true, "topics": []any{"bogus_topic"}}, want: "unsupported subscription topic"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := srv.dispatchLiveTool("graft_coord_subscribe", tc.args)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("subscribe error = %v, want substring %q", err, tc.want)
				}
			})
		}
	})

	// 2. Spawn two overlay sandboxes and test clean -> conflict -> semantic_duplicate -> status snapshot.
	spawnAVal, err := mcpDispatchAll(false, "graft_spawn", map[string]any{
		"name":                "agent-a",
		"command":             "printf",
		"args":                []any{"a"},
		"runtime":             "detached",
		"launch":              "lease",
		"use_overlay_sandbox": true,
		"leased_paths":        []any{"pkg/svc"},
		"use_kernel_overlay":  false,
	})
	if err != nil {
		t.Fatalf("graft_spawn agent-a: %v", err)
	}
	spawnA := decodeMCPSpawnResult(t, spawnAVal)
	defer func() { _, _ = coordd.FinishSpawn(r.GraftDir, spawnA.Record.ID, "completed", "") }()

	spawnBVal, err := mcpDispatchAll(false, "graft_spawn", map[string]any{
		"name":                "agent-b",
		"command":             "printf",
		"args":                []any{"b"},
		"runtime":             "detached",
		"launch":              "lease",
		"use_overlay_sandbox": true,
		"leased_paths":        []any{"pkg/svc"},
		"use_kernel_overlay":  false,
	})
	if err != nil {
		t.Fatalf("graft_spawn agent-b: %v", err)
	}
	spawnB := decodeMCPSpawnResult(t, spawnBVal)
	defer func() { _, _ = coordd.FinishSpawn(r.GraftDir, spawnB.Record.ID, "completed", "") }()

	// Disjoint edits: agent-a modifies Alpha, agent-b modifies Beta.
	if err := os.WriteFile(filepath.Join(spawnA.OverlaySandboxPath, "upper", "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 10
}

func Beta(y int) int {
	return y * 2
}
`), 0o644); err != nil {
		t.Fatalf("write agent-a disjoint edit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(spawnB.OverlaySandboxPath, "upper", "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 20
}
`), 0o644); err != nil {
		t.Fatalf("write agent-b disjoint edit: %v", err)
	}

	// Sync agent-a via auto-discovery (no overlay_id/sandbox_root needed).
	syncAVal, err := mcpDispatchAll(false, "graft_coordd_sync_overlay_draft", map[string]any{
		"agent_id": "agent-a",
	})
	if err != nil {
		t.Fatalf("sync agent-a: %v", err)
	}
	syncA, ok := syncAVal.(JSONCoorddSyncOverlayDraftOutput)
	if !ok {
		t.Fatalf("syncA type = %T, want JSONCoorddSyncOverlayDraftOutput", syncAVal)
	}
	if syncA.SchemaVersion != JSONSchemaVersion || syncA.DraftTreeHash == "" || syncA.OverlayID != spawnA.Record.ID {
		t.Fatalf("unexpected syncA output: %+v", syncA)
	}

	// Sync agent-b via explicit sandbox_root.
	syncBVal, err := mcpDispatchAll(false, "graft_coordd_sync_overlay_draft", map[string]any{
		"agent_id":     "agent-b",
		"sandbox_root": spawnB.OverlaySandboxPath,
	})
	if err != nil {
		t.Fatalf("sync agent-b: %v", err)
	}
	syncB := syncBVal.(JSONCoorddSyncOverlayDraftOutput)
	if syncB.Counts.Agents != 2 || syncB.Counts.Pairs != 1 || syncB.Counts.Clean != 1 || syncB.Counts.Conflict != 0 {
		t.Fatalf("expected clean disjoint pair, got counts=%+v collisions=%+v", syncB.Counts, syncB.Collisions)
	}
	if len(syncB.NewCollisions) != 0 {
		t.Fatalf("expected 0 new collisions for disjoint edits, got %+v", syncB.NewCollisions)
	}

	// Now make agent-b conflict with agent-a on Alpha!
	if err := os.WriteFile(filepath.Join(spawnB.OverlaySandboxPath, "upper", "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 999
}

func Beta(y int) int {
	return y * 20
}
`), 0o644); err != nil {
		t.Fatalf("write agent-b conflicting edit: %v", err)
	}

	syncBConflictVal, err := mcpDispatchAll(false, "graft_coordd_sync_overlay_draft", map[string]any{
		"agent_id":   "agent-b",
		"overlay_id": spawnB.Record.ID,
	})
	if err != nil {
		t.Fatalf("sync agent-b conflict: %v", err)
	}
	syncBConflict := syncBConflictVal.(JSONCoorddSyncOverlayDraftOutput)
	if syncBConflict.Counts.Conflict != 1 || len(syncBConflict.NewCollisions) != 1 {
		t.Fatalf("expected 1 new conflict collision, got counts=%+v new=%+v", syncBConflict.Counts, syncBConflict.NewCollisions)
	}
	if syncBConflict.NewCollisions[0].Kind != coordd.KindConflict {
		t.Fatalf("collision kind = %q, want %q", syncBConflict.NewCollisions[0].Kind, coordd.KindConflict)
	}

	// Query graft_coordd_speculative_status and verify full contract.
	statusVal, err := mcpDispatchAll(false, "graft_coordd_speculative_status", map[string]any{})
	if err != nil {
		t.Fatalf("graft_coordd_speculative_status: %v", err)
	}
	status, ok := statusVal.(JSONCoorddSpeculativeStatusOutput)
	if !ok {
		t.Fatalf("status type = %T, want JSONCoorddSpeculativeStatusOutput", statusVal)
	}
	if status.SchemaVersion != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", status.SchemaVersion, JSONSchemaVersion)
	}
	if status.Counts.Agents != 2 || status.Counts.Pairs != 1 || status.Counts.Conflict != 1 || status.Counts.Clean != 0 {
		t.Fatalf("unexpected status counts: %+v", status.Counts)
	}
	if status.UpdatedAt == nil || status.UpdatedAt.IsZero() {
		t.Fatalf("expected non-zero updated_at in status: %+v", status)
	}
	foundPath := false
	for _, p := range status.CollidingPaths {
		if p == "pkg/svc/service.go" {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatalf("expected pkg/svc/service.go in colliding_paths, got %v", status.CollidingPaths)
	}
	if len(status.CollidingChunks) == 0 {
		t.Fatalf("expected colliding_chunks to be populated, got %v", status.CollidingChunks)
	}

	// Also verify on-demand refresh_overlays=true evaluation works even without persisted file.
	_ = os.Remove(speculativeStatePath(r.GraftDir))
	onDemandVal, err := mcpDispatchAll(false, "graft_coordd_speculative_status", map[string]any{
		"refresh_overlays": true,
	})
	if err != nil {
		t.Fatalf("graft_coordd_speculative_status on-demand: %v", err)
	}
	onDemand := onDemandVal.(JSONCoorddSpeculativeStatusOutput)
	if onDemand.Source != "on_demand" || onDemand.Counts.Agents != 2 || onDemand.Counts.Conflict != 1 {
		t.Fatalf("unexpected on-demand status: source=%q counts=%+v", onDemand.Source, onDemand.Counts)
	}

	t.Run("configured_repo", func(t *testing.T) {
		t.Chdir(t.TempDir())
		srv := newMCPServer(strings.NewReader(""), io.Discard, io.Discard)
		srv.ensureLiveController().setRepoDir(dir)
		_, statusVal, err := srv.dispatchLiveTool("graft_coordd_speculative_status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if status := statusVal.(JSONCoorddSpeculativeStatusOutput); status.Counts.Conflict != 1 {
			t.Fatalf("expected conflict from configured repo, got %+v", status.Counts)
		}
		_, syncVal, err := srv.dispatchLiveTool("graft_coordd_sync_overlay_draft", map[string]any{"agent_id": "agent-a"})
		if err != nil {
			t.Fatal(err)
		}
		if synced := syncVal.(JSONCoorddSyncOverlayDraftOutput); synced.DraftTreeHash != syncA.DraftTreeHash {
			t.Fatalf("synced draft = %s, want %s", synced.DraftTreeHash, syncA.DraftTreeHash)
		}
	})
}
