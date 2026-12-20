package crawler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/naiba/proxyinabox"
)

type cdpCall struct {
	sessionID string
	method    string
	params    interface{}
}

type fakeCDPClient struct {
	calls  []cdpCall
	result []byte
	err    error
	events chan *cdp.Event
}

func (c *fakeCDPClient) Call(
	_ context.Context,
	sessionID, method string,
	params interface{},
) ([]byte, error) {
	c.calls = append(c.calls, cdpCall{sessionID: sessionID, method: method, params: params})
	return c.result, c.err
}

func (c *fakeCDPClient) Event() <-chan *cdp.Event {
	return c.events
}

func TestMoliDebuggerDiscovery(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{"truncated", `{"webSocketDebuggerUrl":`},
		{"missing", `{}`},
		{"other listener", `{"webSocketDebuggerUrl":"ws://127.0.0.1:1/session"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.response)
			}))
			defer server.Close()
			if got, err := moliDebuggerURL(t.Context(), server.Listener.Addr().String()); err == nil || got != "" {
				t.Fatalf("invalid discovery accepted: %q, %v", got, err)
			}
		})
	}
	t.Run("stalled response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if _, err := moliDebuggerURL(ctx, server.Listener.Addr().String()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline, got %v", err)
		}
	})
}

func TestMoliServeArgs(t *testing.T) {
	want := []string{"serve", "--host", "127.0.0.1", "--port", "9333", "--timeout", "60", "--http-timeout", "60000", "--block-host-file-access", "--block-private-networks"}
	if got := buildMoliServeArgs(9333, ""); !slices.Equal(got, want) {
		t.Fatalf("direct args = %q, want %q", got, want)
	}
	proxy := "socks5://127.0.0.1:1080"
	want = append(want, "--http-proxy", proxy)
	if got := buildMoliServeArgs(9333, proxy); !slices.Equal(got, want) {
		t.Fatalf("proxy args = %q, want %q", got, want)
	}
}

func TestNonBrowserScriptDoesNotReleaseAnotherBrowserSession(t *testing.T) {
	sentinel := &BrowserSession{}
	activeSessionMu.Lock()
	previous := activeSession
	activeSession = sentinel
	activeSessionMu.Unlock()
	t.Cleanup(func() {
		activeSessionMu.Lock()
		activeSession = previous
		activeSessionMu.Unlock()
	})

	if _, err := runScript(Source{Name: "plain", Type: "script", Script: `return {}`}); err != nil {
		t.Fatalf("run plain script: %v", err)
	}
	activeSessionMu.Lock()
	got := activeSession
	activeSessionMu.Unlock()
	if got != sentinel {
		t.Fatal("plain script released a browser session it did not own")
	}
}

func TestMissingMoliDoesNotLeaveBrowserSession(t *testing.T) {
	previous := proxyinabox.Config.Moli.Bin
	proxyinabox.Config.Moli.Bin = t.TempDir() + "/moli"
	t.Cleanup(func() { proxyinabox.Config.Moli.Bin = previous })
	if _, err := BrowserFetch("about:blank"); err == nil || !strings.Contains(err.Error(), "moli.bin") {
		t.Fatalf("missing browser: %v", err)
	}
	if _, err := BrowserEval("location.href"); err == nil || MoliProcessCount() != 0 {
		t.Fatalf("failed startup left a session: err=%v, count=%d", err, MoliProcessCount())
	}
}

func TestClosePageUsesTargetCloseTarget(t *testing.T) {
	upstream := &fakeCDPClient{result: []byte(`{"success":true}`)}
	session := &BrowserSession{
		browser: rod.New().Client(upstream),
		page:    &rod.Page{TargetID: "page-1"},
	}

	if err := session.closePage(); err != nil {
		t.Fatalf("closePage() error = %v", err)
	}
	if session.page != nil {
		t.Fatal("closePage() did not clear the current page")
	}
	if len(upstream.calls) != 1 {
		t.Fatalf("upstream calls = %#v, want one", upstream.calls)
	}
	call := upstream.calls[0]
	if call.method != "Target.closeTarget" || call.sessionID != "" {
		t.Fatalf("upstream call = %#v, want browser-level Target.closeTarget", call)
	}
	params, ok := call.params.(proto.TargetCloseTarget)
	if !ok {
		t.Fatalf("params type = %T, want proto.TargetCloseTarget", call.params)
	}
	if params.TargetID != "page-1" {
		t.Fatalf("target ID = %q, want page-1", params.TargetID)
	}
}

func TestClosePageKeepsPageWhenTargetCloseFails(t *testing.T) {
	wantErr := errors.New("close failed")
	upstream := &fakeCDPClient{err: wantErr}
	page := &rod.Page{TargetID: "page-1"}
	session := &BrowserSession{browser: rod.New().Client(upstream), page: page}

	err := session.closePage()
	if !errors.Is(err, wantErr) {
		t.Fatalf("closePage() error = %v, want %v", err, wantErr)
	}
	if session.page != page {
		t.Fatal("closePage() cleared the page after a failed target close")
	}
}

func TestMoliIntegration(t *testing.T) {
	bin := os.Getenv("MOLI_INTEGRATION_BIN")
	if bin == "" {
		t.Skip("set MOLI_INTEGRATION_BIN to run against a release binary")
	}
	previous, cache := proxyinabox.Config.Moli.Bin, proxyinabox.CI
	proxyinabox.Config.Moli.Bin, proxyinabox.CI = bin, nil
	t.Cleanup(func() {
		ReleaseBrowser()
		proxyinabox.Config.Moli.Bin, proxyinabox.CI = previous, cache
	})
	first := "data:text/html," + url.PathEscape(`<body><script>window.owner='first';document.body.innerHTML='<b>'+ (40+2) +'</b>'</script></body>`)
	second := "data:text/html," + url.PathEscape(`<body>192.0.2.7</body>`)
	html, err := BrowserFetch(first)
	if err != nil || !strings.Contains(html, "<b>42</b>") || MoliProcessCount() != 1 {
		t.Fatalf("rendered HTML = %q, count=%d, err=%v", html, MoliProcessCount(), err)
	}
	if got, err := BrowserEval("window.owner"); err != nil || got != "first" {
		t.Fatalf("evaluate = %q, %v", got, err)
	}
	if _, err := BrowserEval(`(() => {throw Error('bad expression')})()`); err == nil {
		t.Fatal("JS exception silently ignored")
	}
	if got, err := BrowserFetch(second); err != nil || got != "192.0.2.7" {
		t.Fatalf("second navigation = %q, %v", got, err)
	}
	if got, err := BrowserEval("typeof window.owner"); err != nil || got != "undefined" {
		t.Fatalf("previous target leaked: %q, %v", got, err)
	}
	ReleaseBrowser()
	ReleaseBrowser()
	if MoliProcessCount() != 0 {
		t.Fatal("Moli still running")
	}
	script := fmt.Sprintf(`assert(browser_fetch(%q)); return {{ip=browser_eval('document.body.textContent'),port=8080,protocol='http'}}`, second)
	proxies, err := runScript(Source{Name: "rendered-list", Type: "script", Script: script})
	if err != nil || len(proxies) != 1 || proxies[0].IP != "192.0.2.7" || proxies[0].Port != "8080" || MoliProcessCount() != 0 {
		t.Fatalf("script proxies=%v err=%v, count=%d", proxies, err, MoliProcessCount())
	}

	// Serve both the page and its external script through a local HTTP proxy.
	// The reserved target cannot resolve if Moli ignores --http-proxy.
	var pageRequests, scriptRequests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case "http://list.example/rendered":
			pageRequests.Add(1)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<body>pending<script src="/list.js"></script></body>`)
		case "http://list.example/list.js":
			scriptRequests.Add(1)
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `document.body.textContent = '192.0.2.9:3128'`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxy.Close()
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	proxyinabox.CI = &testCache{randomProxy: proxy.URL}
	got, err := BrowserFetch("http://list.example/rendered")
	if err != nil || got != "192.0.2.9:3128" || pageRequests.Load() != 1 || scriptRequests.Load() != 1 {
		t.Fatalf("proxied page=%q err=%v requests=%d/%d", got, err, pageRequests.Load(), scriptRequests.Load())
	}
	ReleaseBrowser()
	proxyinabox.CI = nil

	// Each concurrent Lua source must see only its own page, even when one fails.
	results := make(chan error, 2)
	for i := range 2 {
		go func() {
			ip := fmt.Sprintf("192.0.2.%d", i+1)
			body := fmt.Sprintf(`assert(browser_fetch('data:text/html,%s')); sleep(50); assert(browser_eval('document.body.textContent') == '%s'); `, ip, ip)
			if i == 0 {
				body += `error('source failed after navigation')`
			} else {
				body += `return {{ip=browser_eval('document.body.textContent'),port=80}}`
			}
			proxies, err := runScript(Source{Name: ip, Type: "script", Script: body})
			if i == 0 && (err == nil || !strings.Contains(err.Error(), "source failed after navigation")) || i == 1 && (err != nil || len(proxies) != 1 || proxies[0].IP != ip) {
				results <- fmt.Errorf("source %s: proxies=%v, err=%v", ip, proxies, err)
				return
			}
			results <- nil
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if MoliProcessCount() != 0 {
		t.Fatal("browser leaked after concurrent Lua scripts")
	}
}
