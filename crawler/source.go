package crawler

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/naiba/proxyinabox"
	"go.yaml.in/yaml/v3"
)

// Source represents a YAML-driven proxy source configuration
type Source struct {
	Name          string            `yaml:"name"`
	Type          string            `yaml:"type"` // text, json, script
	URL           string            `yaml:"url"`
	Protocol      string            `yaml:"protocol"`
	Headers       map[string]string `yaml:"headers"`
	Interval      string            `yaml:"interval"`
	IPField       string            `yaml:"ip_field"`
	PortField     string            `yaml:"port_field"`
	ProtocolField string            `yaml:"protocol_field"`
	Script        string            `yaml:"script"`
}

// SourceStatus 记录每个 proxy 源的最近抓取状态，用于 dashboard 展示
type SourceStatus struct {
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	LastFetch  time.Time `json:"last_fetch"`
	ProxyCount int       `json:"proxy_count"`
	Error      string    `json:"error"`
	Interval   string    `json:"interval"`
	// AvailableCount 该源当前在代理池中验证通过的可用代理数（实时从缓存统计）
	AvailableCount int                  `json:"available_count"`
	Candidate      SourceCandidateStats `json:"candidate"`
	EmptyFetches   int                  `json:"consecutive_empty_fetches"`
}

var (
	sourceStatuses   []SourceStatus
	sourceStatusesMu sync.RWMutex
)

// GetSourceStatuses 返回所有源状态的快照副本（线程安全）
func GetSourceStatuses() []SourceStatus {
	sourceStatusesMu.RLock()
	defer sourceStatusesMu.RUnlock()
	copy := make([]SourceStatus, len(sourceStatuses))
	for i, s := range sourceStatuses {
		copy[i] = s
		copy[i].Candidate = sourceCandidateSnapshot(s.Name)
	}
	return copy
}

func (s Source) intervalDuration() time.Duration {
	if s.Interval == "" {
		return 5 * time.Minute
	}
	d, err := time.ParseDuration(s.Interval)
	if err != nil || d <= 0 {
		return 5 * time.Minute
	}
	return d
}

func (s Source) httpHeaders() http.Header {
	h := make(http.Header)
	for k, v := range s.Headers {
		h.Set(k, v)
	}
	return h
}

// LoadSources reads all .yaml files from the given directory and returns parsed sources
func LoadSources(dir string) ([]Source, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read sources directory %s: %w", dir, err)
	}
	var sources []Source
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			fmt.Printf("[PIAB] source [❎] failed to read %s: %v\n", entry.Name(), err)
			continue
		}
		var src Source
		if err := yaml.Unmarshal(data, &src); err != nil {
			fmt.Printf("[PIAB] source [❎] failed to parse %s: %v\n", entry.Name(), err)
			continue
		}
		if src.Name == "" {
			// 使用文件名（去掉扩展名）作为 source name 的回退
			src.Name = strings.TrimSuffix(entry.Name(), ".yaml")
		}
		sources = append(sources, src)
	}
	return sources, nil
}

// FetchAllSources starts a goroutine per source to continuously fetch proxies
func FetchAllSources(sources []Source) {
	// 初始化源状态注册表
	sourceStatusesMu.Lock()
	sourceStatuses = make([]SourceStatus, len(sources))
	for i, src := range sources {
		sourceStatuses[i] = SourceStatus{
			Name:     src.Name,
			Type:     src.Type,
			Interval: src.Interval,
		}
	}
	sourceStatusesMu.Unlock()

	if len(sources) == 0 {
		return
	}
	ctx := context.Background()
	updates := make(chan candidateBatch)
	go dispatchCandidates(ctx, updates, ValidateJobs)
	for i, src := range sources {
		go fetchSource(ctx, src, i, updates)
	}
}

// TestFetchSource performs a single fetch for testing purposes (does not send to ValidateJobs)
func TestFetchSource(src Source) ([]proxyinabox.Proxy, error) {
	switch src.Type {
	case "text":
		return fetchTextSource(src)
	case "json":
		return fetchJSONSource(src)
	case "script":
		return runScript(src)
	default:
		return nil, fmt.Errorf("unknown source type: %s", src.Type)
	}
}

// updateSourceStatus 更新指定索引的源状态（每次抓取完成后调用）
func updateSourceStatus(index int, proxyCount int, fetchErr error) {
	sourceStatusesMu.Lock()
	defer sourceStatusesMu.Unlock()
	if index < 0 || index >= len(sourceStatuses) {
		return
	}
	status := &sourceStatuses[index]
	status.LastFetch = time.Now()
	status.ProxyCount = proxyCount
	status.Error = ""
	if fetchErr != nil || proxyCount > 0 {
		status.EmptyFetches = 0
	} else {
		status.EmptyFetches++
	}
	switch {
	case fetchErr != nil:
		status.Error = fetchErr.Error()
	case status.EmptyFetches >= 3:
		status.Error = fmt.Sprintf("no valid proxies in %d consecutive fetches", status.EmptyFetches)
	}
}

// UpdateSourceAvailableCounts 根据代理池快照更新各源的可用代理计数
func UpdateSourceAvailableCounts(proxies []proxyinabox.Proxy) {
	countBySource := make(map[string]int)
	for _, p := range proxies {
		countBySource[p.Source]++
	}
	sourceStatusesMu.Lock()
	defer sourceStatusesMu.Unlock()
	for i := range sourceStatuses {
		sourceStatuses[i].AvailableCount = countBySource[sourceStatuses[i].Name]
	}
}

func fetchSource(ctx context.Context, src Source, statusIndex int, updates chan<- candidateBatch) {
	interval := src.intervalDuration()
	for ctx.Err() == nil {
		started := time.Now()
		candidateFailures.prune(started)
		var proxies []proxyinabox.Proxy
		var err error

		switch src.Type {
		case "text":
			proxies, err = fetchTextSource(src)
		case "json":
			proxies, err = fetchJSONSource(src)
		case "script":
			proxies, err = runScript(src)
		default:
			fmt.Printf("[PIAB] %s [❎] unknown source type: %s\n", src.Name, src.Type)
			updateSourceStatus(statusIndex, 0, fmt.Errorf("unknown source type: %s", src.Type))
			return
		}

		if err != nil {
			fmt.Printf("[PIAB] %s [❎] fetch error: %v\n", src.Name, err)
			updateSourceStatus(statusIndex, 0, err)
		} else {
			fmt.Printf("[PIAB] %s [✅] fetched %d proxies\n", src.Name, len(proxies))
			updateSourceStatus(statusIndex, len(proxies), nil)
			select {
			case updates <- candidateBatch{source: src.Name, proxies: proxies}:
			case <-ctx.Done():
				return
			}
		}

		// Measure from fetch start. Skip missed ticks instead of overlapping slow downloads.
		select {
		case <-time.After(interval - time.Since(started)%interval):
		case <-ctx.Done():
			return
		}
	}
}

func fetchTextSource(src Source) ([]proxyinabox.Proxy, error) {
	var headers []http.Header
	if len(src.Headers) > 0 {
		headers = append(headers, src.httpHeaders())
	}
	body, err := GetDocFromURL(src.URL, headers...)
	if err != nil {
		return nil, err
	}
	return parseTextResponse(body, src), nil
}

func fetchJSONSource(src Source) ([]proxyinabox.Proxy, error) {
	var headers []http.Header
	if len(src.Headers) > 0 {
		headers = append(headers, src.httpHeaders())
	}
	body, err := GetDocFromURL(src.URL, headers...)
	if err != nil {
		return nil, err
	}
	return parseJSONResponse(body, src)
}

// Use the same endpoint checks for text, JSON and Lua before counting or queuing candidates.
func (s Source) appendProxy(proxies []proxyinabox.Proxy, ip, port, protocol string) []proxyinabox.Proxy {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" || !addr.Unmap().IsGlobalUnicast() {
		return proxies
	}
	n, err := strconv.ParseUint(strings.TrimSpace(port), 10, 16)
	if err != nil || n == 0 {
		return proxies
	}
	if protocol == "" {
		protocol = s.Protocol
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	switch protocol {
	case "", "http", "https", "socks4", "socks5", "socks5h":
	default:
		return proxies
	}
	return append(proxies, proxyinabox.Proxy{
		IP: addr.Unmap().String(), Port: strconv.Itoa(int(n)), Source: s.Name, Protocol: protocol,
	})
}

// parseTextResponse parses a plain text body where each line is ip:port
// Handles "ip:port EXTRA" text formats by splitting on space first.
// 同时支持 "protocol://ip:port" 格式（如 trio666 源），自动提取协议并剥离前缀
func parseTextResponse(body string, src Source) []proxyinabox.Proxy {
	proxies := make([]proxyinabox.Proxy, 0, strings.Count(body, "\n")+1)
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// 兼容 "ip:port EXTRA" 格式，只取 ip:port 部分。
		if idx := strings.IndexAny(line, " \t"); idx != -1 {
			line = line[:idx]
		}
		// 支持 "protocol://ip:port" 格式：提取协议并剥离 scheme 前缀
		var protocol string
		if schemeEnd := strings.Index(line, "://"); schemeEnd != -1 {
			if schemeEnd == 0 {
				continue
			}
			protocol = line[:schemeEnd]
			line = line[schemeEnd+3:]
		}
		host, port, err := net.SplitHostPort(line)
		if err != nil {
			continue
		}
		proxies = src.appendProxy(proxies, host, port, protocol)
	}
	return proxies
}

// parseJSONResponse parses a JSON body using field path extraction
// Field paths like "proxies.*.ip" mean: access "proxies" (array), iterate elements, extract "ip"
// Root array paths like "*.host" iterate the root array and extract "host"
func parseJSONResponse(body string, src Source) ([]proxyinabox.Proxy, error) {
	var raw interface{}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, fmt.Errorf("parse JSON source %s: %w", src.Name, err)
	}

	ipValues := extractFieldPath(raw, src.IPField)
	portValues := extractFieldPath(raw, src.PortField)
	protocolValues := extractFieldPath(raw, src.ProtocolField)

	count := len(ipValues)
	if len(portValues) < count {
		count = len(portValues)
	}

	proxies := make([]proxyinabox.Proxy, 0, count)
	for i := 0; i < count; i++ {
		ip := toString(ipValues[i])
		port := toString(portValues[i])
		var protocol string
		if i < len(protocolValues) {
			protocol = toString(protocolValues[i])
		}
		proxies = src.appendProxy(proxies, ip, port, protocol)
	}
	return proxies, nil
}

// extractFieldPath extracts values from parsed JSON using dot-path notation
// e.g. "proxies.*.ip" -> access "proxies" array, iterate, extract "ip" from each
// e.g. "*.host" -> iterate root array, extract "host" from each element
func extractFieldPath(data interface{}, path string) []interface{} {
	if path == "" {
		return nil
	}
	parts := strings.Split(path, ".")
	return extractRecursive([]interface{}{data}, parts)
}

func extractRecursive(current []interface{}, parts []string) []interface{} {
	if len(parts) == 0 {
		return current
	}
	part := parts[0]
	rest := parts[1:]

	var next []interface{}
	for _, item := range current {
		if part == "*" {
			// 展开数组元素
			switch v := item.(type) {
			case []interface{}:
				next = append(next, v...)
			}
		} else {
			// Keep a placeholder for missing fields so IP, port and protocol stay on the same row.
			row, _ := item.(map[string]interface{})
			next = append(next, row[part])
		}
	}
	return extractRecursive(next, rest)
}

// toString converts JSON values (string, float64, etc.) to string
// JSON 中 port 可能是整数也可能是字符串，都需要转换为字符串
func toString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if val == float64(int64(val)) {
			return fmt.Sprintf("%d", int64(val))
		}
		return fmt.Sprintf("%v", val)
	case json.Number:
		return val.String()
	default:
		if v == nil {
			return ""
		}
		return fmt.Sprintf("%v", v)
	}
}
