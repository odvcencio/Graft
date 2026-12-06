package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	relayTestURL  = "https://orchard.example/api/v1/repos/team/graft/events"
	relayTestTime = "2026-12-06T20:15:00Z"
)

type relayTestTransport func(*http.Request) (*http.Response, error)

func (fn relayTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func relayTestClient(t *testing.T, config RelayConfig, transport relayTestTransport) *RelayClient {
	t.Helper()
	config.URL = relayTestURL
	config.HTTPClient = &http.Client{Transport: transport}
	client, err := NewRelayClient(config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func relayTestResponse(status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       body,
	}
}

func relayTestFrame(eventType, payload string) string {
	return fmt.Sprintf("event: %s\ndata: {\"type\":%q,\"repo_id\":17,\"occurred_at\":%q,\"payload\":%s}\n\n",
		eventType, eventType, relayTestTime, payload)
}

func TestRelayStreamsOrchardEvents(t *testing.T) {
	stream := ": connected\n\n" +
		relayTestFrame(RelayFeedUpdated, `{"ref":"refs/coord/feeds/worker","commit":"tip","agent_id":"worker"}`) +
		": ping\r\n\r\n" +
		"event: coord.integration_updated\r\n" +
		"data: {\"type\":\"coord.integration_updated\",\"repo_id\":17,\r\n" +
		"data: \"occurred_at\":\"" + relayTestTime + "\",\"payload\":{\"target\":\"release/v2\",\"sequence\":9007199254740993}}\r\n\r\n"
	client := relayTestClient(t, RelayConfig{Token: "test-token"}, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != relayTestURL {
			t.Errorf("request = %s %s", req.Method, req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		if got := req.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		return relayTestResponse(http.StatusOK, "text/event-stream; charset=utf-8", io.NopCloser(strings.NewReader(stream))), nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stop := errors.New("received both events")
	var events []RelayEvent
	err := client.Run(ctx, func(event RelayEvent) error {
		events = append(events, event)
		if len(events) == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("Run = %v, want callback error", err)
	}
	for _, event := range events {
		if event.RepoID != 17 || event.OccurredAt.Format(time.RFC3339) != relayTestTime {
			t.Errorf("event metadata = %+v", event)
		}
	}
	if got := events[0]; got.Type != RelayFeedUpdated || string(got.Payload["agent_id"]) != `"worker"` || string(got.Payload["commit"]) != `"tip"` {
		t.Errorf("feed event = %+v", got)
	}
	if got := events[1]; got.Type != RelayIntegrationUpdated || string(got.Payload["target"]) != `"release/v2"` || string(got.Payload["sequence"]) != `9007199254740993` {
		t.Errorf("integration event = %+v", got)
	}
}

func TestRelayRejectsMalformedAndOversizedEvents(t *testing.T) {
	valid := relayTestFrame(RelayFeedUpdated, `{"agent_id":"worker"}`)
	padding := strings.Repeat(" ", relayMaxEventBytes-(len(valid)-1))
	boundary := strings.TrimSuffix(valid, "\n\n") + padding + "\n\n"
	validData := strings.SplitN(valid, "\n", 2)[1]
	largeLine := "event: coord.feed_updated\ndata: " + strings.Repeat(" ", 2*relayMaxEventBytes) + "\n" + validData
	largeFrame := "event: coord.feed_updated\ndata: " + padding[:relayMaxEventBytes/2] + "\ndata: " + padding[:relayMaxEventBytes/2] + "\n" + validData
	badFrames := []string{
		"event: coord.feed_updated\ndata: {\n\n",
		strings.Replace(valid, `"repo_id":17`, `"repo_id":0`, 1),
		strings.Replace(valid, relayTestTime, "invalid-date", 1),
		strings.Replace(valid, `{"agent_id":"worker"}`, `"bad payload"`, 1),
		strings.Replace(valid, RelayFeedUpdated, RelayIntegrationUpdated, 1),
		relayTestFrame("push.updated", "{}"),
		validData,
		largeLine,
		largeFrame,
		strings.TrimSuffix(boundary, "\n\n") + " \n\n", // One byte over the event limit.
	}
	stream := strings.Join(badFrames, "") + boundary + valid + strings.TrimSuffix(valid, "\n")
	var events []RelayEvent
	err := readRelayEvents(t.Context(), strings.NewReader(stream), func(event RelayEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil || len(events) != 2 {
		t.Fatalf("received %d events, want only the two complete valid events (error: %v)", len(events), err)
	}
}

func TestRelayReconnectsWithBoundedBackoff(t *testing.T) {
	const minDelay = 5 * time.Millisecond
	const maxDelay = 25 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var attempts []time.Time
	client := relayTestClient(t, RelayConfig{MinBackoff: minDelay, MaxBackoff: maxDelay}, func(req *http.Request) (*http.Response, error) {
		attempts = append(attempts, time.Now())
		if got := req.Header.Get("Authorization"); got != "" {
			t.Errorf("unexpected Authorization header %q", got)
		}
		switch len(attempts) {
		case 1:
			return nil, errors.New("transport unavailable")
		case 2:
			return relayTestResponse(http.StatusServiceUnavailable, "text/plain", http.NoBody), nil
		case 3:
			return relayTestResponse(http.StatusOK, "text/plain", io.NopCloser(strings.NewReader(relayTestFrame(RelayFeedUpdated, "{}")))), nil
		case 10:
			return relayTestResponse(http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(relayTestFrame(RelayIntegrationUpdated, "{}")))), nil
		default:
			return relayTestResponse(http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(": connected\n\n"))), nil
		}
	})
	err := client.Run(ctx, func(event RelayEvent) error {
		if event.Type != RelayIntegrationUpdated {
			t.Errorf("unexpected event %q", event.Type)
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(attempts) != 10 {
		t.Fatalf("Run = %v after %d requests, want cancellation after request 10", err, len(attempts))
	}
	for i := 1; i < len(attempts); i++ {
		want := min(minDelay<<(i-1), maxDelay)
		if got := attempts[i].Sub(attempts[i-1]); got < want {
			t.Errorf("attempt %d followed after %v, want at least %v", i+1, got, want)
		}
	}
}

func TestRelayCancellationClosesStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reading := make(chan struct{})
	closed := make(chan struct{})
	client := relayTestClient(t, RelayConfig{}, func(req *http.Request) (*http.Response, error) {
		body := &relayBlockingBody{ctx: req.Context(), reading: reading, closed: closed}
		return relayTestResponse(http.StatusOK, "text/event-stream", body), nil
	})
	done := make(chan error, 1)
	go func() {
		done <- client.Run(ctx, func(RelayEvent) error { return errors.New("unexpected event") })
	}()
	select {
	case <-reading:
	case <-time.After(3 * time.Second):
		t.Fatal("stream was never read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v, want canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not exit on cancellation")
	}
	select {
	case <-closed:
	default:
		t.Fatal("response body was still open after Run returned")
	}
}

type relayBlockingBody struct {
	ctx     context.Context
	reading chan struct{}
	closed  chan struct{}
}

func (b *relayBlockingBody) Read([]byte) (int, error) {
	close(b.reading)
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *relayBlockingBody) Close() error {
	close(b.closed)
	return nil
}
