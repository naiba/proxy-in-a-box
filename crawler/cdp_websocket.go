package crawler

import (
	"bytes"
	"errors"

	"github.com/go-rod/rod/lib/cdp"
)

// errEmptyCDPMessage ends Rod's message loop when the browser sends a message
// with no content. CDP has no empty messages, so it means the connection is
// shutting down.
var errEmptyCDPMessage = errors.New("browser sent an empty CDP message; treating the connection as closed")

// Rod panics when decoding an empty frame during browser shutdown.
type guardedCDPWebSocket struct {
	cdp.WebSocketable
}

func (w guardedCDPWebSocket) Read() ([]byte, error) {
	data, err := w.WebSocketable.Read()
	if err == nil && len(bytes.TrimSpace(data)) == 0 {
		return nil, errEmptyCDPMessage
	}
	return data, err
}
