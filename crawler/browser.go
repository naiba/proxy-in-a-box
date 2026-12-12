package crawler

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	"github.com/naiba/proxyinabox"
)

const (
	// cdpConnectTimeout 是等待 Obscura CDP 服务就绪的最大时间
	cdpConnectTimeout = 30 * time.Second
	// pageNavigationTimeout 是单次页面导航+渲染的最大时间
	pageNavigationTimeout = 60 * time.Second
	// healthCheckInterval 是轮询 CDP /json/version 的间隔
	healthCheckInterval = 300 * time.Millisecond
	// shutdownGracePeriod 是发送中断信号后等待进程退出的宽限期，超时则 SIGKILL
	shutdownGracePeriod = 3 * time.Second
)

// BrowserSession 管理单次浏览器抓取的完整生命周期（Obscura 进程 + CDP 连接）
// 每个 runScript 调用创建独立 session，用完即销毁，避免资源泄漏
type BrowserSession struct {
	cmd       *exec.Cmd
	port      int
	browser   *rod.Browser
	cdpWS     *cdp.WebSocket // BUG-FIX: 保留 WebSocket 引用，stop() 时先关闭它，让 consumeMessages goroutine 安全退出
	page      *rod.Page
	proxyAddr string
	mu        sync.Mutex
}

// obscuraCDPClient hides optional CDP calls that Obscura does not implement.
// Rod intentionally ignores Page.stopLoading errors before navigation, but
// sending the command still makes Obscura emit a warning for every page load.
type obscuraCDPClient struct {
	rod.CDPClient
}

func (c *obscuraCDPClient) Call(
	ctx context.Context,
	sessionID, method string,
	params interface{},
) ([]byte, error) {
	if method == (proto.PageStopLoading{}).ProtoReq() {
		return []byte(`{}`), nil
	}

	return c.CDPClient.Call(ctx, sessionID, method, params)
}

// 当前活跃 session（每个 runScript goroutine 通过 goroutine-local 模式使用）
var (
	activeSession   *BrowserSession
	activeSessionMu sync.Mutex
)

func allocateRandomPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port, nil
}

func (s *BrowserSession) start() error {
	cfg := proxyinabox.Config.Obscura
	// 默认在 $PATH 中查找 obscura，Docker 镜像已将其安装到 /usr/local/bin/
	if cfg.Bin == "" {
		cfg.Bin = "obscura"
	}
	if _, err := exec.LookPath(cfg.Bin); err != nil {
		return fmt.Errorf("obscura binary not found: %w (set obscura.bin in config or install obscura)", err)
	}

	port, err := allocateRandomPort()
	if err != nil {
		return fmt.Errorf("allocate port: %w", err)
	}
	s.port = port

	args := buildObscuraServeArgs(port, s.proxyAddr)

	s.cmd = exec.Command(cfg.Bin, args...)
	s.cmd.Stdout = os.Stdout
	s.cmd.Stderr = os.Stderr
	s.cmd.Env = buildObscuraEnv(os.Environ())

	if err := s.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start obscura: %w", err)
	}

	fmt.Printf("[PIAB] obscura [🚀] started (pid=%d, port=%d)\n", s.cmd.Process.Pid, s.port)

	// 等待 CDP 服务就绪：轮询 /json/version 获取 WebSocket URL
	wsURL, err := s.waitForCDP()
	if err != nil {
		s.stop()
		return err
	}

	// 手动创建 WebSocket + CDP Client，保留 ws 引用以便 stop() 时主动关闭连接。
	// rod 的 browser.Close() 只发 CDP 命令不关 WebSocket，进程被杀后
	// consumeMessages goroutine 会读到非 JSON 数据触发 panic。
	ws := &cdp.WebSocket{}
	if err := ws.Connect(context.Background(), wsURL, nil); err != nil {
		s.stop()
		return fmt.Errorf("CDP WebSocket connect failed: %w", err)
	}
	s.cdpWS = ws

	// Empty messages from Obscura must end the message loop instead of panicking; see obscuraCDPWebSocket.
	cdpClient := cdp.New().Start(newObscuraCDPWebSocket(ws))
	s.browser = rod.New().Client(&obscuraCDPClient{CDPClient: cdpClient})
	if err := s.browser.Connect(); err != nil {
		s.stop()
		return fmt.Errorf("CDP connect failed: %w", err)
	}

	fmt.Println("[PIAB] obscura [✅] ready")
	return nil
}

func buildObscuraEnv(base []string) []string {
	navigationTimeoutMS := strconv.FormatInt(pageNavigationTimeout.Milliseconds(), 10)
	commandTimeoutMS := strconv.FormatInt((pageNavigationTimeout + 5*time.Second).Milliseconds(), 10)

	return append(base,
		"OBSCURA_NAV_TIMEOUT_MS="+navigationTimeoutMS,
		"OBSCURA_SCRIPT_DEADLINE_MS="+navigationTimeoutMS,
		"OBSCURA_FETCH_TIMEOUT_MS="+navigationTimeoutMS,
		"OBSCURA_CDP_COMMAND_TIMEOUT_MS="+commandTimeoutMS,
		"OBSCURA_MODULE_BUDGET_MS=10000",
	)
}

func buildObscuraServeArgs(port int, proxyAddr string) []string {
	args := []string{
		"serve",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--stealth",
	}
	if proxyAddr != "" {
		args = append(args, "--proxy", proxyAddr)
	}
	return args
}

func (s *BrowserSession) waitForCDP() (string, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", s.port)
	deadline := time.Now().Add(cdpConnectTimeout)

	for time.Now().Before(deadline) {
		// launcher.ResolveURL 查询 /json/version 并提取 WS URL
		wsURL, err := launcher.ResolveURL(addr)
		if err == nil && wsURL != "" {
			return wsURL, nil
		}
		time.Sleep(healthCheckInterval)
	}

	return "", fmt.Errorf("obscura CDP not ready on port %d after %s", s.port, cdpConnectTimeout)
}

func (s *BrowserSession) navigate(targetURL string) error {
	// 每次导航创建新的 page target，确保隔离
	if err := s.closePage(); err != nil {
		return fmt.Errorf("close previous page failed: %w", err)
	}

	// Create an attached about:blank target first, then navigate with Obscura's
	// waitUntil extension. Rod's Page.WaitLoad injects a browser helper that is
	// incompatible with Obscura v0.2.1; Obscura's Page.navigate is synchronous
	// and provides the stronger server-side load guarantee directly.
	page, err := s.browser.Page(proto.TargetCreateTarget{})
	if err != nil {
		return fmt.Errorf("create page failed: %w", err)
	}
	s.page = page

	if err := navigateObscuraPage(page, targetURL); err != nil {
		_ = s.closePage()
		return fmt.Errorf("navigate to %s: %w", targetURL, err)
	}

	return nil
}

type obscuraNavigateParams struct {
	URL       string `json:"url"`
	WaitUntil string `json:"waitUntil"`
}

func navigateObscuraPage(page *rod.Page, targetURL string) error {
	ctx, cancel := context.WithTimeout(page.GetContext(), pageNavigationTimeout)
	defer cancel()

	data, err := page.Call(ctx, string(page.SessionID), "Page.navigate", obscuraNavigateParams{
		URL:       targetURL,
		WaitUntil: "load",
	})
	if err != nil {
		return err
	}

	var result proto.PageNavigateResult
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("decode Page.navigate result: %w", err)
	}
	if result.ErrorText != "" {
		return fmt.Errorf("navigation failed: %s", result.ErrorText)
	}
	return nil
}

// closePage uses Target.closeTarget because Obscura does not implement
// Page.close. The target-level command also avoids leaking old pages between
// browser_fetch calls.
func (s *BrowserSession) closePage() error {
	if s.page == nil {
		return nil
	}

	page := s.page
	result, err := (proto.TargetCloseTarget{TargetID: page.TargetID}).Call(s.browser)
	if err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("Obscura did not close target %s", page.TargetID)
	}

	s.browser.RemoveState(page.TargetID)
	s.page = nil
	return nil
}

func (s *BrowserSession) evaluate(expression string) (string, error) {
	if s.page == nil {
		return "", fmt.Errorf("no page loaded (call navigate first)")
	}

	// go-rod Eval 需要传入 JS 函数形式
	result, err := s.page.Timeout(pageNavigationTimeout).Eval(`() => ` + expression)
	if err != nil {
		return "", fmt.Errorf("evaluate failed: %w", err)
	}
	return result.Value.Str(), nil
}

func (s *BrowserSession) stop() {
	_ = s.closePage()

	// Obscura v0.2.1 treats Browser.close as a graceful WebSocket shutdown.
	// Send it before closing the underlying socket to avoid its
	// "connection reset without closing handshake" warning.
	if s.browser != nil && s.cdpWS != nil {
		_ = s.browser.Timeout(time.Second).Close()
	}

	// The explicit transport close is still required as a fallback before the
	// child process is interrupted. Otherwise Rod's consumeMessages goroutine
	// can attempt to decode process-shutdown bytes as a CDP message.
	if s.cdpWS != nil {
		_ = s.cdpWS.Close()
		s.cdpWS = nil
	}
	s.browser = nil

	if s.cmd == nil || s.cmd.Process == nil {
		return
	}

	fmt.Printf("[PIAB] obscura [🛑] stopping (pid=%d)\n", s.cmd.Process.Pid)

	_ = s.cmd.Process.Signal(os.Interrupt)

	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()

	select {
	case <-done:
		fmt.Println("[PIAB] obscura [✅] stopped")
	case <-time.After(shutdownGracePeriod):
		fmt.Println("[PIAB] obscura [⚠️] force killing")
		_ = s.cmd.Process.Kill()
		<-done
	}

	s.cmd = nil
}

// startSessionWithProxy 启动带指定 proxy 的 Obscura 实例，设置为 activeSession
func startSessionWithProxy(proxyAddr string) (*BrowserSession, error) {
	session := &BrowserSession{proxyAddr: proxyAddr}
	if err := session.start(); err != nil {
		return nil, err
	}
	activeSession = session
	return session, nil
}

// destroyActiveSession 销毁当前 activeSession（调用方必须持有 activeSessionMu）
func destroyActiveSession() {
	if activeSession == nil {
		return
	}
	session := activeSession
	activeSession = nil
	session.stop()
}

// BrowserFetch 启动临时 Obscura 实例 → 导航到 URL → 等待 JS 渲染 → 返回 HTML
// 优先通过代理池中的随机 proxy 启动浏览器（obscura --proxy），若导航失败则销毁 session 并用直连重试。
func BrowserFetch(targetURL string) (string, error) {
	activeSessionMu.Lock()

	if activeSession == nil {
		var proxyAddr string
		if proxyinabox.CI != nil {
			proxyAddr, _ = proxyinabox.CI.RandomProxy()
		}
		if _, err := startSessionWithProxy(proxyAddr); err != nil {
			activeSessionMu.Unlock()
			fmt.Printf("[PIAB] browser [❎] start failed (proxy=%q): %v\n", proxyAddr, err)
			return "", err
		}
	}
	session := activeSession
	activeSessionMu.Unlock()

	session.mu.Lock()
	err := session.navigate(targetURL)
	session.mu.Unlock()

	if err != nil && session.proxyAddr != "" {
		fmt.Printf("[PIAB] browser [⚠️] proxy navigate failed for %s, fallback to direct: %v\n", targetURL, err)
		activeSessionMu.Lock()
		destroyActiveSession()
		fallbackSession, startErr := startSessionWithProxy("")
		activeSessionMu.Unlock()
		if startErr != nil {
			fmt.Printf("[PIAB] browser [❎] fallback direct start failed: %v\n", startErr)
			return "", fmt.Errorf("fallback direct browser start failed: %w", startErr)
		}

		fallbackSession.mu.Lock()
		err = fallbackSession.navigate(targetURL)
		fallbackSession.mu.Unlock()
		if err != nil {
			fmt.Printf("[PIAB] browser [❎] navigate failed (direct fallback) for %s: %v\n", targetURL, err)
			return "", fmt.Errorf("navigate to %s failed (direct fallback): %w", targetURL, err)
		}
		session = fallbackSession
	} else if err != nil {
		fmt.Printf("[PIAB] browser [❎] navigate failed for %s: %v\n", targetURL, err)
		return "", fmt.Errorf("navigate to %s failed: %w", targetURL, err)
	}

	// Obscura 加载完成后直接通过 CDP 获取 HTML，无需额外等待
	session.mu.Lock()
	html, err := session.evaluate("document.body.innerHTML")
	session.mu.Unlock()
	if err != nil {
		fmt.Printf("[PIAB] browser [❎] evaluate failed for %s: %v\n", targetURL, err)
		return "", fmt.Errorf("failed to get rendered HTML: %w", err)
	}

	return html, nil
}

// BrowserEval 在当前 session 的页面上执行 JS 表达式
func BrowserEval(expression string) (string, error) {
	activeSessionMu.Lock()
	session := activeSession
	activeSessionMu.Unlock()

	if session == nil {
		return "", fmt.Errorf("no active browser session (call browser_fetch first)")
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	return session.evaluate(expression)
}

// ReleaseBrowser 停止当前 Obscura 实例，释放所有资源
func ReleaseBrowser() {
	activeSessionMu.Lock()
	destroyActiveSession()
	activeSessionMu.Unlock()
}

// StartObscura 兼容 test-source 子命令的预启动接口
func StartObscura() error {
	activeSessionMu.Lock()
	defer activeSessionMu.Unlock()

	if activeSession != nil {
		return fmt.Errorf("obscura already running")
	}
	session := &BrowserSession{}
	if err := session.start(); err != nil {
		return err
	}
	activeSession = session
	return nil
}

// StopObscura 兼容 test-source 子命令和信号处理的停止接口
func StopObscura() {
	ReleaseBrowser()
}
