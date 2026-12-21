package contract

import (
	"errors"
	"net"
	"strconv"
	"syscall"
	"time"
)

// PortProbe is the outcome of ProbePort. A dial has three answers, not two:
// somebody accepted, nobody is listening, or the dial never finished. The last
// one is what a saturated host produces (a full accept queue drops the SYN and
// the kernel retransmits after 1s), and it must not be read as "nobody is
// listening" — that reading is what made `bd` fall through to port 0 while
// Dolt was alive and merely slow (ga-e5jbpl).
type PortProbe int

const (
	// PortProbeReachable means a TCP connection was accepted.
	PortProbeReachable PortProbe = iota
	// PortProbeRefused means nothing is listening: the kernel refused the
	// connection, or there was no port to dial.
	PortProbeRefused
	// PortProbeInconclusive means every attempt timed out or failed in a way
	// that says nothing about whether a server is listening.
	PortProbeInconclusive
)

// portProbeTimeouts is the dial budget of each attempt. The first attempt keeps
// the historical 250ms so a healthy server costs exactly what it always cost;
// the later ones only run after a dial that neither connected nor was refused.
// 2s on the last attempt covers one kernel SYN retransmit (1s) with margin.
var portProbeTimeouts = []time.Duration{250 * time.Millisecond, time.Second, 2 * time.Second}

// portProbeBackoff is the pause between attempts.
const portProbeBackoff = 50 * time.Millisecond

// Seams for tests; production uses the net and time implementations.
var (
	portProbeDial  = net.DialTimeout
	portProbeSleep = time.Sleep
)

// ProbePort dials host:port over TCP and classifies the result. Only a refused
// connection is final; any other failure is retried with a longer budget and,
// when the attempts run out, reported as PortProbeInconclusive — never as
// PortProbeRefused.
func ProbePort(host, port string) PortProbe {
	// A port that is not a number in 1..65535 cannot be dialed at all, so there is nothing
	// to wait for: it is "no port to dial", not a dial that failed.
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return PortProbeRefused
	}
	addr := net.JoinHostPort(host, port)
	timeouts := portProbeTimeouts
	if !DoltHostIsLocal(host) {
		// No local PID can corroborate a miss on another host, and callers treat that miss as
		// down, so waiting longer only delays the same verdict (and slows every call to a dead host).
		timeouts = timeouts[:1]
	}
	for i, timeout := range timeouts {
		if i > 0 {
			portProbeSleep(portProbeBackoff)
		}
		// empty (ECONNREFUSED: nobody listens) → Refused, no retry;
		// failed (timeout, EADDRNOTAVAIL, EMFILE, ...) → retry, then Inconclusive — never Refused
		conn, err := portProbeDial("tcp", addr, timeout)
		if err == nil {
			_ = conn.Close()
			return PortProbeReachable
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return PortProbeRefused
		}
	}
	return PortProbeInconclusive
}
