package coord

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	RelayFeedUpdated        = "coord.feed_updated"
	RelayIntegrationUpdated = "coord.integration_updated"

	relayMaxEventBytes     = 64 << 10
	relayDefaultMinBackoff = 250 * time.Millisecond
	relayDefaultMaxBackoff = 10 * time.Second
)

// RelayEvent is an Orchard repository event. Payload retains Orchard's JSON
// values, including fields added by newer servers.
type RelayEvent struct {
	Type       string                     `json:"type"`
	RepoID     int64                      `json:"repo_id"`
	OccurredAt time.Time                  `json:"occurred_at"`
	Payload    map[string]json.RawMessage `json:"payload,omitempty"`
}

type RelayConfig struct {
	URL        string // Full Orchard repository events URL.
	Token      string // Optional Bearer token.
	HTTPClient *http.Client
	MinBackoff time.Duration
	MaxBackoff time.Duration
}

// RelayClient reads live coordination events from an Orchard repository.
type RelayClient struct {
	request    *http.Request
	client     *http.Client
	minBackoff time.Duration
	maxBackoff time.Duration
}

func NewRelayClient(config RelayConfig) (*RelayClient, error) {
	request, err := http.NewRequest(http.MethodGet, config.URL, nil)
	if err != nil || request.URL.Hostname() == "" || request.URL.User != nil || request.URL.Fragment != "" ||
		(request.URL.Scheme != "http" && request.URL.Scheme != "https") {
		return nil, errors.New("relay URL must be an absolute HTTP(S) URL without credentials or a fragment")
	}
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Cache-Control", "no-cache")
	if token := strings.TrimSpace(config.Token); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	client := config.HTTPClient
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			// Keep credentials on the configured endpoint.
			return http.ErrUseLastResponse
		}}
	}
	if config.MinBackoff <= 0 {
		config.MinBackoff = relayDefaultMinBackoff
	}
	if config.MaxBackoff <= 0 {
		config.MaxBackoff = relayDefaultMaxBackoff
	}
	return &RelayClient{
		request:    request,
		client:     client,
		minBackoff: min(config.MinBackoff, config.MaxBackoff),
		maxBackoff: config.MaxBackoff,
	}, nil
}

// Run delivers events synchronously until the context is canceled or emit
// returns an error. After a disconnect it retries with capped exponential
// backoff, reset by a delivered event. Orchard does not replay missed events.
func (c *RelayClient) Run(ctx context.Context, emit func(RelayEvent) error) error {
	delay := c.minBackoff
	for ctx.Err() == nil {
		err := c.readResponse(ctx, func(event RelayEvent) error {
			delay = c.minBackoff
			return emit(event)
		})
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
			delay += min(delay, c.maxBackoff-delay)
		}
	}
	return ctx.Err()
}

func (c *RelayClient) readResponse(ctx context.Context, emit func(RelayEvent) error) error {
	response, err := c.client.Do(c.request.Clone(ctx))
	if err != nil {
		return nil // Retry transport failures.
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusGone:
		return fmt.Errorf("relay endpoint returned terminal HTTP %d", response.StatusCode)
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || mediaType != "text/event-stream" {
		return nil
	}
	return readRelayEvents(ctx, response.Body, emit)
}

func readRelayEvents(ctx context.Context, body io.Reader, emit func(RelayEvent) error) error {
	reader := bufio.NewReaderSize(body, relayMaxEventBytes)
	data := make([]byte, 0, relayMaxEventBytes)
	var eventType string
	var eventBytes int
	var discard bool

	for ctx.Err() == nil {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// Drain the rest of this line without growing the reader buffer.
			discard = true
			for err == bufio.ErrBufferFull && ctx.Err() == nil {
				_, err = reader.ReadSlice('\n')
			}
			if err != nil {
				return nil
			}
			continue
		}
		if err != nil {
			return nil // Retry a disconnected stream, dropping any partial event.
		}
		lineBytes := len(line)
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(line) == 0 {
			if !discard && eventType != "" && len(data) > 0 && ctx.Err() == nil {
				var event RelayEvent
				if json.Unmarshal(data, &event) == nil && event.Type == eventType && event.RepoID > 0 && !event.OccurredAt.IsZero() {
					if err := emit(event); err != nil {
						return err
					}
				}
			}
			eventType, eventBytes, discard = "", 0, false
			data = data[:0]
			continue
		}
		if discard || line[0] == ':' {
			continue
		}
		eventBytes += lineBytes
		if eventBytes > relayMaxEventBytes {
			discard = true
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			switch string(value) {
			case RelayFeedUpdated:
				eventType = RelayFeedUpdated
			case RelayIntegrationUpdated:
				eventType = RelayIntegrationUpdated
			default:
				eventType = ""
			}
		case "data":
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
	return nil
}
