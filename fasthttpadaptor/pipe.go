package fasthttpadaptor

import (
	"io"
	"sync"
	"sync/atomic"
)

// pipeWriter is the end of the pipe that a handler which has flushed writes
// to. It gathers what the handler writes in a row, which would otherwise wait
// for the server and be sent write by write.
//
// Nothing waits in the buffer for a Flush that may not come, since the handler
// can wait for the client to react to what it wrote: the write that begins a
// buffer has a goroutine hand it over.
type pipeWriter struct {
	pipe *io.PipeWriter

	mu sync.Mutex
	// sending is whether the pipe is being written to, which takes as long as
	// the client does. The others wait for sent meanwhile, and not for mu, as
	// testing/synctest does not count a goroutine that waits for a mutex as
	// blocked.
	sending bool
	sent    sync.Cond
	// buf is nil while there is nothing in it, so that a stream of events,
	// which idles for most of its life, keeps no buffer.
	buf *buffer
	// delivering is whether a goroutine is about to hand buf over.
	delivering bool
	// run is deliver, for the start of such a goroutine not to allocate.
	run func()
	// writes counts the writes since the last Flush, and several is whether
	// that Flush followed more than one.
	writes  int
	several bool
	// err is what writes return once the handler or the server closed the pipe.
	err error
	// unread is how much of what is being written to the pipe the server has
	// not read yet.
	unread atomic.Int64
}

// newPipe is io.Pipe with a pipeWriter at the end that is written to.
func newPipe() (*io.PipeReader, *pipeWriter) {
	r, w := io.Pipe()
	p := &pipeWriter{pipe: w}
	p.sent.L = &p.mu
	return r, p
}

func (p *pipeWriter) Write(b []byte) (int, error) {
	p.lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return 0, p.err
	}
	if len(b) == 0 {
		return 0, nil
	}
	p.writes++
	if p.buf != nil && len(p.buf.data)+len(b) > bufferSize {
		if err := p.handOver(); err != nil {
			return 0, err
		}
	}
	if p.buf == nil {
		if len(b) >= bufferSize || p.writes == 1 && !p.several {
			// It fills a buffer, or it is probably a whole event, as the last
			// one was a single write, and a Flush follows.
			return p.send(b)
		}
		p.buf = acquireBuffer()
		if !p.delivering {
			p.delivering = true
			if p.run == nil {
				p.run = p.deliver
			}
			go p.run()
		}
	}
	p.buf.data = append(p.buf.data, b...)
	return len(b), nil
}

func (p *pipeWriter) deliver() {
	p.lock()
	defer p.mu.Unlock()
	p.delivering = false
	_ = p.handOver()
}

// Flush returns once the server has read what was written before it, so that
// a client that reads slowly holds up a handler that flushes. It fails if the
// server will not read all of that, whoever has handed it over.
func (p *pipeWriter) Flush() error {
	p.lock()
	defer p.mu.Unlock()
	_ = p.handOver()
	if p.writes > 0 {
		p.several, p.writes = p.writes > 1, 0
	}
	return p.err
}

func (p *pipeWriter) Close() error {
	return p.CloseWithError(nil)
}

// CloseWithError ends the pipe with err, or io.EOF if err is nil, after what
// was written before.
func (p *pipeWriter) CloseWithError(err error) error {
	p.lock()
	defer p.mu.Unlock()
	_ = p.handOver()
	p.err = io.ErrClosedPipe
	return p.pipe.CloseWithError(err)
}

func (p *pipeWriter) lock() {
	p.mu.Lock()
	for p.sending {
		p.sent.Wait()
	}
}

// handOver sends the buffer and gives it up. Like send, it is called with mu
// held, and fails only once the server is done with the stream.
func (p *pipeWriter) handOver() error {
	if p.buf == nil {
		return nil
	}
	_, err := p.send(p.buf.data)
	p.buf.data = p.buf.data[:0]
	bufferPool.Put(p.buf)
	p.buf = nil
	return err
}

func (p *pipeWriter) send(b []byte) (int, error) {
	p.sending = true
	p.mu.Unlock()
	p.unread.Add(int64(len(b)))
	n, err := p.pipe.Write(b)
	p.mu.Lock()
	p.sending = false
	if err != nil {
		p.err = err
	}
	p.sent.Broadcast()
	return n, err
}
