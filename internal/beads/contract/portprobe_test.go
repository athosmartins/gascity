package contract

import (
	"fmt"
	"net"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"
)

type probeDialCall struct {
	addr    string
	timeout time.Duration
}

// stubPortProbe replaces the probe's dial and sleep for one test. dial receives
// the 0-based attempt number. It returns the calls seen and the sleeps taken.
func stubPortProbe(t *testing.T, dial func(attempt int) (net.Conn, error)) (*[]probeDialCall, *[]time.Duration) {
	t.Helper()
	var calls []probeDialCall
	var sleeps []time.Duration
	origDial, origSleep := portProbeDial, portProbeSleep
	portProbeDial = func(network, addr string, timeout time.Duration) (net.Conn, error) {
		if network != "tcp" {
			t.Errorf("dial network = %q, want tcp", network)
		}
		calls = append(calls, probeDialCall{addr: addr, timeout: timeout})
		return dial(len(calls) - 1)
	}
	portProbeSleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	t.Cleanup(func() { portProbeDial, portProbeSleep = origDial, origSleep })
	return &calls, &sleeps
}

func dialRefused() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
}

func dialTimedOut() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
}

func TestProbePortRefusedIsFinalAndNotRetried(t *testing.T) {
	calls, sleeps := stubPortProbe(t, func(int) (net.Conn, error) { return nil, dialRefused() })

	if got := ProbePort("127.0.0.1", "3307"); got != PortProbeRefused {
		t.Fatalf("ProbePort() = %v, want PortProbeRefused", got)
	}
	if len(*calls) != 1 || len(*sleeps) != 0 {
		t.Fatalf("dials = %d, sleeps = %d; a refused connection is an answer and must not be retried", len(*calls), len(*sleeps))
	}
}

func TestProbePortRetriesATimeoutUntilItConnects(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	calls, sleeps := stubPortProbe(t, func(attempt int) (net.Conn, error) {
		if attempt < 2 {
			return nil, dialTimedOut()
		}
		return client, nil
	})

	if got := ProbePort("127.0.0.1", "3307"); got != PortProbeReachable {
		t.Fatalf("ProbePort() = %v, want PortProbeReachable after two timeouts", got)
	}
	if len(*calls) != 3 {
		t.Fatalf("dials = %d, want 3", len(*calls))
	}
	if len(*sleeps) != 2 {
		t.Fatalf("sleeps = %d, want 2 (one between each pair of attempts)", len(*sleeps))
	}
}

func TestProbePortExhaustedTimeoutsAreInconclusiveNeverRefused(t *testing.T) {
	calls, _ := stubPortProbe(t, func(int) (net.Conn, error) { return nil, dialTimedOut() })

	if got := ProbePort("127.0.0.1", "3307"); got != PortProbeInconclusive {
		t.Fatalf("ProbePort() = %v, want PortProbeInconclusive: a dial that never finished is not 'nobody listens'", got)
	}
	var gotTimeouts []time.Duration
	for _, c := range *calls {
		if c.addr != "127.0.0.1:3307" {
			t.Fatalf("dialed %q, want 127.0.0.1:3307", c.addr)
		}
		gotTimeouts = append(gotTimeouts, c.timeout)
	}
	if !reflect.DeepEqual(gotTimeouts, portProbeTimeouts) {
		t.Fatalf("per-attempt timeouts = %v, want %v", gotTimeouts, portProbeTimeouts)
	}
	// The retries only help if the budget outlasts the kernel's 1s SYN retransmit.
	if last := portProbeTimeouts[len(portProbeTimeouts)-1]; last <= time.Second {
		t.Fatalf("last attempt budget = %v, must exceed the 1s SYN retransmit", last)
	}
}

func TestProbePortOtherTransientErrorsAreInconclusiveToo(t *testing.T) {
	// The exact failure bd reported in ga-e5jbpl is EADDRNOTAVAIL ("can't assign requested address").
	stubPortProbe(t, func(int) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL)}
	})

	if got := ProbePort("127.0.0.1", "3307"); got != PortProbeInconclusive {
		t.Fatalf("ProbePort() = %v, want PortProbeInconclusive", got)
	}
}

func TestProbePortOnAnotherHostIsProbedOnce(t *testing.T) {
	calls, sleeps := stubPortProbe(t, func(int) (net.Conn, error) { return nil, dialTimedOut() })

	if got := ProbePort("192.0.2.1", "3307"); got != PortProbeInconclusive {
		t.Fatalf("ProbePort() = %v, want PortProbeInconclusive", got)
	}
	if len(*calls) != 1 || len(*sleeps) != 0 {
		t.Fatalf("dials = %d, sleeps = %d; a non-local host keeps the single fast attempt", len(*calls), len(*sleeps))
	}
	if (*calls)[0].timeout != portProbeTimeouts[0] {
		t.Fatalf("timeout = %v, want %v", (*calls)[0].timeout, portProbeTimeouts[0])
	}
}

func TestProbePortRefusedAfterATimeoutIsFinal(t *testing.T) {
	calls, _ := stubPortProbe(t, func(attempt int) (net.Conn, error) {
		if attempt == 0 {
			return nil, dialTimedOut()
		}
		return nil, dialRefused()
	})

	if got := ProbePort("127.0.0.1", "3307"); got != PortProbeRefused {
		t.Fatalf("ProbePort() = %v, want PortProbeRefused", got)
	}
	if len(*calls) != 2 {
		t.Fatalf("dials = %d, want 2 (timeout, then the refusal ends it)", len(*calls))
	}
}

func TestProbePortWithoutADialablePortNeverDials(t *testing.T) {
	calls, _ := stubPortProbe(t, func(int) (net.Conn, error) { return nil, dialTimedOut() })

	for _, port := range []string{"", " ", "0", "-1", "abc", "65536", "3307 "} {
		if got := ProbePort("127.0.0.1", port); got != PortProbeRefused {
			t.Errorf("ProbePort(%q) = %v, want PortProbeRefused", port, got)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("dials = %d, want 0: there is nothing to dial", len(*calls))
	}
}

func TestProbePortRealSockets(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
	if got := ProbePort("127.0.0.1", port); got != PortProbeReachable {
		t.Fatalf("ProbePort(listening) = %v, want PortProbeReachable", got)
	}

	_ = listener.Close()
	if got := ProbePort("127.0.0.1", port); got != PortProbeRefused {
		t.Fatalf("ProbePort(closed) = %v, want PortProbeRefused", got)
	}
}
