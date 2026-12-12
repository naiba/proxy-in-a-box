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

// obscuraCDPWebSocket turns empty messages into a read error.
//
// Obscura v0.2.9 answers Browser.close and then delivers an empty message
// before the socket closes. Rod's message loop decodes every message it reads
// as JSON and panics on the empty one ("unexpected end of JSON input") in its
// own goroutine, which took the whole process down whenever a browser session
// was stopped. A read error instead makes the loop fail pending calls and end.
type obscuraCDPWebSocket struct {
	cdp.WebSocketable
}

func newObscuraCDPWebSocket(ws cdp.WebSocketable) cdp.WebSocketable {
	return obscuraCDPWebSocket{WebSocketable: ws}
}

func (w obscuraCDPWebSocket) Read() ([]byte, error) {
	data, err := w.WebSocketable.Read()
	if err == nil && len(bytes.TrimSpace(data)) == 0 {
		return nil, errEmptyCDPMessage
	}
	return data, err
}
