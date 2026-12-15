package http2

import "time"

// streamWorker runs one stream job at a time, parked between streams so a
// slow handler cannot stall frame processing. The free list needs no lock:
// only the connection owner touches it.
type streamWorker struct {
	conn        *serverConn
	stream      chan *serverStream
	lastUseTime time.Time
	// registered is the worker's place in conn.allWorkers, so that the
	// workers of a burst that go idle together leave it without a search
	// each.
	registered int
}

// maxIdleStreamWorkerDuration keeps a burst of concurrency from pinning
// goroutines for the life of the connection.
const maxIdleStreamWorkerDuration = 10 * time.Second

// workerIdleLimit is how long a parked worker is kept.
func (c *serverConn) workerIdleLimit() time.Duration {
	if c.config.workerIdleLimit != 0 {
		return c.config.workerIdleLimit
	}
	return maxIdleStreamWorkerDuration
}

// streamJob is the user callback a worker runs for a stream.
type streamJob uint8

const (
	jobNone streamJob = iota
	// jobHandler runs Server.Handler.
	jobHandler
	// jobExpect answers Expect: 100-continue through ExpectHandler or
	// ContinueHandler.
	jobExpect
	// jobError runs Server.ErrorHandler for a request refused before its
	// handler.
	jobError
)

// streamJobState is where a stream stands with the worker bound.
type streamJobState uint8

const (
	jobStateNone streamJobState = iota
	jobStateQueued
	jobStateRunning
	// jobStateAwaitingBody follows an accepted Expect on a buffered request:
	// the handler starts at END_STREAM.
	jobStateAwaitingBody
	// jobStateFinished means no job will start for the stream again.
	jobStateFinished
)

// startJob gives the stream's RequestCtx to a job: it runs at once while fewer
// than maxConcurrentStreams requests hold a slot, else it waits in FIFO
// order. A stream that has its slot runs in it: the handler after an Expect
// job, or an error handler, doesn't wait behind the queue for a slot its own
// stream holds. Pushes have their own limit and never wait.
func (c *serverConn) startJob(stream *serverStream, kind streamJob) {
	stream.job = kind
	stream.handlerStarted = true
	stream.handlerDone = false
	if stream.isPush || stream.holdsJobSlot || c.runningJobs < c.config.maxConcurrentStreams {
		c.runJob(stream)
		return
	}
	stream.jobState = jobStateQueued
	c.jobQueue = append(c.jobQueue, stream)
}

func (c *serverConn) runJob(stream *serverStream) {
	stream.jobState = jobStateRunning
	if !stream.isPush {
		c.reserveJobSlot(stream)
	}
	// A timed-out handler may keep changing its request; its timeout
	// response is framed from these.
	stream.headRequest = stream.request.Request.Header.IsHead()
	stream.connectRequest = stream.request.Request.Header.IsConnect()
	stream.handlerGen = c.handlerGen
	c.pendingHandlers++
	worker := c.acquireStreamWorker()
	stream.worker = worker
	stream.work.Add(1)
	worker.stream <- stream
}

// finishStreamWork ends a job, a StreamHandler, a pump or a Close of the
// stream's and reports it to the event loop. The command is made before the
// call and nothing reads the stream after it: once its work is back, a
// connection that ended may finalize the stream and give it to the pool,
// while this goroutine still posts. Only the connection's end drops the
// command. A reset doesn't: the stream's slot waits for the completion.
func (c *serverConn) finishStreamWork(stream *serverStream, command *serverCommand) {
	stream.work.Done()
	select {
	case c.commands <- *command:
	case <-c.ctx.Done():
	}
}

// reserveJobSlot counts stream's request toward the job bound, once. The slot
// is the request's from its first job on until its RequestCtx has been
// released by whatever used it last, see returnCharges: it isn't given up
// and taken again between a handler, the pump of its response and what
// outlives the stream, or something else could take it in between and the
// bound would be exceeded when the request came back for it.
func (c *serverConn) reserveJobSlot(stream *serverStream) {
	if stream.holdsJobSlot {
		return
	}
	stream.holdsJobSlot = true
	c.runningJobs++
}

func (c *serverConn) releaseJobSlot(stream *serverStream) {
	if !stream.holdsJobSlot {
		return
	}
	stream.holdsJobSlot = false
	c.runningJobs--
}

// dispatchQueuedJobs starts queued jobs in order while slots are free.
func (c *serverConn) dispatchQueuedJobs() {
	for c.jobQueueHead < len(c.jobQueue) && c.runningJobs < c.config.maxConcurrentStreams {
		stream := c.jobQueue[c.jobQueueHead]
		c.jobQueue[c.jobQueueHead] = nil
		c.jobQueueHead++
		c.runJob(stream)
	}
	switch {
	case c.jobQueueHead == len(c.jobQueue):
		c.jobQueue = c.jobQueue[:0]
		c.jobQueueHead = 0
	case c.jobQueueHead >= 32 && c.jobQueueHead > len(c.jobQueue)/2:
		// A queue that never empties sheds its dispatched prefix.
		n := copy(c.jobQueue, c.jobQueue[c.jobQueueHead:])
		clear(c.jobQueue[n:])
		c.jobQueue = c.jobQueue[:n]
		c.jobQueueHead = 0
	}
}

// dequeueJob drops a queued stream; its job never ran, so nothing owns its
// RequestCtx.
func (c *serverConn) dequeueJob(stream *serverStream) {
	if stream.jobState != jobStateQueued {
		return
	}
	for i := c.jobQueueHead; i < len(c.jobQueue); i++ {
		if c.jobQueue[i] != stream {
			continue
		}
		copy(c.jobQueue[i:], c.jobQueue[i+1:])
		c.jobQueue[len(c.jobQueue)-1] = nil
		c.jobQueue = c.jobQueue[:len(c.jobQueue)-1]
		break
	}
	stream.job = jobNone
	stream.jobState = jobStateFinished
	stream.handlerStarted = false
}

func (c *serverConn) acquireStreamWorker() *streamWorker {
	if last := len(c.idleWorkers) - 1; last >= 0 {
		worker := c.idleWorkers[last]
		c.idleWorkers[last] = nil
		c.idleWorkers = c.idleWorkers[:last]
		return worker
	}
	// Buffered: this worker has not reached its receive yet, and the owner
	// must not wait for it to be scheduled.
	worker := &streamWorker{conn: c, stream: make(chan *serverStream, 1), registered: len(c.allWorkers)}
	c.allWorkers = append(c.allWorkers, worker)
	c.workers.Go(worker.run)
	return worker
}

// releaseStreamWorker parks a worker for reuse. The free list is a stack, so
// the workers at its bottom are the ones that go idle.
func (c *serverConn) releaseStreamWorker(stream *serverStream) {
	worker := stream.worker
	if worker == nil {
		return
	}
	stream.worker = nil
	worker.lastUseTime = c.cycleTime
	c.idleWorkers = append(c.idleWorkers, worker)
	c.armWorkerReap()
}

// armWorkerReap schedules the event loop's reap for the oldest parked worker
// unless one is pending; a pending one re-arms itself while workers remain.
// An expiry that finds no parked worker does nothing.
func (c *serverConn) armWorkerReap() {
	if c.workerReapArmed || len(c.idleWorkers) == 0 {
		return
	}
	delay := max(c.workerIdleLimit()-c.cycleTime.Sub(c.idleWorkers[0].lastUseTime), 0)
	if c.workerReapTimer == nil {
		c.workerReapTimer = time.NewTimer(delay)
	} else {
		c.workerReapTimer.Reset(delay)
	}
	c.workerReapArmed = true
}

// reapIdleStreamWorkers stops workers parked too long. The free list is
// ordered by release time, so they are a prefix of it.
func (c *serverConn) reapIdleStreamWorkers() {
	if len(c.idleWorkers) == 0 {
		return
	}
	expiry := time.Now().Add(-c.workerIdleLimit())
	expired := 0
	for expired < len(c.idleWorkers) && c.idleWorkers[expired].lastUseTime.Before(expiry) {
		expired++
	}
	if expired == 0 {
		return
	}
	for _, worker := range c.idleWorkers[:expired] {
		close(worker.stream)
		c.forgetStreamWorker(worker)
	}
	remaining := copy(c.idleWorkers, c.idleWorkers[expired:])
	clear(c.idleWorkers[remaining:])
	c.idleWorkers = c.idleWorkers[:remaining]
}

// forgetStreamWorker takes worker out of allWorkers; the last one takes its
// place.
func (c *serverConn) forgetStreamWorker(worker *streamWorker) {
	last := len(c.allWorkers) - 1
	moved := c.allWorkers[last]
	c.allWorkers[worker.registered] = moved
	moved.registered = worker.registered
	c.allWorkers[last] = nil
	c.allWorkers = c.allWorkers[:last]
}

// stopStreamWorkers must precede workers.Wait; a worker inside a handler exits
// once that handler returns.
func (c *serverConn) stopStreamWorkers() {
	for _, worker := range c.allWorkers {
		close(worker.stream)
	}
	c.allWorkers = nil
	c.idleWorkers = nil
}

func (w *streamWorker) run() {
	for stream := range w.stream {
		switch stream.job {
		case jobExpect:
			w.conn.runExpectJob(stream)
		case jobError:
			w.conn.runErrorJob(stream)
		default:
			w.conn.runHandler(stream)
		}
	}
}
