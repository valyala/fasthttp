package fasthttp

import (
	"fmt"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestUserData(t *testing.T) {
	t.Parallel()

	var u userData

	for i := range 10 {
		key := fmt.Appendf(nil, "key_%d", i)
		u.SetBytes(key, i+5)
		testUserDataGet(t, &u, key, i+5)
		u.SetBytes(key, i)
		testUserDataGet(t, &u, key, i)
	}

	for i := range 10 {
		key := fmt.Appendf(nil, "key_%d", i)
		testUserDataGet(t, &u, key, i)
	}

	u.Reset()

	for i := range 10 {
		key := fmt.Appendf(nil, "key_%d", i)
		testUserDataGet(t, &u, key, nil)
	}
}

func testUserDataGet(t *testing.T, u *userData, key []byte, value any) {
	v := u.GetBytes(key)
	if v == nil && value != nil {
		t.Fatalf("cannot obtain value for key=%q", key)
	}
	if !reflect.DeepEqual(v, value) {
		t.Fatalf("unexpected value for key=%q: %d. Expecting %d", key, v, value)
	}
}

func TestUserDataValueClose(t *testing.T) {
	t.Parallel()

	var u userData

	closeCalls := 0

	// store values implementing io.Closer
	for i := range 5 {
		key := fmt.Sprintf("key_%d", i)
		u.Set(key, &closerValue{closeCalls: &closeCalls})
	}

	// store values without io.Closer
	for i := range 10 {
		key := fmt.Sprintf("key_noclose_%d", i)
		u.Set(key, i)
	}

	u.Reset()

	if closeCalls != 5 {
		t.Fatalf("unexpected number of Close calls: %d. Expecting 10", closeCalls)
	}
}

type closerValue struct {
	closeCalls *int
}

func (cv *closerValue) Close() error {
	(*cv.closeCalls)++
	return nil
}

func TestUserDataDelete(t *testing.T) {
	t.Parallel()

	var u userData

	for i := range 10 {
		key := fmt.Sprintf("key_%d", i)
		u.Set(key, i)
		testUserDataGet(t, &u, []byte(key), i)
	}

	for i := 0; i < 10; i += 2 {
		k := fmt.Sprintf("key_%d", i)
		u.Remove(k)
		if val := u.Get(k); val != nil {
			t.Fatalf("unexpected key= %q, value =%v ,Expecting key= %q, value = nil", k, val, k)
		}
		kk := fmt.Sprintf("key_%d", i+1)
		testUserDataGet(t, &u, []byte(kk), i+1)
	}
	for i := range 10 {
		key := fmt.Sprintf("key_new_%d", i)
		u.Set(key, i)
		testUserDataGet(t, &u, []byte(key), i)
	}
}

func TestUserDataSetAndRemove(t *testing.T) {
	var (
		u        userData
		shortKey = "[]"
		longKey  = "[  ]"
	)

	u.Set(shortKey, "")
	u.Set(longKey, "")
	u.Remove(shortKey)
	u.Set(shortKey, "")
	testUserDataGet(t, &u, []byte(shortKey), "")
	testUserDataGet(t, &u, []byte(longKey), "")
}

func TestUserDataGC(t *testing.T) {
	t.Parallel()

	var u userData
	key := "foo"
	final := make(chan struct{})

	func() {
		val := &RequestHeader{}
		runtime.SetFinalizer(val, func(v *RequestHeader) {
			close(final)
		})

		u.Set(key, val)
	}()

	u.Reset()
	runtime.GC()

	select {
	case <-final:
	case <-time.After(testTimeout(time.Second)):
		t.Fatalf("value is garbage collected")
	}

	// Keep u alive, otherwise val will always get garbage collected.
	u.Set("bar", 1)
}

type removingCloser struct {
	u      *userData
	name   string
	remove string
	closed *[]string
}

func (c *removingCloser) Close() error {
	*c.closed = append(*c.closed, c.name)
	if c.remove != "" {
		c.u.Remove(c.remove)
	}
	return nil
}

func TestUserDataResetCloserRemovesValues(t *testing.T) {
	t.Parallel()

	var u userData
	var closed []string
	for _, kv := range [][2]string{
		{"a", "c"}, // a value Reset hasn't reached yet
		{"b", "a"}, // a value Reset already closed
		{"c", ""},
		{"d", "d"}, // itself
		{"e", ""},
	} {
		u.Set(kv[0], &removingCloser{u: &u, name: kv[0], remove: kv[1], closed: &closed})
	}

	u.Reset()

	// c was removed before its turn, and Remove doesn't close values.
	if got := fmt.Sprint(closed); got != "[a b d e]" {
		t.Fatalf("closed %s, want [a b d e]", got)
	}
	if len(u.entries) != 0 {
		t.Fatalf("%d entries left after Reset", len(u.entries))
	}
	u.Set("f", 1)
	u.Remove("f")
	if len(u.entries) != 0 {
		t.Fatalf("Remove after Reset left %d entries", len(u.entries))
	}
}

type userValueCloseFunc func()

func (f userValueCloseFunc) Close() error {
	f()
	return nil
}

func TestUserDataResetCloserAddsItselfBack(t *testing.T) {
	t.Parallel()

	var req Request
	var calls int
	var closer userValueCloseFunc
	closer = func() {
		calls++
		req.RemoveUserValue("a")
		if calls == 1 {
			req.SetUserValue("a", closer)
		}
	}
	req.SetUserValue("a", closer)
	req.Reset()
	if calls != 1 {
		t.Fatalf("Close called %d times, want 1", calls)
	}
}

func TestUserDataResetCloserResetsValues(t *testing.T) {
	t.Parallel()

	var req Request
	var calls int
	var lateClosed bool
	req.SetUserValue("a", userValueCloseFunc(func() {
		calls++
		req.RemoveUserValue("a")
		req.ResetUserValues()
		// These reuse the slots the outer Reset hasn't reached yet.
		req.SetUserValue("fresh", 42)
		req.SetUserValue("late", userValueCloseFunc(func() {
			lateClosed = true
		}))
		if got := req.UserValue("fresh"); got != 42 {
			t.Errorf("UserValue(fresh) = %v, want 42", got)
		}
	}))
	req.SetUserValue("b", 1)
	req.Reset()
	if calls != 1 {
		t.Fatalf("Close called %d times, want 1", calls)
	}
	// The nested reset closed the original values. Like any value stored
	// while Reset runs, the later ones are dropped without being closed.
	if lateClosed {
		t.Fatal("Reset closed a value stored after the nested reset")
	}
	for _, key := range []string{"b", "fresh", "late"} {
		if got := req.UserValue(key); got != nil {
			t.Fatalf("UserValue(%q) = %v after Reset", key, got)
		}
	}
}

func TestUserDataResetCloserRecoversNestedReset(t *testing.T) {
	t.Parallel()

	var req Request
	var calls [3]int
	req.SetUserValue("a", userValueCloseFunc(func() {
		calls[0]++
		req.RemoveUserValue("a")
		defer func() {
			if r := recover(); r != "b" {
				t.Errorf("recovered %v, want b", r)
			}
		}()
		req.ResetUserValues()
	}))
	req.SetUserValue("b", userValueCloseFunc(func() {
		calls[1]++
		req.RemoveUserValue("b")
		panic("b")
	}))
	// The nested reset didn't reach c, so the outer Reset closes it.
	req.SetUserValue("c", userValueCloseFunc(func() {
		calls[2]++
		req.RemoveUserValue("c")
	}))
	req.Reset()
	if calls != [3]int{1, 1, 1} {
		t.Fatalf("Close calls %v, want [1 1 1]", calls)
	}
	for _, key := range []string{"a", "b", "c"} {
		if got := req.UserValue(key); got != nil {
			t.Fatalf("UserValue(%q) = %v after Reset", key, got)
		}
	}
}

func TestUserDataResetHidesClosedValues(t *testing.T) {
	t.Parallel()

	var req Request
	req.SetUserValue("a", userValueCloseFunc(func() {}))
	// A value stored under a closed key is dropped with the closed one.
	req.SetUserValue("b", userValueCloseFunc(func() {
		req.SetUserValue("b", "fresh")
	}))
	req.SetUserValue("c", userValueCloseFunc(func() {
		for _, key := range []string{"a", "b"} {
			if got := req.UserValue(key); got != nil {
				t.Errorf("UserValue(%q) = %v after Reset closed it", key, got)
			}
		}
		var keys []any
		req.VisitUserValuesAll(func(key, _ any) {
			keys = append(keys, key)
		})
		if !reflect.DeepEqual(keys, []any{"c"}) {
			t.Errorf("visited keys %v, want [c]", keys)
		}
	}))
	req.Reset()
}

func TestUserDataResetCloserRemovesBeforeNilKey(t *testing.T) {
	t.Parallel()

	var req Request
	req.SetUserValue("a", userValueCloseFunc(func() {
		req.RemoveUserValue("other")
		if got := req.UserValue(nil); got != 42 {
			t.Errorf("UserValue(nil) = %v, want 42", got)
		}
		var keys []any
		req.VisitUserValuesAll(func(key, _ any) {
			keys = append(keys, key)
		})
		if !reflect.DeepEqual(keys, []any{"a", nil}) {
			t.Errorf("visited keys %v, want [a <nil>]", keys)
		}
	}))
	req.SetUserValue("other", 1)
	req.SetUserValue(nil, 42)
	req.Reset()
}
