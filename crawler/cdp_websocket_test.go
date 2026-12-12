package crawler

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/cdp"
)

// browserCloseWebSocket answers every request and, like Obscura v0.2.9 after
// Browser.close, then delivers an empty message before the socket closes.
type browserCloseWebSocket struct {
	frames    chan []byte
	closeOnce sync.Once
}

func newBrowserCloseWebSocket() *browserCloseWebSocket {
	return &browserCloseWebSocket{frames: make(chan []byte, 8)}
}

func (w *browserCloseWebSocket) Send(data []byte) error {
	var request struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return err
	}
	response, _ := json.Marshal(map[string]any{"id": request.ID, "result": map[string]any{}})
	w.frames <- response
	w.frames <- []byte{}
	w.closeOnce.Do(func() { close(w.frames) })
	return nil
}

func (w *browserCloseWebSocket) Read() ([]byte, error) {
	frame, ok := <-w.frames
	if !ok {
		return nil, io.EOF
	}
	return frame, nil
}

// Rod's message loop panicked on the empty message ("unexpected end of JSON
// input") in its own goroutine, which took the whole process down whenever a
// browser session was stopped.
func TestCDPClientSurvivesEmptyMessageAfterBrowserClose(t *testing.T) {
	client := cdp.New().Start(newObscuraCDPWebSocket(newBrowserCloseWebSocket()))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Call(ctx, "", "Browser.close", map[string]any{}); err != nil {
		t.Fatalf("Browser.close: %v", err)
	}

	// The message loop must end on the empty message: it closes the event channel.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-client.Event():
			if !open {
				return
			}
		case <-deadline:
			t.Fatal("the CDP message loop did not end after the empty message")
		}
	}
}

func TestObscuraCDPWebSocketPassesMessagesThrough(t *testing.T) {
	inner := newBrowserCloseWebSocket()
	inner.frames <- []byte(`{"method":"Page.loadEventFired","params":{}}`)
	ws := newObscuraCDPWebSocket(inner)
	data, err := ws.Read()
	if err != nil || string(data) != `{"method":"Page.loadEventFired","params":{}}` {
		t.Fatalf("Read() = %q, %v; want the message unchanged", data, err)
	}
	inner.frames <- []byte(" \n")
	if data, err := ws.Read(); err == nil {
		t.Fatalf("Read() of a blank message = %q, nil; want an error", data)
	}
}
