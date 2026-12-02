package stackless

import (
	"runtime"
	"sync"
)

// NewFunc returns stackless wrapper for the function f.
//
// Unlike f, the returned stackless wrapper doesn't use stack space
// on the goroutine that calls it.
// The wrapper may save a lot of stack space if the following conditions
// are met:
//
//   - f doesn't contain blocking calls on network, I/O or channels;
//   - f uses a lot of stack space;
//   - the wrapper is called from high number of concurrent goroutines.
//
// The stackless wrapper returns false if the call cannot be processed
// at the moment due to high load.
func NewFunc(f func(ctx any)) func(ctx any) bool {
	if f == nil {
		// developer sanity-check
		panic("BUG: f cannot be nil")
	}

	funcWorkCh := make(chan *funcWork, runtime.GOMAXPROCS(-1)*2048)
	onceInit := func() {
		n := runtime.GOMAXPROCS(-1)
		for range n {
			go funcWorker(funcWorkCh, f)
		}
	}
	var once sync.Once

	return func(ctx any) bool {
		once.Do(onceInit)
		fw := getFuncWork()
		fw.ctx = ctx

		select {
		case funcWorkCh <- fw:
		default:
			putFuncWork(fw)
			return false
		}
		<-fw.done
		putFuncWork(fw)
		return true
	}
}

// NewBlockingFunc returns a stackless wrapper for the function f that blocks
// until a worker slot is available when the queue is full instead of dropping
// the call.
//
// Unlike f, the returned stackless wrapper doesn't use stack space
// on the goroutine that calls it. See NewFunc for the conditions under which
// this saves stack space.
//
// Calling the returned wrapper recursively from inside f can deadlock: with a
// single worker (for example, GOMAXPROCS(1)), the recursive call waits for the
// worker that is already running f even if the queue has room.
func NewBlockingFunc(f func(ctx any)) func(ctx any) {
	n := runtime.GOMAXPROCS(-1)
	dispatch, _ := newBlockingFunc(f, n, n*2048, nil)
	return dispatch
}

// newBlockingFunc creates a blocking stackless wrapper with the given worker
// count and queue size. The returned stop function closes the worker channel
// so worker goroutines exit; stop can only be called once no dispatch calls
// are running, otherwise a blocked send will panic. If non-nil, onFull is
// called when a dispatch encounters a full queue before blocking on the send.
func newBlockingFunc(f func(ctx any), workers, queueSize int, onFull func()) (dispatch func(ctx any), stop func()) {
	if f == nil {
		// developer sanity-check
		panic("BUG: f cannot be nil")
	}
	workers = max(workers, 1)
	queueSize = max(queueSize, 1)

	funcWorkCh := make(chan *funcWork, queueSize)
	onceInit := func() {
		for range workers {
			go funcWorker(funcWorkCh, f)
		}
	}
	var once sync.Once

	dispatch = func(ctx any) {
		once.Do(onceInit)
		fw := getFuncWork()
		fw.ctx = ctx
		if onFull != nil {
			select {
			case funcWorkCh <- fw:
			default:
				onFull()
				funcWorkCh <- fw
			}
		} else {
			funcWorkCh <- fw
		}
		<-fw.done
		putFuncWork(fw)
	}
	// stop can only be called once no dispatch calls are running,
	// otherwise a blocked send on funcWorkCh will panic.
	stop = func() {
		close(funcWorkCh)
	}
	return dispatch, stop
}

func funcWorker(funcWorkCh <-chan *funcWork, f func(ctx any)) {
	for fw := range funcWorkCh {
		f(fw.ctx)
		fw.done <- struct{}{}
	}
}

func getFuncWork() *funcWork {
	v := funcWorkPool.Get()
	if v == nil {
		v = &funcWork{
			done: make(chan struct{}, 1),
		}
	}
	return v.(*funcWork) //nolint:forcetypeassert
}

func putFuncWork(fw *funcWork) {
	fw.ctx = nil
	funcWorkPool.Put(fw)
}

var funcWorkPool sync.Pool

type funcWork struct {
	ctx  any
	done chan struct{}
}
