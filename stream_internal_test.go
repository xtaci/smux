package smux

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"runtime/debug"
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

func newGatedSessionPair(t *testing.T, version int, wg *sync.WaitGroup) (*Session, *Session, *gateWriteConn) {
	t.Helper()

	cfg := DefaultConfig()
	cfg.Version = version
	cfg.KeepAliveDisabled = true

	clientConn, serverConn := net.Pipe()
	gate := newGateWriteConn(clientConn)

	clientSess, err := Client(gate, cfg)
	if err != nil {
		clientConn.Close()
		serverConn.Close()
		t.Fatal(err)
	}
	serverSess, err := Server(serverConn, cfg)
	if err != nil {
		clientSess.Close()
		serverConn.Close()
		t.Fatal(err)
	}

	t.Cleanup(func() {
		clientSess.Close()
		gate.UnblockWrites()
		serverSess.Close()
		wg.Wait()
	})

	return clientSess, serverSess, gate
}

func TestStreamCloseUnblocksWrite(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, version, &wg)

			cs, err := clientSess.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := serverSess.AcceptStream(); err != nil {
				t.Fatal(err)
			}

			started := gate.BlockWrites()
			writeErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := cs.Write([]byte("blocked payload"))
				writeErrCh <- err
			}()

			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("sendLoop did not enter blocked Write")
			}

			closeErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				closeErrCh <- cs.Close()
			}()

			select {
			case <-cs.GetDieCh():
			case <-time.After(time.Second):
				t.Fatal("Stream.Close did not close stream done channel")
			}

			select {
			case err := <-writeErrCh:
				if err != io.ErrClosedPipe {
					t.Fatalf("Stream.Write error = %v; want %v", err, io.ErrClosedPipe)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("Stream.Write remained blocked after Stream.Close while Session stayed open")
			}

			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}

			gate.UnblockWrites()
			select {
			case err := <-closeErrCh:
				if err != nil {
					t.Fatalf("Stream.Close error after unblock = %v; want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Stream.Close did not finish after conn unblocked")
			}

			cs2, err := clientSess.OpenStream()
			if err != nil {
				t.Fatalf("OpenStream after unblock failed: %v", err)
			}
			ss2, err := serverSess.AcceptStream()
			if err != nil {
				t.Fatalf("AcceptStream after unblock failed: %v", err)
			}

			msg := []byte("session still healthy")
			if n, err := cs2.Write(msg); err != nil || n != len(msg) {
				t.Fatalf("new stream write = (%d, %v); want (%d, nil)", n, err, len(msg))
			}
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(ss2, got); err != nil {
				t.Fatalf("new stream server read failed: %v", err)
			}
			if !bytes.Equal(got, msg) {
				t.Fatalf("new stream received %q; want %q", got, msg)
			}

			reply := []byte("ack")
			if n, err := ss2.Write(reply); err != nil || n != len(reply) {
				t.Fatalf("new stream server write = (%d, %v); want (%d, nil)", n, err, len(reply))
			}
			gotReply := make([]byte, len(reply))
			if _, err := io.ReadFull(cs2, gotReply); err != nil {
				t.Fatalf("new stream client read failed: %v", err)
			}
			if !bytes.Equal(gotReply, reply) {
				t.Fatalf("new stream reply %q; want %q", gotReply, reply)
			}
		})
	}
}

func TestStreamCloseWriteUnblocksWrite(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, version, &wg)

			cs, err := clientSess.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			ss, err := serverSess.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}

			started := gate.BlockWrites()
			writeErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := cs.Write([]byte("blocked payload"))
				writeErrCh <- err
			}()

			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("sendLoop did not enter blocked Write")
			}

			closeWriteErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				closeWriteErrCh <- cs.CloseWrite()
			}()

			select {
			case <-cs.writeDone:
			case <-time.After(time.Second):
				t.Fatal("Stream.CloseWrite did not close writeDone channel")
			}

			select {
			case err := <-writeErrCh:
				if err != io.ErrClosedPipe {
					t.Fatalf("Stream.Write error = %v; want %v", err, io.ErrClosedPipe)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("Stream.Write remained blocked after Stream.CloseWrite while Session stayed open")
			}

			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}

			gate.UnblockWrites()
			select {
			case err := <-closeWriteErrCh:
				if err != nil {
					t.Fatalf("Stream.CloseWrite error after unblock = %v; want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Stream.CloseWrite did not finish after conn unblocked")
			}

			reply := []byte("still readable")
			if n, err := ss.Write(reply); err != nil || n != len(reply) {
				t.Fatalf("server write after client CloseWrite = (%d, %v); want (%d, nil)", n, err, len(reply))
			}
			buf := make([]byte, len(reply))
			if _, err := io.ReadFull(cs, buf); err != nil {
				t.Fatalf("client read after CloseWrite failed: %v", err)
			}
			if !bytes.Equal(buf, reply) {
				t.Fatalf("client read %q; want %q", buf, reply)
			}
		})
	}
}

func TestStreamCloseUnblocksWriteWhenShaperFull(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, version, &wg)

			cs, err := clientSess.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := serverSess.AcceptStream(); err != nil {
				t.Fatal(err)
			}

			started := gate.BlockWrites()
			clientSess.shaper <- writeRequest{
				class:  CLSDATA,
				frame:  newFrame(byte(version), cmdNOP, 0),
				seq:    clientSess.requestID.Add(1),
				result: make(chan writeResult, 1),
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("sendLoop did not block on initial NOP frame")
			}

			fillTimer := time.NewTimer(200 * time.Millisecond)
			defer stopTimer(fillTimer)
		fillLoop:
			for {
				if !fillTimer.Stop() {
					select {
					case <-fillTimer.C:
					default:
					}
				}
				fillTimer.Reset(200 * time.Millisecond)

				req := writeRequest{
					class:  CLSDATA,
					frame:  newFrame(byte(version), cmdNOP, 0),
					seq:    clientSess.requestID.Add(1),
					result: make(chan writeResult, 1),
				}
				select {
				case clientSess.shaper <- req:
				case <-fillTimer.C:
					break fillLoop
				}
			}

			if clientSess.sq.Len() < maxShaperSize || len(clientSess.shaper) != cap(clientSess.shaper) {
				t.Fatalf("shaper not full: sq.Len()=%d (want >=%d), len(shaper)=%d (want %d)",
					clientSess.sq.Len(), maxShaperSize, len(clientSess.shaper), cap(clientSess.shaper))
			}

			payload1 := []byte("writer-1")
			write1ErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := cs.Write(payload1)
				write1ErrCh <- err
			}()

			waitDeadline := time.Now().Add(time.Second)
			for cs.numWritten.Load() < uint32(len(payload1)) {
				if time.Now().After(waitDeadline) {
					t.Fatal("writer 1 did not enter writeFrameInternal")
				}
				time.Sleep(time.Millisecond)
			}
			time.Sleep(15 * time.Millisecond)

			var write2ErrCh chan error
			if version == 2 {
				write2ErrCh = make(chan error, 1)
				writer2Started := make(chan struct{})
				wg.Add(1)
				go func() {
					defer wg.Done()
					close(writer2Started)
					_, err := cs.Write([]byte("writer-2"))
					write2ErrCh <- err
				}()
				<-writer2Started
				time.Sleep(20 * time.Millisecond)
			}

			select {
			case err := <-write1ErrCh:
				t.Fatalf("writer 1 returned early before Stream.Close: %v", err)
			default:
			}
			if write2ErrCh != nil {
				select {
				case err := <-write2ErrCh:
					t.Fatalf("writer 2 returned early before Stream.Close: %v", err)
				default:
				}
			}

			closeErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				closeErrCh <- cs.Close()
			}()

			select {
			case <-cs.GetDieCh():
			case <-time.After(time.Second):
				t.Fatal("Stream.Close did not close stream done channel")
			}

			select {
			case err := <-write1ErrCh:
				if err != io.ErrClosedPipe {
					t.Fatalf("writer 1 error = %v; want %v", err, io.ErrClosedPipe)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("writer 1 remained blocked in sendWriteRequest after Stream.Close")
			}

			if write2ErrCh != nil {
				select {
				case err := <-write2ErrCh:
					if err != io.ErrClosedPipe {
						t.Fatalf("writer 2 error = %v; want %v", err, io.ErrClosedPipe)
					}
				case <-time.After(500 * time.Millisecond):
					t.Fatal("writer 2 remained blocked on v2WriteLock after Stream.Close")
				}
			}

			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}

			gate.UnblockWrites()
			select {
			case err := <-closeErrCh:
				if err != nil {
					t.Fatalf("Stream.Close error after unblock = %v; want nil", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Stream.Close did not finish after conn unblocked")
			}
		})
	}
}

func TestStreamCloseUnblocksV2SendWindowUpdate(t *testing.T) {
	for _, useWriteTo := range []bool{false, true} {
		name := "Read"
		if useWriteTo {
			name = "WriteTo"
		}
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			clientSess, serverSess, gate := newGatedSessionPair(t, 2, &wg)

			cs, err := clientSess.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			ss, err := serverSess.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}

			payload := []byte("queued payload triggering v2 window update")
			if n, err := ss.Write(payload); err != nil || n != len(payload) {
				t.Fatalf("server write = (%d, %v); want (%d, nil)", n, err, len(payload))
			}

			waitDeadline := time.Now().Add(time.Second)
			for {
				cs.bufferLock.Lock()
				buffered := cs.bufferRing.len()
				cs.bufferLock.Unlock()
				if buffered > 0 {
					break
				}
				if time.Now().After(waitDeadline) {
					t.Fatal("timed out waiting for payload to be buffered on client stream")
				}
				time.Sleep(time.Millisecond)
			}

			started := gate.BlockWrites()
			readErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if useWriteTo {
					_, err := cs.WriteTo(io.Discard)
					readErrCh <- err
					return
				}
				_, err := cs.Read(make([]byte, len(payload)))
				readErrCh <- err
			}()

			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatalf("%s did not enter blocked sendWindowUpdate", name)
			}

			closeErrCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				closeErrCh <- cs.Close()
			}()

			select {
			case <-cs.GetDieCh():
			case <-time.After(time.Second):
				t.Fatal("Stream.Close did not close stream done channel")
			}

			select {
			case err := <-readErrCh:
				if err != io.ErrClosedPipe {
					t.Fatalf("%s error = %v; want %v", name, err, io.ErrClosedPipe)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("%s remained blocked in sendWindowUpdate after Stream.Close while Session stayed open", name)
			}

			if clientSess.IsClosed() {
				t.Fatal("client session unexpectedly closed")
			}

			gate.UnblockWrites()
			select {
			case err := <-closeErrCh:
				if err != nil {
					t.Fatalf("Stream.Close error after unblock = %v; want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Stream.Close did not finish after conn unblocked")
			}
		})
	}
}

func TestWriteFrameInternalCancelPrecedenceOverDeadline(t *testing.T) {
	newMinimalSession := func(shaper chan writeRequest) *Session {
		return &Session{
			config:     DefaultConfig(),
			done:       make(chan struct{}),
			writeDone:  make(chan struct{}),
			shaper:     shaper,
			activeCall: libsync.NewQuit(),
		}
	}

	frame := newFrame(1, cmdPSH, 1)
	frame.data = []byte("payload")

	t.Run("entry", func(t *testing.T) {
		sess := newMinimalSession(nil)
		cancel := make(chan struct{})
		deadline := make(chan struct{})
		close(cancel)
		close(deadline)

		for range 100 {
			if _, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA); err != io.ErrClosedPipe {
				t.Fatalf("writeFrameInternal error = %v; want %v", err, io.ErrClosedPipe)
			}
		}
	})

	t.Run("sendWriteRequest", func(t *testing.T) {
		sess := newMinimalSession(nil)
		cancel := make(chan struct{})
		deadline := make(chan struct{})
		close(cancel)
		close(deadline)

		req := writeRequest{
			class:  CLSDATA,
			frame:  frame,
			result: make(chan writeResult, 1),
		}
		for range 100 {
			if err := sendWriteRequest(sess, req, deadline, cancel); err != io.ErrClosedPipe {
				t.Fatalf("sendWriteRequest error = %v; want %v", err, io.ErrClosedPipe)
			}
		}
	})

	t.Run("postEnqueue", func(t *testing.T) {
		for range 50 {
			shaper := make(chan writeRequest)
			sess := newMinimalSession(shaper)
			cancel := make(chan struct{})
			deadline := make(chan struct{})

			done := make(chan error, 1)
			go func() {
				_, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA)
				done <- err
			}()

			req := <-shaper
			close(cancel)
			close(deadline)

			if err := <-done; err != io.ErrClosedPipe {
				t.Fatalf("writeFrameInternal post-enqueue error = %v; want %v", err, io.ErrClosedPipe)
			}
			req.result <- writeResult{n: len(frame.data)}
		}
	})
}

func TestSendWindowUpdatePreservesSessionWriteErrClosedPipe(t *testing.T) {
	t.Run("openStream", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Version = 2
		sess := &Session{
			config:       cfg,
			streams:      xsync.NewMap[uint32, *stream](),
			readDone:     make(chan struct{}),
			writeDone:    make(chan struct{}),
			bucketNotify: make(chan struct{}, 1),
			done:         make(chan struct{}),
			activeCall:   libsync.NewQuit(),
			writeErr:     io.ErrClosedPipe,
		}
		sess.writeClosed.Store(true)
		close(sess.writeDone)

		st := newStream(1, cfg.MaxFrameSize, sess)
		if err := st.sendWindowUpdate(1); err != io.ErrClosedPipe {
			t.Fatalf("sendWindowUpdate error = %v; want %v", err, io.ErrClosedPipe)
		}
	})

	t.Run("halfCloseRaceWithSessionWriteErr", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			writeErr error
		}{
			{name: "closedPipe", writeErr: io.ErrClosedPipe},
			{name: "customErr", writeErr: errors.New("broken pipe")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Version = 2
				shaper := make(chan writeRequest)
				sess := &Session{
					config:       cfg,
					streams:      xsync.NewMap[uint32, *stream](),
					readDone:     make(chan struct{}),
					writeDone:    make(chan struct{}),
					bucketNotify: make(chan struct{}, 1),
					shaper:       shaper,
					done:         make(chan struct{}),
					activeCall:   libsync.NewQuit(),
				}
				st := newStream(1, cfg.MaxFrameSize, sess)
				sess.streams.Store(st.id, st)
				buf := malloc(4)
				copy(*buf, "data")
				st.pushBytes(buf)

				errCh := make(chan error, 1)
				go func() {
					errCh <- st.sendWindowUpdate(1)
				}()

				req := <-shaper
				st.fin()
				if !st.isWriteClosed.Swap(true) {
					close(st.writeDone)
				}
				sess.writeErr = tc.writeErr
				sess.writeClosed.Store(true)
				close(sess.writeDone)
				st.tryHalfCloseCleanup()

				if err := <-errCh; err != tc.writeErr {
					t.Fatalf("sendWindowUpdate error = %v; want %v", err, tc.writeErr)
				}
				req.result <- writeResult{err: tc.writeErr}
			})
		}
	})
}

type cmdGateConn struct {
	net.Conn
	started chan struct{}
	release chan struct{}
	finErr  error
}

func (c *cmdGateConn) Write(p []byte) (int, error) {
	if len(p) >= 2 && p[1] == cmdFIN && c.finErr != nil {
		return 0, c.finErr
	}
	if len(p) >= 2 && p[1] == cmdPSH && c.started != nil {
		select {
		case c.started <- struct{}{}:
		default:
		}
		<-c.release
	}
	return c.Conn.Write(p)
}

type gateVectorConn struct {
	net.Conn
	started chan struct{}
	release chan struct{}
}

func (c *gateVectorConn) WriteBuffers(parts [][]byte) (int, error) {
	if len(parts) > 0 && len(parts[0]) >= 2 && parts[0][1] == cmdPSH {
		select {
		case c.started <- struct{}{}:
		default:
		}
		<-c.release
	}
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return c.Conn.Write(out)
}

func TestStreamCloseDoesNotRetainWriteBufferWhenQueued(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, half := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/CloseWrite=%v", version, half), func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Version = version
				cfg.KeepAliveDisabled = true

				c, p := net.Pipe()
				gate := &cmdGateConn{
					Conn:    c,
					started: make(chan struct{}, 1),
					release: make(chan struct{}),
				}
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(gate.release) }) }

				client, err := Client(gate, cfg)
				if err != nil {
					t.Fatal(err)
				}
				server, err := Server(p, cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					release()
					client.Close()
					server.Close()
				})

				a, err := client.OpenStream()
				if err != nil {
					t.Fatal(err)
				}
				peerA, err := server.AcceptStream()
				if err != nil {
					t.Fatal(err)
				}
				defer runtime.KeepAlive(peerA)

				b, err := client.OpenStream()
				if err != nil {
					t.Fatal(err)
				}
				peerB, err := server.AcceptStream()
				if err != nil {
					t.Fatal(err)
				}

				first := make(chan error, 1)
				go func() {
					_, err := a.Write([]byte("hold"))
					first <- err
				}()
				select {
				case <-gate.started:
				case <-time.After(time.Second):
					t.Fatal("first write did not start")
				}

				buf := []byte("ORIGINAL")
				done := make(chan writeResult, 1)
				go func() {
					n, err := b.Write(buf)
					done <- writeResult{n, err}
				}()

				waitEnd := time.Now().Add(time.Second)
				for client.sq.Len() == 0 {
					if time.Now().After(waitEnd) {
						t.Fatal("second write not queued")
					}
					runtime.Gosched()
				}

				closed := make(chan error, 1)
				go func() {
					if half {
						closed <- b.CloseWrite()
					} else {
						closed <- b.Close()
					}
				}()

				var r writeResult
				select {
				case r = <-done:
					if r.err != io.ErrClosedPipe {
						t.Fatalf("Write returned (%d, %v); want io.ErrClosedPipe", r.n, r.err)
					}
					copy(buf, "REPLACED")
				case <-time.After(500 * time.Millisecond):
					t.Fatal("Write still blocked after closing stream")
				}

				release()
				if err := <-first; err != nil {
					t.Fatal(err)
				}
				if err := <-closed; err != nil {
					t.Fatal(err)
				}

				if err := peerB.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(peerB)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 0 && string(got) != "ORIGINAL" {
					t.Fatalf("Write returned (%d, %v), peer subsequently read %q", r.n, r.err, got)
				}
			})
		}
	}
}

func TestStreamCloseDoesNotRetainWriteBufferInFlightWriteBuffers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.KeepAliveDisabled = true

	c, p := net.Pipe()
	gate := &gateVectorConn{
		Conn:    c,
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }

	client, err := Client(gate, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Server(p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		release()
		client.Close()
		server.Close()
	})

	a, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	b, err := server.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}

	data := []byte("ORIGINAL")
	done := make(chan error, 1)
	go func() {
		_, err := a.Write(data)
		done <- err
	}()
	select {
	case <-gate.started:
	case <-time.After(time.Second):
		t.Fatal("WriteBuffers did not start")
	}

	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	select {
	case err := <-done:
		if err != io.ErrClosedPipe {
			t.Fatalf("Write error = %v; want %v", err, io.ErrClosedPipe)
		}
	case <-time.After(time.Second):
		t.Fatal("Write still blocked after Close")
	}

	copy(data, "REPLACED")
	release()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}

	if err := b.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ORIGINAL" {
		t.Fatalf("in-flight WriteBuffers sent %q; want %q", got, "ORIGINAL")
	}
}

func TestHalfCloseV2ReadPreservesSessionWriteError(t *testing.T) {
	failure := errors.New("FIN failed")
	cfg := DefaultConfig()
	cfg.Version = 2
	cfg.KeepAliveDisabled = true

	c, p := net.Pipe()
	wrap := &cmdGateConn{Conn: c, finErr: failure}
	client, err := Client(wrap, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Server(p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	a, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	b, err := server.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.KeepAlive(b)

	if _, err := b.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := b.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	<-a.readDone
	if err := a.CloseWrite(); err != failure {
		t.Fatalf("CloseWrite = %v; want %v", err, failure)
	}
	<-client.writeDone

	buf := make([]byte, 4)
	n, err := a.Read(buf)
	if n != 4 || err != failure {
		t.Fatalf("Read after failed FIN = (%d, %v); want (4, %v)", n, err, failure)
	}
}

func TestStreamCloseAfterNormalHalfCloseUnblocksV2SendWindowUpdate(t *testing.T) {
	var wg sync.WaitGroup
	clientSess, serverSess, gate := newGatedSessionPair(t, 2, &wg)

	cs, err := clientSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ss, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("unread data after half close")
	if _, err := ss.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := ss.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cs.readDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for peer FIN")
	}
	if err := cs.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cs.GetDieCh():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for half-close done")
	}

	started := gate.BlockWrites()
	readErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := cs.Read(make([]byte, len(payload)))
		readErrCh <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("Read did not enter blocked sendWindowUpdate")
	}

	if err := cs.Close(); err != io.ErrClosedPipe {
		t.Fatalf("Close after half-close = %v; want %v", err, io.ErrClosedPipe)
	}

	select {
	case err := <-readErrCh:
		if err != io.ErrClosedPipe {
			t.Fatalf("Read error = %v; want %v", err, io.ErrClosedPipe)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Read remained blocked in sendWindowUpdate after Stream.Close")
	}
}

func TestStalledWritesBoundRetainedPayloadMemory(t *testing.T) {
	const (
		frameSize = 32768
		writers   = 512
	)

	cfg := DefaultConfig()
	cfg.Version = 1
	cfg.MaxFrameSize = frameSize
	cfg.MaxReceiveBuffer = 256 << 10
	cfg.MaxStreamBuffer = 256 << 10
	cfg.KeepAliveDisabled = true

	clientConn, serverConn := net.Pipe()
	gate := newGateWriteConn(clientConn)

	clientSess, err := Client(gate, cfg)
	if err != nil {
		clientConn.Close()
		serverConn.Close()
		t.Fatal(err)
	}
	serverSess, err := Server(serverConn, cfg)
	if err != nil {
		clientSess.Close()
		serverConn.Close()
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	t.Cleanup(func() {
		clientSess.Close()
		gate.UnblockWrites()
		serverSess.Close()
		wg.Wait()
	})

	cs, err := clientSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ss, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(io.Discard, ss)
	}()

	started := gate.BlockWrites()
	sharedBuf := bytes.Repeat([]byte("ORIGINAL"), frameSize/len("ORIGINAL"))

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	writeErrs := make(chan error, writers)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cs.Write(sharedBuf)
			writeErrs <- err
		}()
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("sendLoop did not enter blocked Write")
	}

	wantWritten := uint32(writers * frameSize)
	waitDeadline := time.Now().Add(2 * time.Second)
	for cs.numWritten.Load() != wantWritten {
		if time.Now().After(waitDeadline) {
			t.Fatalf("numWritten = %d; want %d", cs.numWritten.Load(), wantWritten)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var delta uint64
	if after.HeapAlloc > before.HeapAlloc {
		delta = after.HeapAlloc - before.HeapAlloc
	}
	if delta > 4<<20 {
		t.Fatalf("stalled writes retained %d bytes above baseline (before=%d, after=%d); want <= %d",
			delta, before.HeapAlloc, after.HeapAlloc, 4<<20)
	}

	closeErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		closeErrCh <- cs.Close()
	}()

	select {
	case <-cs.GetDieCh():
	case <-time.After(time.Second):
		t.Fatal("Stream.Close did not close stream done channel")
	}

	unblockTimer := time.NewTimer(2 * time.Second)
	defer unblockTimer.Stop()
	for i := range writers {
		select {
		case err := <-writeErrs:
			if err != io.ErrClosedPipe {
				t.Fatalf("writer %d error = %v; want %v", i, err, io.ErrClosedPipe)
			}
		case <-unblockTimer.C:
			t.Fatalf("timed out waiting for writer %d to unblock after Stream.Close", i)
		}
	}

	for i := range sharedBuf {
		sharedBuf[i] = 'X'
	}

	gate.UnblockWrites()
	select {
	case err := <-closeErrCh:
		if err != nil {
			t.Fatalf("Stream.Close error = %v; want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stream.Close did not finish after conn unblocked")
	}

	cs2, err := clientSess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream after unblock failed: %v", err)
	}
	ss2, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatalf("AcceptStream after unblock failed: %v", err)
	}
	defer cs2.Close()
	defer ss2.Close()

	msg := []byte("session healthy after stalled stream close")
	if n, err := cs2.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("cs2.Write = (%d, %v); want (%d, nil)", n, err, len(msg))
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(ss2, got); err != nil {
		t.Fatalf("ss2.ReadFull failed: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("ss2 received %q; want %q", got, msg)
	}
}

type pshQuotaGateConn struct {
	net.Conn
	mu           sync.Mutex
	pshCount     int
	gate1Started chan struct{}
	gate1        chan struct{}
	gate2Started chan struct{}
	gate2        chan struct{}
	closedCh     chan struct{}
	closeOnce    sync.Once
	gate1Once    sync.Once
	gate2Once    sync.Once
}

func newPSHQuotaGateConn(c net.Conn) *pshQuotaGateConn {
	return &pshQuotaGateConn{
		Conn:         c,
		gate1Started: make(chan struct{}, 1),
		gate1:        make(chan struct{}),
		gate2Started: make(chan struct{}, 1),
		gate2:        make(chan struct{}),
		closedCh:     make(chan struct{}),
	}
}

func (c *pshQuotaGateConn) ReleaseGate1() {
	c.gate1Once.Do(func() { close(c.gate1) })
}

func (c *pshQuotaGateConn) ReleaseGate2() {
	c.gate2Once.Do(func() { close(c.gate2) })
}

func (c *pshQuotaGateConn) Write(p []byte) (int, error) {
	if len(p) >= 2 && p[1] == cmdPSH {
		c.mu.Lock()
		c.pshCount++
		n := c.pshCount
		c.mu.Unlock()

		switch n {
		case 1:
			select {
			case c.gate1Started <- struct{}{}:
			default:
			}
			select {
			case <-c.gate1:
			case <-c.closedCh:
				return 0, io.ErrClosedPipe
			}
		case 5:
			select {
			case c.gate2Started <- struct{}{}:
			default:
			}
			select {
			case <-c.gate2:
			case <-c.closedCh:
				return 0, io.ErrClosedPipe
			}
		}
	}
	return c.Conn.Write(p)
}

func (c *pshQuotaGateConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return c.Conn.Close()
}

func TestStalledDataWritesPreserveControlFrameProgress(t *testing.T) {
	const (
		frameSize   = 32768
		numDataStrm = 32
	)

	cfg := DefaultConfig()
	cfg.Version = 2
	cfg.MaxFrameSize = frameSize
	cfg.MaxReceiveBuffer = 128 << 10
	cfg.MaxStreamBuffer = 128 << 10
	cfg.KeepAliveDisabled = true

	clientConn, serverConn := net.Pipe()
	gate := newPSHQuotaGateConn(clientConn)

	clientSess, err := Client(gate, cfg)
	if err != nil {
		clientConn.Close()
		serverConn.Close()
		t.Fatal(err)
	}
	serverSess, err := Server(serverConn, cfg)
	if err != nil {
		clientSess.Close()
		serverConn.Close()
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	t.Cleanup(func() {
		gate.ReleaseGate1()
		gate.ReleaseGate2()
		clientSess.Close()
		serverSess.Close()
		wg.Wait()
	})

	dataStreams := make([]*Stream, numDataStrm)
	serverDataStreams := make([]*Stream, numDataStrm)
	for i := range numDataStrm {
		cs, err := clientSess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ss, err := serverSess.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		dataStreams[i] = cs
		serverDataStreams[i] = ss
		wg.Add(1)
		go func(s *Stream) {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, s)
		}(ss)
	}

	readerClient, err := clientSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	readerServer, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}

	readerMsg := []byte("trigger-v2-upd")
	if _, err := readerServer.Write(readerMsg); err != nil {
		t.Fatal(err)
	}
	waitBufDeadline := time.Now().Add(time.Second)
	for {
		readerClient.bufferLock.Lock()
		buffered := readerClient.bufferRing.len()
		readerClient.bufferLock.Unlock()
		if buffered > 0 {
			break
		}
		if time.Now().After(waitBufDeadline) {
			t.Fatal("timed out waiting for readerClient to buffer server payload")
		}
		time.Sleep(time.Millisecond)
	}

	shared32KiB := bytes.Repeat([]byte("D"), frameSize)
	dataWriteErrs := make([]chan error, numDataStrm)
	var completedWrites atomic.Int32
	startDataWriter := func(idx int) {
		ch := make(chan error, 1)
		dataWriteErrs[idx] = ch
		wg.Add(1)
		go func(s *Stream, errCh chan error) {
			defer wg.Done()
			_, err := s.Write(shared32KiB)
			completedWrites.Add(1)
			errCh <- err
		}(dataStreams[idx], ch)
	}

	for i := range numDataStrm - 1 {
		startDataWriter(i)
	}

	select {
	case <-gate.gate1Started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for 1st cmdPSH at gate1")
	}

	waitWritersDeadline := time.Now().Add(time.Second)
	for i := range numDataStrm - 1 {
		for dataStreams[i].numWritten.Load() < frameSize {
			if time.Now().After(waitWritersDeadline) {
				t.Fatalf("data stream %d did not enter writeV2", i)
			}
			time.Sleep(time.Millisecond)
		}
	}
	time.Sleep(10 * time.Millisecond)

	startDataWriter(numDataStrm - 1)
	for dataStreams[numDataStrm-1].numWritten.Load() < frameSize {
		if time.Now().After(waitWritersDeadline) {
			t.Fatalf("data stream %d did not enter writeV2", numDataStrm-1)
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)

	sqBeforeCtrl := clientSess.sq.Len()

	type openOutcome struct {
		stream *Stream
		err    error
	}
	openCh := make(chan openOutcome, 1)
	acceptCh := make(chan openOutcome, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		s, err := clientSess.OpenStream()
		openCh <- openOutcome{stream: s, err: err}
	}()
	go func() {
		defer wg.Done()
		s, err := serverSess.AcceptStream()
		acceptCh <- openOutcome{stream: s, err: err}
	}()

	type readOutcome struct {
		data []byte
		err  error
	}
	readCh := make(chan readOutcome, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, len(readerMsg))
		n, err := readerClient.Read(buf)
		readCh <- readOutcome{data: buf[:n], err: err}
	}()

	waitCtrlDeadline := time.Now().Add(time.Second)
	for clientSess.sq.Len() < sqBeforeCtrl+2 {
		if time.Now().After(waitCtrlDeadline) {
			t.Fatalf("control frames did not enter shaper queue: sq.Len()=%d, want >=%d",
				clientSess.sq.Len(), sqBeforeCtrl+2)
		}
		time.Sleep(time.Millisecond)
	}

	gate.ReleaseGate1()

	var openedClient, openedServer *Stream
	select {
	case res := <-openCh:
		if res.err != nil {
			t.Fatalf("OpenStream failed behind stalled data writes: %v", res.err)
		}
		openedClient = res.stream
	case <-time.After(500 * time.Millisecond):
		t.Fatal("OpenStream blocked behind stalled CLSDATA writes")
	}

	select {
	case res := <-acceptCh:
		if res.err != nil {
			t.Fatalf("AcceptStream failed: %v", res.err)
		}
		openedServer = res.stream
	case <-time.After(500 * time.Millisecond):
		t.Fatal("AcceptStream did not receive cmdSYN")
	}

	select {
	case res := <-readCh:
		if res.err != nil {
			t.Fatalf("readerClient.Read (v2 cmdUPD) failed: %v", res.err)
		}
		if !bytes.Equal(res.data, readerMsg) {
			t.Fatalf("readerClient.Read = %q; want %q", res.data, readerMsg)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("readerClient.Read (v2 cmdUPD) blocked behind stalled CLSDATA writes")
	}

	select {
	case <-gate.gate2Started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for 5th cmdPSH to hit gate2")
	}

	if blocked := numDataStrm - int(completedWrites.Load()); blocked < 28 {
		t.Fatalf("blocked data writes = %d; want >= 28", blocked)
	}

	close31ErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		close31ErrCh <- dataStreams[numDataStrm-1].Close()
	}()

	select {
	case err := <-dataWriteErrs[numDataStrm-1]:
		if err != io.ErrClosedPipe {
			t.Fatalf("closed budget-blocked stream Write error = %v; want %v", err, io.ErrClosedPipe)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("budget-blocked Write did not unblock on Stream.Close")
	}

	gate.ReleaseGate2()

	select {
	case err := <-close31ErrCh:
		if err != nil {
			t.Fatalf("dataStreams[31].Close() error = %v; want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dataStreams[31].Close() did not complete after releasing gate2")
	}

	for i := range numDataStrm - 1 {
		select {
		case err := <-dataWriteErrs[i]:
			if err != nil {
				t.Fatalf("dataStreams[%d].Write error = %v; want nil", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("dataStreams[%d].Write did not complete after releasing gate2", i)
		}
	}

	_ = openedClient.Close()
	_ = openedServer.Close()
	_ = readerClient.Close()
	_ = readerServer.Close()
	for i := range numDataStrm - 1 {
		_ = dataStreams[i].Close()
		_ = serverDataStreams[i].Close()
	}
	_ = serverDataStreams[numDataStrm-1].Close()
}

type resultCancelRaceConn struct {
	net.Conn
	pshWritten     chan struct{}
	releasePSH     chan struct{}
	triggerClose   chan struct{}
	releaseBarrier chan struct{}
	closedCh       chan struct{}
	closeOnce      sync.Once
	pshOnce        sync.Once
	barrierOnce    sync.Once
}

func newResultCancelRaceConn(c net.Conn) *resultCancelRaceConn {
	return &resultCancelRaceConn{
		Conn:           c,
		pshWritten:     make(chan struct{}, 1),
		releasePSH:     make(chan struct{}),
		triggerClose:   make(chan struct{}, 1),
		releaseBarrier: make(chan struct{}),
		closedCh:       make(chan struct{}),
	}
}

func (c *resultCancelRaceConn) ReleasePSH() {
	c.pshOnce.Do(func() { close(c.releasePSH) })
}

func (c *resultCancelRaceConn) ReleaseBarrier() {
	c.barrierOnce.Do(func() { close(c.releaseBarrier) })
}

func (c *resultCancelRaceConn) Write(p []byte) (int, error) {
	if len(p) >= 2 && p[1] == cmdPSH {
		n, err := c.Conn.Write(p)
		if err != nil {
			return n, err
		}
		select {
		case c.pshWritten <- struct{}{}:
		default:
		}
		select {
		case <-c.releasePSH:
		case <-c.closedCh:
			return 0, io.ErrClosedPipe
		}
		return n, nil
	}
	if len(p) >= 2 && p[1] == cmdNOP {
		select {
		case c.triggerClose <- struct{}{}:
		default:
		}
		select {
		case <-c.releaseBarrier:
		case <-c.closedCh:
			return 0, io.ErrClosedPipe
		}
	}
	return c.Conn.Write(p)
}

func (c *resultCancelRaceConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return c.Conn.Close()
}

func TestWriteFrameInternalResultAndCancelRace(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

		shaper := make(chan writeRequest)
		sess := &Session{
			config:     DefaultConfig(),
			done:       make(chan struct{}),
			writeDone:  make(chan struct{}),
			shaper:     shaper,
			activeCall: libsync.NewQuit(),
		}

		frame := newFrame(1, cmdPSH, 1)
		frame.data = []byte("payload")
		deadline := make(chan struct{})
		cancel := make(chan struct{})

		resCh := make(chan writeResult, 1)
		go func() {
			n, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA)
			resCh <- writeResult{n: n, err: err}
		}()

		req := <-shaper
		runtime.Gosched()

		req.result <- writeResult{n: len(frame.data), err: nil}
		close(cancel)

		res := <-resCh
		if res.n != len(frame.data) || res.err != io.ErrClosedPipe {
			t.Fatalf("writeFrameInternal = (%d, %v); want (%d, %v)",
				res.n, res.err, len(frame.data), io.ErrClosedPipe)
		}
	})

	t.Run("streamWrite", func(t *testing.T) {
		for _, version := range []int{1, 2} {
			for _, half := range []bool{false, true} {
				name := fmt.Sprintf("v%d/Close", version)
				if half {
					name = fmt.Sprintf("v%d/CloseWrite", version)
				}
				t.Run(name, func(t *testing.T) {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
					prevGC := debug.SetGCPercent(-1)
					defer debug.SetGCPercent(prevGC)

					const maxAttempts = 64
					observedRace := false

					for range maxAttempts {
						cfg := DefaultConfig()
						cfg.Version = version
						cfg.KeepAliveDisabled = true

						clientConn, serverConn := net.Pipe()
						raceConn := newResultCancelRaceConn(clientConn)

						clientSess, err := Client(raceConn, cfg)
						if err != nil {
							clientConn.Close()
							serverConn.Close()
							t.Fatal(err)
						}
						serverSess, err := Server(serverConn, cfg)
						if err != nil {
							clientSess.Close()
							serverConn.Close()
							t.Fatal(err)
						}

						var wg sync.WaitGroup
						cleanupIter := func() {
							raceConn.ReleasePSH()
							raceConn.ReleaseBarrier()
							clientSess.Close()
							serverSess.Close()
							wg.Wait()
						}

						cs, err := clientSess.OpenStream()
						if err != nil {
							cleanupIter()
							t.Fatal(err)
						}
						ss, err := serverSess.AcceptStream()
						if err != nil {
							cleanupIter()
							t.Fatal(err)
						}

						payload := []byte("payload")
						serverReadDone := make(chan struct{})
						wg.Add(1)
						go func() {
							defer wg.Done()
							buf := make([]byte, len(payload))
							_, _ = io.ReadFull(ss, buf)
							close(serverReadDone)
							_, _ = io.Copy(io.Discard, ss)
						}()

						type streamWriteOutcome struct {
							n               int
							err             error
							writeDoneClosed bool
						}
						writeResCh := make(chan streamWriteOutcome, 1)
						wg.Add(1)
						go func() {
							defer wg.Done()
							n, err := cs.Write(payload)
							writeDoneClosed := false
							select {
							case <-cs.writeDone:
								writeDoneClosed = true
							default:
							}
							writeResCh <- streamWriteOutcome{
								n:               n,
								err:             err,
								writeDoneClosed: writeDoneClosed,
							}
						}()

						select {
						case <-raceConn.pshWritten:
						case <-time.After(time.Second):
							cleanupIter()
							t.Fatal("sendLoop did not write cmdPSH")
						}
						select {
						case <-serverReadDone:
						case <-time.After(time.Second):
							cleanupIter()
							t.Fatal("server stream did not finish reading cmdPSH")
						}

						clientSess.shaper <- writeRequest{
							class:  CLSDATA,
							frame:  newFrame(byte(version), cmdNOP, 0),
							seq:    clientSess.requestID.Add(1),
							result: make(chan writeResult, 1),
						}
						waitSQ := time.Now().Add(time.Second)
						for clientSess.sq.Len() < 1 {
							if time.Now().After(waitSQ) {
								cleanupIter()
								t.Fatal("barrier NOP did not enter shaper queue")
							}
							runtime.Gosched()
						}

						closeErrCh := make(chan error, 1)
						closeParked := make(chan struct{})
						wg.Add(1)
						go func() {
							defer wg.Done()
							close(closeParked)
							select {
							case <-raceConn.triggerClose:
								if half {
									closeErrCh <- cs.CloseWrite()
								} else {
									closeErrCh <- cs.Close()
								}
							case <-clientSess.done:
							}
						}()
						<-closeParked
						runtime.Gosched()

						raceConn.ReleasePSH()

						var outcome streamWriteOutcome
						select {
						case outcome = <-writeResCh:
						case <-time.After(time.Second):
							cleanupIter()
							t.Fatal("timed out waiting for Stream.Write result")
						}

						raceConn.ReleaseBarrier()
						select {
						case err := <-closeErrCh:
							if err != nil {
								cleanupIter()
								t.Fatalf("close operation failed: %v", err)
							}
						case <-time.After(time.Second):
							cleanupIter()
							t.Fatal("timed out waiting for Close/CloseWrite to finish")
						}

						cleanupIter()

						if !outcome.writeDoneClosed {
							// Under -race, Go's randomizeScheduler may schedule
							// cs.Write ahead of the Close/CloseWrite goroutine;
							// before writeDone closes, Write must still succeed.
							if outcome.n != len(payload) || outcome.err != nil {
								t.Fatalf("pre-close Stream.Write = (%d, %v); want (%d, nil)",
									outcome.n, outcome.err, len(payload))
							}
							continue
						}

						if outcome.n != len(payload) || outcome.err != io.ErrClosedPipe {
							t.Fatalf("Stream.Write = (%d, %v); want (%d, %v)",
								outcome.n, outcome.err, len(payload), io.ErrClosedPipe)
						}
						observedRace = true
						break
					}

					if !observedRace {
						t.Fatalf("Close/CloseWrite did not win scheduler race before Write resumed across %d attempts", maxAttempts)
					}
				})
			}
		}
	})

	t.Run("bothPreReady", func(t *testing.T) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

		newMinimalSession := func(shaper chan writeRequest) *Session {
			return &Session{
				config:     DefaultConfig(),
				done:       make(chan struct{}),
				writeDone:  make(chan struct{}),
				shaper:     shaper,
				activeCall: libsync.NewQuit(),
			}
		}

		t.Run("cancelFirst", func(t *testing.T) {
			for range 100 {
				shaper := make(chan writeRequest)
				sess := newMinimalSession(shaper)
				frame := newFrame(1, cmdPSH, 1)
				frame.data = []byte("payload")
				deadline := make(chan struct{})
				cancel := make(chan struct{})

				resCh := make(chan writeResult, 1)
				go func() {
					n, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA)
					resCh <- writeResult{n: n, err: err}
				}()

				req := <-shaper
				runtime.Gosched()

				close(cancel)
				req.result <- writeResult{n: len(frame.data), err: nil}

				res := <-resCh
				if res.n != len(frame.data) || res.err != io.ErrClosedPipe {
					t.Fatalf("writeFrameInternal = (%d, %v); want (%d, %v)",
						res.n, res.err, len(frame.data), io.ErrClosedPipe)
				}
			}
		})

		t.Run("deadlineFirstWithSuccess", func(t *testing.T) {
			for range 100 {
				shaper := make(chan writeRequest)
				sess := newMinimalSession(shaper)
				frame := newFrame(1, cmdPSH, 1)
				frame.data = []byte("payload")
				deadline := make(chan struct{})
				cancel := make(chan struct{})

				resCh := make(chan writeResult, 1)
				go func() {
					n, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA)
					resCh <- writeResult{n: n, err: err}
				}()

				req := <-shaper
				runtime.Gosched()

				close(deadline)
				req.result <- writeResult{n: len(frame.data), err: nil}

				res := <-resCh
				if res.n != len(frame.data) || res.err != nil {
					t.Fatalf("writeFrameInternal = (%d, %v); want (%d, nil)",
						res.n, res.err, len(frame.data))
				}
			}
		})

		t.Run("deadlineFirstWithSocketErr", func(t *testing.T) {
			for range 100 {
				shaper := make(chan writeRequest)
				sess := newMinimalSession(shaper)
				frame := newFrame(1, cmdPSH, 1)
				frame.data = []byte("payload")
				deadline := make(chan struct{})
				cancel := make(chan struct{})

				resCh := make(chan writeResult, 1)
				go func() {
					n, err := writeFrameInternal(sess, frame, deadline, cancel, CLSDATA)
					resCh <- writeResult{n: n, err: err}
				}()

				req := <-shaper
				runtime.Gosched()

				close(deadline)
				req.result <- writeResult{n: 3, err: io.ErrShortWrite}

				res := <-resCh
				if res.n != 3 || res.err != io.ErrShortWrite {
					t.Fatalf("writeFrameInternal = (%d, %v); want (3, %v)",
						res.n, res.err, io.ErrShortWrite)
				}
			}
		})
	})
}

func TestWriteV2PreEnqueueTimeoutRollsBackNumWritten(t *testing.T) {
	const (
		frameSize  = 32768
		windowSize = 65536
	)

	cfg := DefaultConfig()
	cfg.Version = 2
	cfg.MaxFrameSize = frameSize
	cfg.MaxReceiveBuffer = windowSize
	cfg.MaxStreamBuffer = windowSize
	cfg.KeepAliveDisabled = true

	clientConn, serverConn := net.Pipe()
	gate := newGateWriteConn(clientConn)

	clientSess, err := Client(gate, cfg)
	if err != nil {
		clientConn.Close()
		serverConn.Close()
		t.Fatal(err)
	}
	serverSess, err := Server(serverConn, cfg)
	if err != nil {
		clientSess.Close()
		serverConn.Close()
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	t.Cleanup(func() {
		clientSess.Close()
		gate.UnblockWrites()
		serverSess.Close()
		wg.Wait()
	})

	openDrainedPair := func() *Stream {
		cs, err := clientSess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ss, err := serverSess.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, ss)
		}()
		return cs
	}

	csA1 := openDrainedPair()
	csA2 := openDrainedPair()

	csB, err := clientSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ssB, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}

	warmup := []byte{0}
	if n, err := csB.Write(warmup); err != nil || n != 1 {
		t.Fatalf("csB warmup Write = (%d, %v); want (1, nil)", n, err)
	}
	warmupRead := make([]byte, 1)
	if _, err := io.ReadFull(ssB, warmupRead); err != nil {
		t.Fatalf("ssB warmup ReadFull: %v", err)
	}
	waitWindowDeadline := time.Now().Add(time.Second)
	for atomic.LoadUint32(&csB.peerWindow) != windowSize || csB.peerConsumed.Load() != 1 {
		if time.Now().After(waitWindowDeadline) {
			t.Fatalf("csB peerWindow=%d peerConsumed=%d; want %d and 1",
				atomic.LoadUint32(&csB.peerWindow), csB.peerConsumed.Load(), windowSize)
		}
		time.Sleep(time.Millisecond)
	}

	started := gate.BlockWrites()

	filler := make([]byte, frameSize)
	fillerErrs := make(chan error, 2)
	for _, cs := range []*Stream{csA1, csA2} {
		wg.Add(1)
		go func(s *Stream) {
			defer wg.Done()
			_, err := s.Write(filler)
			fillerErrs <- err
		}(cs)
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("sendLoop did not enter blocked Write")
	}

	waitBudgetDeadline := time.Now().Add(time.Second)
	for {
		clientSess.writeBudget.mu.Lock()
		full := clientSess.writeBudget.usedBytes >= clientSess.writeBudget.limitBytes
		clientSess.writeBudget.mu.Unlock()
		if full {
			break
		}
		if time.Now().After(waitBudgetDeadline) {
			t.Fatal("writeBudget did not saturate")
		}
		time.Sleep(time.Millisecond)
	}

	blockedPayload := make([]byte, frameSize)
	for i := range 2 {
		if err := csB.SetWriteDeadline(time.Now().Add(15 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if n, err := csB.Write(blockedPayload); n != 0 || err != ErrTimeout {
			t.Fatalf("csB pre-enqueue Write %d = (%d, %v); want (0, %v)", i+1, n, err, ErrTimeout)
		}
	}

	if err := csB.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	gate.UnblockWrites()

	for i := range 2 {
		select {
		case err := <-fillerErrs:
			if err != nil {
				t.Fatalf("filler Write %d error = %v; want nil", i+1, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("filler Write %d did not complete after unblock", i+1)
		}
	}

	msg := []byte("recovered after pre-enqueue timeouts")
	if err := csB.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := csB.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("csB recovery Write = (%d, %v); want (%d, nil)", n, err, len(msg))
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(ssB, got); err != nil {
		t.Fatalf("ssB recovery ReadFull: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("ssB received %q; want %q", got, msg)
	}
}
