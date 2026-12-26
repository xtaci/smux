// MIT License
//
// Copyright (c) 2016-2026 xtaci
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package smux

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// writeResult records the payload bytes written and any resulting error.
type writeResult struct {
	n   int
	err error
}

// writeRequest represents a frame waiting to be written by sendLoop.
type writeRequest struct {
	class CLASSID
	frame Frame
	seq   uint32

	claimed atomic.Bool
	ready   chan struct{}
	result  chan writeResult
}

func (wr *writeRequest) sendReady() {
	wr.ready <- struct{}{}
}

func (wr *writeRequest) sendResult(n int, err error) {
	wr.result <- writeResult{n: n, err: err}
}

// writeRequestPool reduces allocation of writeRequest objects
var writeRequestPool = sync.Pool{
	New: func() any {
		r := new(writeRequest)
		r.ready = make(chan struct{}, 1)
		r.result = make(chan writeResult, 1)
		return r
	},
}

func drainChannel[T any](ch <-chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func freeWriteRequest(wr *writeRequest) {
	wr.class = 0
	wr.frame = Frame{}
	wr.seq = 0
	wr.claimed.Store(false)

	// Drain the channels to avoid blocking future sends if caller is Finalizer.
	drainChannel(wr.ready)
	drainChannel(wr.result)

	runtime.SetFinalizer(wr, nil)
	writeRequestPool.Put(wr)
}

func newWriteRequest(class CLASSID, frame Frame, seq uint32) *writeRequest {
	r := writeRequestPool.Get().(*writeRequest)
	r.class = class
	r.frame = frame
	r.seq = seq
	r.claimed.Store(false)
	runtime.SetFinalizer(r, freeWriteRequest)
	return r
}
