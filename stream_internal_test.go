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

	"github.com/pion/transport/v5/deadline"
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
			s.write.Close()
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
		sess.shaper <- &writeRequest{
			class:  CLSDATA,
			frame:  frame,
			ready:  make(chan struct{}, 1),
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

func (c *shortWriteBuffersConn) Write(p []byte) (int, error) {
	c.writeCalls.Add(1)
	n := len(p)
	if c.writeN > n {
		return n, c.writeErr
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
	sess.shaper <- &writeRequest{
		frame:  newFrame(byte(cfg.Version), cmdPSH, 1),
		ready:  make(chan struct{}, 1),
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
		sess.shaper <- &writeRequest{
			class:  CLSDATA,
			frame:  frame,
			ready:  make(chan struct{}, 1),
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
	n, err := sess.writeFrameInternal(CLSDATA, frame, nil)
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
	n, err := sess.writeFrameInternal(CLSDATA, frame, nil)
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
	if _, err := sess.writeFrameInternal(CLSDATA, frame, nil); err != wantErr {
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
	s.write.Close()
	s.tryHalfCloseCleanup()

	if err := s.waitRead(); err != nil {
		t.Fatalf("expected nil for buffered half-close stream, got %v", err)
	}
}

func TestStreamWaitReadHalfCloseDrainedEOF(t *testing.T) {
	s := newUnitTestStream()
	s.fin()
	s.write.Close()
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
	s.close.Close()
	s.both.Close()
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
	s.write.Close()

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

func TestWriteV2ConsumedErrorReportsWritten(t *testing.T) {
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
	if _, err := serverSession.AcceptStream(); err != nil {
		t.Fatal(err)
	}

	// Only two of the four bytes fit in the peer window, so Write blocks
	// after a partial write until the peer reports consumption.
	atomic.StoreUint32(&clientStream.peerWindow, 2)
	type writeResult struct {
		n   int
		err error
	}
	done := make(chan writeResult, 1)
	go func() {
		n, err := clientStream.Write([]byte("data"))
		done <- writeResult{n: n, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for clientStream.numWritten.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("numWritten = %d; want 2", clientStream.numWritten.Load())
		}
		time.Sleep(time.Millisecond)
	}

	// A peer that claims to have consumed more than was sent is a protocol
	// error, but the two bytes already written must still be reported.
	clientStream.update(100, 2)
	select {
	case result := <-done:
		if result.err != ErrConsumed {
			t.Fatalf("expected ErrConsumed, got %v", result.err)
		}
		if result.n != 2 {
			t.Fatalf("written = %d; want 2", result.n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not return after bogus window update")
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

func newSessionPairWithConn(t *testing.T, cfg *Config, clientConn, serverConn net.Conn, unblock func(), wg *sync.WaitGroup) (*Session, *Session) {
	t.Helper()
	cfg.KeepAliveDisabled = true
	clientSess, err := Client(clientConn, cfg)
	if err != nil {
		t.Fatal(err)
	}
	serverSess, err := Server(serverConn, cfg)
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	ss, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.KeepAlive(cs); runtime.KeepAlive(ss) })
	return cs, ss
}

func openDrainedStream(t *testing.T, clientSess, serverSess *Session, wg *sync.WaitGroup) *Stream {
	t.Helper()
	cs, ss := openStreamPair(t, clientSess, serverSess)
	wg.Add(1)
	go func() {
		defer wg.Done()
		io.Copy(io.Discard, ss)
	}()
	return cs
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
	if err != nil {
		t.Fatal(err)
	}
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
	finErr       error
	pshN         atomic.Int32
	onPSH        func(n int)
	onPSHWritten func(n int)
}

func (c *cmdGateConn) Write(p []byte) (int, error) {
	if len(p) >= 2 && p[1] == cmdFIN && c.finErr != nil {
		return 0, c.finErr
	}
	isPSH := len(p) >= 2 && p[1] == cmdPSH
	var pshIdx int
	if isPSH {
		pshIdx = int(c.pshN.Add(1))
		if c.onPSH != nil {
			c.onPSH(pshIdx)
		}
	}
	n, err := c.Conn.Write(p)
	if isPSH && err == nil && c.onPSHWritten != nil {
		c.onPSHWritten(pshIdx)
	}
	return n, err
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
					closeOp, sigCh = cs.CloseWrite, cs.write.done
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

			nopReq := func() *writeRequest {
				return &writeRequest{
					class:  CLSDATA,
					frame:  newFrame(byte(version), cmdNOP, 0),
					seq:    clientSess.requestID.Add(1),
					ready:  make(chan struct{}, 1),
					result: make(chan writeResult, 1),
				}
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
			time.Sleep(20 * time.Millisecond)

			var write2ErrCh <-chan error
			if version == 2 {
				write2ErrCh = goWrite(&wg, cs, []byte("writer-2"))
				time.Sleep(20 * time.Millisecond)
			}
			if len(write1ErrCh) != 0 || len(write2ErrCh) != 0 {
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
		name    string
		writeTo bool
	}{{"Read", false}, {"WriteTo", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, 2, &wg)
			cs, ss := openStreamPair(t, clientSess, serverSess)

			payload := []byte("queued payload triggering v2 window update")
			if n, err := ss.Write(payload); err != nil || n != len(payload) {
				t.Fatalf("server write = (%d, %v); want (%d, nil)", n, err, len(payload))
			}
			waitFor(t, "payload buffered", func() bool { return hasBufferedData(cs) })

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

				if err := peerB.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(peerB)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 0 && string(got) != "ORIGINAL" {
					t.Fatalf("peer subsequently read %q; want empty or ORIGINAL", got)
				}
			})
		}
	}
}

func TestStreamCloseDoesNotRetainWriteBufferInFlightWrite(t *testing.T) {
	c, p := net.Pipe()
	latch := newGateLatch()
	var wg sync.WaitGroup
	client, server := newSessionPairWithConn(t, DefaultConfig(), &cmdGateConn{Conn: c, onPSH: func(int) { latch.wait() }}, p, latch.release, &wg)
	a, b := openStreamPair(t, client, server)

	data := []byte("ORIGINAL")
	done := goWrite(&wg, a, data)
	waitSignal(t, latch.hit, "in-flight conn.Write start")

	closed := goErr(&wg, a.Close)
	assertRecvErr(t, done, time.Second, io.ErrClosedPipe, "Write")
	copy(data, "REPLACED")
	latch.release()
	assertRecvErr(t, closed, time.Second, nil, "Close")

	if err := b.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ORIGINAL" {
		t.Fatalf("in-flight Write sent %q; want %q", got, "ORIGINAL")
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
	if err != nil {
		t.Fatal(err)
	}
	if err := b.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	<-a.read.done
	if err := a.CloseWrite(); err != failure {
		t.Fatalf("CloseWrite = %v; want %v", err, failure)
	}
	<-client.writeDone

	if n, err := a.Read(make([]byte, 4)); n != 4 || err != nil {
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
	waitFor(t, "all writers enter shaper queue", func() bool { return clientSess.sq.Len() >= writers-1 })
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

func TestWriteV2TimeoutDoesNotLeakSendWindow(t *testing.T) {
	const frameSize, windowSize = 32768, 65536
	cfg := DefaultConfig()
	cfg.Version, cfg.MaxFrameSize = 2, frameSize
	cfg.MaxReceiveBuffer, cfg.MaxStreamBuffer = windowSize, windowSize

	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPairWithConfig(t, cfg, &wg)
	csA := openDrainedStream(t, clientSess, serverSess, &wg)
	csB, ssB := openStreamPair(t, clientSess, serverSess)

	assertStreamTransfer(t, csB, ssB, []byte{0})
	waitFor(t, "csB window update", func() bool {
		return atomic.LoadUint32(&csB.peerWindow) == windowSize && csB.peerConsumed.Load() == 1
	})

	started := gate.BlockWrites()
	filler := goWrite(&wg, csA, make([]byte, frameSize))
	waitSignal(t, started, "sendLoop blocked Write")

	blockedPayload := make([]byte, frameSize)
	for i := range 2 {
		if err := csB.SetWriteDeadline(time.Now().Add(15 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if n, err := csB.Write(blockedPayload); n != 0 || err != ErrTimeout {
			t.Fatalf("csB timed-out Write %d = (%d, %v); want (0, %v)", i+1, n, err, ErrTimeout)
		}
	}

	if err := csB.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	gate.UnblockWrites()
	assertRecvErr(t, filler, time.Second, nil, "filler Write")

	if err := csB.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	assertStreamTransfer(t, csB, ssB, []byte("recovered after cancelled timeout"))
}

func TestWriteReturnsNilWhenDeadlineExpiresAfterLastFrame(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Version = version
			c, p := net.Pipe()
			var cs *Stream
			conn := &cmdGateConn{
				Conn: c,
				onPSHWritten: func(int) {
					cs.SetWriteDeadline(time.Unix(1, 0))
				},
			}
			var wg sync.WaitGroup
			client, server := newSessionPairWithConn(t, cfg, conn, p, nil, &wg)
			cs = openDrainedStream(t, client, server, &wg)

			payload := []byte("payload")
			if n, err := cs.Write(payload); n != len(payload) || err != nil {
				t.Fatalf("Write = (%d, %v); want (%d, nil)", n, err, len(payload))
			}
		})
	}
}

func TestCancelledWritesSafeUnderAggressiveGC(t *testing.T) {
	stopGC := make(chan struct{})
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()
	defer func() {
		close(stopGC)
		gcWG.Wait()
	}()

	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPair(t, 2, &wg)
	payload := bytes.Repeat([]byte("g"), 4096)

	for iter := range 40 {
		streams := make([]*Stream, 4)
		for w := range streams {
			streams[w] = openDrainedStream(t, clientSess, serverSess, &wg)
		}

		started := gate.BlockWrites()
		writeErrs := make([]<-chan error, len(streams))
		for w, cs := range streams {
			writeErrs[w] = goWrite(&wg, cs, payload)
		}
		waitSignal(t, started, "sendLoop blocked Write")

		closeErrs := make([]<-chan error, 0, 2)
		closeErrs = append(closeErrs, goErr(&wg, streams[0].Close))
		closeErrs = append(closeErrs, goErr(&wg, streams[1].CloseWrite))
		if err := streams[2].SetWriteDeadline(time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
		if err := streams[3].SetWriteDeadline(time.Now().Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}

		for w, ch := range writeErrs {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d worker %d: Write hung", iter, w)
			}
		}

		gate.UnblockWrites()
		for _, ch := range closeErrs {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: Close/CloseWrite hung", iter)
			}
		}
		for w := 1; w < len(streams); w++ {
			streams[w].Close()
		}
	}
}

func newMinimalTestSession(shaper chan *writeRequest) *Session {
	return &Session{
		config:     DefaultConfig(),
		done:       make(chan struct{}),
		writeDone:  make(chan struct{}),
		shaper:     shaper,
		activeCall: libsync.NewQuit(),
	}
}

func newStreamDone() streamDone {
	return streamDone{done: make(chan struct{})}
}

func TestWriteFrameInternalCancelPrecedenceOverDeadline(t *testing.T) {
	frame := newFrame(1, cmdPSH, 1)
	frame.data = []byte("payload")
	closedDir := newStreamDone()
	closedDir.Close()
	expiredDeadline := deadline.New()
	expiredDeadline.Set(time.Unix(1, 0))

	t.Run("entry", func(t *testing.T) {
		st := newStream(1, DefaultConfig().MaxFrameSize, newMinimalTestSession(nil))
		for range 100 {
			if n, err := st.writeFrameInternal(CLSDATA, frame, &closedDir, expiredDeadline); n != 0 || err != io.ErrClosedPipe {
				t.Fatalf("writeFrameInternal = (%d, %v); want (0, %v)", n, err, io.ErrClosedPipe)
			}
		}
	})

	t.Run("activeCallClosed", func(t *testing.T) {
		for range 100 {
			sess := newMinimalTestSession(nil)
			sess.writeErr = errors.New("broken pipe")
			sess.writeClosed.Store(true)
			sess.activeCall.Wait()
			st := newStream(1, sess.config.MaxFrameSize, sess)
			dir := newStreamDone()
			dir.Close()
			if n, err := st.writeFrameInternal(CLSDATA, frame, &dir, expiredDeadline); n != 0 || err != io.ErrClosedPipe {
				t.Fatalf("writeFrameInternal = (%d, %v); want (0, %v)", n, err, io.ErrClosedPipe)
			}
		}
	})

	t.Run("sendWriteRequest", func(t *testing.T) {
		st := newStream(1, DefaultConfig().MaxFrameSize, newMinimalTestSession(nil))
		req := &writeRequest{class: CLSDATA, frame: frame, ready: make(chan struct{}, 1), result: make(chan writeResult, 1)}
		for range 100 {
			if err := st.sendWriteRequest(req, &closedDir, expiredDeadline); err != io.ErrClosedPipe {
				t.Fatalf("sendWriteRequest = %v; want %v", err, io.ErrClosedPipe)
			}
		}
	})

	t.Run("postEnqueue", func(t *testing.T) {
		for range 50 {
			shaper := make(chan *writeRequest)
			st := newStream(1, DefaultConfig().MaxFrameSize, newMinimalTestSession(shaper))
			dir := newStreamDone()
			dl := deadline.New()
			type out struct {
				n   int
				err error
			}
			done := make(chan out, 1)
			go func() {
				n, err := st.writeFrameInternal(CLSDATA, frame, &dir, dl)
				done <- out{n: n, err: err}
			}()
			<-shaper
			dir.Close()
			dl.Set(time.Unix(1, 0))
			got := <-done
			if got.n != 0 || got.err != io.ErrClosedPipe {
				t.Fatalf("post-enqueue = (%d, %v); want (0, %v)", got.n, got.err, io.ErrClosedPipe)
			}
		}
	})
}

func TestWriteDeadlineAfterClaimCommitsBytesWithoutDuplicate(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Version = version
			cfg.MaxFrameSize = 8
			c, p := net.Pipe()
			latch := newGateLatch()
			var wg sync.WaitGroup
			client, server := newSessionPairWithConn(t, cfg, &cmdGateConn{
				Conn: c,
				onPSH: func(n int) {
					if n == 1 {
						latch.wait()
					}
				},
			}, p, latch.release, &wg)
			cs, ss := openStreamPair(t, client, server)

			type writeOut struct {
				n   int
				err error
			}
			writeCh := make(chan writeOut, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, err := cs.Write([]byte("0123456789abcdef"))
				writeCh <- writeOut{n: n, err: err}
			}()

			waitSignal(t, latch.hit, "first frame blocked in conn.Write")
			if err := cs.SetWriteDeadline(time.Unix(1, 0)); err != nil {
				t.Fatal(err)
			}

			select {
			case out := <-writeCh:
				if out.n != 8 || out.err != ErrTimeout {
					t.Fatalf("Write = (%d, %v); want (8, %v)", out.n, out.err, ErrTimeout)
				}
			case <-time.After(time.Second):
				t.Fatal("Write remained blocked after WriteDeadline")
			}

			readCh := make(chan []byte, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, _ := io.ReadAll(ss)
				readCh <- got
			}()

			latch.release()
			if err := cs.SetWriteDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			if err := cs.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if got := string(<-readCh); got != "01234567" {
				t.Fatalf("peer received %q; want %q", got, "01234567")
			}
		})
	}
}

func TestSendWindowUpdateRetriesIncrAfterFailure(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Version = 2
	cfg.MaxStreamBuffer = 16
	cfg.MaxReceiveBuffer = 64

	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPairWithConfig(t, cfg, &wg)
	blocker := openDrainedStream(t, clientSess, serverSess, &wg)
	cs, ss := openStreamPair(t, clientSess, serverSess)

	if n, err := ss.Write([]byte("0123456789abcdef")); err != nil || n != 16 {
		t.Fatalf("server Write = (%d, %v); want (16, nil)", n, err)
	}
	waitFor(t, "payload buffered", func() bool { return hasBufferedData(cs) })

	buf := make([]byte, 16)
	if n, err := cs.Read(buf[:2]); n != 2 || err != nil {
		t.Fatalf("first Read = (%d, %v); want (2, nil)", n, err)
	}
	waitFor(t, "initial peerConsumed=2", func() bool { return ss.peerConsumed.Load() == 2 })

	started := gate.BlockWrites()
	blockerErr := goWrite(&wg, blocker, []byte("hold"))
	waitSignal(t, started, "blocker Write stalled in sendLoop")

	if err := cs.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := cs.Read(buf[:10]); n != 10 || err != ErrTimeout {
		t.Fatalf("second Read = (%d, %v); want (10, %v)", n, err, ErrTimeout)
	}

	gate.UnblockWrites()
	assertRecvErr(t, blockerErr, time.Second, nil, "blocker Write")

	if err := cs.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if n, err := cs.Read(buf[:1]); n != 1 || err != nil {
		t.Fatalf("third Read = (%d, %v); want (1, nil)", n, err)
	}
	waitFor(t, "peerConsumed retries to 13", func() bool { return ss.peerConsumed.Load() == 13 })
}

// Buffered data sent before the peer's FIN must remain readable after the
// connection ends, for both protocol versions and both reading methods.
func TestReadFinishedStreamAfterConnectionEnds(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, size := range []int{100, 60000} {
			for _, method := range []string{"Read", "WriteTo"} {
				for _, halfClose := range []bool{false, true} {
					name := fmt.Sprintf("v%d/%d/%s/halfClose=%v", version, size, method, halfClose)
					t.Run(name, func(t *testing.T) {
						config := DefaultConfig()
						config.Version = version
						config.KeepAliveDisabled = true
						a, b := net.Pipe()
						server, err := Server(a, config)
						if err != nil {
							t.Fatal(err)
						}
						defer func() { _ = server.Close() }()
						client, err := Client(b, config)
						if err != nil {
							t.Fatal(err)
						}
						defer func() { _ = client.Close() }()

						receiver, err := client.OpenStream()
						if err != nil {
							t.Fatal(err)
						}
						sender, err := server.AcceptStream()
						if err != nil {
							t.Fatal(err)
						}
						payload := bytes.Repeat([]byte("smux"), size/4)
						if _, err := sender.Write(payload); err != nil {
							t.Fatal(err)
						}
						if halfClose {
							err = sender.CloseWrite()
						} else {
							err = sender.Close()
						}
						if err != nil {
							t.Fatal(err)
						}

						wait := func(ch <-chan struct{}, what string) {
							t.Helper()
							select {
							case <-ch:
							case <-time.After(5 * time.Second):
								t.Fatalf("timed out waiting for %s", what)
							}
						}
						wait(receiver.read.done, "peer FIN")
						if err := server.Close(); err != nil {
							t.Fatal(err)
						}
						wait(client.readDone, "connection end")

						var got bytes.Buffer
						if method == "WriteTo" {
							n, err := receiver.WriteTo(&got)
							if err != nil {
								t.Errorf("WriteTo returned %d bytes and error %v", n, err)
							}
							if n != int64(len(payload)) {
								t.Errorf("WriteTo returned %d bytes, want %d", n, len(payload))
							}
						} else {
							buf := make([]byte, 512)
							for {
								n, err := receiver.Read(buf)
								got.Write(buf[:n])
								if err == io.EOF {
									break
								}
								if err != nil {
									t.Errorf("Read returned error %v after %d bytes", err, got.Len())
									break
								}
							}
						}
						if !bytes.Equal(got.Bytes(), payload) {
							t.Errorf("received %d bytes, want %d identical bytes", got.Len(), len(payload))
						}
					})
				}
			}
		}
	}
}
