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
	"time"

	"golang.org/x/sys/unix"
)

const (
	// Payload size moved over loopback by the tests below.
	netstatTestBytes = 4 << 20

	netstatHelperEnv = "PROMETHEUS_TEST_NETSTAT_HELPER"
)

// networkBytesOrSkip returns the network byte counters of the current process,
// skipping the test if the statistics socket is not available (e.g. in a sandbox).
func networkBytesOrSkip(t *testing.T) (rx, tx uint64) {
	t.Helper()

	rx, tx, err := getNetworkBytes()
	if err != nil {
		t.Skipf("Network statistics are not available: %v.", err)
	}
	return rx, tx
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

	rxAfter, txAfter := networkBytesOrSkip(t)

	// The upper bound only guards against counting more than this process did,
	// the exact numbers include the protocol overhead of the kernel.
	for name, delta := range map[string]int64{
		"received":    int64(rxAfter) - int64(rxBefore),
		"transmitted": int64(txAfter) - int64(txBefore),
	} {
		if delta < netstatTestBytes || delta > 4*netstatTestBytes {
			t.Errorf("Bytes %s changed by %d, want a value in [%d, %d].", name, delta, netstatTestBytes, 4*netstatTestBytes)
		}
	}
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
			rxOpen, txOpen := rxBefore, txBefore
			if tc.collectOpen {
				rxOpen, txOpen = networkBytesOrSkip(t)
			}
			client.Close()
			server.Close()

			// The second round makes sure that the final counts were handled, which the
			// kernel sends independently of the collection.
			for range 2 {
				rx, tx := networkBytesOrSkip(t)
				if rx < rxOpen || tx < txOpen {
					t.Errorf("Counters decreased from %d/%d to %d/%d after closing the connection.", rxOpen, txOpen, rx, tx)
				}
				for name, delta := range map[string]uint64{
					"received":    rx - rxBefore,
					"transmitted": tx - txBefore,
				} {
					if delta < netstatTestBytes || delta >= 2*netstatTestBytes {
						t.Errorf("Bytes %s changed by %d, want a value in [%d, %d).", name, delta, netstatTestBytes, 2*netstatTestBytes)
					}
				}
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

	rxAfter, txAfter := networkBytesOrSkip(t)
	for name, delta := range map[string]uint64{
		"received":    rxAfter - rxBefore,
		"transmitted": txAfter - txBefore,
	} {
		if delta < packets*packetSize || delta >= 2*packets*packetSize {
			t.Errorf("Bytes %s changed by %d, want a value in [%d, %d).", name, delta, packets*packetSize, 2*packets*packetSize)
		}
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

	rxAfter, txAfter := networkBytesOrSkip(t)
	for name, delta := range map[string]uint64{
		"received":    rxAfter - rxBefore,
		"transmitted": txAfter - txBefore,
	} {
		if delta < conns*perConn || delta >= 2*conns*perConn {
			t.Errorf("Bytes %s changed by %d, want a value in [%d, %d).", name, delta, conns*perConn, 2*conns*perConn)
		}
	}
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

	rxAfter, txAfter := networkBytesOrSkip(t)
	for name, delta := range map[string]uint64{
		"received":    rxAfter - rxBefore,
		"transmitted": txAfter - txBefore,
	} {
		if delta < conns*perConn || delta >= 2*conns*perConn {
			t.Errorf("Bytes %s changed by %d, want a value in [%d, %d).", name, delta, conns*perConn, 2*conns*perConn)
		}
	}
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
			if _, _, err := getNetworkBytes(); err != nil {
				b.Skipf("Network statistics are not available: %v.", err)
			}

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
	c, err := newNstatClient()
	if err != nil {
		t.Skipf("Network statistics are not available: %v.", err)
	}
	if _, _, err := c.networkBytes(); err != nil {
		t.Fatal(err)
	}
	c.close()
	if _, _, err := c.networkBytes(); err == nil {
		t.Error("Got no error after the subscription was closed.")
	}
}

// TestNstatSocketCloseOnExec verifies that child processes do not inherit the socket.
func TestNstatSocketCloseOnExec(t *testing.T) {
	f, err := openNstatSocket()
	if err != nil {
		t.Skipf("Network statistics are not available: %v.", err)
	}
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
		reply := make(chan nstatReply, 1)
		c := &nstatClient{pendingContext: 2, pendingReply: reply}
		if err := c.handleDatagram(encodeNstatMsgs(t,
			nstatMsgErr{Hdr: nstatMsgHdr{Context: 1, Type: nstatMsgTypeError, Length: 20}, Error: uint32(unix.EAGAIN)},
			nstatMsgHdr{Context: 1, Type: nstatMsgTypeSuccess, Length: nstatMsgHdrSize},
			nstatMsgErr{Hdr: nstatMsgHdr{Context: 2, Type: nstatMsgTypeError, Length: 20}, Error: uint32(unix.ENOBUFS)},
		)); err != nil {
			t.Fatal(err)
		}
		if r := <-reply; !errors.Is(r.err, unix.ENOBUFS) {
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
	for name, delta := range map[string]int64{
		"received":    int64(rxAfter) - int64(rxBefore),
		"transmitted": int64(txAfter) - int64(txBefore),
	} {
		if delta > netstatTestBytes/2 || delta < -netstatTestBytes/2 {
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
