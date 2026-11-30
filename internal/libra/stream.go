package libra

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// StreamEvent is one frame type from GET /v1/me/notifications/stream.
// Unknown types are ignored by the parser.
type StreamEvent string

const (
	// StreamReady means the connection is established; the server has already
	// registered this client for pushes.
	StreamReady StreamEvent = "ready"
	// StreamNotificationUpdate means something changed. The frame carries no
	// notification content, so the caller fetches the list.
	StreamNotificationUpdate StreamEvent = "notification_update"
	// StreamReconnect means the server is about to close the connection
	// (token or connection lifetime). Reconnecting is normal, not a failure.
	StreamReconnect StreamEvent = "reconnect"
)

// streamIdleTimeout is the documented client-side liveness bound: the server
// sends a `retry:` heartbeat every 25s, so 45s of silence means a dead link.
const streamIdleTimeout = 45 * time.Second

// ErrStreamReconnect is returned after a reconnect frame, once the server has
// asked this connection to end. Callers should reconnect with a fresh token.
var ErrStreamReconnect = errors.New("libra: server asked the notification stream to reconnect")

var errStreamIdle = errors.New("libra: notification stream went silent")

// Stream keeps GET /v1/me/notifications/stream open and reports each event to
// onEvent. The callback returns false to stop reading (for example after a
// terminal auth failure elsewhere).
//
// The endpoint is the only one without the {c,m,d,t} envelope: once the status
// is 200 the body is a bare event stream. A 401 on the connection attempt
// refreshes the token once, matching get().
func (c *Client) Stream(ctx context.Context, onEvent func(StreamEvent) bool) error {
	for attempt := range 2 {
		tok, err := c.accessToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			c.cfg.BaseURL+"/api/v1/me/notifications/stream", nil)
		if err != nil {
			return fmt.Errorf("libra: stream request: %w", err)
		}
		// The stream only accepts the Authorization header; a query token
		// would leak into logs and browser history.
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("User-Agent", browserUA)

		res, err := c.streamHC.Do(req)
		if err != nil {
			return fmt.Errorf("libra: notification stream: %w", err)
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			if err := c.refreshFor(ctx, tok); err != nil {
				return err
			}
			continue
		}
		if res.StatusCode != http.StatusOK {
			raw, readErr := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			if readErr != nil {
				return fmt.Errorf("libra: read stream error (HTTP %d): %w", res.StatusCode, readErr)
			}
			return decodeEnvelope("/api/v1/me/notifications/stream", res.StatusCode, raw, nil)
		}
		defer res.Body.Close()
		return readStream(ctx, res.Body, onEvent)
	}
	return ErrUnauthorized
}

// readStream consumes SSE frames. It bounds silence independently of the
// overall context so a half-open TCP connection cannot wedge the reminder
// loop forever.
func readStream(ctx context.Context, body io.Reader, onEvent func(StreamEvent) bool) error {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	lines := make(chan string)
	errs := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-connCtx.Done():
				return
			}
		}
		err := sc.Err()
		if err == nil {
			err = io.EOF
		}
		select {
		case errs <- err:
		case <-connCtx.Done():
		}
	}()

	idle := time.NewTimer(streamIdleTimeout)
	defer idle.Stop()
	var data []string
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errs:
			return err
		case <-idle.C:
			return fmt.Errorf("%w after %s", errStreamIdle, streamIdleTimeout)
		case line := <-lines:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(streamIdleTimeout)

			line = strings.TrimSuffix(line, "\r")
			switch {
			case line == "":
				if len(data) == 0 {
					continue
				}
				raw := strings.Join(data, "\n")
				data = data[:0]
				ev, ok := parseStreamEvent(raw)
				if !ok {
					continue
				}
				if onEvent != nil && !onEvent(ev) {
					return nil
				}
				if ev == StreamReconnect {
					return ErrStreamReconnect
				}
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
	}
}

func parseStreamEvent(raw string) (StreamEvent, bool) {
	var v struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return "", false
	}
	switch ev := StreamEvent(v.Type); ev {
	case StreamReady, StreamNotificationUpdate, StreamReconnect:
		return ev, true
	default:
		return "", false
	}
}
