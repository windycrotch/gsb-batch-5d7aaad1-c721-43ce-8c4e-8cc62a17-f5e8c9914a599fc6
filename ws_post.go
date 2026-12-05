package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Post sends an info or action request over the websocket and waits for its response.
//
// Connection lifecycle guarantees:
//   - When the connection is down while the request is being sent, Post waits
//     until the client reconnects and then sends the frame, so a request issued
//     during a reconnect is not lost. It never waits forever: closing the
//     client or canceling the context ends the wait with an explicit error.
//   - A frame that reached a connection which then breaks fails with an error
//     wrapping ErrWebsocketDisconnected as soon as the drop is detected,
//     without waiting for the caller's context to time out.
//   - After Close, Post fails with an error wrapping ErrWebsocketClosed.
func (w *WebsocketClient) Post(
	ctx context.Context,
	requestType string,
	payload any,
) (json.RawMessage, error) {
	id := w.nextPostID.Add(1)
	respCh := make(chan wsPostResult, 1)

	w.postMu.Lock()
	w.pendingPosts[id] = respCh
	w.postMu.Unlock()
	defer func() {
		w.postMu.Lock()
		delete(w.pendingPosts, id)
		w.postMu.Unlock()
	}()

	command := wsPostCommand{
		Method:  "post",
		ID:      id,
		Request: wsPostRequest{Type: requestType, Payload: payload},
	}

	for {
		if err := w.writeJSON(command); err != nil {
			if errors.Is(err, ErrWebsocketClosed) {
				return nil, fmt.Errorf("websocket post: %w", err)
			}
			// The connection is down and the frame was not written. Wait for
			// the next lifecycle event: a reconnect installs a fresh
			// connection (then we retry), Close or context cancellation ends
			// the wait with an explicit error.
			if err := w.waitForConnection(ctx, respCh); err != nil {
				return nil, fmt.Errorf("websocket post: %w", err)
			}
			continue
		}
		break
	}

	select {
	case result := <-respCh:
		if result.Err != nil {
			return nil, fmt.Errorf("websocket post: %w", result.Err)
		}
		if result.Response.Type == "error" {
			var text string
			if err := json.Unmarshal(result.Response.Payload, &text); err != nil {
				text = string(result.Response.Payload)
			}
			return nil, errors.New(text)
		}
		return result.Response.Payload, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("websocket post: %w", ctx.Err())
	}
}

// waitForConnection blocks until a connection becomes usable again, the client
// is closed, or the context is canceled. It is only reached when the request
// frame has not been written yet, so a disconnect notification observed here
// means "retry after reconnecting"; only a close is terminal.
func (w *WebsocketClient) waitForConnection(
	ctx context.Context,
	respCh chan wsPostResult,
) error {
	for {
		if w.closed.Load() {
			return ErrWebsocketClosed
		}

		w.connMu.RLock()
		event := w.connEvent
		conn := w.conn
		w.connMu.RUnlock()
		if conn != nil {
			return nil
		}

		select {
		case <-event:
			// Generation ended: loop to re-check whether it was a reconnect
			// (retry) or a close (terminate).
			continue
		case <-w.done:
			return ErrWebsocketClosed
		case <-ctx.Done():
			return ctx.Err()
		case result, ok := <-respCh:
			// A lifecycle transition failed the pending entry while the frame
			// was still unsent. A close is terminal; a disconnect just means
			// the retry must wait for the next connection.
			if ok && errors.Is(result.Err, ErrWebsocketClosed) {
				return ErrWebsocketClosed
			}
			continue
		}
	}
}
