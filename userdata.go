package fasthttp

import (
	"io"
	"sync"
)

// removedUserDataKey marks entries removed during Reset. A nil key is valid.
type removedUserDataKey struct{}

type userDataKV struct {
	key   any
	value any
}

type userData struct {
	// mu guards entries against concurrent reads by RequestCtx.Value.
	// Other readers run on the goroutine that owns the request.
	mu      sync.Mutex
	entries []userDataKV
	// resetting is set while Reset walks entries by index; Remove then
	// clears an entry in place instead of moving another one into its slot.
	resetting bool
	// resets counts completed Resets, so Reset can tell when a closer reset
	// the values itself.
	resets uint32
}

func (d *userData) Set(key, value any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b, ok := key.([]byte); ok {
		key = string(b)
	}
	args := d.entries
	n := len(args)
	for i := range n {
		kv := &args[i]
		if kv.key == key {
			kv.value = value
			return
		}
	}

	if value == nil {
		return
	}

	c := cap(args)
	if c > n {
		args = args[:n+1]
		kv := &args[n]
		kv.key = key
		kv.value = value
		d.entries = args
		return
	}

	kv := userDataKV{}
	kv.key = key
	kv.value = value
	args = append(args, kv)
	d.entries = args
}

func (d *userData) SetBytes(key []byte, value any) {
	d.Set(key, value)
}

func (d *userData) Get(key any) any {
	if b, ok := key.([]byte); ok {
		key = b2s(b)
	}
	args := d.entries
	n := len(args)
	for i := range n {
		kv := &args[i]
		if kv.key == key {
			return kv.value
		}
	}
	return nil
}

func (d *userData) GetBytes(key []byte) any {
	return d.Get(key)
}

func (d *userData) Reset() {
	if len(d.entries) == 0 {
		return
	}
	d.mu.Lock()
	// A closer may reset the values itself. Leave the flag as that reset's
	// caller had it, also when a Close panics through this Reset.
	resetting := d.resetting
	d.resetting = true
	resets := d.resets
	defer func() {
		d.resetting = resetting
		d.mu.Unlock()
	}()
	// Close may append entries and reallocate the slice. Read the current
	// slice but only visit the original entries so a closer cannot keep
	// adding itself back indefinitely.
	for i, n := 0, len(d.entries); i < n && i < len(d.entries); i++ {
		vc, ok := d.entries[i].value.(io.Closer)
		if !ok {
			continue
		}
		func() {
			d.mu.Unlock()
			defer d.mu.Lock()
			vc.Close()
		}()
		if d.resets != resets {
			// The closer reset the values itself, which closed the rest of
			// the original entries. Any entries now were stored after that.
			break
		}
		// Retire the slot so later closers can't reach the closed value,
		// nor a value Close stored under its key, which Reset drops anyway.
		d.entries[i] = userDataKV{key: removedUserDataKey{}}
	}
	clear(d.entries)
	d.entries = d.entries[:0]
	d.resets++
}

// hasCloser reports whether Reset would close a value.
func (d *userData) hasCloser() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.entries {
		if _, ok := d.entries[i].value.(io.Closer); ok {
			return true
		}
	}
	return false
}

func (d *userData) Remove(key any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b, ok := key.([]byte); ok {
		key = b2s(b)
	}
	args := d.entries
	n := len(args)
	for i := 0; i < n; i++ {
		kv := &args[i]
		if kv.key == key {
			if d.resetting {
				*kv = userDataKV{key: removedUserDataKey{}}
				return
			}
			n--
			args[i], args[n] = args[n], args[i]
			args[n].key = nil
			args[n].value = nil
			args = args[:n]
			d.entries = args
			return
		}
	}
}

func (d *userData) RemoveBytes(key []byte) {
	d.Remove(key)
}
