package nbhttp

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lesismal/nbio/mempool"
)

// ownershipAllocator wraps a real allocator and tracks which buffers are
// currently owned by a response. A Free of a buffer that is not currently
// owned means some response returned its buffer to the pool more than once.
type ownershipAllocator struct {
	base mempool.Allocator

	mu          sync.Mutex
	live        map[*[]byte]bool
	doubleFrees int
}

func newOwnershipAllocator(base mempool.Allocator) *ownershipAllocator {
	return &ownershipAllocator{
		base: base,
		live: make(map[*[]byte]bool),
	}
}

func (a *ownershipAllocator) Malloc(size int) *[]byte {
	pbuf := a.base.Malloc(size)
	a.mu.Lock()
	a.live[pbuf] = true
	a.mu.Unlock()
	return pbuf
}

func (a *ownershipAllocator) Realloc(pbuf *[]byte, size int) *[]byte {
	out := a.base.Realloc(pbuf, size)
	a.mu.Lock()
	if out != pbuf {
		delete(a.live, pbuf)
		a.live[out] = true
	}
	a.mu.Unlock()
	return out
}

func (a *ownershipAllocator) Append(pbuf *[]byte, more ...byte) *[]byte {
	return a.base.Append(pbuf, more...)
}

func (a *ownershipAllocator) AppendString(pbuf *[]byte, more string) *[]byte {
	return a.base.AppendString(pbuf, more)
}

func (a *ownershipAllocator) Free(pbuf *[]byte) {
	if pbuf == nil {
		return
	}
	a.mu.Lock()
	if !a.live[pbuf] {
		a.doubleFrees++
	} else {
		delete(a.live, pbuf)
	}
	a.mu.Unlock()
	a.base.Free(pbuf)
}

func (a *ownershipAllocator) doubleFreeCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.doubleFrees
}

func (a *ownershipAllocator) liveCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.live)
}

// useOwnershipAllocator replaces the package-global default pool for the
// duration of a test. Tests using it must not be marked parallel.
func useOwnershipAllocator(t *testing.T) *ownershipAllocator {
	t.Helper()
	tracker := newOwnershipAllocator(mempool.New(1024, 1024*1024))
	old := mempool.DefaultMemPool
	mempool.DefaultMemPool = tracker
	t.Cleanup(func() {
		mempool.DefaultMemPool = old
	})
	return tracker
}

func newChunkedTestResponse(t *testing.T, conn net.Conn) *Response {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	res := NewResponse(&Parser{Conn: conn, Engine: NewEngine(Config{})}, req)
	res.WriteHeader(http.StatusOK)
	return res
}

// A chunked response that already has a cached buffer and then writes at least
// maxPacketSize bytes must not return its cached buffer to the pool until its
// last use in writeChunk.
func TestResponseWriteChunkLargeWriteOwnsBufferOnce(t *testing.T) {
	tracker := useOwnershipAllocator(t)
	conn := &responseTestConn{}
	res := newChunkedTestResponse(t, conn)
	defer releaseResponse(res)

	if _, err := res.Write([]byte("head")); err != nil {
		t.Fatal(err)
	}
	if res.buffer == nil {
		t.Fatal("expected the response header to be buffered before the large write")
	}

	if _, err := res.Write(bytes.Repeat([]byte("a"), maxPacketSize)); err != nil {
		t.Fatal(err)
	}
	if got := tracker.doubleFreeCount(); got != 0 {
		t.Fatalf("writeChunk returned a pooled buffer more than once: %d double frees", got)
	}
}

// If the cached buffer pushes the chunk over maxPacketSize and the next data
// payload alone is small, writeChunk retains the buffer in res.buffer. The
// retained buffer must still be owned by the response until flush frees it.
func TestResponseWriteChunkRetainedBufferFreedOnce(t *testing.T) {
	tracker := useOwnershipAllocator(t)
	conn := &responseTestConn{}
	res := newChunkedTestResponse(t, conn)
	defer releaseResponse(res)

	if _, err := res.Write(bytes.Repeat([]byte("a"), maxPacketSize-1000)); err != nil {
		t.Fatal(err)
	}
	if res.buffer == nil {
		t.Fatal("expected a cached chunk buffer near maxPacketSize")
	}
	if _, err := res.Write(bytes.Repeat([]byte("b"), 1000)); err != nil {
		t.Fatal(err)
	}
	if res.buffer == nil {
		t.Fatal("expected the small remainder chunk to stay buffered")
	}

	if err := res.flush(conn); err != nil {
		t.Fatal(err)
	}
	if got := tracker.doubleFreeCount(); got != 0 {
		t.Fatalf("retained buffer was returned to the pool more than once: %d double frees", got)
	}
	if got := tracker.liveCount(); got != 0 {
		t.Fatalf("%d pooled buffers were not released after flush", got)
	}
}

type responseFailWriteConn struct {
	responseTestConn
	writes int
	failAt int
	err    error
}

func (c *responseFailWriteConn) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == c.failAt {
		return 0, c.err
	}
	return c.Buffer.Write(p)
}

func TestResponseWriteChunkWriteErrorReleasesBufferOnce(t *testing.T) {
	writeErr := errors.New("write failed")
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("write %d", failAt), func(t *testing.T) {
			tracker := useOwnershipAllocator(t)
			conn := &responseFailWriteConn{failAt: failAt, err: writeErr}
			res := newChunkedTestResponse(t, conn)
			defer releaseResponse(res)

			if _, err := res.Write([]byte("head")); err != nil {
				t.Fatal(err)
			}
			if _, err := res.Write(bytes.Repeat([]byte("a"), maxPacketSize)); !errors.Is(err, writeErr) {
				t.Fatalf("Write error = %v, want %v", err, writeErr)
			}
			if res.buffer != nil {
				t.Fatal("response retained a buffer after the write error")
			}
			if got := tracker.doubleFreeCount(); got != 0 {
				t.Fatalf("write error path returned a pooled buffer more than once: %d double frees", got)
			}
		})
	}
}
