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
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// This file implements a client for the undocumented "com.apple.network.statistics"
// kernel control socket, which is what Apple's own `nettop`/`netstat` tools use to
// report per-process network byte counters. There is no public Apple API for this
// and no cgo or third-party dependency is used: the protocol is implemented directly
// on top of golang.org/x/sys/unix, using the same PF_SYSTEM/SYSPROTO_CONTROL socket
// mechanism as the utun driver. Struct layouts below mirror bsd/net/ntstat.h from
// Apple's XNU source (https://github.com/apple-oss-distributions/xnu/blob/main/bsd/net/ntstat.h).

const (
	netStatControlName = "com.apple.network.statistics"

	// Plain BSD sockets, which is what Go's net package creates, are tracked by the
	// kernel providers. The userland providers (3 and 5) track flows of the userland
	// networking stack. They are deliberately not queried, because Go sockets do not
	// show up there and their pid filtering could not be verified.
	nstatProviderTCPKernel uint32 = 2
	nstatProviderUDPKernel uint32 = 4

	nstatMsgTypeAddAllSrcs uint32 = 1002
	nstatMsgTypeQuerySrc   uint32 = 1004

	nstatMsgTypeSuccess    uint32 = 0
	nstatMsgTypeError      uint32 = 1
	nstatMsgTypeSrcRemoved uint32 = 10002
	nstatMsgTypeSrcCounts  uint32 = 10004
	nstatMsgTypeSrcUpdate  uint32 = 10006

	// Set in a request, it allows the kernel to answer a query for all sources in
	// fragments. Set in the SUCCESS response, it means that sources are left and
	// that the query has to be repeated with the same context.
	nstatMsgHdrFlagContinuation uint16 = 1 << 1

	// The 64-bit filter mask from bsd/net/ntstat.h. Older XNU headers defined the pid
	// filter as 0x01000000, which current XNU uses for something unrelated.
	// SUPPRESS_SRC_ADDED silences the notification for every socket on the machine.
	// It also makes the kernel report the final counts of a closed socket as
	// SRC_UPDATE instead of SRC_COUNTS.
	nstatFilterSuppressSrcAdded  uint64 = 0x00100000
	nstatFilterSpecificUserByPid uint64 = 0x100000000

	// NSTAT_SRC_REF_ALL, addresses all sources of the client in a query.
	nstatSrcRefAll = ^uint64(0)

	// Upper bound for one collection including waiting for concurrent ones, so that a
	// stalled kernel can't hang it.
	nstatCollectTimeout = 2 * time.Second

	// The kernel drops messages that do not fit into the receive buffer. The minimum
	// has to hold a fragment of a query response (up to 100 sources of 144 bytes),
	// which is more than the default of 8 KiB. The rest is headroom for sockets that
	// are closed faster than the reader goroutine gets to run, about 1000 per MiB. The
	// kernel only uses the memory for queued messages.
	nstatRecvBufSize    = 6 << 20
	nstatMinRecvBufSize = 32 << 10

	// Large enough for any message (MAX_NSTAT_MSG_HDR_LENGTH in ntstat.h is 65532).
	nstatReadBufSize = 64 << 10

	nstatMsgHdrSize = 16
)

type nstatMsgHdr struct {
	Context uint64
	Type    uint32
	Length  uint16
	Flags   uint16
}

type nstatMsgAddAllSrcs struct {
	Hdr        nstatMsgHdr
	Filter     uint64
	Events     uint64
	Provider   uint32
	TargetPid  int32
	TargetUUID [16]byte
}

type nstatMsgQuerySrcReq struct {
	Hdr    nstatMsgHdr
	SrcRef uint64
}

type nstatMsgSrcRemoved struct {
	Hdr    nstatMsgHdr
	SrcRef uint64
}

// nstatCounts mirrors the leading fields of struct nstat_counts. The real struct
// has more trailing fields (retransmits, RTT estimates, etc.). Only the byte
// counters are needed, and decoding leaves the rest of the message unread, so
// trimming here avoids coupling to the full XNU layout.
type nstatCounts struct {
	RxPackets uint64
	RxBytes   uint64
	TxPackets uint64
	TxBytes   uint64
}

// nstatMsgSrcCounts mirrors struct nstat_msg_src_counts and the leading fields of
// struct nstat_msg_src_update, which are laid out identically.
type nstatMsgSrcCounts struct {
	Hdr        nstatMsgHdr
	SrcRef     uint64
	EventFlags uint64
	Counts     nstatCounts
}

// nstatMsgErr mirrors the leading fields of struct nstat_msg_error. The trailing
// Reserved field is unused here.
type nstatMsgErr struct {
	Hdr   nstatMsgHdr
	Error uint32
}

// nstatTotals accumulates the byte counters of the sockets of this process from
// the messages of the kernel. The total never decreases, because the last known
// counts of a socket are kept after it was closed. It is not safe for concurrent use.
type nstatTotals struct {
	closedRx, closedTx uint64
	// Last known counts of the open sockets by source reference.
	active map[uint64]nstatCounts
	// Sources removed since the start of the current query. The kernel may deliver
	// counts that it collected for a source after the removal of that source, which
	// would count the socket twice. It is nil if no query is running.
	removed map[uint64]struct{}
}

// update records the current counts of an open socket.
func (t *nstatTotals) update(srcRef uint64, counts nstatCounts) {
	if _, ok := t.removed[srcRef]; !ok {
		t.active[srcRef] = counts
	}
}

// remove retires a closed socket. If the kernel had to drop the final counts, the
// ones of the last query are used.
func (t *nstatTotals) remove(srcRef uint64) {
	if counts, ok := t.active[srcRef]; ok {
		t.closedRx += counts.RxBytes
		t.closedTx += counts.TxBytes
		delete(t.active, srcRef)
	}
	if t.removed != nil {
		t.removed[srcRef] = struct{}{}
	}
}

func (t *nstatTotals) sum() (rxBytes, txBytes uint64) {
	rxBytes, txBytes = t.closedRx, t.closedTx
	for _, counts := range t.active {
		rxBytes += counts.RxBytes
		txBytes += counts.TxBytes
	}
	return rxBytes, txBytes
}

// nstatReply is the outcome of a request.
type nstatReply struct {
	flags uint16
	err   error
}

// errNstatTimeout is returned if the kernel does not answer in time.
var errNstatTimeout = errors.New("timeout waiting for the kernel")

// nstatClient is a persistent subscription to the network statistics of the sockets
// of this process. A goroutine started by newNstatClient reads all messages of the
// kernel until the client is closed.
type nstatClient struct {
	file *os.File
	// Closed after the reader goroutine has stopped and readErr was set.
	stopped chan struct{}
	readErr error

	// Serializes requests, the kernel only supports one fragmented query at a time.
	requestMtx  sync.Mutex
	lastContext uint64

	// Receives the reply to the pending request. It is shared by all requests, because
	// the reader goroutine must not use a channel created in a testing/synctest bubble,
	// which the caller of a collection may run in.
	replies chan nstatReply

	// Protects the fields below, which are shared with the reader goroutine.
	mtx    sync.Mutex
	totals nstatTotals
	// Context of the request waiting for a reply, 0 if there is none.
	pendingContext uint64
}

// processNstat holds the subscription shared by all process collectors.
var processNstat struct {
	mtx    sync.Mutex
	client *nstatClient
}

// getNetworkBytes returns the total bytes received and sent over the network by the
// current process, summed across its TCP and UDP sockets. The totals never decrease.
//
// The first successful call subscribes to the statistics and starts a goroutine that
// lives as long as the process. Sockets that were closed before that are not counted.
// A failed subscription is retried by the next call. However, if an established
// subscription breaks, all further calls fail, because a new one could not tell which
// bytes were already counted.
//
// The totals are too low if the kernel had to drop the final counts of closed sockets,
// see nstatRecvBufSize. If the receive buffer is full during a call, the counts of open
// sockets may be dropped as well without an error. The next call makes up for those.
func getNetworkBytes() (rxBytes, txBytes uint64, err error) {
	deadline := time.Now().Add(nstatCollectTimeout)
	c, err := sharedNstatClient(deadline)
	if err != nil {
		return 0, 0, err
	}
	return c.networkBytes(deadline)
}

func sharedNstatClient(deadline time.Time) (*nstatClient, error) {
	processNstat.mtx.Lock()
	defer processNstat.mtx.Unlock()

	if processNstat.client == nil {
		c, err := newNstatClient(deadline)
		if err != nil {
			return nil, err
		}
		processNstat.client = c
	}
	return processNstat.client, nil
}

// newNstatClient subscribes to the statistics of this process.
func newNstatClient(deadline time.Time) (*nstatClient, error) {
	file, err := openNstatSocket()
	if err != nil {
		return nil, err
	}

	c := startNstatClient(file)
	for _, provider := range []uint32{nstatProviderTCPKernel, nstatProviderUDPKernel} {
		if err := c.subscribe(provider, deadline); err != nil {
			c.close()
			return nil, fmt.Errorf("nstat: subscribing to provider %d: %w", provider, err)
		}
	}
	return c, nil
}

// startNstatClient returns a client without any subscriptions and starts its reader
// goroutine. The client takes ownership of file.
func startNstatClient(file *os.File) *nstatClient {
	c := &nstatClient{
		file:    file,
		stopped: make(chan struct{}),
		replies: make(chan nstatReply, 1),
		totals:  nstatTotals{active: map[uint64]nstatCounts{}},
	}
	go c.readLoop()
	return c
}

// openNstatSocket returns a connected control socket. It is in non-blocking mode, so
// that waiting for messages is left to the runtime poller and does not block a thread.
func openNstatSocket() (*os.File, error) {
	// The socket stays open, so make sure that child processes do not inherit it.
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, 2 /* SYSPROTO_CONTROL */)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("nstat: socket: %w", err)
	}

	ctlInfo := &unix.CtlInfo{}
	copy(ctlInfo.Name[:], netStatControlName)
	if err := unix.IoctlCtlInfo(fd, ctlInfo); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("nstat: IoctlCtlInfo: %w", err)
	}

	if err := unix.Connect(fd, &unix.SockaddrCtl{ID: ctlInfo.Id}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("nstat: connect: %w", err)
	}

	// The maximum size is limited by the kern.ipc.maxsockbuf sysctl.
	for size := nstatRecvBufSize; ; size /= 2 {
		err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, size)
		if err == nil {
			break
		}
		if size/2 < nstatMinRecvBufSize {
			unix.Close(fd)
			return nil, fmt.Errorf("nstat: SO_RCVBUF: %w", err)
		}
	}

	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("nstat: O_NONBLOCK: %w", err)
	}
	return os.NewFile(uintptr(fd), netStatControlName), nil
}

// close ends the subscription and waits for the reader goroutine to stop.
func (c *nstatClient) close() {
	c.file.Close()
	<-c.stopped
}

// networkBytes refreshes the counts of the open sockets and returns the totals of
// all sockets seen since the subscription.
func (c *nstatClient) networkBytes(deadline time.Time) (rxBytes, txBytes uint64, err error) {
	c.requestMtx.Lock()
	defer c.requestMtx.Unlock()

	c.mtx.Lock()
	c.totals.removed = map[uint64]struct{}{}
	c.mtx.Unlock()

	err = c.queryAll(deadline)

	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.totals.removed = nil
	if err != nil {
		return 0, 0, fmt.Errorf("nstat: querying counts: %w", err)
	}
	rxBytes, txBytes = c.totals.sum()
	return rxBytes, txBytes, nil
}

// subscribe subscribes to the sockets of this process known to the given provider,
// including those created later.
func (c *nstatClient) subscribe(provider uint32, deadline time.Time) error {
	c.requestMtx.Lock()
	defer c.requestMtx.Unlock()

	c.lastContext++
	req := nstatMsgAddAllSrcs{
		Hdr:       nstatMsgHdr{Context: c.lastContext, Type: nstatMsgTypeAddAllSrcs},
		Filter:    nstatFilterSpecificUserByPid | nstatFilterSuppressSrcAdded,
		Provider:  provider,
		TargetPid: int32(os.Getpid()),
	}
	_, err := c.roundTrip(&req, &req.Hdr, deadline)
	return err
}

// queryAll makes the kernel send the counts of all open sockets of this process. They
// were all handled by the reader goroutine when queryAll returns.
func (c *nstatClient) queryAll(deadline time.Time) error {
	// All fragments of a query share a context. It must not be reused by another query,
	// as a late reply to a query that timed out could be mistaken for the current one.
	c.lastContext++
	for {
		req := nstatMsgQuerySrcReq{
			Hdr: nstatMsgHdr{
				Context: c.lastContext,
				Type:    nstatMsgTypeQuerySrc,
				Flags:   nstatMsgHdrFlagContinuation,
			},
			SrcRef: nstatSrcRefAll,
		}
		flags, err := c.roundTrip(&req, &req.Hdr, deadline)
		if err != nil {
			return err
		}
		if flags&nstatMsgHdrFlagContinuation == 0 {
			return nil
		}
	}
}

// roundTrip sends msg after filling in the message length of hdr, which must point to
// the header embedded in msg, and waits for the SUCCESS or ERROR message that carries
// the same context. It returns the header flags of the former. The caller must hold
// requestMtx.
func (c *nstatClient) roundTrip(msg any, hdr *nstatMsgHdr, deadline time.Time) (flags uint16, err error) {
	hdr.Length = uint16(binary.Size(msg))
	data, err := binary.Append(nil, binary.LittleEndian, msg)
	if err != nil {
		return 0, fmt.Errorf("encoding request: %w", err)
	}

	c.mtx.Lock()
	c.pendingContext = hdr.Context
	c.mtx.Unlock()
	defer func() {
		c.mtx.Lock()
		c.pendingContext = 0
		c.mtx.Unlock()
		// Drop a reply that arrived after giving up, no other one can follow.
		select {
		case <-c.replies:
		default:
		}
	}()

	if _, err := c.file.Write(data); err != nil {
		return 0, err
	}

	timeout := time.NewTimer(time.Until(deadline))
	defer timeout.Stop()
	select {
	case r := <-c.replies:
		return r.flags, r.err
	case <-c.stopped:
		return 0, c.readErr
	case <-timeout.C:
		return 0, errNstatTimeout
	}
}

// readLoop handles the messages of the kernel until reading fails, which includes the
// client being closed. Its name is part of the documentation of
// collectors.NewProcessCollector, which tells users of goleak how to ignore it.
func (c *nstatClient) readLoop() {
	defer close(c.stopped)

	buf := make([]byte, nstatReadBufSize)
	for {
		n, err := c.file.Read(buf)
		if err == nil {
			err = c.handleDatagram(buf[:n])
		}
		if err != nil {
			c.readErr = fmt.Errorf("reader stopped: %w", err)
			// Without a reader the subscription is of no use.
			c.file.Close()
			return
		}
	}
}

func (c *nstatClient) handleDatagram(data []byte) error {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return forEachNstatMsg(data, c.handleMsg)
}

// handleMsg updates the state of the client from a single message. The caller must
// hold mtx.
func (c *nstatClient) handleMsg(hdr nstatMsgHdr, msg []byte) error {
	switch hdr.Type {
	case nstatMsgTypeSrcCounts, nstatMsgTypeSrcUpdate:
		var m nstatMsgSrcCounts
		if err := decodeNstatMsg(msg, &m); err != nil {
			return fmt.Errorf("decoding counts: %w", err)
		}
		c.totals.update(m.SrcRef, m.Counts)
	case nstatMsgTypeSrcRemoved:
		// This is also sent for the sockets of all other processes, which are not
		// part of the totals.
		var m nstatMsgSrcRemoved
		if err := decodeNstatMsg(msg, &m); err != nil {
			return fmt.Errorf("decoding SRC_REMOVED: %w", err)
		}
		c.totals.remove(m.SrcRef)
	case nstatMsgTypeSuccess:
		c.reply(hdr, nil)
	case nstatMsgTypeError:
		var m nstatMsgErr
		if err := decodeNstatMsg(msg, &m); err != nil {
			return fmt.Errorf("decoding ERROR: %w", err)
		}
		c.reply(hdr, fmt.Errorf("kernel returned an error: %w", unix.Errno(m.Error)))
	}
	return nil
}

// reply completes the pending request if hdr belongs to it.
func (c *nstatClient) reply(hdr nstatMsgHdr, err error) {
	if c.pendingContext != 0 && c.pendingContext == hdr.Context {
		// This does not block, as the channel is buffered and empty at the start of a
		// request, which only gets a single reply.
		c.replies <- nstatReply{flags: hdr.Flags, err: err}
		c.pendingContext = 0
	}
}

// forEachNstatMsg calls fn for every message in a datagram. The kernel may pack
// several messages into a single datagram, each of them starting with a header
// whose Length covers the whole message (see the note on aggregate responses in
// ntstat.h).
func forEachNstatMsg(data []byte, fn func(hdr nstatMsgHdr, msg []byte) error) error {
	for len(data) > 0 {
		if len(data) < nstatMsgHdrSize {
			return fmt.Errorf("short message (%d bytes)", len(data))
		}
		var hdr nstatMsgHdr
		if err := decodeNstatMsg(data, &hdr); err != nil {
			return fmt.Errorf("decoding header: %w", err)
		}
		msgLen := int(hdr.Length)
		if msgLen < nstatMsgHdrSize || msgLen > len(data) {
			// Not a valid length, treat the rest of the datagram as a single message.
			msgLen = len(data)
		}
		if err := fn(hdr, data[:msgLen]); err != nil {
			return err
		}
		data = data[msgLen:]
	}
	return nil
}

// decodeNstatMsg decodes the leading fields of msg into v. Trailing bytes of the
// message that v does not cover are ignored.
func decodeNstatMsg(msg []byte, v any) error {
	_, err := binary.Decode(msg, binary.LittleEndian, v)
	return err
}
