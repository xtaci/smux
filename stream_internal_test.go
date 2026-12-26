package smux

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	libsync "github.com/xtaci/xlib-go/sync"
)

type shortWriteWriter struct {
	n   int
	err error
}

func (w shortWriteWriter) Write(b []byte) (int, error) {
	return w.n, w.err
}

func TestStreamWriteToShortWrite(t *testing.T) {
	writeErr := errors.New("destination write failed")
	for _, version := range []int{1, 2} {
		for _, tc := range []shortWriteWriter{{n: 0}, {n: 3}, {n: 3, err: writeErr}} {
			t.Run(fmt.Sprintf("v%d/n=%d/error=%v", version, tc.n, tc.err), func(t *testing.T) {
				s := newUnitTestStream()
				s.sess.config.Version = version
				// Bound the wait if WriteTo incorrectly continues after the short write.
				s.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				buf := malloc(6)
				copy(*buf, "abcdef")
				s.pushBytes(buf)
				s.fin()

				n, gotErr := io.Copy(tc, s)
				wantErr := tc.err
				if wantErr == nil {
					wantErr = io.ErrShortWrite
				}
				if gotErr != wantErr {
					t.Fatalf("copy error = %v; want %v", gotErr, wantErr)
				}
				if n != int64(tc.n) {
					t.Fatalf("copied %d bytes; want %d", n, tc.n)
				}
			})
		}
	}
}

func TestStreamWriteToReturnsForcedClose(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			s := newUnitTestStream()
			s.sess.config.Version = version
			s.sessionClose()

			if _, err := s.WriteTo(io.Discard); err != io.ErrClosedPipe {
				t.Fatalf("WriteTo error = %v; want %v", err, io.ErrClosedPipe)
			}
		})

		t.Run(fmt.Sprintf("v%d-after-fin", version), func(t *testing.T) {
			s := newUnitTestStream()
			s.sess.config.Version = version
			s.fin()
			if !s.isWriteClosed.Swap(true) {
				close(s.writeDone)
			}
			s.tryHalfCloseCleanup()
			if err := s.Close(); err != io.ErrClosedPipe {
				t.Fatalf("Close error = %v; want %v", err, io.ErrClosedPipe)
			}

			if _, err := s.WriteTo(io.Discard); err != io.ErrClosedPipe {
				t.Fatalf("WriteTo error after forced close = %v; want %v", err, io.ErrClosedPipe)
			}
		})
	}
}

func TestStreamReadReturnsForcedClose(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			s := newUnitTestStream()
			s.sess.config.Version = version
			s.sessionClose()

			if _, err := s.Read(make([]byte, 1)); err != io.ErrClosedPipe {
				t.Fatalf("Read error = %v; want %v", err, io.ErrClosedPipe)
			}
		})
	}
}

func TestSessionCloseRecyclesStreamBuffers(t *testing.T) {
	s := newUnitTestStream()
	conn, peer := net.Pipe()
	defer peer.Close()
	s.sess.conn = conn
	s.sess.done = make(chan struct{})
	s.sess.bucket.Add(int32(s.sess.config.MaxReceiveBuffer))

	s.sess.readDone = make(chan struct{})
	close(s.sess.readDone)

	s.sess.writeDone = make(chan struct{})
	close(s.sess.writeDone)

	s.sess.shaperDone = make(chan struct{})
	close(s.sess.shaperDone)

	buf := malloc(6)
	copy(*buf, "abcdef")
	s.pushBytes(buf)
	s.sess.bucket.Add(-6)

	if err := s.sess.Close(); err != nil {
		t.Fatal("session close failed:", err)
	}

	s.bufferLock.Lock()
	buffered := s.bufferRing.len()
	s.bufferLock.Unlock()
	if buffered != 0 {
		t.Fatalf("session close left %d buffers", buffered)
	}
	if s.sess.streams.Size() != 0 {
		t.Fatalf("session close left %d streams", s.sess.streams.Size())
	}
	if got := s.sess.bucket.Load(); got != int32(s.sess.config.MaxReceiveBuffer) {
		t.Fatalf("receive bucket = %d; want %d", got, s.sess.config.MaxReceiveBuffer)
	}
}

func TestSessionCloseDrainsPendingWriteRequests(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true
	conn, peer := net.Pipe()
	defer peer.Close()

	sess := newSession(cfg, conn, true)
	for range 32 {
		frame := newFrame(byte(cfg.Version), cmdPSH, 1)
		frame.data = make([]byte, cfg.MaxFrameSize)
		sess.shaper <- writeRequest{
			class:  CLSDATA,
			frame:  frame,
			result: make(chan writeResult, 1),
		}
	}

	if err := sess.Close(); err != nil {
		t.Fatal("session close failed:", err)
	}
	if got := len(sess.shaper); got != 0 {
		t.Fatalf("session close left %d requests in shaper channel", got)
	}
	if got := sess.sq.Len(); got != 0 {
		t.Fatalf("session close left %d requests in shaper queue", got)
	}
}

type delayedWriteErrorConn struct {
	net.Conn
	started chan struct{}
	release <-chan struct{}
	err     error
}

func (c *delayedWriteErrorConn) Write([]byte) (int, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	<-c.release
	return 0, c.err
}

type shortWriteConn struct {
	net.Conn
	writeN int
}

func (c *shortWriteConn) Write(p []byte) (int, error) {
	if c.writeN < 0 {
		return 0, nil
	}
	if c.writeN > len(p) {
		return len(p), nil
	}
	return c.writeN, nil
}

type shortWriteBuffersConn struct {
	net.Conn
	writeN     int
	writeErr   error
	writeCalls atomic.Int32
}

func (c *shortWriteBuffersConn) WriteBuffers(v [][]byte) (int, error) {
	c.writeCalls.Add(1)
	total := 0
	for _, b := range v {
		total += len(b)
	}
	if c.writeN > total {
		return total, c.writeErr
	}
	if c.writeN < 0 {
		return 0, c.writeErr
	}
	return c.writeN, c.writeErr
}

func TestSocketWriteErrorDrainsPendingWriteRequests(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true
	conn, peer := net.Pipe()
	defer peer.Close()

	writeErr := errors.New("write failed")
	release := make(chan struct{})
	wrapped := &delayedWriteErrorConn{
		Conn:    conn,
		started: make(chan struct{}, 1),
		release: release,
		err:     writeErr,
	}
	sess := newSession(cfg, wrapped, true)
	sess.shaper <- writeRequest{
		frame:  newFrame(byte(cfg.Version), cmdPSH, 1),
		result: make(chan writeResult, 1),
	}
	select {
	case <-wrapped.started:
	case <-time.After(time.Second):
		t.Fatal("sendLoop did not start writing")
	}

	for range 32 {
		frame := newFrame(byte(cfg.Version), cmdPSH, 1)
		frame.data = make([]byte, cfg.MaxFrameSize)
		sess.shaper <- writeRequest{
			class:  CLSDATA,
			frame:  frame,
			result: make(chan writeResult, 1),
		}
	}
	close(release)

	select {
	case <-sess.shaperDone:
	case <-time.After(time.Second):
		t.Fatal("shaperLoop did not stop after the socket write error")
	}
	if got := len(sess.shaper); got != 0 {
		t.Fatalf("socket write error left %d requests in shaper channel", got)
	}
	if got := sess.sq.Len(); got != 0 {
		t.Fatalf("socket write error left %d requests in shaper queue", got)
	}
	if err := sess.Close(); err != nil {
		t.Fatal("session close failed:", err)
	}
}

func TestWriteFrameInternalShortWriteReturnsError(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true
	conn, peer := net.Pipe()
	defer peer.Close()

	wrapped := &shortWriteConn{Conn: conn, writeN: headerSize + 1}
	sess := newSession(cfg, wrapped, true)
	defer sess.Close()

	frame := newFrame(byte(cfg.Version), cmdPSH, 1)
	frame.data = []byte("payload")
	n, err := writeFrameInternal[struct{}](sess, frame, nil, nil, CLSDATA)
	if err != io.ErrShortWrite {
		t.Fatalf("writeFrameInternal error = %v; want %v", err, io.ErrShortWrite)
	}
	if n < 0 || n > len(frame.data) {
		t.Fatalf("writeFrameInternal n = %d; want within [0,%d]", n, len(frame.data))
	}

	select {
	case <-sess.writeDone:
	case <-time.After(time.Second):
		t.Fatal("short write did not notify socket write error")
	}
}

func TestWriteFrameInternalShortWriteFromWriteBuffersReturnsError(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true
	conn, peer := net.Pipe()
	defer peer.Close()

	wrapped := &shortWriteBuffersConn{
		Conn:   conn,
		writeN: headerSize + 1, // only one payload byte reported written
	}
	sess := newSession(cfg, wrapped, true)
	defer sess.Close()

	frame := newFrame(byte(cfg.Version), cmdPSH, 1)
	frame.data = []byte("payload")
	n, err := writeFrameInternal[struct{}](sess, frame, nil, nil, CLSDATA)
	if err != io.ErrShortWrite {
		t.Fatalf("writeFrameInternal error = %v; want %v", err, io.ErrShortWrite)
	}
	if n < 0 || n > len(frame.data) {
		t.Fatalf("writeFrameInternal n = %d; want within [0,%d]", n, len(frame.data))
	}
	if calls := wrapped.writeCalls.Load(); calls == 0 {
		t.Fatal("WriteBuffers was not used")
	}

	select {
	case <-sess.writeDone:
	case <-time.After(time.Second):
		t.Fatal("short WriteBuffers did not notify socket write error")
	}
}

func TestWriteFrameInternalWriteBuffersErrorPreserved(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true
	conn, peer := net.Pipe()
	defer peer.Close()

	wantErr := errors.New("synthetic writebuffers failure")
	wrapped := &shortWriteBuffersConn{
		Conn:     conn,
		writeN:   headerSize + 1,
		writeErr: wantErr,
	}
	sess := newSession(cfg, wrapped, true)
	defer sess.Close()

	frame := newFrame(byte(cfg.Version), cmdPSH, 1)
	frame.data = []byte("payload")
	if _, err := writeFrameInternal[struct{}](sess, frame, nil, nil, CLSDATA); err != wantErr {
		t.Fatalf("writeFrameInternal error = %v; want %v", err, wantErr)
	}
}

// stopTimer stops the supplied timer and drains its channel if needed.
func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func newUnitTestStream() *Stream {
	cfg := DefaultConfig()
	sess := &Session{
		config:       cfg,
		streams:      xsync.NewMap[uint32, *stream](),
		readDone:     make(chan struct{}),
		writeDone:    make(chan struct{}),
		bucketNotify: make(chan struct{}, 1),
		activeCall:   libsync.NewQuit(),
	}
	stream := newStream(1, cfg.MaxFrameSize, sess)
	sess.streams.Store(stream.id, stream)
	return &Stream{stream: stream}
}

func TestStreamWaitReadTimeout(t *testing.T) {
	s := newUnitTestStream()
	s.readDeadline.Set(time.Now().Add(20 * time.Millisecond))
	if err := s.waitRead(); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
}

func TestStreamWaitReadFinWithBufferedData(t *testing.T) {
	s := newUnitTestStream()
	buf := []byte("abc")
	s.pushBytes(&buf)

	s.fin()
	if err := s.waitRead(); err != nil {
		t.Fatalf("expected nil after fin with buffered data, got %v", err)
	}

	readBuf := make([]byte, 3)
	n, err := s.tryReadV1(readBuf)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 bytes, got %d", n)
	}
	if !bytes.Equal(readBuf, []byte("abc")) {
		t.Fatalf("read mismatch: %q", readBuf)
	}
}

func TestStreamWaitReadHalfCloseWithBufferedData(t *testing.T) {
	s := newUnitTestStream()
	buf := []byte("abc")
	s.pushBytes(&buf)

	s.fin()
	if !s.isWriteClosed.Swap(true) {
		close(s.writeDone)
	}
	s.tryHalfCloseCleanup()

	if err := s.waitRead(); err != nil {
		t.Fatalf("expected nil for buffered half-close stream, got %v", err)
	}
}

func TestStreamWaitReadHalfCloseDrainedEOF(t *testing.T) {
	s := newUnitTestStream()
	s.fin()
	if !s.isWriteClosed.Swap(true) {
		close(s.writeDone)
	}
	s.tryHalfCloseCleanup()

	if err := s.waitRead(); err != io.EOF {
		t.Fatalf("expected io.EOF for drained half-close stream, got %v", err)
	}
}

func TestStreamRecycleTokens(t *testing.T) {
	s := newUnitTestStream()
	b1 := []byte("hello")
	b2 := []byte("world!")
	s.pushBytes(&b1)
	s.pushBytes(&b2)

	n := s.recycleTokens()
	if n != len(b1)+len(b2) {
		t.Fatalf("unexpected recycled bytes: %d", n)
	}
	if s.bufferRing.len() != 0 {
		t.Fatalf("expected empty buffer ring, got %d", s.bufferRing.len())
	}
}

func TestStreamRecycleTokensShrinksBufferRing(t *testing.T) {
	s := newUnitTestStream()
	for i := range defaultBufferRingCapacity * 2 {
		buf := malloc(1)
		(*buf)[0] = byte(i)
		s.pushBytes(buf)
	}
	if len(s.bufferRing.bufs) <= defaultBufferRingCapacity {
		t.Fatal("expected buffer ring to grow")
	}

	if n := s.recycleTokens(); n != defaultBufferRingCapacity*2 {
		t.Fatalf("recycled %d bytes; want %d", n, defaultBufferRingCapacity*2)
	}
	if cap := len(s.bufferRing.bufs); cap != defaultBufferRingCapacity {
		t.Fatalf("buffer ring capacity = %d; want %d", cap, defaultBufferRingCapacity)
	}
}

func TestStreamUpdateNotifiesWriter(t *testing.T) {
	s := newUnitTestStream()
	s.update(7, 9)

	if got := s.peerConsumed.Load(); got != 7 {
		t.Fatalf("peerConsumed mismatch: %d", got)
	}
	if got := atomic.LoadUint32(&s.peerWindow); got != 9 {
		t.Fatalf("peerWindow mismatch: %d", got)
	}

	select {
	case <-s.chUpdate:
		// ok
	default:
		t.Fatal("expected chUpdate notification")
	}
}

func TestStreamSetDeadlineWakesUp(t *testing.T) {
	s := newUnitTestStream()
	if err := s.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("SetDeadline failed: %v", err)
	}

	select {
	case <-s.chReaderWakeup:
		// ok
	default:
		t.Fatal("expected reader wakeup")
	}

	select {
	case <-s.chWriterWakeup:
		// ok
	default:
		t.Fatal("expected writer wakeup")
	}
}

func TestStreamWaitReadClosed(t *testing.T) {
	s := newUnitTestStream()
	s.forcedClose.Store(true)
	close(s.done)
	if err := s.waitRead(); err != io.ErrClosedPipe {
		t.Fatalf("expected io.ErrClosedPipe, got %v", err)
	}
}

func TestSendWindowUpdateTimeout(t *testing.T) {
	cfg := DefaultConfig()
	sess := &Session{
		config:       cfg,
		streams:      xsync.NewMap[uint32, *stream](),
		readDone:     make(chan struct{}),
		writeDone:    make(chan struct{}),
		bucketNotify: make(chan struct{}, 1),
		shaper:       nil,
		done:         make(chan struct{}),
		activeCall:   libsync.NewQuit(),
	}
	st := newStream(1, cfg.MaxFrameSize, sess)
	st.readDeadline.Set(time.Now().Add(-time.Second))

	if err := st.sendWindowUpdate(1); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
}

func TestStopTimer(t *testing.T) {
	stopTimer(nil)

	timer := time.NewTimer(time.Nanosecond)
	<-timer.C
	stopTimer(timer)

	active := time.NewTimer(time.Second)
	stopTimer(active)
}

func TestNewBufferRingMinCapacity(t *testing.T) {
	r := newBufferRing(0)
	if len(r.bufs) != 1 {
		t.Fatalf("expected capacity 1, got %d", len(r.bufs))
	}
}

func newUnitTestStreamV2() *stream {
	cfg := DefaultConfig()
	cfg.Version = 2
	sess := &Session{
		config:       cfg,
		streams:      xsync.NewMap[uint32, *stream](),
		readDone:     make(chan struct{}),
		writeDone:    make(chan struct{}),
		bucketNotify: make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
	st := newStream(1, cfg.MaxFrameSize, sess)
	sess.streams.Store(st.id, st)
	return st
}

func TestWriteV2ClosedPipe(t *testing.T) {
	s := newUnitTestStreamV2()
	close(s.writeDone)

	if _, err := s.writeV2([]byte("x")); err != io.ErrClosedPipe {
		t.Fatalf("expected io.ErrClosedPipe, got %v", err)
	}
}

func TestWriteV2ConsumedError(t *testing.T) {
	s := newUnitTestStreamV2()
	s.peerConsumed.Store(10)
	s.numWritten.Store(0)
	atomic.StoreUint32(&s.peerWindow, 0)

	if _, err := s.writeV2([]byte("x")); err != ErrConsumed {
		t.Fatalf("expected ErrConsumed, got %v", err)
	}
}

func TestWriteV2TimeoutWhenWindowZero(t *testing.T) {
	s := newUnitTestStreamV2()
	atomic.StoreUint32(&s.peerWindow, 0)
	s.writeDeadline.Set(time.Now().Add(-time.Second))

	if _, err := s.writeV2([]byte("data")); err != ErrTimeout {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
}

func TestWriteV2CounterWraparound(t *testing.T) {
	config := DefaultConfig()
	config.Version = 2
	clientConn, serverConn := net.Pipe()
	clientSession, err := Client(clientConn, config)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()
	serverSession, err := Server(serverConn, config)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()

	clientStream, err := clientSession.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	serverStream, err := serverSession.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}

	const transferSize = 512 << 10
	// Model an existing transfer just below 4 GiB, then send through the wrap.
	start := ^uint32(0) - 1023
	clientStream.numWritten.Store(start)
	clientStream.peerConsumed.Store(start)
	atomic.StoreUint32(&serverStream.numRead, start)

	payload := bytes.Repeat([]byte{0x5a}, transferSize)
	writeDone := make(chan error, 1)
	go func() {
		n, err := clientStream.Write(payload)
		if err == nil && n != len(payload) {
			err = io.ErrShortWrite
		}
		writeDone <- err
	}()

	received := make([]byte, len(payload))
	if _, err := io.ReadFull(serverStream, received); err != nil {
		t.Fatal("read across counter wraparound:", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatal("write across counter wraparound:", err)
	}
	if !bytes.Equal(received, payload) {
		t.Fatal("payload changed across counter wraparound")
	}

	want := start + uint32(transferSize)
	if want >= start {
		t.Fatal("test transfer did not cross the uint32 boundary")
	}
	if got := clientStream.numWritten.Load(); got != want {
		t.Fatalf("numWritten = %d; want %d", got, want)
	}

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if got := clientStream.peerConsumed.Load(); got == want {
			break
		}
		select {
		case <-clientStream.chUpdate:
		case <-timer.C:
			t.Fatalf("peerConsumed = %d; want %d", clientStream.peerConsumed.Load(), want)
		}
	}
}

type gateWriteConn struct {
	net.Conn
	mu        sync.Mutex
	gate      chan struct{}
	started   chan struct{}
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newGateWriteConn(c net.Conn) *gateWriteConn {
	return &gateWriteConn{
		Conn:     c,
		closedCh: make(chan struct{}),
	}
}

func (c *gateWriteConn) BlockWrites() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate = make(chan struct{})
	c.started = make(chan struct{}, 1)
	return c.started
}

func (c *gateWriteConn) UnblockWrites() {
	c.mu.Lock()
	gate := c.gate
	c.gate = nil
	c.mu.Unlock()
	if gate != nil {
		close(gate)
	}
}

func (c *gateWriteConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	gate := c.gate
	started := c.started
	c.mu.Unlock()

	if gate != nil {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-c.closedCh:
			return 0, io.ErrClosedPipe
		}
	}
	return c.Conn.Write(p)
}

func (c *gateWriteConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closedCh)
	})
	return c.Conn.Close()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newSessionPairWithConn(t *testing.T, cfg *Config, clientConn, serverConn net.Conn, unblock func(), wg *sync.WaitGroup) (*Session, *Session) {
	t.Helper()
	cfg.KeepAliveDisabled = true
	clientSess, err := Client(clientConn, cfg)
	must(t, err)
	serverSess, err := Server(serverConn, cfg)
	must(t, err)
	t.Cleanup(func() {
		if unblock != nil {
			unblock()
		}
		clientSess.Close()
		serverSess.Close()
		wg.Wait()
	})
	return clientSess, serverSess
}

func newGatedSessionPairWithConfig(t *testing.T, cfg *Config, wg *sync.WaitGroup) (*Session, *Session, *gateWriteConn) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	gate := newGateWriteConn(clientConn)
	clientSess, serverSess := newSessionPairWithConn(t, cfg, gate, serverConn, gate.UnblockWrites, wg)
	return clientSess, serverSess, gate
}

func newGatedSessionPair(t *testing.T, version int, wg *sync.WaitGroup) (*Session, *Session, *gateWriteConn) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Version = version
	return newGatedSessionPairWithConfig(t, cfg, wg)
}

func openStreamPair(t *testing.T, clientSess, serverSess *Session) (*Stream, *Stream) {
	t.Helper()
	cs, err := clientSess.OpenStream()
	must(t, err)
	ss, err := serverSess.AcceptStream()
	must(t, err)
	t.Cleanup(func() { runtime.KeepAlive(cs); runtime.KeepAlive(ss) })
	return cs, ss
}

func openDrainedStream(t *testing.T, clientSess, serverSess *Session, wg *sync.WaitGroup) *Stream {
	t.Helper()
	cs, ss := openStreamPair(t, clientSess, serverSess)
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = io.Copy(io.Discard, ss) }()
	return cs
}

func newMinimalTestSession(shaper chan writeRequest) *Session {
	return &Session{config: DefaultConfig(), done: make(chan struct{}), writeDone: make(chan struct{}), writeSlots: make(chan struct{}, 1), shaper: shaper, activeCall: libsync.NewQuit()}
}

func goErr(wg *sync.WaitGroup, fn func() error) <-chan error {
	ch := make(chan error, 1)
	wg.Add(1)
	go func() { defer wg.Done(); ch <- fn() }()
	return ch
}

func goWrite(wg *sync.WaitGroup, s *Stream, p []byte) <-chan error {
	return goErr(wg, func() error { _, err := s.Write(p); return err })
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func assertRecvErr(t *testing.T, ch <-chan error, timeout time.Duration, want error, desc string) {
	t.Helper()
	select {
	case err := <-ch:
		if err != want {
			t.Fatalf("%s = %v; want %v", desc, err, want)
		}
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertStreamTransfer(t *testing.T, writer, reader *Stream, payload []byte) {
	t.Helper()
	if n, err := writer.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v); want (%d, nil)", n, err, len(payload))
	}
	got := make([]byte, len(payload))
	_, err := io.ReadFull(reader, got)
	must(t, err)
	if !bytes.Equal(got, payload) {
		t.Fatalf("received %q; want %q", got, payload)
	}
}

func hasBufferedData(s *Stream) bool {
	s.bufferLock.Lock()
	defer s.bufferLock.Unlock()
	return s.bufferRing.len() > 0
}

type gateLatch struct {
	hit, open         chan struct{}
	hitOnce, openOnce sync.Once
}

func newGateLatch() *gateLatch {
	return &gateLatch{hit: make(chan struct{}), open: make(chan struct{})}
}

func (l *gateLatch) wait() {
	l.hitOnce.Do(func() { close(l.hit) })
	<-l.open
}

func (l *gateLatch) release() { l.openOnce.Do(func() { close(l.open) }) }

type cmdGateConn struct {
	net.Conn
	finErr error
	pshN   atomic.Int32
	onPSH  func(n int)
}

func (c *cmdGateConn) Write(p []byte) (int, error) {
	if len(p) >= 2 && p[1] == cmdFIN && c.finErr != nil {
		return 0, c.finErr
	}
	if len(p) >= 2 && p[1] == cmdPSH && c.onPSH != nil {
		c.onPSH(int(c.pshN.Add(1)))
	}
	return c.Conn.Write(p)
}

type gateVectorConn struct {
	net.Conn
	latch *gateLatch
}

func (c *gateVectorConn) WriteBuffers(parts [][]byte) (int, error) {
	if len(parts) > 0 && len(parts[0]) >= 2 && parts[0][1] == cmdPSH {
		c.latch.wait()
	}
	return c.Conn.Write(bytes.Join(parts, nil))
}

func TestStreamCloseUnblocksWrite(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, half := range []bool{false, true} {
			op := "Close"
			if half {
				op = "CloseWrite"
			}
			t.Run(fmt.Sprintf("v%d/%s", version, op), func(t *testing.T) {
				var wg sync.WaitGroup
				clientSess, serverSess, gate := newGatedSessionPair(t, version, &wg)
				cs, ss := openStreamPair(t, clientSess, serverSess)

				started := gate.BlockWrites()
				writeErrCh := goWrite(&wg, cs, []byte("blocked payload"))
				waitSignal(t, started, "sendLoop blocked Write")

				closeOp, sigCh := cs.Close, cs.GetDieCh()
				if half {
					closeOp, sigCh = cs.CloseWrite, cs.writeDone
				}
				closeErrCh := goErr(&wg, closeOp)
				waitSignal(t, sigCh, op+" signal")

				assertRecvErr(t, writeErrCh, 500*time.Millisecond, io.ErrClosedPipe, "Stream.Write")
				if clientSess.IsClosed() {
					t.Fatal("client session unexpectedly closed")
				}
				gate.UnblockWrites()
				assertRecvErr(t, closeErrCh, time.Second, nil, op)
				if half {
					assertStreamTransfer(t, ss, cs, []byte("still readable"))
					return
				}
				cs2, ss2 := openStreamPair(t, clientSess, serverSess)
				assertStreamTransfer(t, cs2, ss2, []byte("session still healthy"))
				assertStreamTransfer(t, ss2, cs2, []byte("ack"))
			})
		}
	}
}

func TestStreamCloseUnblocksWriteWhenShaperFull(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, version, &wg)
			cs, _ := openStreamPair(t, clientSess, serverSess)

			nopReq := func() writeRequest {
				return writeRequest{class: CLSDATA, frame: newFrame(byte(version), cmdNOP, 0), seq: clientSess.requestID.Add(1), result: make(chan writeResult, 1)}
			}
			started := gate.BlockWrites()
			clientSess.shaper <- nopReq()
			waitSignal(t, started, "sendLoop blocked on initial NOP")

			for range maxShaperSize {
				clientSess.shaper <- nopReq()
			}
			waitFor(t, "shaper queue full", func() bool { return clientSess.sq.Len() >= maxShaperSize })
			for range cap(clientSess.shaper) {
				clientSess.shaper <- nopReq()
			}
			if clientSess.sq.Len() < maxShaperSize || len(clientSess.shaper) != cap(clientSess.shaper) {
				t.Fatalf("shaper not full: sq.Len()=%d, len(shaper)=%d/%d", clientSess.sq.Len(), len(clientSess.shaper), cap(clientSess.shaper))
			}

			payload1 := []byte("writer-1")
			write1ErrCh := goWrite(&wg, cs, payload1)
			waitFor(t, "writer 1 enter writeFrameEnqueued", func() bool { return cs.numWritten.Load() >= uint32(len(payload1)) })
			time.Sleep(15 * time.Millisecond)

			var write2ErrCh <-chan error
			if version == 2 {
				write2ErrCh = goWrite(&wg, cs, []byte("writer-2"))
				time.Sleep(20 * time.Millisecond)
			}
			if len(write1ErrCh) != 0 || (write2ErrCh != nil && len(write2ErrCh) != 0) {
				t.Fatal("writer returned early before Stream.Close")
			}

			closeErrCh := goErr(&wg, cs.Close)
			waitSignal(t, cs.GetDieCh(), "stream done")
			assertRecvErr(t, write1ErrCh, 500*time.Millisecond, io.ErrClosedPipe, "writer 1")
			if write2ErrCh != nil {
				assertRecvErr(t, write2ErrCh, 500*time.Millisecond, io.ErrClosedPipe, "writer 2")
			}
			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}
			gate.UnblockWrites()
			assertRecvErr(t, closeErrCh, 2*time.Second, nil, "Stream.Close")
		})
	}
}

func TestStreamCloseUnblocksV2SendWindowUpdate(t *testing.T) {
	for _, tc := range []struct {
		name               string
		writeTo, halfClose bool
	}{{"Read", false, false}, {"WriteTo", true, false}, {"AfterNormalHalfClose", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, 2, &wg)
			cs, ss := openStreamPair(t, clientSess, serverSess)

			payload := []byte("queued payload triggering v2 window update")
			if n, err := ss.Write(payload); err != nil || n != len(payload) {
				t.Fatalf("server write = (%d, %v); want (%d, nil)", n, err, len(payload))
			}
			if tc.halfClose {
				must(t, ss.CloseWrite())
				waitSignal(t, cs.readDone, "peer FIN")
				must(t, cs.CloseWrite())
				waitSignal(t, cs.GetDieCh(), "half-close done")
			} else {
				waitFor(t, "payload buffered", func() bool { return hasBufferedData(cs) })
			}

			started := gate.BlockWrites()
			readErrCh := goErr(&wg, func() error {
				if tc.writeTo {
					_, err := cs.WriteTo(io.Discard)
					return err
				}
				_, err := cs.Read(make([]byte, len(payload)))
				return err
			})
			waitSignal(t, started, tc.name+" blocked in sendWindowUpdate")

			if tc.halfClose {
				if err := cs.Close(); err != io.ErrClosedPipe {
					t.Fatalf("Close after half-close = %v; want %v", err, io.ErrClosedPipe)
				}
				assertRecvErr(t, readErrCh, 500*time.Millisecond, io.ErrClosedPipe, "Read")
				return
			}

			closeErrCh := goErr(&wg, cs.Close)
			waitSignal(t, cs.GetDieCh(), "stream done")
			assertRecvErr(t, readErrCh, 500*time.Millisecond, io.ErrClosedPipe, tc.name)
			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}
			gate.UnblockWrites()
			assertRecvErr(t, closeErrCh, time.Second, nil, "Stream.Close")
		})
	}
}

func TestWriteFrameInternalCancelPrecedenceOverDeadline(t *testing.T) {
	frame := newFrame(1, cmdPSH, 1)
	frame.data = []byte("payload")
	cancel, deadline := make(chan struct{}), make(chan struct{})
	close(cancel)
	close(deadline)
	sess := newMinimalTestSession(nil)
	sess.writeSlots <- struct{}{}
	req := writeRequest{class: CLSDATA, frame: frame, result: make(chan writeResult, 1)}

	t.Run("entry", func(t *testing.T) {
		for range 100 {
			if _, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA); err != io.ErrClosedPipe {
				t.Fatalf("writeFrameInternal = %v; want %v", err, io.ErrClosedPipe)
			}
		}
	})
	t.Run("sendWriteRequest", func(t *testing.T) {
		for range 100 {
			if err := sendWriteRequest(sess, req, deadline, cancel); err != io.ErrClosedPipe {
				t.Fatalf("sendWriteRequest = %v; want %v", err, io.ErrClosedPipe)
			}
		}
	})
	t.Run("postEnqueue", func(t *testing.T) {
		for range 50 {
			shaper := make(chan writeRequest)
			s := newMinimalTestSession(shaper)
			c, d := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() { _, err := writeFrameInternal(s, frame, d, c, CLSDATA); done <- err }()
			r := <-shaper
			close(c)
			close(d)
			if err := <-done; err != io.ErrClosedPipe {
				t.Fatalf("post-enqueue = %v; want %v", err, io.ErrClosedPipe)
			}
			s.releaseWritePayload(&r)
			r.result <- writeResult{n: len(frame.data)}
		}
	})
}

func TestSendWindowUpdatePreservesSessionWriteErrClosedPipe(t *testing.T) {
	t.Run("openStream", func(t *testing.T) {
		st := newUnitTestStreamV2()
		st.sess.activeCall = libsync.NewQuit()
		st.sess.writeErr = io.ErrClosedPipe
		st.sess.writeClosed.Store(true)
		close(st.sess.writeDone)
		if err := st.sendWindowUpdate(1); err != io.ErrClosedPipe {
			t.Fatalf("sendWindowUpdate = %v; want %v", err, io.ErrClosedPipe)
		}
	})

	t.Run("halfCloseRaceWithSessionWriteErr", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{{"closedPipe", io.ErrClosedPipe}, {"customErr", errors.New("broken pipe")}} {
			t.Run(tc.name, func(t *testing.T) {
				st := newUnitTestStreamV2()
				st.sess.activeCall = libsync.NewQuit()
				st.sess.shaper = make(chan writeRequest)
				buf := malloc(4)
				copy(*buf, "data")
				st.pushBytes(buf)

				errCh := make(chan error, 1)
				go func() { errCh <- st.sendWindowUpdate(1) }()

				req := <-st.sess.shaper
				st.fin()
				st.isWriteClosed.Store(true)
				close(st.writeDone)
				st.sess.writeErr = tc.err
				st.sess.writeClosed.Store(true)
				close(st.sess.writeDone)
				st.tryHalfCloseCleanup()

				if err := <-errCh; err != tc.err {
					t.Fatalf("sendWindowUpdate = %v; want %v", err, tc.err)
				}
				req.result <- writeResult{err: tc.err}
			})
		}
	})
}

func TestStreamCloseDoesNotRetainWriteBufferWhenQueued(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, half := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/CloseWrite=%v", version, half), func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Version = version
				c, p := net.Pipe()
				latch := newGateLatch()
				var wg sync.WaitGroup
				client, server := newSessionPairWithConn(t, cfg, &cmdGateConn{Conn: c, onPSH: func(int) { latch.wait() }}, p, latch.release, &wg)
				a, _ := openStreamPair(t, client, server)
				b, peerB := openStreamPair(t, client, server)

				first := goWrite(&wg, a, []byte("hold"))
				waitSignal(t, latch.hit, "first write start")

				buf := []byte("ORIGINAL")
				done := goWrite(&wg, b, buf)
				waitFor(t, "second write queued", func() bool { return client.sq.Len() > 0 })

				closeOp := b.Close
				if half {
					closeOp = b.CloseWrite
				}
				closed := goErr(&wg, closeOp)
				assertRecvErr(t, done, 500*time.Millisecond, io.ErrClosedPipe, "queued Write")
				copy(buf, "REPLACED")

				latch.release()
				assertRecvErr(t, first, time.Second, nil, "first Write")
				assertRecvErr(t, closed, time.Second, nil, "Close/CloseWrite")

				must(t, peerB.SetReadDeadline(time.Now().Add(time.Second)))
				got, err := io.ReadAll(peerB)
				must(t, err)
				if len(got) != 0 && string(got) != "ORIGINAL" {
					t.Fatalf("peer subsequently read %q; want empty or ORIGINAL", got)
				}
			})
		}
	}
}

func TestStreamCloseDoesNotRetainWriteBufferInFlightWriteBuffers(t *testing.T) {
	c, p := net.Pipe()
	latch := newGateLatch()
	var wg sync.WaitGroup
	client, server := newSessionPairWithConn(t, DefaultConfig(), &gateVectorConn{Conn: c, latch: latch}, p, latch.release, &wg)
	a, b := openStreamPair(t, client, server)

	data := []byte("ORIGINAL")
	done := goWrite(&wg, a, data)
	waitSignal(t, latch.hit, "WriteBuffers start")

	closed := goErr(&wg, a.Close)
	assertRecvErr(t, done, time.Second, io.ErrClosedPipe, "Write")
	copy(data, "REPLACED")
	latch.release()
	assertRecvErr(t, closed, time.Second, nil, "Close")

	must(t, b.SetReadDeadline(time.Now().Add(time.Second)))
	got, err := io.ReadAll(b)
	must(t, err)
	if string(got) != "ORIGINAL" {
		t.Fatalf("in-flight WriteBuffers sent %q; want %q", got, "ORIGINAL")
	}
}

func TestHalfCloseV2ReadPreservesSessionWriteError(t *testing.T) {
	failure := errors.New("FIN failed")
	cfg := DefaultConfig()
	cfg.Version = 2
	c, p := net.Pipe()
	var wg sync.WaitGroup
	client, server := newSessionPairWithConn(t, cfg, &cmdGateConn{Conn: c, finErr: failure}, p, nil, &wg)
	a, b := openStreamPair(t, client, server)

	_, err := b.Write([]byte("data"))
	must(t, err)
	must(t, b.CloseWrite())
	<-a.readDone
	if err := a.CloseWrite(); err != failure {
		t.Fatalf("CloseWrite = %v; want %v", err, failure)
	}
	<-client.writeDone

	if n, err := a.Read(make([]byte, 4)); n != 4 || err != failure {
		t.Fatalf("Read after failed FIN = (%d, %v); want (4, %v)", n, err, failure)
	}
}

func TestStalledWritesBoundRetainedPayloadMemory(t *testing.T) {
	const frameSize, writers = 32768, 512
	cfg := DefaultConfig()
	cfg.Version, cfg.MaxFrameSize = 1, frameSize
	cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = 256<<10, 256<<10

	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPairWithConfig(t, cfg, &wg)
	cs := openDrainedStream(t, clientSess, serverSess, &wg)

	started := gate.BlockWrites()
	sharedBuf := bytes.Repeat([]byte("ORIGINAL"), frameSize/len("ORIGINAL"))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)

	writeErrs := make([]<-chan error, writers)
	for i := range writers {
		writeErrs[i] = goWrite(&wg, cs, sharedBuf)
	}

	waitSignal(t, started, "sendLoop blocked Write")
	waitFor(t, "all writers enter writeFrameEnqueued", func() bool { return cs.numWritten.Load() == uint32(writers*frameSize) })
	time.Sleep(10 * time.Millisecond)

	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > 4<<20 {
		t.Fatalf("stalled writes retained %d bytes above baseline; want <= %d", after.HeapAlloc-before.HeapAlloc, 4<<20)
	}

	closeErrCh := goErr(&wg, cs.Close)
	waitSignal(t, cs.GetDieCh(), "stream done")
	for i := range writers {
		assertRecvErr(t, writeErrs[i], 2*time.Second, io.ErrClosedPipe, fmt.Sprintf("writer %d", i))
	}
	for i := range sharedBuf {
		sharedBuf[i] = 'X'
	}

	gate.UnblockWrites()
	assertRecvErr(t, closeErrCh, 2*time.Second, nil, "Stream.Close")

	cs2, ss2 := openStreamPair(t, clientSess, serverSess)
	assertStreamTransfer(t, cs2, ss2, []byte("session healthy after stalled stream close"))
}

func TestStalledDataWritesPreserveControlFrameProgress(t *testing.T) {
	const frameSize, numDataStrm = 32768, 16
	cfg := DefaultConfig()
	cfg.Version, cfg.MaxFrameSize = 2, frameSize
	cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = 128<<10, 128<<10

	clientConn, serverConn := net.Pipe()
	g1, g5 := newGateLatch(), newGateLatch()
	gates := map[int]*gateLatch{1: g1, 5: g5}
	gate := &cmdGateConn{Conn: clientConn, onPSH: func(n int) {
		if l := gates[n]; l != nil {
			l.wait()
		}
	}}

	var wg sync.WaitGroup
	clientSess, serverSess := newSessionPairWithConn(t, cfg, gate, serverConn, func() { g1.release(); g5.release() }, &wg)
	if cap(clientSess.writeSlots) != 4 {
		t.Fatalf("cap(writeSlots) = %d; want 4", cap(clientSess.writeSlots))
	}

	dataStreams := make([]*Stream, numDataStrm)
	for i := range numDataStrm {
		dataStreams[i] = openDrainedStream(t, clientSess, serverSess, &wg)
	}

	readerClient, readerServer := openStreamPair(t, clientSess, serverSess)
	readerMsg := []byte("trigger-v2-upd")
	_, err := readerServer.Write(readerMsg)
	must(t, err)
	waitFor(t, "readerClient buffer", func() bool { return hasBufferedData(readerClient) })

	shared32KiB := bytes.Repeat([]byte("D"), frameSize)
	dataWriteErrs := make([]<-chan error, numDataStrm)
	var completedWrites atomic.Int32
	startDataWriter := func(idx int) {
		s := dataStreams[idx]
		dataWriteErrs[idx] = goErr(&wg, func() error {
			_, err := s.Write(shared32KiB)
			completedWrites.Add(1)
			return err
		})
	}

	last := numDataStrm - 1
	for i := range last {
		startDataWriter(i)
	}
	waitSignal(t, g1.hit, "1st cmdPSH")
	for i := range last {
		waitFor(t, "initial stream enter writeV2", func() bool { return dataStreams[i].numWritten.Load() >= frameSize })
	}
	time.Sleep(10 * time.Millisecond)
	startDataWriter(last)
	waitFor(t, "last stream enter writeV2", func() bool { return dataStreams[last].numWritten.Load() >= frameSize })
	time.Sleep(10 * time.Millisecond)

	sqBeforeCtrl := clientSess.sq.Len()
	openErrCh := goErr(&wg, func() error { _, err := clientSess.OpenStream(); return err })
	acceptErrCh := goErr(&wg, func() error { _, err := serverSess.AcceptStream(); return err })
	gotRead := make([]byte, len(readerMsg))
	readErrCh := goErr(&wg, func() error { _, err := io.ReadFull(readerClient, gotRead); return err })
	waitFor(t, "control frames queued", func() bool { return clientSess.sq.Len() >= sqBeforeCtrl+2 })

	g1.release()
	assertRecvErr(t, openErrCh, 500*time.Millisecond, nil, "OpenStream")
	assertRecvErr(t, acceptErrCh, 500*time.Millisecond, nil, "AcceptStream")
	assertRecvErr(t, readErrCh, 500*time.Millisecond, nil, "readerClient.Read")
	if !bytes.Equal(gotRead, readerMsg) {
		t.Fatalf("read %q; want %q", gotRead, readerMsg)
	}
	waitSignal(t, g5.hit, "5th cmdPSH")
	if blocked := numDataStrm - int(completedWrites.Load()); blocked < 12 {
		t.Fatalf("blocked data writes = %d; want >= 12", blocked)
	}

	closeLastErrCh := goErr(&wg, dataStreams[last].Close)
	assertRecvErr(t, dataWriteErrs[last], 500*time.Millisecond, io.ErrClosedPipe, "slot-blocked Write")
	g5.release()
	assertRecvErr(t, closeLastErrCh, 2*time.Second, nil, "last stream Close")
	for i := range last {
		assertRecvErr(t, dataWriteErrs[i], 2*time.Second, nil, fmt.Sprintf("dataStreams[%d].Write", i))
	}
}

func TestWriteFrameInternalResultAndCancelRace(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	payload := []byte("payload")

	for _, tc := range []struct {
		name                     string
		resultFirst, useDeadline bool
		res                      writeResult
		wantN                    int
		wantErr                  error
	}{
		{"resultFirst", true, false, writeResult{n: len(payload)}, len(payload), io.ErrClosedPipe},
		{"cancelFirst", false, false, writeResult{n: len(payload)}, len(payload), io.ErrClosedPipe},
		{"deadlineFirstWithSuccess", false, true, writeResult{n: len(payload)}, len(payload), nil},
		{"deadlineFirstWithSocketErr", false, true, writeResult{n: 3, err: io.ErrShortWrite}, 3, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 100 {
				shaper := make(chan writeRequest)
				sess := newMinimalTestSession(shaper)
				frame := newFrame(1, cmdPSH, 1)
				frame.data = payload
				deadline, cancel := make(chan struct{}), make(chan struct{})

				n, enq, err := 0, false, error(nil)
				done := make(chan struct{})
				go func() {
					n, enq, err = writeFrameEnqueued(sess, frame, deadline, cancel, CLSDATA)
					close(done)
				}()

				req := <-shaper
				runtime.Gosched()
				sess.releaseWritePayload(&req)
				sig := cancel
				if tc.useDeadline {
					sig = deadline
				}
				if tc.resultFirst {
					req.result <- tc.res
					close(sig)
				} else {
					close(sig)
					req.result <- tc.res
				}

				<-done
				if !enq || n != tc.wantN || err != tc.wantErr {
					t.Fatalf("writeFrameEnqueued = (%d, %v, %v); want (%d, true, %v)", n, enq, err, tc.wantN, tc.wantErr)
				}
				if len(sess.writeSlots) != 0 {
					t.Fatalf("writeSlots leaked: len=%d", len(sess.writeSlots))
				}
			}
		})
	}
}

func TestWriteV2PreEnqueueTimeoutRollsBackNumWritten(t *testing.T) {
	const frameSize, windowSize = 32768, 65536
	cfg := DefaultConfig()
	cfg.Version, cfg.MaxFrameSize = 2, frameSize
	cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = windowSize, windowSize

	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPairWithConfig(t, cfg, &wg)
	csA1, csA2 := openDrainedStream(t, clientSess, serverSess, &wg), openDrainedStream(t, clientSess, serverSess, &wg)
	csB, ssB := openStreamPair(t, clientSess, serverSess)

	assertStreamTransfer(t, csB, ssB, []byte{0})
	waitFor(t, "csB window update", func() bool {
		return atomic.LoadUint32(&csB.peerWindow) == windowSize && csB.peerConsumed.Load() == 1
	})

	started := gate.BlockWrites()
	filler := make([]byte, frameSize)
	filler1, filler2 := goWrite(&wg, csA1, filler), goWrite(&wg, csA2, filler)
	waitSignal(t, started, "sendLoop blocked Write")
	waitFor(t, "writeSlots full", func() bool { return len(clientSess.writeSlots) == cap(clientSess.writeSlots) })

	blockedPayload := make([]byte, frameSize)
	for i := range 2 {
		must(t, csB.SetWriteDeadline(time.Now().Add(15*time.Millisecond)))
		if n, err := csB.Write(blockedPayload); n != 0 || err != ErrTimeout {
			t.Fatalf("csB pre-enqueue Write %d = (%d, %v); want (0, %v)", i+1, n, err, ErrTimeout)
		}
	}

	must(t, csB.SetWriteDeadline(time.Time{}))
	gate.UnblockWrites()
	assertRecvErr(t, filler1, time.Second, nil, "filler Write 1")
	assertRecvErr(t, filler2, time.Second, nil, "filler Write 2")

	must(t, csB.SetWriteDeadline(time.Now().Add(time.Second)))
	assertStreamTransfer(t, csB, ssB, []byte("recovered after pre-enqueue timeouts"))
}
