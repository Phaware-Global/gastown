package workerclient

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/sockproto"
)

// readAll reads the ring from pos to its current end without blocking: the
// ring must be closed.
func readAll(r *outRing, pos uint64) (out []byte, streams []sockproto.FrameType) {
	for {
		t, b, lost := r.next(pos, nil)
		if b == nil || lost > 0 {
			return out, streams
		}
		out = append(out, b...)
		streams = append(streams, t)
		pos += uint64(len(b))
	}
}

// TestOutRing_WrapAndOffsets pins the ring's arithmetic: every byte produced
// has an offset, the ring keeps exactly the most recent max bytes, a reader
// inside that window gets every byte in order from its offset, and a reader
// behind it is told how many bytes are gone.
func TestOutRing_WrapAndOffsets(t *testing.T) {
	r := newOutRing(10, false)
	r.append(sockproto.FrameStdout, []byte("abcdef")) // offsets 0..5
	r.append(sockproto.FrameStderr, []byte("ghij"))   // 6..9: exactly full
	r.append(sockproto.FrameStdout, []byte("klm"))    // 10..12: drops "abc"
	require.Equal(t, uint64(13), r.produced())
	r.close()

	// The oldest chunk was trimmed, not dropped whole: the window is byte-exact.
	out, streams := readAll(r, 3)
	assert.Equal(t, "defghijklm", string(out))
	assert.Equal(t, []sockproto.FrameType{sockproto.FrameStdout, sockproto.FrameStderr, sockproto.FrameStdout}, streams,
		"chunks keep their stream, so pipe mode keeps stdout and stderr apart")

	// From the middle of a chunk.
	out, _ = readAll(r, 8)
	assert.Equal(t, "ijklm", string(out))

	// At the end of a closed ring there is nothing, and nothing lost.
	_, b, lost := r.next(13, nil)
	assert.Nil(t, b)
	assert.Zero(t, lost)

	// Behind the window: the gap is reported, never papered over.
	_, b, lost = r.next(0, nil)
	assert.Nil(t, b)
	assert.Equal(t, uint64(3), lost)
	_, b, lost = r.next(2, nil)
	assert.Nil(t, b)
	assert.Equal(t, uint64(1), lost)
}

// A single write larger than the ring keeps its tail, and the counter still
// counts all of it.
func TestOutRing_WriteLargerThanTheRing(t *testing.T) {
	r := newOutRing(4, false)
	r.append(sockproto.FrameStdout, []byte("0123456789"))
	r.close()
	assert.Equal(t, uint64(10), r.produced())
	out, _ := readAll(r, 6)
	assert.Equal(t, "6789", string(out))
	_, _, lost := r.next(0, nil)
	assert.Equal(t, uint64(6), lost)
}

// TestOutRing_AppendNeverBlocksWithoutHold: with nobody reading, any amount of
// output is absorbed at once.
func TestOutRing_AppendNeverBlocksWithoutHold(t *testing.T) {
	r := newOutRing(1024, false)
	r.attachReader(0) // attached, and never reads
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := bytes.Repeat([]byte("x"), 700)
		for i := 0; i < 1000; i++ {
			r.append(sockproto.FrameStdout, chunk)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("append blocked on a reader that is not reading")
	}
	assert.Equal(t, uint64(700_000), r.produced())
}

// TestOutRing_HoldWaitsForTheReaderOnly pins the detach-timeout-0 mode: an
// attached reader is never overrun, and a reader that goes away releases the
// writer.
func TestOutRing_HoldWaitsForTheReaderOnly(t *testing.T) {
	r := newOutRing(8, true)
	r.attachReader(0)
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		r.append(sockproto.FrameStdout, []byte("01234567")) // fills the ring
		r.append(sockproto.FrameStdout, []byte("89"))       // must wait for the reader
	}()
	select {
	case <-wrote:
		t.Fatal("append overran an attached reader")
	case <-time.After(200 * time.Millisecond):
	}
	_, b, lost := r.next(0, nil)
	require.Zero(t, lost)
	require.Equal(t, "01234567", string(b))
	select {
	case <-wrote:
	case <-time.After(10 * time.Second):
		t.Fatal("append did not resume once the reader caught up")
	}

	// Nobody attached: nothing to wait for.
	r.detachReader()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.append(sockproto.FrameStdout, bytes.Repeat([]byte("y"), 100))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("append waited with no reader attached")
	}
}

// A blocked reader returns when its stop function turns true and it is woken.
func TestOutRing_NextStops(t *testing.T) {
	r := newOutRing(8, false)
	stop := make(chan struct{})
	got := make(chan []byte, 1)
	go func() {
		_, b, _ := r.next(0, func() bool { return isClosed(stop) })
		got <- b
	}()
	close(stop)
	r.wake()
	select {
	case b := <-got:
		assert.Nil(t, b)
	case <-time.After(10 * time.Second):
		t.Fatal("next ignored its stop function")
	}
}
