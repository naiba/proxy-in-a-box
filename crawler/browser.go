package crawler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/naiba/proxyinabox"
)

const (
	cdpConnectTimeout     = 30 * time.Second
	pageNavigationTimeout = 60 * time.Second
	healthCheckInterval   = 200 * time.Millisecond
	shutdownGracePeriod   = 3 * time.Second
)

// A browser-backed script owns one Moli process. Each navigation gets a fresh target.
type BrowserSession struct {
	cmd       *exec.Cmd
	exited    chan struct{}
	browser   *rod.Browser
	cdpWS     *cdp.WebSocket
	page      *rod.Page
	proxyAddr string
}

var (
	activeSession   *BrowserSession
	activeSessionMu sync.Mutex
	moliProcesses   atomic.Int64
)

// MoliProcessCount reports only children started by this crawler, without pgrep.
func MoliProcessCount() int64 { return moliProcesses.Load() }

func buildMoliServeArgs(port int, proxyAddr string) []string {
	args := []string{
		"serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--timeout", strconv.Itoa(int(pageNavigationTimeout / time.Second)),
		"--http-timeout", strconv.FormatInt(pageNavigationTimeout.Milliseconds(), 10),
		"--block-host-file-access", "--block-private-networks",
	}
	if proxyAddr != "" {
		args = append(args, "--http-proxy", proxyAddr)
	}
	return args
}

func (s *BrowserSession) start() error {
	bin := proxyinabox.Config.Moli.Bin
	if bin == "" {
		bin = "moli"
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("allocate Moli port: %w", err)
	}
	addr := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	cmd := exec.Command(bin, buildMoliServeArgs(port, s.proxyAddr)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Moli (check moli.bin): %w", err)
	}
	exited := make(chan struct{})
	s.cmd, s.exited = cmd, exited
	moliProcesses.Add(1)
	go func() {
		_ = cmd.Wait()
		moliProcesses.Add(-1)
		close(exited)
	}()

	if err := s.connect(addr); err != nil {
		s.stop()
		return err
	}
	return nil
}

// Keep discovery on the child listener and bound the read even if the child stalls.
func moliDebuggerURL(ctx context.Context, addr string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/json/version", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", httpStatusError(resp.StatusCode)
	}
	var version struct {
		DebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&version); err != nil {
		return "", err
	}
	u, err := url.Parse(version.DebuggerURL)
	if err != nil || u.Scheme != "ws" || u.Host != addr || u.User != nil {
		return "", fmt.Errorf("invalid Moli debugger URL")
	}
	return u.String(), nil
}

func (s *BrowserSession) connect(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cdpConnectTimeout)
	defer cancel()
	// Rod's discovery command and WebSocket handshake can outlive the dial context.
	process := s.cmd.Process
	stopWatchdog := context.AfterFunc(ctx, func() { _ = process.Kill() })
	defer stopWatchdog()
	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.exited:
			return fmt.Errorf("Moli exited before CDP became ready: %s", s.cmd.ProcessState)
		case <-ctx.Done():
			return fmt.Errorf("waiting for Moli CDP: %w", ctx.Err())
		case <-ticker.C:
		}
		wsURL, err := moliDebuggerURL(ctx, addr)
		if err != nil {
			continue
		}
		ws := &cdp.WebSocket{}
		if err := ws.Connect(ctx, wsURL, nil); err != nil {
			return fmt.Errorf("connect Moli WebSocket: %w", err)
		}
		s.cdpWS = ws
		client := cdp.New().Start(guardedCDPWebSocket{ws})
		s.browser = rod.New().Client(client)
		if err := s.browser.Connect(); err != nil {
			return fmt.Errorf("connect Moli CDP: %w", err)
		}
		return nil
	}
}

func (s *BrowserSession) navigate(targetURL string) error {
	if err := s.closePage(); err != nil {
		return fmt.Errorf("close previous page: %w", err)
	}
	ctx, cancel := context.WithTimeout(s.browser.GetContext(), pageNavigationTimeout)
	defer cancel()
	page, err := s.browser.Context(ctx).Page(proto.TargetCreateTarget{URL: targetURL})
	if err != nil {
		return fmt.Errorf("navigate: %w", err)
	}
	s.page = page.Context(s.browser.GetContext())
	if err := page.WaitLoad(); err != nil {
		_ = s.closePage()
		return fmt.Errorf("wait for page load: %w", err)
	}
	return nil
}

func (s *BrowserSession) closePage() error {
	if s.page == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.browser.GetContext(), shutdownGracePeriod)
	defer cancel()
	target := s.page.TargetID
	result, err := (proto.TargetCloseTarget{TargetID: target}).Call(s.browser.Context(ctx))
	if err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("Moli did not close target %s", target)
	}
	s.browser.RemoveState(target)
	s.page = nil
	return nil
}

func (s *BrowserSession) evaluate(expression string) (string, error) {
	if s.page == nil {
		return "", fmt.Errorf("no page loaded (call browser_fetch first)")
	}
	ctx, cancel := context.WithTimeout(s.page.GetContext(), pageNavigationTimeout)
	defer cancel()
	result, err := s.page.Context(ctx).Eval(`() => ` + expression)
	if err != nil {
		return "", fmt.Errorf("evaluate: %w", err)
	}
	return result.Value.Str(), nil
}

func (s *BrowserSession) stop() {
	if s.browser != nil {
		_ = s.browser.Timeout(time.Second).Close()
		s.browser, s.page = nil, nil
	}
	if s.cdpWS != nil {
		_ = s.cdpWS.Close()
		s.cdpWS = nil
	}
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.exited:
	case <-time.After(shutdownGracePeriod):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
	s.cmd = nil
}

// BrowserFetch keeps the page alive for browser_eval until the Lua script exits.
func BrowserFetch(targetURL string) (string, error) {
	activeSessionMu.Lock()
	defer activeSessionMu.Unlock()
	var proxyAddr string
	if activeSession == nil && proxyinabox.CI != nil {
		proxyAddr, _ = proxyinabox.CI.RandomProxy()
	}
	for {
		if activeSession == nil {
			session := &BrowserSession{proxyAddr: proxyAddr}
			if err := session.start(); err != nil {
				if proxyAddr == "" {
					return "", err
				}
				proxyAddr = ""
				continue
			}
			activeSession = session
		}
		if err := activeSession.navigate(targetURL); err != nil {
			wasProxied := activeSession.proxyAddr != ""
			activeSession.stop()
			activeSession = nil
			if !wasProxied {
				return "", err
			}
			// A failed proxy gets one direct retry in a fresh browser.
			proxyAddr = ""
			continue
		}
		return activeSession.evaluate("document.body.innerHTML")
	}
}

// BrowserEval executes an expression in the current script's page.
func BrowserEval(expression string) (string, error) {
	activeSessionMu.Lock()
	defer activeSessionMu.Unlock()
	if activeSession == nil {
		return "", fmt.Errorf("no active browser session (call browser_fetch first)")
	}
	return activeSession.evaluate(expression)
}

// ReleaseBrowser stops the current Moli child and waits for it to be reaped.
func ReleaseBrowser() {
	activeSessionMu.Lock()
	defer activeSessionMu.Unlock()
	if activeSession != nil {
		activeSession.stop()
		activeSession = nil
	}
}
