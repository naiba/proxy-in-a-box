// Package routing describes a business connection, independently of source
// admission, verification and the HTTP/SOCKS transport implementation.
package routing

import "time"

type Tier string

const (
	Preferred   Tier = "preferred"
	Regular     Tier = "regular"
	Exploration Tier = "exploration"
	Degraded    Tier = "degraded"
)

// Result includes only proxy connection phases. Origin TLS, time to first
// byte, uploads and the lifetime of an established tunnel are not dial time.
type Result struct {
	Started        time.Time
	TCP, Handshake time.Duration
	Success        bool
}

// Lease owns one endpoint slot from selection through socket/response close.
// Report is called only for resolved transport outcomes. Release also runs
// when selection was speculative or the attempt was canceled without a report.
type Lease struct {
	URI     string
	Tier    Tier
	Report  func(Result) bool
	Release func()
}

func (l Lease) Done() {
	if l.Release != nil {
		l.Release()
	}
}
