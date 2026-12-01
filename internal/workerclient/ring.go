package workerclient

import (
	"sync"

	"github.com/steveyegge/gastown/internal/sockproto"
)

// defaultExecBuffer is the output an exec keeps for a launcher that is absent
// or behind (Config.ExecBuffer).
const defaultExecBuffer = 1 << 20

// outRing holds the most recent max bytes of an exec's output as
// (stream, bytes) chunks, so pipe mode keeps stdout and stderr apart. Every
// byte produced has an offset: total counts them all, including the ones the
// ring no longer holds. Memory only, never written to disk: it is terminal
// output and can contain whatever the agent printed.
type outRing struct {
	mu     sync.Mutex
	cond   *sync.Cond
	max    int
	chunks []ringChunk
	size   int    // bytes held
	total  uint64 // bytes produced; the offset of the next byte
	closed bool   // no more output will be produced

	// hold makes append wait for an attached reader rather than drop bytes it
	// has not read yet. It is set when a dropped stream cancels the exec
	// (detach timeout 0): nothing could resume a reader that fell behind, so
	// the agent keeps the backpressure it had before the ring existed.
	hold    bool
	reading bool
	readPos uint64

	// onHold, when set, is called with readPos each time append is about to
	// wait for the reader — a test seam. It runs under mu, so it must not call
	// back into the ring. nil in production.
	onHold func(readPos uint64)
}

type ringChunk struct {
	t sockproto.FrameType
	b []byte
}

func newOutRing(max int, hold bool) *outRing {
	if max <= 0 {
		max = defaultExecBuffer
	}
	r := &outRing{max: max, hold: hold}
	r.cond = sync.NewCond(&r.mu)
	return r
}

// append adds output, dropping the oldest bytes beyond max. Without hold it
// never blocks, so the agent never blocks on output, whether a launcher is
// attached, slow or absent.
func (r *outRing) append(t sockproto.FrameType, p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(p) > 0 && !r.closed {
		n := min(len(p), r.max)
		for r.hold && r.reading && !r.closed && r.readPos+uint64(r.max) < r.total+uint64(n) {
			if r.onHold != nil {
				r.onHold(r.readPos)
			}
			r.cond.Wait()
		}
		r.chunks = append(r.chunks, ringChunk{t: t, b: append([]byte(nil), p[:n]...)})
		r.size += n
		r.total += uint64(n)
		for r.size > r.max {
			excess := r.size - r.max
			if first := r.chunks[0].b; len(first) <= excess {
				r.size -= len(first)
				r.chunks = r.chunks[1:]
			} else {
				r.chunks[0].b = first[excess:]
				r.size -= excess
			}
		}
		p = p[n:]
		r.cond.Broadcast()
	}
}

// next returns the output at offset pos: the rest of the chunk that holds it.
// It blocks until there is some, and returns no bytes when the ring is closed
// and pos is its end, or when stop reports true (whoever makes stop true must
// call wake). lost is non-zero, with no bytes, when pos is older than
// anything the ring still holds: the count of bytes between pos and the
// oldest one kept.
func (r *outRing) next(pos uint64, stop func() bool) (t sockproto.FrameType, b []byte, lost uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		if stop != nil && stop() {
			return 0, nil, 0
		}
		if start := r.total - uint64(r.size); pos < start {
			return 0, nil, start - pos
		}
		// Newest first: a reader that keeps up wants the last chunk.
		off := r.total
		for i := len(r.chunks) - 1; i >= 0 && pos < off; i-- {
			off -= uint64(len(r.chunks[i].b))
			if pos >= off {
				b = r.chunks[i].b[pos-off:]
				if r.reading {
					r.readPos = pos + uint64(len(b))
					r.cond.Broadcast()
				}
				return r.chunks[i].t, b, 0
			}
		}
		if r.closed {
			return 0, nil, 0
		}
		r.cond.Wait()
	}
}

// attachReader and detachReader bracket a stream's use of the ring; they
// matter only with hold.
func (r *outRing) attachReader(pos uint64) {
	r.mu.Lock()
	r.reading, r.readPos = true, pos
	r.mu.Unlock()
}

func (r *outRing) detachReader() {
	r.mu.Lock()
	r.reading = false
	r.cond.Broadcast()
	r.mu.Unlock()
}

// release stops append waiting for a reader, for good. An exec that is being
// ended must have its terminal drained whatever its launcher is doing: a pty
// child cannot finish exiting while its output sits unread.
func (r *outRing) release() {
	r.mu.Lock()
	r.hold = false
	r.cond.Broadcast()
	r.mu.Unlock()
}

// close marks the end of the output. Idempotent.
func (r *outRing) close() {
	r.mu.Lock()
	r.closed = true
	r.cond.Broadcast()
	r.mu.Unlock()
}

// wake makes a blocked next re-evaluate its stop function.
func (r *outRing) wake() {
	r.mu.Lock()
	r.cond.Broadcast()
	r.mu.Unlock()
}

// produced is the offset of the next byte.
func (r *outRing) produced() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}
