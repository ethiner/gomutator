package instrument

import (
	"fmt"
	"strings"

	"github.com/ethiner/gomutator/internal/mutators"
)

// RuntimeSource returns the source of the runtime file added to package pkgName.
//
// Every helper evaluates its arguments exactly once, from left to right, when it is called.
//
//   - _gomutator_cmp(id, op, a, b): used for comparisons of ordered types. If one of the five
//     mutants whose IDs start at id is active, it compares a and b with the replacement operator,
//     and otherwise with the original operator op (ROR).
//   - _gomutator_iarith and _gomutator_farith(id, op, a, b): compute with the replacement
//     arithmetic operator if the mutant id is active (AOR). % is only for integers, so there are
//     separate versions for integers and floating-point numbers.
//   - _gomutator_cond(id, c): returns true if id is active, false if id+1 is active, and c
//     otherwise (COND). It is generic over ~bool so that it also works for conditions of a named
//     bool type.
//   - _gomutator_flip(id, v): returns !v if id is active, and v otherwise. It wraps the right operand
//     of logical operators, and neither records nor counts anything.
//   - _gomutator_left(id, v): the same for the left operand of a logical operator. It counts a hit,
//     because the left operand is evaluated exactly once whenever the expression is.
//   - _gomutator_logic(id, same, v): the same for the result v of a logical expression (LOR). same
//     is the result for which the replacement gives the same: true for a && b, which is only true if
//     both operands are, and false for a || b. For any other result, the mutant is infected. That
//     includes the results that a decided alone, for which only the mutant evaluates b.
//   - _gomutator_not(id, v): the same as _gomutator_left, but the mutant is infected whenever this is
//     reached. It wraps the operand of ! (NOT), where the result always differs, and the left operand
//     a of a logical operator if evaluating b can have side effects, panic, or not return
//     (mutators.Skippable). Only one of the original and the mutant evaluates b, so they differ even
//     if the results are the same.
//   - _gomutator_on(id): reports whether id is active. Statement deletion (STMT) wraps the
//     statement as if _gomutator_on(id) {} else { original statement }. Swapping == and != on types
//     that are not ordered (ROR) uses the form ((a == b) != _gomutator_on(id)), which inverts the
//     result of the comparison if the mutant is active.
//   - _gomutator_zero[T](id, v): returns the zero value of T if id is active, and v otherwise
//     (ZERO). T is written explicitly as the result type of the function. It is for the first result
//     of a return. _gomutator_zeroalso is the same for the others, but does not count a hit.
//   - _gomutator_iassign and _gomutator_fassign(id, op, p, v): compute *p op= v, using the
//     replacement operator if the mutant id is active (AOR for assignment operators). p is the
//     address of the left-hand side.
//
// If the environment variable EnvRecord holds the path of a file, the record mode is on. The
// helpers keep returning the original value and, the first time the value of a mutant at the site
// differs from the original (the mutant is infected), append its ID to the file, one per line.
// Writes are not buffered, so what has been written survives os.Exit, a panic, or a timeout.
// Whether an ID has already been written is checked atomically in an array that covers the range
// [first, first+n) of the mutant IDs of this package (IDs outside the range are written every
// time). When not recording, every helper only checks one bool variable.
//
// A hit is one evaluation of a site. Each site has exactly one helper that counts it, whatever the
// values are. The record mode counts the hits of every site and appends a line "hit ID COUNT", with
// the ID of the first mutant of the site, whenever the count reaches a power of 2. So the highest
// count written for a site is right to within a factor of 2, also if the process is stopped.
// While a mutant is active, only the hits of its own site are counted, by the same helpers. The
// process exits with ExitHitLimit when there have been more hits than EnvHitLimit allows and it has
// also run for as long as EnvHitTime says: the mutation has made a loop run (almost) forever. The
// hits alone do not show that. A mutation can also make a loop much longer that still ends, and a
// computer evaluates a site millions of times in a few milliseconds.
//
// The new imports get aliases that start with _gomutator_ (so that they do not collide with
// identifiers of the target package). The code is written so that it also builds with the language
// version go1.18 (RuntimeLang).
func RuntimeSource(pkgName string, first, n int) []byte {
	var table strings.Builder
	for _, op := range mutators.Comparisons {
		table.WriteString("\t{")
		for i, r := range mutators.RORReplacements(op) {
			if i > 0 {
				table.WriteString(", ")
			}
			fmt.Fprintf(&table, "%d", mutators.OpIndex(r))
		}
		fmt.Fprintf(&table, "}, // %s\n", op)
	}
	var cases strings.Builder
	for i, op := range mutators.Comparisons {
		fmt.Fprintf(&cases, "\tcase %d:\n\t\treturn a %s b\n", i, op)
	}
	var aor strings.Builder
	for _, op := range mutators.Arith {
		r, _ := mutators.AORReplacement(op)
		fmt.Fprintf(&aor, "%d, ", mutators.ArithIndex(r))
	}
	arithCases := func(withRem bool) string {
		var b strings.Builder
		for i, op := range mutators.Arith {
			if op == mutators.Arith[len(mutators.Arith)-1] && !withRem {
				continue
			}
			fmt.Fprintf(&b, "\tcase %d:\n\t\treturn a %s b\n", i, op)
		}
		return b.String()
	}
	src := fmt.Appendf(nil, `// Code generated by gomutator. DO NOT EDIT.

package %[1]s

import (
	"os"
	"strconv"

	_gomutator_math "math"
	_gomutator_reflect "reflect"
	_gomutator_sort "sort"
	_gomutator_sync "sync"
	_gomutator_time "time"
	_gomutator_atomic "sync/atomic"
	_gomutator_unsafe "unsafe"
)

var %[2]s = func() int {
	n, err := strconv.Atoi(os.Getenv(%[6]q))
	if err != nil {
		return -1
	}
	return n
}()

type %[3]s interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64 | ~string
}

var %[5]s = [%[7]d][%[8]d]int{
%[9]s}

func %[4]s[T %[3]s](id, op int, a, b T) bool {
	if _gomutator_recOn {
		_gomutator_recHit(id)
		if !_gomutator_recDone(id, %[8]d) {
			_gomutator_recCmp(id, op, a, b)
		}
	}
	if d := %[2]s - id; d >= 0 && d < %[8]d {
		_gomutator_hit()
		op = %[5]s[op][d]
	}
	switch op {
%[10]s	}
	panic("gomutator: unknown operator")
}

type %[11]s interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

type %[12]s interface {
	~float32 | ~float64
}

var %[13]s = [...]int{%[14]s}

func %[15]s[T %[11]s](id, op int, a, b T) T {
	if _gomutator_recOn {
		_gomutator_recHit(id)
		if !_gomutator_recDone(id, 1) {
			_gomutator_recIArith(id, op, a, b)
		}
	}
	if %[2]s == id {
		_gomutator_hit()
		op = %[13]s[op]
	}
	switch op {
%[16]s	}
	panic("gomutator: unknown operator")
}

func %[17]s[T %[12]s](id, op int, a, b T) T {
	if _gomutator_recOn {
		_gomutator_recHit(id)
		if !_gomutator_recDone(id, 1) {
			_gomutator_recFArith(id, op, a, b)
		}
	}
	if %[2]s == id {
		_gomutator_hit()
		op = %[13]s[op]
	}
	switch op {
%[18]s	}
	panic("gomutator: unknown operator")
}

func %[19]s[B ~bool](id int, c B) B {
	if _gomutator_recOn {
		_gomutator_recHit(id)
		if c {
			_gomutator_infect(id + 1)
		} else {
			_gomutator_infect(id)
		}
	}
	switch %[2]s {
	case id:
		_gomutator_hit()
		return true
	case id + 1:
		_gomutator_hit()
		return false
	}
	return c
}

func %[24]s[B ~bool](id int, v B) B {
	if %[2]s == id {
		return !v
	}
	return v
}

func %[27]s[B ~bool](id int, v B) B {
	if (_gomutator_recOn || %[2]s == id) && _gomutator_reach(id, false) {
		return !v
	}
	return v
}

func %[25]s[B ~bool](id int, same, v B) B {
	if _gomutator_recOn && v != same {
		_gomutator_infect(id)
	}
	return %[24]s(id, v)
}

func %[26]s[B ~bool](id int, v B) B {
	if (_gomutator_recOn || %[2]s == id) && _gomutator_reach(id, true) {
		return !v
	}
	return v
}

func %[20]s(id int) bool {
	return (_gomutator_recOn || %[2]s == id) && _gomutator_reach(id, true)
}

func %[21]s[T any](id int, v T) T {
	if _gomutator_recOn {
		_gomutator_recHit(id)
	}
	if %[2]s == id {
		_gomutator_hit()
	}
	return %[28]s(id, v)
}

func %[28]s[T any](id int, v T) T {
	if _gomutator_recOn && !_gomutator_recDone(id, 1) {
		_gomutator_recZero(id, v)
	}
	if %[2]s == id {
		var zero T
		return zero
	}
	return v
}

func %[22]s[T %[11]s](id, op int, p *T, v T) {
	*p = %[15]s(id, op, *p, v)
}

func %[23]s[T %[12]s](id, op int, p *T, v T) {
	*p = %[17]s(id, op, *p, v)
}
`, pkgName, identActive, identOrdered, identCmp, identTable, EnvActive,
		len(mutators.Comparisons), len(mutators.Comparisons)-1, table.String(), cases.String(),
		identInt, identFloat, identAOR, aor.String(), identIArith, arithCases(true), identFArith, arithCases(false),
		identCond, identOn, identZero, identIAssign, identFAssign,
		identFlip, identLogic, identNot, identLeft, identZeroAlso)
	// _gomutator_iop returns two values: the result and whether it panicked.
	iopCases := strings.ReplaceAll(arithCases(true), " b\n", " b, false\n")
	src = fmt.Appendf(src, recordSource, EnvRecord, first, n, cases.String(), identTable, len(mutators.Comparisons)-1,
		identInt, iopCases, identAOR, identFloat, arithCases(false))
	src = fmt.Appendf(src, hitSource, EnvHitLimit, first, n, ExitHitLimit, identActive, EnvHitTime)
	return fmt.Appendf(src, mapOrderSource, identSeq, EnvMapOrder)
}

// mapOrderSource is the part of the runtime file that wraps map ranges (RuntimeSource).
//
//   - _gomutator_seq(m): wraps the map m in a range expression (range _gomutator_seq(m)). Without
//     the environment variable EnvMapOrder, it just ranges over m (recording in the natural order, and
//     most launches with no mutant active). With asc or desc, it iterates in ascending or descending key
//     order (the two runs of the record mode that vary the order, and launches for evaluation).
//   - In the record mode (EnvRecord), reaching a wrapped range appends a map line to the record
//     file, once per process (_gomutator_recMap). If both natural-order recording runs of a test
//     pass and neither has a map line, the runner skips the two runs that vary the order (if no
//     wrapped range is reached, the sequence of values is the same as in the natural order whatever
//     the order is).
//   - _gomutator_seqSorted: copies the keys and values and iterates over the sorted keys. While
//     iterating, it looks up each key in m again. Keys deleted during the iteration are skipped,
//     and changed values are used as changed (this follows the rules for ranging over a map; added
//     keys are not visited). A key that is not equal to itself, such as NaN, cannot be looked up,
//     so the copied value is used. The order of such keys, and of pointers and channels, which are
//     compared by their address, is not the same in every process.
//   - _gomutator_keyCmp: compares keys with reflect. It panics for kinds that cannot be compared
//     (this normally does not happen, because types containing functions cannot be keys), and
//     _gomutator_seqSorted recovers and iterates in the order in which the keys were copied.
//
// There is only one returned function, and its path for the natural order is kept small (the record
// mode and varied orders go to _gomutator_seqSlow after checking a single bool variable).
// _gomutator_seq and the returned function are inlined, and the function of the range body does not
// escape to the heap, so a wrapped range adds no allocations in the natural order (checked with
// -gcflags=-m and testing.AllocsPerRun on go1.27.1; TestMapOrderRuntime). With two returned
// functions, one per path, the compiler could not tell which one is called. The body function and
// the variables it changes would then escape to the heap, costing 2 allocations per range.
const mapOrderSource = `
var _gomutator_mapOrder = func() int {
	switch os.Getenv(%[2]q) {
	case "asc":
		return 1
	case "desc":
		return 2
	}
	return 0
}()

// _gomutator_mapSlow reports whether wrapped ranges go through _gomutator_seqSlow (in record mode, or when
// varying the order).
var _gomutator_mapSlow = _gomutator_mapOrder != 0 || _gomutator_recOn

func %[1]s[M ~map[K]V, K comparable, V any](m M) func(func(K, V) bool) {
	return func(yield func(K, V) bool) {
		if _gomutator_mapSlow {
			_gomutator_seqSlow(map[K]V(m), yield)
			return
		}
		for k, v := range m {
			if !yield(k, v) {
				return
			}
		}
	}
}

// _gomutator_seqSlow records in record mode that a wrapped range was reached (_gomutator_recMap), and
// iterates in sorted order when varying the order, or in natural order otherwise.
func _gomutator_seqSlow[K comparable, V any](m map[K]V, yield func(K, V) bool) {
	if _gomutator_recOn {
		_gomutator_recMap()
	}
	if _gomutator_mapOrder != 0 {
		_gomutator_seqSorted(m, yield)
		return
	}
	for k, v := range m {
		if !yield(k, v) {
			return
		}
	}
}

// _gomutator_recMapSeen reports whether this process has written the map line (1 if written).
var _gomutator_recMapSeen uint32

// _gomutator_recMap appends the map line to the record file once per process (it is written before iterating,
// so it remains even if the test stops later). The flag is set after the write, as in _gomutator_infect.
func _gomutator_recMap() {
	if _gomutator_atomic.LoadUint32(&_gomutator_recMapSeen) != 0 {
		return
	}
	_gomutator_recMu.Lock()
	defer _gomutator_recMu.Unlock()
	if _gomutator_atomic.LoadUint32(&_gomutator_recMapSeen) != 0 {
		return
	}
	_gomutator_recWrite("map")
	_gomutator_atomic.StoreUint32(&_gomutator_recMapSeen, 1)
}

func _gomutator_seqSorted[K comparable, V any](m map[K]V, yield func(K, V) bool) {
	keys := make([]K, 0, len(m))
	vals := make([]V, 0, len(m))
	for k, v := range m {
		keys = append(keys, k)
		vals = append(vals, v)
	}
	idx := make([]int, len(keys))
	for i := range idx {
		idx[i] = i
	}
	func() {
		defer func() { recover() }()
		_gomutator_sort.SliceStable(idx, func(i, j int) bool {
			a := _gomutator_reflect.ValueOf(&keys[idx[i]]).Elem()
			b := _gomutator_reflect.ValueOf(&keys[idx[j]]).Elem()
			return _gomutator_keyCmp(a, b) < 0
		})
	}()
	if _gomutator_mapOrder == 2 {
		for i, j := 0, len(idx)-1; i < j; i, j = i+1, j-1 {
			idx[i], idx[j] = idx[j], idx[i]
		}
	}
	for _, i := range idx {
		k, v := keys[i], vals[i]
		if k == k {
			var ok bool
			if v, ok = m[k]; !ok {
				continue
			}
		}
		if !yield(k, v) {
			return
		}
	}
}

func _gomutator_cmp3[T ~int64 | ~uint64 | ~float64 | ~string](a, b T) int {
	switch {
	case a != a && b != b:
		return 0
	case a != a || a < b:
		return -1
	case b != b || a > b:
		return 1
	}
	return 0
}

func _gomutator_keyCmp(a, b _gomutator_reflect.Value) int {
	switch a.Kind() {
	case _gomutator_reflect.Int, _gomutator_reflect.Int8, _gomutator_reflect.Int16, _gomutator_reflect.Int32, _gomutator_reflect.Int64:
		return _gomutator_cmp3(a.Int(), b.Int())
	case _gomutator_reflect.Uint, _gomutator_reflect.Uint8, _gomutator_reflect.Uint16, _gomutator_reflect.Uint32,
		_gomutator_reflect.Uint64, _gomutator_reflect.Uintptr:
		return _gomutator_cmp3(a.Uint(), b.Uint())
	case _gomutator_reflect.Float32, _gomutator_reflect.Float64:
		return _gomutator_cmp3(a.Float(), b.Float())
	case _gomutator_reflect.Complex64, _gomutator_reflect.Complex128:
		if c := _gomutator_cmp3(real(a.Complex()), real(b.Complex())); c != 0 {
			return c
		}
		return _gomutator_cmp3(imag(a.Complex()), imag(b.Complex()))
	case _gomutator_reflect.String:
		return _gomutator_cmp3(a.String(), b.String())
	case _gomutator_reflect.Bool:
		if a.Bool() == b.Bool() {
			return 0
		}
		if b.Bool() {
			return -1
		}
		return 1
	case _gomutator_reflect.Ptr, _gomutator_reflect.Chan, _gomutator_reflect.UnsafePointer:
		return _gomutator_cmp3(uint64(a.Pointer()), uint64(b.Pointer()))
	case _gomutator_reflect.Array:
		for i := 0; i < a.Len(); i++ {
			if c := _gomutator_keyCmp(a.Index(i), b.Index(i)); c != 0 {
				return c
			}
		}
		return 0
	case _gomutator_reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if c := _gomutator_keyCmp(a.Field(i), b.Field(i)); c != 0 {
				return c
			}
		}
		return 0
	case _gomutator_reflect.Interface:
		if a.IsNil() || b.IsNil() {
			switch {
			case a.IsNil() == b.IsNil():
				return 0
			case a.IsNil():
				return -1
			}
			return 1
		}
		ta, tb := a.Elem().Type(), b.Elem().Type()
		if ta != tb {
			if c := _gomutator_cmp3(ta.PkgPath()+"."+ta.String(), tb.PkgPath()+"."+tb.String()); c != 0 {
				return c
			}
			return 0
		}
		return _gomutator_keyCmp(a.Elem(), b.Elem())
	}
	panic("gomutator: key cannot be compared")
}
`

// recordSource is the part of the runtime file for the record mode (RuntimeSource).
//
//   - _gomutator_infect(id): writes the infection of the mutant id to the file, only the first
//     time.
//   - _gomutator_recDone(id, n): reports whether all n mutants starting at id have already been
//     written (to save the work of comparing values).
//   - _gomutator_recCmp, _gomutator_recIArith, _gomutator_recFArith, and _gomutator_recZero:
//     compare the original value with the value of the mutant. If computing the replacement panics
//     during the comparison (integer division by zero), they recover and count the values as
//     different.
const recordSource = `
var _gomutator_recPath = os.Getenv(%[1]q)

var _gomutator_recOn = _gomutator_recPath != ""

// _gomutator_recSeen reports which of the %[3]d mutants starting at ID %[2]d have been written (1 if written).
var _gomutator_recSeen = func() []uint32 {
	if !_gomutator_recOn {
		return nil
	}
	return make([]uint32, %[3]d)
}()

var _gomutator_recMu _gomutator_sync.Mutex

var _gomutator_recFile *os.File

// _gomutator_infect sets the flag after the write. If it were set first, another goroutine that sees the same ID
// could return before the write finishes, and if the process then exits, the infection would not be recorded.
// From the second call on, it returns without taking the lock.
func _gomutator_infect(id int) {
	i := id - %[2]d
	in := i >= 0 && i < len(_gomutator_recSeen)
	if in && _gomutator_atomic.LoadUint32(&_gomutator_recSeen[i]) != 0 {
		return
	}
	_gomutator_recMu.Lock()
	defer _gomutator_recMu.Unlock()
	if in && _gomutator_atomic.LoadUint32(&_gomutator_recSeen[i]) != 0 {
		return
	}
	_gomutator_recWrite(strconv.Itoa(id))
	if in {
		_gomutator_atomic.StoreUint32(&_gomutator_recSeen[i], 1)
	}
}

// _gomutator_recWrite appends a line to the record file. The caller holds _gomutator_recMu.
func _gomutator_recWrite(line string) {
	if _gomutator_recFile == nil {
		f, err := os.OpenFile(_gomutator_recPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			_gomutator_recFail(err)
		}
		_gomutator_recFile = f
	}
	if _, err := _gomutator_recFile.WriteString(line + "\n"); err != nil {
		_gomutator_recFail(err)
	}
}

// _gomutator_recFail stops the process with a nonzero exit code when the record cannot be written (the recording
// then counts as failed, and the runner does not narrow by that test). With a panic, a recover in the target code
// could swallow it, and an infection that was not written would be read as "not infected".
func _gomutator_recFail(err error) {
	os.Stderr.WriteString("gomutator: could not write the infection record: " + err.Error() + "\n")
	os.Exit(3)
}

func _gomutator_recDone(id, n int) bool {
	for d := 0; d < n; d++ {
		i := id + d - %[2]d
		if i < 0 || i >= len(_gomutator_recSeen) || _gomutator_atomic.LoadUint32(&_gomutator_recSeen[i]) == 0 {
			return false
		}
	}
	return true
}

func _gomutator_cmpop[T _gomutator_ordered](op int, a, b T) bool {
	switch op {
%[4]s	}
	panic("gomutator: unknown operator")
}

func _gomutator_recCmp[T _gomutator_ordered](id, op int, a, b T) {
	o := _gomutator_cmpop(op, a, b)
	for d := 0; d < %[6]d; d++ {
		if _gomutator_cmpop(%[5]s[op][d], a, b) != o {
			_gomutator_infect(id + d)
		}
	}
}

func _gomutator_iop[T %[7]s](op int, a, b T) (r T, panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	switch op {
%[8]s	}
	panic("gomutator: unknown operator")
}

func _gomutator_recIArith[T %[7]s](id, op int, a, b T) {
	o, op1 := _gomutator_iop(op, a, b)
	m, mp := _gomutator_iop(%[9]s[op], a, b)
	if op1 != mp || !op1 && o != m {
		_gomutator_infect(id)
	}
}

func _gomutator_fop[T %[10]s](op int, a, b T) T {
	switch op {
%[11]s	}
	panic("gomutator: unknown operator")
}

func _gomutator_recFArith[T %[10]s](id, op int, a, b T) {
	o := _gomutator_fop(op, a, b)
	m := _gomutator_fop(%[9]s[op], a, b)
	if !_gomutator_fsame(o, m) {
		_gomutator_infect(id)
	}
}

// _gomutator_fsame reports whether a and b have the same bits (-0 and +0 differ; NaNs with the same bits are equal).
func _gomutator_fsame[T %[10]s](a, b T) bool {
	if _gomutator_unsafe.Sizeof(a) == 4 {
		return *(*uint32)(_gomutator_unsafe.Pointer(&a)) == *(*uint32)(_gomutator_unsafe.Pointer(&b))
	}
	return *(*uint64)(_gomutator_unsafe.Pointer(&a)) == *(*uint64)(_gomutator_unsafe.Pointer(&b))
}

func _gomutator_recZero[T any](id int, v T) {
	if !_gomutator_isZero(_gomutator_reflect.ValueOf(&v).Elem()) {
		_gomutator_infect(id)
	}
}

// _gomutator_isZero reports whether v is exactly the zero value of its type. Floating-point numbers are compared
// by bits (-0 differs). Non-nil empty slices and maps differ. Padding is ignored.
func _gomutator_isZero(v _gomutator_reflect.Value) bool {
	switch v.Kind() {
	case _gomutator_reflect.Float32, _gomutator_reflect.Float64:
		return _gomutator_math.Float64bits(v.Float()) == 0
	case _gomutator_reflect.Complex64, _gomutator_reflect.Complex128:
		c := v.Complex()
		return _gomutator_math.Float64bits(real(c)) == 0 && _gomutator_math.Float64bits(imag(c)) == 0
	case _gomutator_reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if !_gomutator_isZero(v.Index(i)) {
				return false
			}
		}
		return true
	case _gomutator_reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !_gomutator_isZero(v.Field(i)) {
				return false
			}
		}
		return true
	case _gomutator_reflect.Slice, _gomutator_reflect.Map, _gomutator_reflect.Chan, _gomutator_reflect.Func,
		_gomutator_reflect.Ptr, _gomutator_reflect.Interface, _gomutator_reflect.UnsafePointer:
		return v.IsNil()
	}
	return v.IsZero()
}
`

// hitSource is the part of the runtime file that counts hits (RuntimeSource).
//
//   - _gomutator_recHit(id): counts a hit of the site id in the record mode, and appends a hit line
//     to the record file if the count is a power of 2. IDs outside the range of the package are not
//     counted.
//   - _gomutator_reach(id, infects): for the helpers of sites with a single mutant that do not look at
//     values. It counts a hit, records the infection of id if infects is set, and reports whether id
//     is active. The helpers only call it if there is something to do, so that they can be inlined.
//   - _gomutator_hit(): counts a hit of the site of the active mutant. It is called only if there is
//     an active mutant and this is its site.
//   - _gomutator_hitOver(n): called for each hit n beyond the limit. It exits if enough time has
//     passed. To keep loops fast, it only reads the clock at the first of these hits, for a loop that
//     takes long for each turn, and at every 4096th hit. (In a loop that reaches the limit before
//     the time has passed, the turns are short.)
//
// In a bubble of testing/synctest, the clock shows a time before the start of the process, so the
// process does not exit there, and only the time limit of the runner stops a loop.
//
// The process exits instead of panicking, because a recover in the target code could swallow a
// panic. It prints nothing, because the target code may have replaced os.Stderr with something that
// blocks.
//
// The limit applies only to the process that the runner has started. Only the package of the active
// mutant reads EnvHitLimit and EnvHitTime, and it removes them from the environment, so that child
// processes do not inherit them. (A test can expect a child process to fail, or ignore that it does.
// If a child that loops forever exited, such a test would pass, and the mutant would not be
// detected. Without a limit, the child keeps the test waiting until its time limit.)
const hitSource = `
// _gomutator_recHits holds the number of hits of each site, at the ID of its first mutant.
var _gomutator_recHits = func() []int64 {
	if !_gomutator_recOn {
		return nil
	}
	return make([]int64, %[3]d)
}()

func _gomutator_recHit(id int) {
	i := id - %[2]d
	if i < 0 || i >= len(_gomutator_recHits) {
		return
	}
	n := _gomutator_atomic.AddInt64(&_gomutator_recHits[i], 1)
	if n&(n-1) != 0 {
		return
	}
	_gomutator_recMu.Lock()
	defer _gomutator_recMu.Unlock()
	_gomutator_recWrite("hit " + strconv.Itoa(id) + " " + strconv.FormatInt(n, 10))
}

// The process exits after more than _gomutator_hitLimit hits, but not before it has run for
// _gomutator_hitTime. There is no limit if _gomutator_hitLimit is 0.
var _gomutator_hitLimit, _gomutator_hitTime = func() (int64, _gomutator_time.Duration) {
	if i := %[5]s - %[2]d; i < 0 || i >= %[3]d {
		return 0, 0
	}
	n, err := strconv.ParseInt(os.Getenv(%[1]q), 10, 64)
	ms, err2 := strconv.ParseInt(os.Getenv(%[6]q), 10, 64)
	os.Unsetenv(%[1]q)
	os.Unsetenv(%[6]q)
	if err != nil || err2 != nil {
		return 0, 0
	}
	return n, _gomutator_time.Duration(ms) * _gomutator_time.Millisecond
}()

var _gomutator_hitStart = _gomutator_time.Now()

// _gomutator_hits is the number of hits of the site of the active mutant. It is only counted if there is a limit.
var _gomutator_hits int64

func _gomutator_reach(id int, infects bool) bool {
	if _gomutator_recOn {
		_gomutator_recHit(id)
		if infects {
			_gomutator_infect(id)
		}
	}
	if %[5]s != id {
		return false
	}
	_gomutator_hit()
	return true
}

func _gomutator_hit() {
	if _gomutator_hitLimit > 0 {
		if n := _gomutator_atomic.AddInt64(&_gomutator_hits, 1); n > _gomutator_hitLimit {
			_gomutator_hitOver(n)
		}
	}
}

func _gomutator_hitOver(n int64) {
	if (n == _gomutator_hitLimit+1 || n&4095 == 0) && _gomutator_time.Since(_gomutator_hitStart) >= _gomutator_hitTime {
		os.Exit(%[4]d)
	}
}
`
