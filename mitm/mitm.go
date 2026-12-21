package mitm

import (
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/naiba/proxyinabox/routing"
	"github.com/patrickmn/go-cache"
)

const (
	version                              = "1.0"
	basename                             = "NBMITM"
	defaultMaxUpstreamAttempts           = 5
	maxConfiguredUpstreamAttempts        = 10
	defaultUpstreamConnectTimeout        = 2 * time.Second
	defaultUpstreamHandshakeTimeout      = 7 * time.Second
	defaultUpstreamResponseHeaderTimeout = 12 * time.Second
	defaultUpstreamRequestTimeout        = 20 * time.Second
)

// TLSConfig TLS配置
type TLSConfig struct {
	PrivateKeyFile  string
	CertFile        string
	Organization    string
	CommonName      string
	ServerTLSConfig *tls.Config
}

// MITM 中间人
type MITM struct {
	ListenHTTPS bool   //开启 HTTPS 代理服务器
	EnableMITM  bool   //启用 HTTPS 中间人解密，关闭时 CONNECT 走 TCP 隧道透传
	HTTPAddr    string //HTTP listen addr
	HTTPSAddr   string //HTTPS listen addr
	TLSConf     *TLSConfig
	Print       bool //打印请求详情

	// ReserveExit supersedes Scheduler when the pool supports live load tracking.
	ReserveExit    func(*http.Request, map[string]struct{}) (routing.Lease, error)
	Scheduler      func(req *http.Request) (proxy string, err error) //代理调度 func
	Filter         func(req *http.Request) error                     //请求鉴权、清洗、限流
	OnProxyFailure func(proxyURI string)                             //上游代理不可用时的回调（如 407 需要认证）
	// OnProxyTargetFailure temporarily excludes one upstream for one target.
	// Target-specific failures must not quarantine an otherwise healthy proxy.
	OnProxyTargetFailure func(proxyURI string, target string)
	OnEndpointResult     func(proxyURI string, started time.Time, success bool) bool
	metrics              requestMetrics

	MaxUpstreamAttempts           int
	UpstreamConnectTimeout        time.Duration
	UpstreamHandshakeTimeout      time.Duration
	UpstreamResponseHeaderTimeout time.Duration
	UpstreamRequestTimeout        time.Duration
	UpstreamTotalTimeout          time.Duration
	UpstreamHedgeDelay            time.Duration

	cache       *cache.Cache
	pk          *rsa.PrivateKey
	pkPem       []byte
	issuingCert *x509.Certificate
}

// Init mitm
func (m *MITM) Init() {
	m.cache = cache.New(time.Hour, time.Minute)

	if !m.EnableMITM {
		return
	}

	m.GenerateCA()

	if m.TLSConf.CommonName == "" {
		m.TLSConf.CommonName = basename
	}
	if m.TLSConf.Organization == "" {
		m.TLSConf.Organization = basename + "/v" + version
	}

	if m.TLSConf.ServerTLSConfig == nil {
		m.TLSConf.ServerTLSConfig = &tls.Config{
			CipherSuites: []uint16{
				tls.TLS_RSA_WITH_RC4_128_SHA,
				tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
				tls.TLS_RSA_WITH_AES_128_CBC_SHA,
				tls.TLS_RSA_WITH_AES_256_CBC_SHA,
				tls.TLS_RSA_WITH_AES_128_CBC_SHA256,
				tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_ECDSA_WITH_RC4_128_SHA,
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
				tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
				tls.TLS_ECDHE_RSA_WITH_RC4_128_SHA,
				tls.TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA,
				tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
				tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
				tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
				tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
				tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
				tls.TLS_FALLBACK_SCSV,
			},
			PreferServerCipherSuites: true,
			InsecureSkipVerify:       true,
		}
	}
}

func (m *MITM) newServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           http.HandlerFunc(m.serve),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		// Disable HTTP/2.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}
}

func positiveDuration(value time.Duration, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (m *MITM) upstreamAttemptLimit() int {
	limit := m.MaxUpstreamAttempts
	if limit <= 0 {
		limit = defaultMaxUpstreamAttempts
	}
	if limit > maxConfiguredUpstreamAttempts {
		return maxConfiguredUpstreamAttempts
	}
	return limit
}

func (m *MITM) upstreamConnectTimeout() time.Duration {
	return positiveDuration(m.UpstreamConnectTimeout, defaultUpstreamConnectTimeout)
}

func (m *MITM) upstreamHandshakeTimeout() time.Duration {
	return positiveDuration(m.UpstreamHandshakeTimeout, defaultUpstreamHandshakeTimeout)
}

func (m *MITM) upstreamResponseHeaderTimeout() time.Duration {
	return positiveDuration(m.UpstreamResponseHeaderTimeout, defaultUpstreamResponseHeaderTimeout)
}

func (m *MITM) upstreamRequestTimeout() time.Duration {
	return positiveDuration(m.UpstreamRequestTimeout, defaultUpstreamRequestTimeout)
}

func (m *MITM) nextProxy(r *http.Request, tried map[string]struct{}) (routing.Lease, error) {
	if m.Scheduler == nil && m.ReserveExit == nil {
		return routing.Lease{}, errors.New("proxy scheduler is not configured")
	}
	var lastDuplicate string
	for range m.upstreamAttemptLimit() * 2 {
		if err := r.Context().Err(); err != nil {
			return routing.Lease{}, err
		}
		var exit routing.Lease
		var err error
		if m.ReserveExit != nil {
			exit, err = m.ReserveExit(r, tried)
		} else {
			exit.URI, err = m.Scheduler(r)
		}
		if err != nil {
			exit.Done()
			return routing.Lease{}, err
		}
		if _, exists := tried[exit.URI]; exists {
			exit.Done()
			lastDuplicate = exit.URI
			continue
		}
		tried[exit.URI] = struct{}{}
		return exit, nil
	}
	return routing.Lease{}, fmt.Errorf("proxy scheduler repeatedly selected an already attempted proxy %q", lastDuplicate)
}

func (m *MITM) reportTargetFailure(proxyURI string, target string) {
	if m.OnProxyTargetFailure != nil {
		m.OnProxyTargetFailure(proxyURI, target)
	}
}

func (m *MITM) ServeHTTP() {
	//start http proxy server
	httpServer := m.newServer(m.HTTPAddr)
	go func() {
		fmt.Println("[MITM]", "proxy server", "[💖]", "http://"+m.HTTPAddr)
		if e := httpServer.ListenAndServe(); e != nil {
			panic(e)
		}
	}()

	//start https proxy server
	if m.ListenHTTPS {
		httpsServer := m.newServer(m.HTTPSAddr)
		go func() {
			fmt.Println("[MITM]", "proxy server", "[💖]", "https://"+m.HTTPSAddr)
			if e := httpsServer.ListenAndServeTLS(m.TLSConf.CertFile, m.TLSConf.PrivateKeyFile); e != nil {
				panic(e)
			}
		}()
	}
}

func (m *MITM) serve(w http.ResponseWriter, r *http.Request) {
	if m.Filter != nil {
		if e := m.Filter(r); e != nil {
			GlobalRequestStats.TotalRequests.Add(1)
			GlobalRequestStats.FailedRequests.Add(1)
			http.Error(w, e.Error(), http.StatusProxyAuthRequired)
			return
		}
	}
	if r.Method == http.MethodConnect {
		if m.EnableMITM {
			m.injectHTTPS(w, r)
		} else {
			m.tunnelHTTPS(w, r)
		}
	} else {
		m.Dump(w, r)
	}
}

func (m *MITM) injectHTTPS(resp http.ResponseWriter, req *http.Request) {
	addr := req.Host
	host := strings.Split(addr, ":")[0]

	cert, err := m.FakeCert(host)
	if err != nil {
		GlobalRequestStats.TotalRequests.Add(1)
		GlobalRequestStats.FailedRequests.Add(1)
		msg := fmt.Sprintf("[MITM] injectHTTPS [💖] Could not get mitm cert for name: %s\nerror: %s", host, err)
		badGateWay(resp, msg)
		return
	}

	// handle connection
	connIn, _, err := resp.(http.Hijacker).Hijack()
	if err != nil {
		GlobalRequestStats.TotalRequests.Add(1)
		GlobalRequestStats.FailedRequests.Add(1)
		msg := fmt.Sprintf("[MITM] injectHTTPS [💖] Unable to access underlying connection from client: %s", err)
		badGateWay(resp, msg)
		return
	}
	tlsConfig := copyTLSConfig(m.TLSConf.ServerTLSConfig)
	tlsConfig.Certificates = []tls.Certificate{*cert}
	tlsConnIn := tls.Server(connIn, tlsConfig)
	listener := &mitmListener{tlsConnIn}
	handler := http.HandlerFunc(func(resp2 http.ResponseWriter, req2 *http.Request) {
		req2.URL.Scheme = "https"
		req2.URL.Host = req2.Host
		m.Dump(resp2, req2)
	})

	go func() {
		err = http.Serve(listener, handler)
		if err != nil && err != io.EOF {
			fmt.Printf("[MITM] injectHTTPS [💖] Error serving mitm'ed connection: %s", err)
		}
	}()

	connIn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
}

// tunnelHTTPS 不解密 HTTPS 流量，直接建立 TCP 隧道透传，客户端与目标服务器直接完成 TLS 握手
func (m *MITM) tunnelHTTPS(w http.ResponseWriter, r *http.Request) {
	r, observation, finish := m.beginRequest(r, true)
	defer finish()
	targetAddr := r.Host
	if _, _, err := net.SplitHostPort(targetAddr); err != nil {
		targetAddr = net.JoinHostPort(strings.Trim(targetAddr, "[]"), "443")
	}
	remoteConn, upstreamProto, err := m.connectTunnel(r, observation, targetAddr)
	if err != nil {
		badGateWay(w, "Failed to establish upstream tunnel")
		return
	}
	upstreamStats := GlobalUpstreamStats.Get(upstreamProto)
	observation.stage = "client_write"
	if observation.interrupted(r.Context()) {
		remoteConn.Close()
		upstreamStats.FailedRequests.Add(1)
		badGateWay(w, "Tunnel setup canceled")
		return
	}
	clientConn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		remoteConn.Close()
		observation.failures = append(observation.failures, "client_hijack")
		upstreamStats.FailedRequests.Add(1)
		badGateWay(w, "Failed to take over connection")
		return
	}
	deadline, _ := r.Context().Deadline()
	err = clientConn.SetWriteDeadline(deadline)
	if err == nil {
		_, err = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}
	if err == nil {
		err = clientConn.SetWriteDeadline(time.Time{})
	}
	if err != nil {
		clientConn.Close()
		remoteConn.Close()
		upstreamStats.FailedRequests.Add(1)
		observation.failures = append(observation.failures, "client_write")
		return
	}
	observation.success = true
	upstreamStats.SuccessRequests.Add(1)

	// BUG-FIX: 之前 io.Copy 直接搬运数据没有统计字节数，导致 HTTPS 隧道模式流量不增长
	go func() {
		io.Copy(&trafficCountingWriter{inner: remoteConn, upstreamProtocol: upstreamProto}, buffered.Reader)
		remoteConn.Close()
	}()
	go func() {
		io.Copy(&trafficCountingWriter{inner: clientConn, upstreamProtocol: upstreamProto}, remoteConn)
		clientConn.Close()
	}()
}

func copyTLSConfig(c *tls.Config) *tls.Config {
	return &tls.Config{
		Certificates:             c.Certificates,
		NameToCertificate:        c.NameToCertificate,
		GetCertificate:           c.GetCertificate,
		RootCAs:                  c.RootCAs,
		NextProtos:               c.NextProtos,
		ServerName:               c.ServerName,
		ClientAuth:               c.ClientAuth,
		ClientCAs:                c.ClientCAs,
		InsecureSkipVerify:       c.InsecureSkipVerify,
		CipherSuites:             c.CipherSuites,
		PreferServerCipherSuites: c.PreferServerCipherSuites,
		SessionTicketsDisabled:   c.SessionTicketsDisabled,
		SessionTicketKey:         c.SessionTicketKey,
		ClientSessionCache:       c.ClientSessionCache,
		MinVersion:               c.MinVersion,
		MaxVersion:               c.MaxVersion,
		CurvePreferences:         c.CurvePreferences,
	}
}

func badGateWay(w http.ResponseWriter, msg string) {
	w.WriteHeader(http.StatusBadGateway)
	w.Write([]byte(msg))
}
