// Command equivalent prints the result of each function given to add. TestEquivalent reads the comments
// that start with "equivalent:" (see there), and adds more cases at the end of the file.
package main

import (
	"fmt"
	"math"
	"strings"
	"unsafe"
)

type entry struct {
	name string
	f    func() any
}

var entries []entry

func add(name string, f func() any) { entries = append(entries, entry{name, f}) }

func main() {
	for _, e := range entries {
		ticks = 0
		fmt.Println(e.name, result(e.f))
	}
}

func result(f func() any) (v any) {
	defer func() {
		if r := recover(); r != nil {
			v = r
		}
	}()
	return f()
}

var ticks int

// tick counts the iterations of a loop, and ends one that does not stop.
func tick() {
	if ticks++; ticks > 1000 {
		panic("endless loop")
	}
}

func each[T any](f func(T) any, xs ...T) any {
	var out []any
	for _, x := range xs {
		ticks = 0
		out = append(out, result(func() any { return f(x) }))
	}
	return out
}

func pairs(f func(x, c int) any) any {
	var out []any
	for _, x := range []int{-1, 0, 1, 2} {
		for _, c := range []int{-1, 0, 1, 2} {
			out = append(out, f(x, c))
		}
	}
	return out
}

type (
	small int8
	code  uint8
	word  uint
	count int
	kilo  float64
	text  string
	list  []int
)

const (
	smallest small = -1 << 7
	anyCode  code  = 1<<8 - 1
	limit          = 2
)

func (c *count) inc()      { *c++ }
func (c count) twice() int { return int(c) * 2 }
func (l *list) pop()       { *l = (*l)[:len(*l)-1] }
func (l list) first() int  { return append(l, 7)[0] }

var (
	global  int
	globalN uint
	globalV []int
)

func inside[T ~uint8](x, y T) any {
	if x >= 0 { // equivalent: none
		return x > y // equivalent: none
	}
	return y
}

// Comparisons of integers with constants in other places and forms.
func init() {
	add("condition always true", func() any {
		return each(func(x uint8) any {
			if x >= 0 { // equivalent: true; differ: rest
				return 1
			}
			return 0
		}, 0, 1, 255)
	})
	add("condition always false", func() any {
		return each(func(x int8) any {
			if 127 < x { // equivalent: false; differ: rest
				return 1
			}
			return 0
		}, -128, 1, 127)
	})
	add("condition of a loop", func() any {
		return each(func(x uint) any {
			for x > 0 { // equivalent: !=; differ: rest
				tick()
				x /= 2
			}
			return ticks
		}, 0, 1, 9)
	})
	add("countdown", func() any {
		return each(func(x uint8) any {
			for ; x >= 0; x-- { // equivalent: true; differ: < == != false
				tick()
			}
			return ticks
		}, 0, 1, 9)
	})
	add("part of a condition", func() any {
		return each(func(x uint8) any {
			if x > 0 && x < 9 { // equivalent: !=
				return 1
			}
			return 0
		}, 0, 1, 9)
	})
	add("other forms of constants", func() any {
		return each(func(x uint8) any {
			return []any{
				(x) > (0.0),              // equivalent: !=; differ: rest
				x < 'ÿ',                  // equivalent: !=; differ: rest
				x == math.MaxUint8-limit, // equivalent: none; differ: rest
				x-1 < math.MaxUint8,      // equivalent: !=; differ: rest
				uint8(3) > x/64,          // equivalent: none; differ: < <= >= ==
			}
		}, 0, 1, 253, 254, 255)
	})
	add("next to the bounds", func() any {
		return each(func(x int8) any {
			return []any{
				x > -127, // equivalent: none; differ: rest
				x < 126,  // equivalent: none; differ: rest
				x > 0,    // equivalent: none; differ: rest
			}
		}, -128, -127, 0, 1, 126, 127)
	})
	add("bounds of a smaller type", func() any {
		return each(func(x int16) any {
			return []any{
				x > math.MinInt8, // equivalent: none; differ: rest
				x < math.MaxInt8, // equivalent: none; differ: rest
			}
		}, -200, -128, 0, 127, 200)
	})
	add("bounds of int32 for an int", func() any {
		return each(func(x int) any {
			return x < math.MaxInt32 // equivalent: none
		}, 0, 1)
	})
	add("no constant", func() any {
		return each(func(x uint8) any {
			var zero uint8
			return x > zero // equivalent: none; differ: < <= ==
		}, 0, 1)
	})
	add("float", func() any {
		return each(func(x float64) any {
			return []any{
				x > 0,               // equivalent: none; differ: rest
				x < math.MaxFloat64, // equivalent: none; differ: rest
			}
		}, 0, -1, 1, math.MaxFloat64, math.Inf(1), math.NaN())
	})
	add("named float", func() any {
		return each(func(x kilo) any {
			return x >= 0 // equivalent: none; differ: rest
		}, 0, -1, 1, kilo(math.NaN()))
	})
	add("type parameter", func() any { return fmt.Sprint(inside(uint8(0), 1), inside(code(2), 1)) })
	add("interface", func() any {
		return each(func(x any) any {
			if x != 0 { // equivalent: none; differ: rest
				return 1
			}
			return 0
		}, 0, "")
	})
	add("length and a negative constant", func() any {
		return each(func(s string) any {
			return len(s) > -1 // equivalent: !=; differ: < <= ==
		}, "", "a")
	})
	add("condition with a length", func() any {
		return each(func(s string) any {
			if len(s) >= 0 { // equivalent: true; differ: rest
				return 1
			}
			return 0
		}, "", "a")
	})
}

type point struct{ x, y int }

func named(v int) (x int) {
	x = v
	if x < 0 { // equivalent: <=; differ: rest
		x = 0
	}
	return
}

func deferred(v int) (x int) {
	defer func() { x++ }()
	x = v
	if x < 0 { // equivalent: none; differ: true
		x = 0
	}
	return
}

func (c count) clamped() any {
	if c < 0 { // equivalent: <=; differ: rest
		c = 0
	}
	return c
}

// Clamps.
func init() {
	add("clamp to a constant", func() any {
		return each(func(x int) any {
			if x < 0 { // equivalent: <=; differ: rest
				x = 0
			}
			if -1 >= -x { // equivalent: none
				x += 0
			}
			if x > limit { // equivalent: >=; differ: rest
				x = limit
			}
			return x
		}, -1, 0, 1, 2, 3)
	})
	add("clamp to a negative constant", func() any {
		return each(func(x int32) any {
			if -2 > (x) { // equivalent: >=; differ: rest
				(x) = (-2)
			}
			return x
		}, -3, -2, 0)
	})
	add("clamp to the least value", func() any {
		return each(func(x uint8) any {
			if x <= 0 { // equivalent: false < ==; differ: rest
				x = 0
			}
			return x
		}, 0, 1, 2)
	})
	add("clamp of named types", func() any {
		return fmt.Sprint(count(-1).clamped(), count(0).clamped(), count(1).clamped(), named(-1), named(0), named(1))
	})
	add("clamp in the init statement", func() any {
		return each(func(v int) any {
			out := 0
			if x := v - 1; x < 0 { // equivalent: <=
				x = 0
			}
			if out = v; out > 1 { // equivalent: >=; differ: rest
				out = 1
			}
			return out
		}, 0, 1, 2)
	})
	add("clamp after else", func() any {
		return each(func(x int) any {
			if x == 7 {
				return x
			} else if x < 0 { // equivalent: <=; differ: rest
				x = 0
			}
			return x
		}, -1, 0, 1)
	})
	add("clamp the limit", func() any {
		return pairs(func(x, c int) any {
			if x < c { // equivalent: <=; differ: rest
				c = x
			}
			return c
		})
	})
	add("clamp a variable of a function literal", func() any {
		return func(x int) any {
			f := func(y, c int) int {
				if y < c { // equivalent: <=; differ: true
					y = c
				}
				return y
			}
			return fmt.Sprint(f(-1, 0), f(0, 0), f(1, 0), x)
		}(3)
	})
	add("clamp in loops that call no function", func() any {
		return each(func(x int) any {
			for range 2 {
				for range []int{1} {
					if x < 0 { // equivalent: <=; differ: rest
						x = 0
					}
				}
			}
			return x
		}, -1, 0, 1)
	})
	add("clamp in a loop and a switch", func() any {
		var out []any
		for _, x := range []int{-1, 0, 1} {
			switch y := any(x).(type) {
			case int:
				if y < 0 { // equivalent: <=; differ: rest
					y = 0
				}
				out = append(out, y)
			}
		}
		return out
	})
	add("clamp and a method that gets a copy", func() any {
		return each(func(x count) any {
			if x < 0 { // equivalent: <=; differ: rest
				x = 0
			}
			return x.twice()
		}, -1, 0, 1)
	})

	add("clamp with else", func() any {
		return each(func(x int) any {
			if x < 0 { // equivalent: none; differ: rest
				x = 0
			} else {
				x += 5
			}
			return x
		}, -1, 0, 1)
	})
	add("clamp and another statement", func() any {
		return each(func(x int) any {
			n := 0
			if x < 0 { // equivalent: none; differ: rest
				x = 0
				n++
			}
			return fmt.Sprint(x, n)
		}, -1, 0, 1)
	})
	add("clamp of two variables", func() any {
		return each(func(x int) any {
			n := 0
			if x < 0 { // equivalent: none; differ: rest
				x, n = 0, 1
			}
			return fmt.Sprint(x, n)
		}, -1, 0, 1)
	})
	add("empty body", func() any {
		return each(func(x int) any {
			if x < 0 { // equivalent: none
			}
			return x
		}, -1, 0, 1)
	})
	add("other constant", func() any {
		return each(func(x int) any {
			if x < 0 { // equivalent: none; differ: rest
				x = 1
			}
			return x
		}, -1, 0, 2)
	})
	add("other spelling of the constant", func() any {
		return each(func(x int) any {
			if x < 2 { // equivalent: none; differ: true
				x = limit
			}
			return x
		}, 1, 2, 3)
	})
	add("other variable", func() any {
		return pairs(func(x, c int) any {
			y, d := 5, 6
			if x < c { // equivalent: none; differ: rest
				y = c
			}
			z := 7
			if x < c { // equivalent: none; differ: rest
				z = x
			}
			if x < c { // equivalent: none; differ: rest
				x = d
			}
			return fmt.Sprint(x, y, z)
		})
	})
	add("other assignment", func() any {
		return pairs(func(x, c int) any {
			if x < c { // equivalent: none; differ: rest
				x += c
			}
			return x
		})
	})
	add("other condition", func() any {
		return pairs(func(x, c int) any {
			y, z := x, x
			ok := x != 7
			if x < c && ok { // equivalent: none; differ: true
				x = c
			}
			if !(y < c) { // equivalent: none; differ: > >= != ==
				y = c
			}
			if z < c+0 { // equivalent: none; differ: rest
				z = c + 1
			}
			return fmt.Sprint(x, y, z)
		})
	})
	add("loop instead of if", func() any {
		return pairs(func(x, c int) any {
			ticks = 0
			for x < c { // equivalent: none
				tick()
				x = c
			}
			return x
		})
	})
	add("clamp of a float", func() any {
		return each(func(x float64) any {
			if x < 0 { // equivalent: none; differ: rest
				x = 0
			}
			return math.Float64bits(x)
		}, -1, 0, math.Copysign(0, -1), 1)
	})
	add("clamp of a string", func() any {
		return each(func(x string) any {
			c := strings.Clone("b")
			if x < c { // equivalent: none; differ: rest
				x = c
			}
			return x + fmt.Sprint(unsafe.StringData(x) == unsafe.StringData(c))
		}, "a", "b", "c")
	})
	add("clamp of a field", func() any {
		return each(func(x int) any {
			p, q := point{x: x}, &point{x: x}
			if p.x < 0 { // equivalent: none; differ: true
				p.x = 0
			}
			if q.x < 0 { // equivalent: none; differ: true
				q.x = 0
			}
			if p.y < q.x { // equivalent: none; differ: false
				p.y = q.x
			}
			return fmt.Sprint(p, *q)
		}, -1, 0, 1)
	})
	add("clamp of a package variable", func() any {
		return each(func(x int) any {
			global = x
			if global < 0 { // equivalent: none; differ: true
				global = 0
			}
			if x < global { // equivalent: none; differ: false
				x = global
			}
			return fmt.Sprint(x, global)
		}, -1, 0, 1)
	})
	add("clamp of an element", func() any {
		return each(func(x int) any {
			m, s, a := map[string]int{}, []int{x}, [1]int{x}
			if x > 5 {
				m["k"] = x
			}
			if m["k"] <= 0 { // equivalent: none; differ: < false
				m["k"] = 0
			}
			if s[0] < 0 { // equivalent: none; differ: true
				s[0] = 0
			}
			if a[0] < 0 { // equivalent: none; differ: true
				a[0] = 0
			}
			return fmt.Sprint(len(m), m, s, a)
		}, -1, 0, 6)
	})
	add("clamp through a pointer", func() any {
		return each(func(x int) any {
			p := new(int)
			*p = x
			if *p < 0 { // equivalent: none; differ: true
				*p = 0
			}
			return *p
		}, -1, 0, 1)
	})
	add("clamp to a call", func() any {
		return each(func(x int) any {
			calls := 0
			next := func() int { calls++; return calls }
			if x < next() { // equivalent: none; differ: rest
				x = next()
			}
			return fmt.Sprint(x, calls)
		}, 0, 1, 2)
	})
	add("clamp to a length", func() any {
		return each(func(x int) any {
			s := []int{1}
			if x > len(s) { // equivalent: none; differ: true
				x = len(s)
			}
			return x
		}, 0, 1, 2)
	})
	add("clamp of an address", func() any {
		return each(func(x int) any {
			c := 0
			p, q := &x, &(c)
			if x < 0 { // equivalent: none; differ: true
				x = 0
			}
			y := *p
			if y < c { // equivalent: none
				y = c
			}
			return fmt.Sprint(y, *q)
		}, -1, 0, 1)
	})
	add("clamp of a captured variable", func() any {
		return each(func(x int) any {
			c := 0
			f := func() int { return x + c }
			if x < 0 { // equivalent: none; differ: true
				x = 0
			}
			y := f()
			if y < c { // equivalent: none
				y = c
			}
			return y
		}, -1, 0, 1)
	})
	add("clamp in a function literal", func() any {
		return each(func(x int) any {
			func() {
				if x < 0 { // equivalent: none; differ: true
					x = 0
				}
			}()
			return x
		}, -1, 0, 1)
	})
	add("clamp in a range over a function", func() any {
		return each(func(x int) any {
			for range func(yield func() bool) { yield() } {
				if x < 0 { // equivalent: none; differ: true
					x = 0
				}
				y := x - 1
				if y < 0 { // equivalent: <=
					y = 0
				}
				x += y
			}
			return x
		}, -1, 0, 1)
	})
	add("clamp and a range over a function that assigns", func() any {
		x := 0
		for x = range func(yield func(int) bool) { yield(-1) } {
		}
		if x < 0 { // equivalent: none; differ: false
			x = 0
		}
		return x
	})
	add("clamp and a method with a pointer receiver", func() any {
		return each(func(x count) any {
			y := x
			x.inc()
			if x < 0 { // equivalent: none; differ: true
				x = 0
			}
			f := y.inc
			if y < 0 { // equivalent: none; differ: true
				y = 0
			}
			f()
			return fmt.Sprint(x, y)
		}, -2, 0, 1)
	})
	add("clamp of a captured result", func() any { return fmt.Sprint(deferred(-1), deferred(0), deferred(1)) })
}

func upTo[T ~uint8](n T) any {
	for i := T(0); i < n; i++ { // equivalent: none
		tick()
	}
	return ticks
}

// Counting loops.
func init() {
	add("count to a constant", func() any {
		sum := 0
		for i := 0; i < 5; i++ { // equivalent: !=; differ: rest
			tick()
			sum += i
		}
		for i := int8(-3); limit > i; i++ { // equivalent: !=; differ: rest
			tick()
			sum += int(i)
		}
		for i := limit; i < 1<<limit; (i)++ { // equivalent: !=; differ: rest
			tick()
			if i == 3 {
				continue
			}
			sum += i
		}
		for i := 4; i < 4; i++ { // equivalent: !=; differ: <= >= == true
			tick()
			sum += i
		}
		return fmt.Sprint(sum, ticks)
	})
	add("count to a length", func() any {
		return each(func(s string) any {
			v, b := make(list, len(s), len(s)+1), text(s)
			for i := 0; i < len(v); i++ { // equivalent: !=; differ: rest
				tick()
				v[i] += i + v.first()
			}
			for i := 0; cap(v) > i; i++ { // equivalent: !=; differ: rest
				tick()
			}
			for i := 0; i < len(b); i++ { // equivalent: !=; differ: rest
				tick()
				if b[i] == 'x' {
					break
				}
			}
			v = append(v, 1)
			return fmt.Sprint(ticks, v)
		}, "", "a", "axb")
	})
	add("count to the length of an array", func() any {
		a := [3]int{}
		p := &a
		for i := 0; i < len(a); i++ { // equivalent: !=; differ: rest
			tick()
			a[i] = i
		}
		for i := 0; i < len(p); i++ { // equivalent: !=; differ: rest
			tick()
		}
		return ticks
	})
	add("count to an unsigned variable", func() any {
		return each(func(n uint8) any {
			for i := uint8(0); i < n; i++ { // equivalent: !=; differ: rest
				tick()
			}
			n /= 2
			w := word(n)
			for i := word(0); w > i; i++ { // equivalent: !=; differ: rest
				tick()
				for i := i; i == 0; i++ { // equivalent: <=
					tick()
				}
				i := i
				i++
			}
			return ticks
		}, 0, 1, 3, 255)
	})
	add("count to the greatest value", func() any {
		for i := uint8(250); i < 255; i++ { // equivalent: !=; differ: rest
			tick()
		}
		for i := int8(120); 127 > i; i++ { // equivalent: !=; differ: rest
			tick()
		}
		return ticks
	})

	add("count from more than the constant", func() any {
		for i := int8(5); i < 3; i++ { // equivalent: none; differ: > >= != true
			tick()
		}
		return ticks
	})
	add("count to a signed variable", func() any {
		return each(func(n int8) any {
			for i := int8(0); i < n; i++ { // equivalent: none; differ: rest
				tick()
			}
			for i := int8(0); n > i; i++ { // equivalent: none; differ: rest
				tick()
			}
			return ticks
		}, -1, 0, 1)
	})
	add("count from a variable", func() any {
		return each(func(s uint8) any {
			n := uint8(3)
			for i := s; i < n; i++ { // equivalent: none; differ: rest
				tick()
			}
			for i := s; i < 3; i++ { // equivalent: none; differ: rest
				tick()
			}
			return ticks
		}, 0, 3, 5)
	})
	add("count from 1", func() any {
		return each(func(n uint8) any {
			for i := uint8(1); i < n; i++ { // equivalent: none; differ: rest
				tick()
			}
			for i := 1; i < len(make([]int, n)); i++ { // equivalent: none; differ: rest
				tick()
			}
			v := make([]int, n)
			for i := 1; i < len(v); i++ { // equivalent: none; differ: rest
				tick()
			}
			return ticks
		}, 0, 1, 3)
	})
	add("count to a type parameter", func() any { return each(upTo[uint8], 0, 2) })
	add("other operators of the loop", func() any {
		return each(func(n uint8) any {
			for i := uint8(0); i <= n; i++ { // equivalent: none; differ: rest
				tick()
			}
			for i := uint8(0); n >= i; i++ { // equivalent: none; differ: rest
				tick()
			}
			for i := uint8(0); i != n; i++ { // equivalent: none
				tick()
			}
			for i := uint8(0); i < n && i < 9; i++ { // equivalent: none
				tick()
			}
			return ticks
		}, 0, 1, 3)
	})
	add("other steps", func() any {
		n := uint8(3)
		for i := uint8(0); i < n; i += 2 { // equivalent: none; differ: != true
			tick()
		}
		for i := uint8(0); i < n; i-- { // equivalent: none
			tick()
			break
		}
		for i, j := uint8(0), 0; i < n; j++ { // equivalent: none; differ: true false
			tick()
			i += 2
		}
		for i := uint8(0); i < n; { // equivalent: none; differ: != true
			tick()
			i += 2
		}
		return ticks
	})
	add("other starts", func() any {
		n, i := uint8(3), uint8(5)
		for ; i < n; i++ { // equivalent: none; differ: != true
			tick()
		}
		for i = 0; i < n; i++ { // equivalent: none; differ: true false
			tick()
		}
		for i, j := uint8(0), 0; i < n; i++ { // equivalent: none; differ: true false
			tick()
			j++
		}
		for j := uint8(0); i < n; j++ { // equivalent: none; differ: true
			tick()
		}
		for i := uint8(1); i < n; i++ { // equivalent: none
			tick()
		}
		return ticks
	})
	add("other counter", func() any {
		j := uint8(9)
		n := uint8(3)
		for i := uint8(0); j < n; i++ { // equivalent: none; differ: != true
			tick()
		}
		for i := uint8(0); j < n; j++ { // equivalent: none; differ: != true
			tick()
			i++
		}
		return ticks
	})
	add("count a float", func() any {
		for i := 0.0; i < 2.5; i++ { // equivalent: none; differ: != true
			tick()
		}
		return ticks
	})
	add("counter changed in the loop", func() any {
		n := uint8(3)
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			i++
			if i == 3 {
				i++
			}
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			i = 7
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			i += 2
			if i == 2 {
				i += 2
			}
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			for i = range uint8(9) {
			}
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			for _, i = range []uint8{7} {
			}
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			c := make(chan uint8, 1)
			c <- 7
			select {
			case i = <-c:
			}
		}
		return ticks
	})
	add("counter changed elsewhere", func() any {
		n := uint8(3)
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			p := &i
			*p = 7
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			func() { i = 7 }()
		}
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			for range func(yield func() bool) { yield() } {
				i = 7
			}
		}
		for i := count(0); i < 4; i++ { // equivalent: none; differ: != true
			tick()
			i.inc()
			if i == 3 {
				i.inc()
			}
		}
		return ticks
	})
	add("limit changed in the loop", func() any {
		n := uint8(5)
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			n -= 3
		}
		n = 5
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			var err error
			n, err = 0, nil
			_ = err
		}
		return ticks
	})
	add("limit changed elsewhere", func() any {
		n, m := uint8(5), uint8(5)
		p := &n
		for i := uint8(0); i < n; i++ { // equivalent: none; differ: != true
			tick()
			*p = 0
		}
		set := func() { m = 0 }
		for i := uint8(0); i < m; i++ { // equivalent: none; differ: != true
			tick()
			set()
		}
		globalN = 5
		for i := uint(0); i < globalN; i++ { // equivalent: none; differ: != true
			tick()
			globalN = 0
		}
		l := struct{ n uint8 }{5}
		for i := uint8(0); i < l.n; i++ { // equivalent: none; differ: != true
			tick()
			l.n = 0
		}
		k := uint8(5)
		for i := uint8(0); i < k-1; i++ { // equivalent: none; differ: != true
			tick()
			k = 1
		}
		return ticks
	})
	add("length changed in the loop", func() any {
		v := make([]int, 5)
		for i := 0; i < len(v); i++ { // equivalent: none; differ: != true
			tick()
			v = v[:len(v)/2]
		}
		v = make([]int, 5)
		for i := 0; i < cap(v); i++ { // equivalent: none; differ: != true
			tick()
			for v = range func(yield func([]int) bool) { yield(nil) } {
			}
		}
		s := "abcde"
		for i := 0; i < len(s); i++ { // equivalent: none; differ: != true
			tick()
			s = ""
		}
		return ticks
	})
	add("length changed elsewhere", func() any {
		v, w, l := make([]int, 5), make([]int, 5), make(list, 5)
		p := &v
		for i := 0; i < len(v); i++ { // equivalent: none; differ: != true
			tick()
			*p = nil
		}
		for i := 0; i < len(w); i++ { // equivalent: none; differ: != true
			tick()
			func() { w = nil }()
		}
		for i := 0; i < len(l); i++ { // equivalent: none; differ: != true
			tick()
			l.pop()
			l.pop()
		}
		globalV = make([]int, 5)
		for i := 0; i < len(globalV); i++ { // equivalent: none; differ: != true
			tick()
			globalV = nil
		}
		f := struct{ v []int }{make([]int, 5)}
		for i := 0; i < len(f.v); i++ { // equivalent: none; differ: != true
			tick()
			f.v = nil
		}
		*p = make([]int, 5)
		for i := 0; i < len(*p); i++ { // equivalent: none; differ: != true
			tick()
			*p = nil
		}
		return ticks
	})
	add("length of a map or a channel", func() any {
		m := map[int]int{0: 0, 1: 1, 2: 2, 3: 3}
		for i := 0; i < len(m); i++ { // equivalent: none; differ: != true
			tick()
			clear(m)
		}
		c := make(chan int, 5)
		for range cap(c) {
			c <- 1
		}
		for i := 0; i < len(c); i++ { // equivalent: none; differ: != true
			tick()
			<-c
			<-c
		}
		return ticks
	})
	add("other function named len", func() any {
		v := make([]int, 5)
		len := func(v []int) int { return -1 }
		for i := 0; i < len(v); i++ { // equivalent: none; differ: != true
			tick()
		}
		return ticks
	})
}
