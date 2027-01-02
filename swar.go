package fasthttp

import "encoding/binary"

// The helpers below examine eight bytes at once by treating a uint64 as eight
// byte lanes. Words are loaded little-endian, so byte i of a slice is lane i.
// A borrow from a lower lane can only add a false match above a lane that
// already matched, which keeps the any-lane answers exact.

const (
	// lowBits has bit 0 of every lane set; a byte times lowBits repeats that
	// byte in all lanes.
	lowBits uint64 = 0x0101010101010101
	// highBits has bit 7 of every lane set.
	highBits uint64 = 0x8080808080808080
	// caseLanes has the ASCII case bit, which is set in lower case, in every
	// lane.
	caseLanes uint64 = 0x20 * lowBits
	// With the high bits cleared, adding notBelowA to a word sets the high
	// bit of exactly the lanes that are 'a' or above, and adding aboveZ that
	// of exactly the lanes past 'z'. Neither sum carries into the next lane.
	notBelowA uint64 = (0x80 - 'a') * lowBits
	aboveZ    uint64 = (0x80 - 'z' - 1) * lowBits
	// notBelow0 and above9 do the same for the digits.
	notBelow0 uint64 = (0x80 - '0') * lowBits
	above9    uint64 = (0x80 - '9' - 1) * lowBits
)

func loadWord(b []byte) uint64 {
	return binary.LittleEndian.Uint64(b)
}

func storeWord(b []byte, w uint64) {
	binary.LittleEndian.PutUint64(b, w)
}

// repeatByte returns a word with c in every lane.
func repeatByte(c byte) uint64 {
	return uint64(c) * lowBits
}

// anyByteBelow reports whether any lane of w is below n. n must not exceed 0x80.
//
// Subtracting n borrows into a lane's high bit exactly when the lane is below
// n; lanes that already had their high bit set are excluded.
func anyByteBelow(w uint64, n byte) bool {
	return (w-repeatByte(n))&^w&highBits != 0
}

// anyByteEqual reports whether any lane of w equals c.
func anyByteEqual(w uint64, c byte) bool {
	return anyByteBelow(w^repeatByte(c), 1)
}

// anyByteIsCTL reports whether any lane of w is an ASCII control character:
// below 0x20, or 0x7f (DEL). Both lane tests are written out in one
// expression rather than composed from anyByteBelow and anyByteEqual, which
// costs enough in the inliner's model to push callers over its budget.
func anyByteIsCTL(w uint64) bool {
	x := w ^ repeatByte(0x7f)
	return ((w-repeatByte(0x20))&^w|(x-lowBits)&^x)&highBits != 0
}

// anyCookieValueStop reports whether any lane of w is '"', ';' or '\', the
// bytes a cookie value can't carry. Like anyByteIsCTL, the three lane tests
// are written out in one expression, which keeps it within the inliner's
// budget.
func anyCookieValueStop(w uint64) bool {
	q := w ^ repeatByte('"')
	s := w ^ repeatByte(';')
	b := w ^ repeatByte('\\')
	return ((q-lowBits)&^q|(s-lowBits)&^s|(b-lowBits)&^b)&highBits != 0
}

// lowercaseWord returns w with every ASCII uppercase lane lowercased.
//
// With the high bits cleared no lane can carry into its neighbour, so adding
// 0x80-'A' sets a lane's high bit exactly when the lane is at least 'A', and
// adding 0x80-('Z'+1) exactly when it is past 'Z'. Non-ASCII lanes are
// excluded, and the remaining markers move from bit 7 to bit 5, the ASCII
// case bit.
func lowercaseWord(w uint64) uint64 {
	ascii := w &^ highBits
	atLeastA := ascii + (0x80-'A')*lowBits
	pastZ := ascii + (0x80-('Z'+1))*lowBits
	return w | (atLeastA&^pastZ&^w&highBits)>>2
}

// canonicalHeaderKeyWord returns w with every ASCII letter lane in the case
// header key normalization gives it: upper case at the start of the key and
// after a '-', lower case everywhere else. after has bit 7 of lane 0 set when
// lane 0 starts the key or follows a '-'. Other lanes are left unchanged.
//
// Shifting w left by two moves each lane's case bit to bit 7, and shifting
// the '-' lanes up by one lane marks the lanes that follow one: a letter is in
// the wrong case exactly where those two bits agree, and flipping its case bit
// corrects it.
func canonicalHeaderKeyWord(w, after uint64) uint64 {
	const hyphens = '-' * lowBits
	f := (w | caseLanes) &^ highBits
	letter := (f + notBelowA) &^ (f + aboveZ) &^ w & highBits
	// Setting each lane's high bit before subtracting keeps a borrow from
	// crossing lanes: only a lane of x that is zero, a '-' in w, ends up with
	// its high bit clear.
	x := w ^ hyphens
	hyphen := ^((x | highBits) - lowBits | x) & highBits
	return w ^ (letter&^(w<<2^(hyphen<<8|after)))>>2
}

// controlLanes returns a word with bit 7 set in exactly the lanes of w that
// hold an ASCII control character: below 0x20, or 0x7f (DEL). With the high
// bits cleared, adding 0x80-0x20 sets a lane's high bit exactly when the lane
// is at least 0x20, and adding one exactly when it is 0x7f; lanes of 0x80 and
// above are left out.
func controlLanes(w uint64) uint64 {
	const notBelowSpace = (0x80 - 0x20) * lowBits
	b := w &^ highBits
	return (^(b + notBelowSpace) | (b + lowBits)) &^ w & highBits
}

// invalidHeaderValueLanes returns a word with bit 7 set in exactly the
// lanes of w that cannot appear in a header field value: the control
// characters controlLanes flags, except HTAB, which a value may carry.
// DEL is flagged by controlLanes and is not HTAB, so it stays flagged.
func invalidHeaderValueLanes(w uint64) uint64 {
	return controlLanes(w) &^ matchByteMask(w, '\t')
}

// foldEqualWords reports whether x and y hold the same bytes lane by lane,
// with ASCII letters compared regardless of case. Lanes may differ only in the
// case bit, which d<<2 moves to bit 7, and only where x holds a letter: the
// XOR of the two biased sums has bit 7 set exactly in the lanes that hold a
// letter once case-folded, and a lane of 0x80 or above has it set in x.
func foldEqualWords(x, y uint64) bool {
	d := x ^ y
	if d&^caseLanes != 0 {
		return false
	}
	f := (x | caseLanes) &^ highBits
	letter := (f + notBelowA) ^ (f + aboveZ)
	return d<<2&(^letter|x) == 0
}

// matchByteMask returns a word with bit 7 set in exactly the lanes of w that
// equal c. Setting each lane's high bit before subtracting keeps a borrow
// from crossing into the next lane.
func matchByteMask(w uint64, c byte) uint64 {
	x := w ^ repeatByte(c)
	return ^((x | highBits) - lowBits | x) & highBits
}

// argEscapeMask marks the first '%' or '+' in w. A borrow can mark
// later bytes too, so only the first set lane is significant.
func argEscapeMask(w uint64) uint64 {
	x := w ^ repeatByte('%')
	y := w ^ repeatByte('+')
	return ((x-lowBits)&^x | (y-lowBits)&^y) & highBits
}

// replacePlusWord returns w with every '+' (0x2b) lane replaced by ' ' (0x20).
// '+' ^ ' ' is 0x0b, so moving each '+' lane's bit-7 marker down to bit 0 and
// multiplying by 0x0b flips those lanes in place without branches.
func replacePlusWord(w uint64) uint64 {
	return w ^ (matchByteMask(w, '+')>>7)*('+'^' ')
}

// headerKeyLanes returns a word with bit 7 set in exactly the lanes of w that
// hold an ASCII letter, a digit or a '-', the bytes nearly every header key
// is made of.
func headerKeyLanes(w uint64) uint64 {
	const hyphens = '-' * lowBits
	b := w &^ highBits
	f := b | caseLanes
	x := w ^ hyphens
	letter := (f + notBelowA) &^ (f + aboveZ)
	digit := (b + notBelow0) &^ (b + above9)
	hyphen := ^((x | highBits) - lowBits | x)
	return (letter | digit | hyphen) &^ w & highBits
}
