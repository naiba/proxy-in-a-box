package crawler

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/proxyinabox"
)

func TestSourceHTTPStatusAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		first, next, attempts, wantError int
	}{
		{"successful partial response", 206, 500, 1, 0},
		{"last successful status", 299, 500, 1, 0},
		{"unresolved redirect", 302, 200, 1, 302},
		{"missing list", 404, 200, 1, 404},
		{"rate limited", 429, 200, 1, 429},
		{"timeout recovers", 408, 200, 2, 0},
		{"upstream recovers", 503, 200, 2, 0},
		{"retry exhausted", 500, 502, 2, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status := tc.first
				if attempts.Add(1) > 1 {
					status = tc.next
				}
				w.WriteHeader(status)
				if status >= 300 {
					fmt.Fprint(w, "192.0.2.1:80")
					return
				}
				fmt.Fprint(w, "192.0.2.2:81")
			}))
			defer server.Close()
			body, err := getURLThroughProxyWithRetryLimit(server.URL, time.Second, "", 2, 1024)
			if n := int(attempts.Load()); n != tc.attempts {
				t.Fatalf("attempts=%d, want %d", n, tc.attempts)
			}
			if tc.wantError != 0 {
				if !errors.Is(err, httpStatusError(tc.wantError)) || body != nil {
					t.Fatalf("status %d: body=%q, err=%v", tc.wantError, body, err)
				}
			} else if err != nil || string(body) != "192.0.2.2:81" {
				t.Fatalf("body=%q, err=%v", body, err)
			}
		})
	}
}

func TestMissingSourceReportsHTTPErrorAcrossFormats(t *testing.T) {
	previous, cache := proxyinabox.Config.SourceFetch, proxyinabox.CI
	t.Cleanup(func() { proxyinabox.Config.SourceFetch, proxyinabox.CI = previous, cache })
	proxyinabox.Config.SourceFetch.ProxyFallback = true
	hit := make(chan struct{}, 4)
	proxyinabox.CI = &testCache{randomProxyHit: hit}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "404: Not Found")
	}))
	defer server.Close()
	for _, typ := range []string{"text", "json", "script"} {
		src := Source{Type: typ, URL: server.URL, Script: fmt.Sprintf(`assert(fetch(%q)==nil); return {}`, server.URL)}
		got, err := TestFetchSource(src)
		if !errors.Is(err, httpStatusError(404)) || len(got) != 0 {
			t.Fatalf("%s: got %v, err=%v", typ, got, err)
		}
	}
	got, err := runScript(Source{Script: fmt.Sprintf(`fetch(%q); return {{ip='192.0.2.8',port=80}}`, server.URL)})
	if err != nil || len(got) != 1 || got[0].URI() != "http://192.0.2.8:80" {
		t.Fatalf("partial result = %v, %v", got, err)
	}
	if len(hit) != 0 {
		t.Fatal("404 attempted proxy fallback")
	}
}

func TestSourceEndpointValidation(t *testing.T) {
	text := strings.Join([]string{"404: Not Found", "# Updated: today", "hostname:80", "999.0.0.1:443", "user@192.0.2.1:8080", "192.0.2.1:", "192.0.2.1:0", "192.0.2.1:-1", "192.0.2.1:65536", "192.0.2.1:http", "ftp://192.0.2.1:21", "://192.0.2.1:22", "0.0.0.0:80", "[fe80::1%eth0]:80", "SOCKS5://192.0.2.2:00001\tUS", "[2001:db8::7]:65535"}, "\n")
	src := Source{Name: "mixed", Protocol: "http", IPField: "*.addr.ip", PortField: "*.port", ProtocolField: "*.protocol"}
	fromJSON, err := parseJSONResponse(`[{"addr":{"ip":"192.0.2.1"}}, {"port":8080}, null, {"addr":{"ip":"192.0.2.3"},"port":2.5}, {"addr":{"ip":"192.0.2.2"},"port":1,"protocol":"SOCKS5"}, {"addr":{"ip":"2001:db8::7"},"port":"65535"}]`, src)
	if err != nil {
		t.Fatal(err)
	}
	src.Script = `return {{ip='bad',port=80},{ip='192.0.2.1'},{port=80},{ip='192.0.2.1',port=0},{ip='192.0.2.2',port=1,protocol='socks5'},{ip='2001:db8::7',port='65535'}}`
	fromLua, err := runScript(src)
	if err != nil {
		t.Fatal(err)
	}
	for typ, got := range map[string][]proxyinabox.Proxy{"text": parseTextResponse(text, src), "json": fromJSON, "lua": fromLua} {
		var uris []string
		for _, p := range got {
			if p.Source != src.Name {
				t.Errorf("%s: unexpected source %q", typ, p.Source)
			}
			uris = append(uris, p.URI())
		}
		if !slices.Equal(uris, []string{"socks5://192.0.2.2:1", "http://[2001:db8::7]:65535"}) {
			t.Errorf("%s: got %q", typ, uris)
		}
	}
}

func TestConsecutiveEmptySourceFetches(t *testing.T) {
	sourceStatusesMu.Lock()
	previous := sourceStatuses
	sourceStatuses = []SourceStatus{{Name: "empty"}, {Name: "other"}}
	sourceStatusesMu.Unlock()
	t.Cleanup(func() { sourceStatusesMu.Lock(); sourceStatuses = previous; sourceStatusesMu.Unlock() })
	for _, step := range []struct {
		count  int
		err    error
		streak int
		want   string
	}{
		{0, nil, 1, ""}, {0, nil, 2, ""}, {0, nil, 3, "no valid proxies in 3 consecutive fetches"},
		{0, nil, 4, "no valid proxies in 4 consecutive fetches"}, {1, nil, 0, ""}, {0, nil, 1, ""},
		{0, httpStatusError(404), 0, "unexpected HTTP status 404"}, {0, nil, 1, ""},
	} {
		updateSourceStatus(0, step.count, step.err)
		s := GetSourceStatuses()
		if s[0].LastFetch.IsZero() || s[0].ProxyCount != step.count || s[0].EmptyFetches != step.streak || s[0].Error != step.want || !s[1].LastFetch.IsZero() {
			t.Fatalf("step %+v: %+v", step, s)
		}
	}
}
