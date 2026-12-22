package fasthttp

import "unsafe"

// sharesArray reports whether b starts in the array of a, up to a's capacity.
func sharesArray(a, b []byte) bool {
	start := uintptr(unsafe.Pointer(unsafe.SliceData(a)))
	at := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return at >= start && at-start < uintptr(cap(a))
}
