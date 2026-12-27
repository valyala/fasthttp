package fasthttp

import "unsafe"

// sharesArray reports whether b starts in the array of a, up to a's capacity.
func sharesArray(a, b []byte) bool {
	return offsetInArray(a, b) >= 0
}

// offsetInArray returns where in the array of a b starts, or -1 if it doesn't
// start in it, up to a's capacity.
func offsetInArray(a, b []byte) int {
	start := uintptr(unsafe.Pointer(unsafe.SliceData(a)))
	at := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	if at < start || at-start >= uintptr(cap(a)) {
		return -1
	}
	return int(at - start)
}
