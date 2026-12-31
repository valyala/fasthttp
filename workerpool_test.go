package fasthttp

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/valyala/fasthttp/fasthttputil"
)

func TestWorkerPoolStartStopSerial(t *testing.T) {
	t.Parallel()

	testWorkerPoolStartStop()
}

func TestWorkerPoolStartStopConcurrent(t *testing.T) {
	t.Parallel()

	concurrency := 10
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			testWorkerPoolStartStop()
			ch <- struct{}{}
		}()
	}
	for range concurrency {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}
}

func testWorkerPoolStartStop() {
	wp := &workerPool{
		WorkerFunc:      func(conn net.Conn) error { return nil },
		MaxWorkersCount: 10,
		Logger:          defaultLogger,
	}
	for range 10 {
		wp.Start()
		wp.Stop()
	}
}

func TestWorkerPoolMaxWorkersCountSerial(t *testing.T) {
	t.Parallel()

	testWorkerPoolMaxWorkersCountMulti(t)
}

func TestWorkerPoolMaxWorkersCountConcurrent(t *testing.T) {
	t.Parallel()

	concurrency := 4
	ch := make(chan struct{}, concurrency)
	for range concurrency {
		go func() {
			testWorkerPoolMaxWorkersCountMulti(t)
			ch <- struct{}{}
		}()
	}
	for range concurrency {
		select {
		case <-ch:
		case <-time.After(testTimeout(time.Second * 2)):
			t.Fatalf("timeout")
		}
	}
}

func testWorkerPoolMaxWorkersCountMulti(t *testing.T) {
	for range 5 {
		testWorkerPoolMaxWorkersCount(t)
	}
}

func testWorkerPoolMaxWorkersCount(t *testing.T) {
	ready := make(chan struct{})
	wp := &workerPool{
		WorkerFunc: func(conn net.Conn) error {
			buf := make([]byte, 100)
			n, err := conn.Read(buf)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			buf = buf[:n]
			if string(buf) != "foobar" {
				t.Errorf("unexpected data read: %q. Expecting %q", buf, "foobar")
			}
			if _, err = conn.Write([]byte("baz")); err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			<-ready

			return nil
		},
		MaxWorkersCount: 10,
		Logger:          defaultLogger,
		connState:       func(net.Conn, ConnState) {},
	}
	wp.Start()

	ln := fasthttputil.NewInmemoryListener()

	clientCh := make(chan struct{}, wp.MaxWorkersCount)
	for i := 0; i < wp.MaxWorkersCount; i++ {
		go func() {
			conn, err := ln.Dial()
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if _, err = conn.Write([]byte("foobar")); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			data, err := io.ReadAll(conn)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if string(data) != "baz" {
				t.Errorf("unexpected value read: %q. Expecting %q", data, "baz")
			}
			if err = conn.Close(); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			clientCh <- struct{}{}
		}()
	}

	for i := 0; i < wp.MaxWorkersCount; i++ {
		conn, err := ln.Accept()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !wp.Serve(conn) {
			t.Fatalf("worker pool must have enough workers to serve the conn")
		}
	}

	go func() {
		if _, err := ln.Dial(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()
	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for range 5 {
		if wp.Serve(conn) {
			t.Fatalf("worker pool must be full")
		}
	}
	if err = conn.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	close(ready)

	for i := 0; i < wp.MaxWorkersCount; i++ {
		select {
		case <-clientCh:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout")
		}
	}

	if err := ln.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wp.Stop()
}

func TestWorkerPoolStopStopsCleanerImmediately(t *testing.T) {
	t.Parallel()

	wp := &workerPool{
		WorkerFunc:            func(conn net.Conn) error { return nil },
		MaxWorkersCount:       4,
		MaxIdleWorkerDuration: time.Hour,
		Logger:                defaultLogger,
		connState:             func(net.Conn, ConnState) {},
	}
	wp.Start()
	cleanerDone := wp.cleanerDone

	stopDone := make(chan struct{})
	go func() {
		wp.Stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("Stop did not return immediately while cleaner was waiting")
	}

	select {
	case <-cleanerDone:
	default:
		t.Fatalf("cleaner goroutine did not exit before Stop returned")
	}
}

func TestWorkerPoolRestartReusesWorkers(t *testing.T) {
	t.Parallel()

	served := make(chan struct{}, 2)
	wp := &workerPool{
		WorkerFunc: func(conn net.Conn) error {
			served <- struct{}{}
			return nil
		},
		MaxWorkersCount:       4,
		MaxIdleWorkerDuration: time.Minute,
		Logger:                defaultLogger,
		connState:             func(net.Conn, ConnState) {},
	}

	// Stop and restart before serving to verify mustStop is cleared on Start.
	wp.Start()
	wp.Stop()
	wp.Start()
	defer wp.Stop()

	serveOne := func() {
		pc := fasthttputil.NewPipeConns()
		if !wp.Serve(pc.Conn1()) {
			t.Fatalf("worker pool refused connection after restart")
		}
		select {
		case <-served:
		case <-time.After(testTimeout(time.Second)):
			t.Fatalf("timeout waiting for worker")
		}
		_ = pc.Close()
	}

	waitReady := func(wantReady, wantWorkers int) {
		deadline := time.Now().Add(testTimeout(time.Second))
		for time.Now().Before(deadline) {
			wp.lock.Lock()
			readyCount := len(wp.ready)
			workersCount := wp.workersCount
			wp.lock.Unlock()
			if readyCount == wantReady && workersCount == wantWorkers {
				return
			}
			time.Sleep(time.Millisecond)
		}
		wp.lock.Lock()
		readyCount := len(wp.ready)
		workersCount := wp.workersCount
		wp.lock.Unlock()
		t.Fatalf("unexpected worker pool state: ready=%d workers=%d, want ready=%d workers=%d",
			readyCount, workersCount, wantReady, wantWorkers)
	}

	serveOne()
	waitReady(1, 1)

	serveOne()
	waitReady(1, 1)
}

func TestWorkerPoolCleanIdleWorkers(t *testing.T) {
	t.Parallel()

	served := make(chan struct{}, 1)
	wp := &workerPool{
		WorkerFunc: func(conn net.Conn) error {
			served <- struct{}{}
			return nil
		},
		MaxWorkersCount:       2,
		MaxIdleWorkerDuration: 20 * time.Millisecond,
		Logger:                defaultLogger,
		connState:             func(net.Conn, ConnState) {},
	}
	wp.Start()
	cleanerDone := wp.cleanerDone

	pc := fasthttputil.NewPipeConns()
	if !wp.Serve(pc.Conn1()) {
		t.Fatalf("worker pool refused connection")
	}
	select {
	case <-served:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("timeout waiting for worker")
	}
	_ = pc.Close()

	deadline := time.Now().Add(testTimeout(time.Second))
	for time.Now().Before(deadline) {
		wp.lock.Lock()
		readyCount := len(wp.ready)
		workersCount := wp.workersCount
		wp.lock.Unlock()
		if readyCount == 0 && workersCount == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	wp.lock.Lock()
	readyCount := len(wp.ready)
	workersCount := wp.workersCount
	wp.lock.Unlock()
	if readyCount != 0 || workersCount != 0 {
		t.Fatalf("idle worker was not cleaned up: ready=%d workers=%d", readyCount, workersCount)
	}

	wp.Stop()
	select {
	case <-cleanerDone:
	default:
		t.Fatalf("cleaner goroutine did not exit before Stop returned")
	}
}

func BenchmarkWorkerPoolStartStop(b *testing.B) {
	wp := &workerPool{
		WorkerFunc:      func(conn net.Conn) error { return nil },
		MaxWorkersCount: 10,
		Logger:          defaultLogger,
	}

	b.ReportAllocs()
	for b.Loop() {
		wp.Start()
		wp.Stop()
	}
}
