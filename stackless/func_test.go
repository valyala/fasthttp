package stackless

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewFuncSimple(t *testing.T) {
	t.Parallel()

	var n atomic.Uint64
	f := NewFunc(func(ctx any) {
		n.Add(uint64(ctx.(int))) //nolint:forcetypeassert
	})

	iterations := 4 * 1024
	for range iterations {
		if !f(2) {
			t.Fatalf("f mustn't return false")
		}
	}
	if got := n.Load(); got != uint64(2*iterations) {
		t.Fatalf("Unexpected n: %d. Expecting %d", got, 2*iterations)
	}
}

func TestNewFuncMulti(t *testing.T) {
	t.Parallel()

	var n1, n2 atomic.Uint64
	f1 := NewFunc(func(ctx any) {
		n1.Add(uint64(ctx.(int))) //nolint:forcetypeassert
	})
	f2 := NewFunc(func(ctx any) {
		n2.Add(uint64(ctx.(int))) //nolint:forcetypeassert
	})

	iterations := 4 * 1024

	f1Done := make(chan error, 1)
	go func() {
		var err error
		for range iterations {
			if !f1(3) {
				err = errors.New("f1 mustn't return false")
				break
			}
		}
		f1Done <- err
	}()

	f2Done := make(chan error, 1)
	go func() {
		var err error
		for range iterations {
			if !f2(5) {
				err = errors.New("f2 mustn't return false")
				break
			}
		}
		f2Done <- err
	}()

	select {
	case err := <-f1Done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timeout")
	}

	select {
	case err := <-f2Done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timeout")
	}

	if got1 := n1.Load(); got1 != uint64(3*iterations) {
		t.Fatalf("unexpected n1: %d. Expecting %d", got1, 3*iterations)
	}
	if got2 := n2.Load(); got2 != uint64(5*iterations) {
		t.Fatalf("unexpected n2: %d. Expecting %d", got2, 5*iterations)
	}
}

func TestNewBlockingFuncSimple(t *testing.T) {
	t.Parallel()

	var n atomic.Uint64
	f := NewBlockingFunc(func(ctx any) {
		n.Add(uint64(ctx.(int))) //nolint:forcetypeassert
	})

	iterations := 4 * 1024
	for range iterations {
		f(2)
	}
	if got := n.Load(); got != uint64(2*iterations) {
		t.Fatalf("unexpected n: %d. Expecting %d", got, 2*iterations)
	}
}

func TestNewBlockingFuncHighLoad(t *testing.T) {
	t.Parallel()

	const (
		workers   = 2
		queueSize = 2
		callers   = 16
	)

	type workItem struct {
		in  int
		out int
	}

	var (
		active      atomic.Int32
		maxActive   atomic.Int32
		entered     = make(chan struct{}, callers)
		queueFull   = make(chan struct{}, callers)
		release     = make(chan struct{})
		releaseOnce sync.Once
	)
	closeRelease := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}

	dispatch, stop := newBlockingFunc(func(ctx any) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		entered <- struct{}{}
		<-release

		item := ctx.(*workItem) //nolint:forcetypeassert
		item.out = item.in * 2
	}, workers, queueSize, func() {
		queueFull <- struct{}{}
	})

	items := make([]workItem, callers)
	var wg sync.WaitGroup
	defer func() {
		closeRelease()
		wg.Wait()
		stop()
	}()

	// First occupy all worker slots so the queue starts empty while workers are blocked.
	for i := range workers {
		item := &items[i]
		item.in = i + 1
		wg.Go(func() {
			dispatch(item)
		})
	}
	for range workers {
		<-entered
	}

	// Launch the remaining callers so queueSize items fill the queue and the rest
	// attempt to dispatch while the queue is full.
	for i := workers; i < callers; i++ {
		item := &items[i]
		item.in = i + 1
		wg.Go(func() {
			dispatch(item)
		})
	}
	for range callers - workers - queueSize {
		<-queueFull
	}
	if got := maxActive.Load(); got != workers {
		t.Fatalf("max concurrent workers while saturated = %d; want %d", got, workers)
	}

	closeRelease()
	wg.Wait()

	for i, item := range items {
		want := (i + 1) * 2
		if item.out != want {
			t.Fatalf("caller %d: out = %d; want %d", i, item.out, want)
		}
	}
	if got := maxActive.Load(); got > workers {
		t.Fatalf("max concurrent workers = %d; exceeded limit %d", got, workers)
	}
}
