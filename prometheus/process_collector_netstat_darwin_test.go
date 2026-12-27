// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin && !ios

package prometheus

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// Payload size moved over loopback by the tests below.
	netstatTestBytes = 4 << 20

	netstatHelperEnv = "PROMETHEUS_TEST_NETSTAT_HELPER"
)

// networkBytesOrSkip returns the network byte counters of the current process,
// skipping the test only if a sandbox denies access to the statistics.
func networkBytesOrSkip(t testing.TB) (rx, tx uint64) {
	t.Helper()

	rx, tx, err := getNetworkBytes()
	skipIfNstatDenied(t, err)
	return rx, tx
}

// skipIfNstatDenied fails the test for any error but a denied access.
func skipIfNstatDenied(t testing.TB, err error) {
	t.Helper()

	if errors.Is(err, unix.EPERM) {
		t.Skipf("Network statistics are not available: %v.", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// checkNetworkBytes verifies that both counters increased by want since the given
// values. The kernel counts the payload only, the tolerance is for other sockets of
// the test binary.
func checkNetworkBytes(t *testing.T, rxBefore, txBefore, want uint64) {
	t.Helper()

	rx, tx := networkBytesOrSkip(t)
	if rx < rxBefore || tx < txBefore {
		t.Fatalf("Counters decreased from %d/%d to %d/%d.", rxBefore, txBefore, rx, tx)
	}
	limit := want + want/10
	for name, delta := range map[string]uint64{
		"received":    rx - rxBefore,
		"transmitted": tx - txBefore,
	} {
		if delta < want || delta > limit {
			t.Errorf("Bytes %s changed by %d, want a value in [%d, %d].", name, delta, want, limit)
		}
	}
}

// transferOverLoopback sends n bytes through a new loopback TCP connection and
// returns both ends of it, which are kept open for the caller to close.
func transferOverLoopback(t testing.TB, n int) (client, server net.Conn) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()

	client, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Reset instead of lingering in TIME_WAIT on close, otherwise repeated runs
	// exhaust the ephemeral ports.
	if tc, ok := client.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	server = <-accepted
	if server == nil {
		t.Fatal("Accepting the loopback connection failed.")
	}

	go func() { _, _ = client.Write(make([]byte, n)) }()
	if _, err := io.CopyN(io.Discard, server, int64(n)); err != nil {
		t.Fatal(err)
	}
	return client, server
}

func TestDarwinNetworkBytes(t *testing.T) {
	rxBefore, txBefore := networkBytesOrSkip(t)

	client, server := transferOverLoopback(t, netstatTestBytes)
	defer client.Close()
	defer server.Close()

	checkNetworkBytes(t, rxBefore, txBefore, netstatTestBytes)
}

// TestDarwinNetworkBytesClosedSockets verifies that the bytes of a socket are counted
// exactly once, no matter whether it was closed before or after a collection.
func TestDarwinNetworkBytesClosedSockets(t *testing.T) {
	for _, tc := range []struct {
		name string
		// Whether to collect while the connection is open.
		collectOpen bool
	}{
		{name: "closed between two collections", collectOpen: false},
		{name: "closed after a collection", collectOpen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rxBefore, txBefore := networkBytesOrSkip(t)

			client, server := transferOverLoopback(t, netstatTestBytes)
			if tc.collectOpen {
				checkNetworkBytes(t, rxBefore, txBefore, netstatTestBytes)
			}
			client.Close()
			server.Close()

			// The second round makes sure that the final counts were handled, which the
			// kernel sends independently of the collection.
			for range 2 {
				checkNetworkBytes(t, rxBefore, txBefore, netstatTestBytes)
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// TestDarwinNetworkBytesUDP covers the UDP provider.
func TestDarwinNetworkBytesUDP(t *testing.T) {
	const (
		packets    = 50
		packetSize = 1000
	)
	rxBefore, txBefore := networkBytesOrSkip(t)

	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := net.Dial("udp", server.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Wait for every packet, so that none is dropped.
	buf := make([]byte, packetSize)
	for range packets {
		if _, err := client.Write(buf); err != nil {
			t.Fatal(err)
		}
		if err := server.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := server.ReadFrom(buf); err != nil {
			t.Fatal(err)
		}
	}

	checkNetworkBytes(t, rxBefore, txBefore, packets*packetSize)
}

// TestDarwinNetworkBytesDirection verifies that received and transmitted bytes are not
// mixed up, which transfers within the process can't tell.
func TestDarwinNetworkBytesDirection(t *testing.T) {
	const packetSize = 1000

	// Get a port that nobody listens on.
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := server.LocalAddr().String()
	server.Close()

	rxBefore, txBefore := networkBytesOrSkip(t)
	client, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var sent uint64
	for range 50 {
		// A write fails if it reports that an earlier packet was refused.
		if _, err := client.Write(make([]byte, packetSize)); err == nil {
			sent += packetSize
		}
	}
	if sent == 0 {
		t.Fatal("No packet was sent.")
	}

	rx, tx := networkBytesOrSkip(t)
	if delta := tx - txBefore; delta < sent || delta > sent+sent/10 {
		t.Errorf("Bytes transmitted changed by %d, want a value in [%d, %d].", delta, sent, sent+sent/10)
	}
	if delta := rx - rxBefore; delta > sent/10 {
		t.Errorf("Bytes received changed by %d without receiving any data.", delta)
	}
}

// TestDarwinNetworkBytesManySockets verifies that the counters are complete when the
// process owns more sockets than the kernel reports in one response.
func TestDarwinNetworkBytesManySockets(t *testing.T) {
	const (
		// Every connection has two sockets, a response covers at most 100.
		conns   = 150
		perConn = 1000
	)
	rxBefore, txBefore := networkBytesOrSkip(t)

	for range conns {
		client, server := transferOverLoopback(t, perConn)
		defer client.Close()
		defer server.Close()
	}

	checkNetworkBytes(t, rxBefore, txBefore, conns*perConn)
}

// TestDarwinNetworkBytesConcurrent verifies that the counters never decrease and end up
// complete while several collections run concurrently to connections being closed.
func TestDarwinNetworkBytesConcurrent(t *testing.T) {
	const (
		collectors = 4
		conns      = 200
		perConn    = 1000
	)
	rxBefore, txBefore := networkBytesOrSkip(t)

	var wg sync.WaitGroup
	done := make(chan struct{})
	for range collectors {
		wg.Go(func() {
			var rxLast, txLast uint64
			for {
				select {
				case <-done:
					return
				default:
				}
				rx, tx, err := getNetworkBytes()
				if err != nil {
					t.Errorf("Collecting failed: %v.", err)
					return
				}
				if rx < rxLast || tx < txLast {
					t.Errorf("Counters decreased from %d/%d to %d/%d.", rxLast, txLast, rx, tx)
					return
				}
				rxLast, txLast = rx, tx
			}
		})
	}
	func() {
		defer wg.Wait()
		defer close(done)
		for range conns {
			client, server := transferOverLoopback(t, perConn)
			client.Close()
			server.Close()
		}
	}()

	checkNetworkBytes(t, rxBefore, txBefore, conns*perConn)
}

func BenchmarkDarwinNetworkBytes(b *testing.B) {
	for _, conns := range []int{0, 50, 500} {
		b.Run(fmt.Sprintf("sockets=%d", 2*conns), func(b *testing.B) {
			for range conns {
				client, server := transferOverLoopback(b, 1000)
				defer client.Close()
				defer server.Close()
			}
			// Subscribe outside of the measurement.
			networkBytesOrSkip(b)

			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := getNetworkBytes(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestNstatClientStopped verifies that a broken subscription is reported as an error
// instead of blocking the collection or returning stale values.
func TestNstatClientStopped(t *testing.T) {
	deadline := time.Now().Add(nstatCollectTimeout)
	c, err := newNstatClient(deadline)
	skipIfNstatDenied(t, err)
	if _, _, err := c.networkBytes(deadline); err != nil {
		t.Fatal(err)
	}
	c.close()
	if _, _, err := c.networkBytes(deadline); err == nil {
		t.Error("Got no error after the subscription was closed.")
	}
}

// TestNstatClientStoppedDuringQuery verifies that a collection does not wait for its
// timeout if the subscription breaks in the meantime.
func TestNstatClientStoppedDuringQuery(t *testing.T) {
	c, kernel := newFakeNstatClient(t)
	if err := kernel.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := kernel.Read(make([]byte, 1024)); err != nil {
			t.Errorf("Reading the request failed: %v.", err)
		}
		// Too short for a message, which stops the reader.
		if _, err := kernel.Write([]byte{0}); err != nil {
			t.Errorf("Sending the reply failed: %v.", err)
		}
	})
	_, _, err := c.networkBytes(time.Now().Add(5 * time.Second))
	wg.Wait()
	if err == nil || errors.Is(err, errNstatTimeout) {
		t.Errorf("Got error %v, want the one that stopped the reader.", err)
	}
}

// TestNstatClientSlowReader verifies that the receive buffer holds the final counts of
// thousands of closed sockets while the reader goroutine does not get to run.
func TestNstatClientSlowReader(t *testing.T) {
	const (
		// Every connection has two sockets.
		conns   = 1500
		perConn = 1000
	)
	c, err := newNstatClient(time.Now().Add(nstatCollectTimeout))
	skipIfNstatDenied(t, err)
	defer c.close()

	conn, err := c.file.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var (
		size       int
		sockoptErr error
	)
	if err := conn.Control(func(fd uintptr) {
		size, sockoptErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
	}); err != nil {
		t.Fatal(err)
	}
	if sockoptErr != nil {
		t.Fatal(sockoptErr)
	}
	if size < nstatRecvBufSize {
		t.Skipf("The system limits the receive buffer to %d bytes.", size)
	}

	rxBefore, txBefore, err := c.networkBytes(time.Now().Add(nstatCollectTimeout))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		// The reader needs the lock to handle messages.
		c.mtx.Lock()
		defer c.mtx.Unlock()
		for range conns {
			client, server := transferOverLoopback(t, perConn)
			client.Close()
			server.Close()
		}
	}()
	rx, tx, err := c.networkBytes(time.Now().Add(nstatCollectTimeout))
	if err != nil {
		t.Fatal(err)
	}
	for name, delta := range map[string]uint64{
		"received":    rx - rxBefore,
		"transmitted": tx - txBefore,
	} {
		if delta < conns*perConn {
			t.Errorf("Bytes %s changed by %d, want at least %d.", name, delta, conns*perConn)
		}
	}
}

// TestDarwinNetworkBytesSynctest verifies that collecting works in a bubble if the
// subscription was created outside of it.
func TestDarwinNetworkBytesSynctest(t *testing.T) {
	networkBytesOrSkip(t)
	synctest.Test(t, func(t *testing.T) {
		networkBytesOrSkip(t)
	})
	networkBytesOrSkip(t)
}

// newFakeNstatClient returns a client that talks to the returned file instead of the
// kernel.
func newFakeNstatClient(t *testing.T) (*nstatClient, *os.File) {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
	}
	kernel := os.NewFile(uintptr(fds[1]), "kernel")
	c := startNstatClient(os.NewFile(uintptr(fds[0]), "client"))
	t.Cleanup(func() {
		c.close()
		kernel.Close()
	})
	return c, kernel
}

// TestNstatClientTimeout verifies that concurrent collections share their waiting time
// if the kernel does not answer.
func TestNstatClientTimeout(t *testing.T) {
	const timeout = 200 * time.Millisecond
	c, _ := newFakeNstatClient(t)

	start := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, _, err := c.networkBytes(start.Add(timeout)); !errors.Is(err, errNstatTimeout) {
				t.Errorf("Got error %v, want %v.", err, errNstatTimeout)
			}
		})
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < timeout || elapsed > 4*timeout {
		t.Errorf("Collections took %v, want about %v.", elapsed, timeout)
	}
}

// TestNstatClientLateReply verifies that the reply to a query that timed out does not
// complete the next one.
func TestNstatClientLateReply(t *testing.T) {
	c, kernel := newFakeNstatClient(t)
	if err := kernel.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	readRequest := func() (hdr nstatMsgHdr) {
		buf := make([]byte, 1024)
		n, err := kernel.Read(buf)
		if err != nil {
			t.Errorf("Reading the request failed: %v.", err)
			return hdr
		}
		if err := decodeNstatMsg(buf[:n], &hdr); err != nil {
			t.Error(err)
		}
		return hdr
	}
	send := func(msg any) {
		if _, err := kernel.Write(encodeNstatMsgs(t, msg)); err != nil {
			t.Errorf("Sending the reply failed: %v.", err)
		}
	}

	if _, _, err := c.networkBytes(time.Now().Add(50 * time.Millisecond)); !errors.Is(err, errNstatTimeout) {
		t.Fatalf("Got error %v, want %v.", err, errNstatTimeout)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		late, current := readRequest(), readRequest()
		send(nstatMsgHdr{Context: late.Context, Type: nstatMsgTypeSuccess, Length: nstatMsgHdrSize})
		// Give the client the chance to fall for it.
		time.Sleep(50 * time.Millisecond)
		send(nstatMsgSrcCounts{
			Hdr:    nstatMsgHdr{Type: nstatMsgTypeSrcCounts, Length: 64},
			SrcRef: 1,
			Counts: nstatCounts{RxBytes: 10, TxBytes: 20},
		})
		send(nstatMsgHdr{Context: current.Context, Type: nstatMsgTypeSuccess, Length: nstatMsgHdrSize})
	})
	rx, tx, err := c.networkBytes(time.Now().Add(10 * time.Second))
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if rx != 10 || tx != 20 {
		t.Errorf("Got totals %d/%d, want 10/20.", rx, tx)
	}
}

// TestDarwinNetworkBytesSandbox verifies that the metrics are left out without an error
// if a sandbox denies access to the statistics.
func TestDarwinNetworkBytesSandbox(t *testing.T) {
	if os.Getenv(netstatHelperEnv) == "1" {
		if _, _, err := getNetworkBytes(); !errors.Is(err, unix.EPERM) {
			t.Fatalf("Got error %v, want %v.", err, unix.EPERM)
		}
		reg := NewRegistry()
		reg.MustRegister(NewProcessCollector(ProcessCollectorOpts{ReportErrors: true}))
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, mf := range mfs {
			if strings.HasPrefix(mf.GetName(), "process_network_") {
				t.Errorf("Got unexpected metric %s.", mf.GetName())
			}
		}
		return
	}

	const profile = "(version 1)(allow default)(deny system-socket)"
	if err := exec.Command("sandbox-exec", "-p", profile, "/usr/bin/true").Run(); err != nil {
		t.Skipf("Sandboxes are not available: %v.", err)
	}
	cmd := exec.Command("sandbox-exec", "-p", profile, os.Args[0], "-test.run=^TestDarwinNetworkBytesSandbox$")
	cmd.Env = append(os.Environ(), netstatHelperEnv+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("Sandboxed process failed: %v, output:\n%s", err, output)
	}
}

// TestNstatSocketCloseOnExec verifies that child processes do not inherit the socket.
func TestNstatSocketCloseOnExec(t *testing.T) {
	f, err := openNstatSocket()
	skipIfNstatDenied(t, err)
	defer f.Close()

	conn, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var (
		flags    int
		fcntlErr error
	)
	if err := conn.Control(func(fd uintptr) {
		flags, fcntlErr = unix.FcntlInt(fd, unix.F_GETFD, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if fcntlErr != nil {
		t.Fatal(fcntlErr)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Error("The socket is inherited by child processes.")
	}
}

// TestNstatClientHandleDatagram covers message sequences that can't be provoked
// reliably with real sockets.
func TestNstatClientHandleDatagram(t *testing.T) {
	counts := func(msgType uint32, srcRef, rx, tx uint64) nstatMsgSrcCounts {
		return nstatMsgSrcCounts{
			Hdr:    nstatMsgHdr{Type: msgType, Length: 64},
			SrcRef: srcRef,
			Counts: nstatCounts{RxBytes: rx, TxBytes: tx},
		}
	}
	removed := func(srcRef uint64) nstatMsgSrcRemoved {
		return nstatMsgSrcRemoved{
			Hdr:    nstatMsgHdr{Type: nstatMsgTypeSrcRemoved, Length: 24},
			SrcRef: srcRef,
		}
	}

	for _, tc := range []struct {
		name           string
		msgs           []any
		wantRx, wantTx uint64
		wantActive     int
	}{
		{
			name:       "open sockets use the latest counts",
			msgs:       []any{counts(nstatMsgTypeSrcCounts, 1, 10, 20), counts(nstatMsgTypeSrcCounts, 2, 1, 2), counts(nstatMsgTypeSrcCounts, 1, 30, 40)},
			wantRx:     31,
			wantTx:     42,
			wantActive: 2,
		},
		{
			name:   "closed socket keeps its final counts",
			msgs:   []any{counts(nstatMsgTypeSrcCounts, 1, 10, 20), counts(nstatMsgTypeSrcUpdate, 1, 30, 40), removed(1)},
			wantRx: 30,
			wantTx: 40,
		},
		{
			name:   "closed socket without final counts keeps the last known ones",
			msgs:   []any{counts(nstatMsgTypeSrcCounts, 1, 10, 20), removed(1)},
			wantRx: 10,
			wantTx: 20,
		},
		{
			name:   "counts delivered after the removal are ignored",
			msgs:   []any{counts(nstatMsgTypeSrcUpdate, 1, 30, 40), removed(1), counts(nstatMsgTypeSrcCounts, 1, 10, 20)},
			wantRx: 30,
			wantTx: 40,
		},
		{
			name: "removed socket of another process",
			msgs: []any{removed(7)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &nstatClient{totals: nstatTotals{
				active:  map[uint64]nstatCounts{},
				removed: map[uint64]struct{}{},
			}}
			if err := c.handleDatagram(encodeNstatMsgs(t, tc.msgs...)); err != nil {
				t.Fatal(err)
			}
			if rx, tx := c.totals.sum(); rx != tc.wantRx || tx != tc.wantTx {
				t.Errorf("Got totals %d/%d, want %d/%d.", rx, tx, tc.wantRx, tc.wantTx)
			}
			if len(c.totals.active) != tc.wantActive {
				t.Errorf("Got %d active sockets, want %d.", len(c.totals.active), tc.wantActive)
			}
		})
	}

	t.Run("reply to an earlier request is ignored", func(t *testing.T) {
		c := &nstatClient{pendingContext: 2, replies: make(chan nstatReply, 1)}
		if err := c.handleDatagram(encodeNstatMsgs(t,
			nstatMsgErr{Hdr: nstatMsgHdr{Context: 1, Type: nstatMsgTypeError, Length: 20}, Error: uint32(unix.EAGAIN)},
			nstatMsgHdr{Context: 1, Type: nstatMsgTypeSuccess, Length: nstatMsgHdrSize},
			nstatMsgErr{Hdr: nstatMsgHdr{Context: 2, Type: nstatMsgTypeError, Length: 20}, Error: uint32(unix.ENOBUFS)},
		)); err != nil {
			t.Fatal(err)
		}
		if r := <-c.replies; !errors.Is(r.err, unix.ENOBUFS) {
			t.Errorf("Got error %v, want %v.", r.err, unix.ENOBUFS)
		}
	})
}

// TestDarwinNetworkBytesOtherProcesses verifies that the traffic of other
// processes is not attributed to the current one.
func TestDarwinNetworkBytesOtherProcesses(t *testing.T) {
	rxBefore, txBefore := networkBytesOrSkip(t)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDarwinNetworkBytesHelperProcess$")
	cmd.Env = append(os.Environ(), netstatHelperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Closing stdin lets the helper exit.
		stdin.Close()
		_ = cmd.Wait()
	}()

	// The helper keeps its connection open after it printed this line.
	var output strings.Builder
	r := bufio.NewReader(stdout)
	for {
		line, err := r.ReadString('\n')
		output.WriteString(line)
		if err != nil {
			t.Fatalf("Helper process did not become ready: %v, output:\n%s", err, output.String())
		}
		if strings.TrimSpace(line) == "ready" {
			break
		}
	}

	rxAfter, txAfter := networkBytesOrSkip(t)

	// The helper moved netstatTestBytes in each direction, none of it is ours.
	for name, delta := range map[string]uint64{
		"received":    rxAfter - rxBefore,
		"transmitted": txAfter - txBefore,
	} {
		if delta > netstatTestBytes/10 {
			t.Errorf("Bytes %s changed by %d while only another process transferred data.", name, delta)
		}
	}
}

// TestDarwinNetworkBytesHelperProcess is not a real test. It is run as a
// subprocess by TestDarwinNetworkBytesOtherProcesses.
func TestDarwinNetworkBytesHelperProcess(t *testing.T) {
	if os.Getenv(netstatHelperEnv) != "1" {
		t.Skip("Only runs as a helper process.")
	}

	client, server := transferOverLoopback(t, netstatTestBytes)
	defer client.Close()
	defer server.Close()

	_, _ = os.Stdout.WriteString("ready\n")
	// Keep the connection open until the parent is done.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func encodeNstatMsgs(t *testing.T, msgs ...any) []byte {
	t.Helper()

	var data []byte
	for _, m := range msgs {
		var err error
		if data, err = binary.Append(data, binary.LittleEndian, m); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

func TestForEachNstatMsg(t *testing.T) {
	counts := func(srcRef uint64) nstatMsgSrcCounts {
		return nstatMsgSrcCounts{
			Hdr:    nstatMsgHdr{Type: nstatMsgTypeSrcCounts, Length: 64},
			SrcRef: srcRef,
		}
	}
	success := nstatMsgHdr{Type: nstatMsgTypeSuccess, Length: nstatMsgHdrSize}

	for _, tc := range []struct {
		name      string
		data      []byte
		wantTypes []uint32
		wantErr   bool
	}{
		{
			name:      "single message",
			data:      encodeNstatMsgs(t, success),
			wantTypes: []uint32{nstatMsgTypeSuccess},
		},
		{
			name:      "several messages in one datagram",
			data:      encodeNstatMsgs(t, counts(1), counts(2), success),
			wantTypes: []uint32{nstatMsgTypeSrcCounts, nstatMsgTypeSrcCounts, nstatMsgTypeSuccess},
		},
		{
			name: "invalid length covers the rest of the datagram",
			data: encodeNstatMsgs(t, nstatMsgHdr{Type: nstatMsgTypeSrcCounts}, uint64(7)),
			// A single message with 8 bytes of payload.
			wantTypes: []uint32{nstatMsgTypeSrcCounts},
		},
		{
			name:    "truncated header",
			data:    encodeNstatMsgs(t, success)[:nstatMsgHdrSize-1],
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotTypes []uint32
			err := forEachNstatMsg(tc.data, func(hdr nstatMsgHdr, msg []byte) error {
				gotTypes = append(gotTypes, hdr.Type)
				if hdr.Type == nstatMsgTypeSrcCounts && len(msg) == 64 {
					var m nstatMsgSrcCounts
					if err := decodeNstatMsg(msg, &m); err != nil {
						return err
					}
					if m.SrcRef != uint64(len(gotTypes)) {
						t.Errorf("Got source reference %d, want %d.", m.SrcRef, len(gotTypes))
					}
				}
				return nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Got error %v, want error: %t.", err, tc.wantErr)
			}
			if len(gotTypes) != len(tc.wantTypes) {
				t.Fatalf("Got message types %v, want %v.", gotTypes, tc.wantTypes)
			}
			for i := range gotTypes {
				if gotTypes[i] != tc.wantTypes[i] {
					t.Fatalf("Got message types %v, want %v.", gotTypes, tc.wantTypes)
				}
			}
		})
	}

	t.Run("callback error stops the iteration", func(t *testing.T) {
		stop := errors.New("stop")
		calls := 0
		err := forEachNstatMsg(encodeNstatMsgs(t, counts(1), counts(2)), func(nstatMsgHdr, []byte) error {
			calls++
			return stop
		})
		if !errors.Is(err, stop) || calls != 1 {
			t.Fatalf("Got error %v after %d calls, want %v after 1 call.", err, calls, stop)
		}
	})
}
