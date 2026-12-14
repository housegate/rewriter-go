package reverse

import (
	"math/rand"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBuildOffsetMap(t *testing.T) {
	// identical → identity (and the trailing N→M entry).
	if got := buildOffsetMap("abc", "abc"); !reflect.DeepEqual(got, []int{0, 1, 2, 3}) {
		t.Errorf("identical: %v", got)
	}
	// rewritten inserts a leading 'a': the surviving 'b' remaps to original offset 0.
	if got := buildOffsetMap("ab", "b"); !reflect.DeepEqual(got, []int{0, 0, 1}) {
		t.Errorf("insert: %v", got)
	}
	// empty rewritten → just [M].
	if got := buildOffsetMap("", "xyz"); !reflect.DeepEqual(got, []int{3}) {
		t.Errorf("empty rewritten: %v", got)
	}
	// empty original → all zero, trailing 0.
	if got := buildOffsetMap("ab", ""); !reflect.DeepEqual(got, []int{0, 0, 0}) {
		t.Errorf("empty original: %v", got)
	}
}

func TestRemapErrorPositions(t *testing.T) {
	pm := buildOffsetMap("ab", "b") // [0,0,1], rewritten len 2
	// "position 2" (1-based) → pm[1]+1 = 1.
	if got := remapErrorPositions("failed at position 2 here", pm); got != "failed at position 1 here" {
		t.Errorf("remap: %q", got)
	}
	// out-of-range position left as-is.
	if got := remapErrorPositions("position 99", pm); got != "position 99" {
		t.Errorf("oob: %q", got)
	}
	// no position token → unchanged; empty map → unchanged.
	if got := remapErrorPositions("no number", pm); got != "no number" {
		t.Errorf("none: %q", got)
	}
	if got := remapErrorPositions("position 1", []int{0}); got != "position 1" {
		t.Errorf("emptymap: %q", got)
	}
}

// A padded query whose rewrite drops the padding forced buildOffsetMap through
// an edit distance of the padding's length while it kept a full copy of V per
// step: a 64 KiB comment retained ~68 GB (F-c65daeca21). Mapping must stay
// within a small memory and time budget at any size up to maxRemapSQL, and
// positions it cannot map are left as they are.
func TestInvertPaddedQueryIsBounded(t *testing.T) {
	for _, pad := range []int{4 << 10, 64 << 10, maxRemapSQL - 64} {
		t.Run(strconv.Itoa(pad), func(t *testing.T) {
			rewritten := "SELECT a FROM phys.t"
			original := "SELECT a FROM db1.t /*" + strings.Repeat(" ", pad) + "*/"
			msg := "Code: 47. Unknown identifier: a at position 8 (line 1, col 8)"
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			start := time.Now()
			got := Invert(msg, original, rewritten, nil, nil)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
				t.Fatalf("Invert allocated %d bytes for a %d-byte pad", alloc, pad)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("Invert took %v for a %d-byte pad", elapsed, pad)
			}
			if !strings.Contains(got, "position 8 ") {
				t.Fatalf("unmappable position was changed: %q", got)
			}
		})
	}
}

// The diff runs only for a message that names a position.
func TestInvertSkipsOffsetMapWithoutPosition(t *testing.T) {
	original := "SELECT a FROM db1.t /*" + strings.Repeat(" ", 64<<10) + "*/"
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_ = Invert("Code: 60. Table phys.t does not exist", original, "SELECT a FROM phys.t", nil, nil)
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 8<<20 {
		t.Fatalf("Invert allocated %d bytes for a message with no position", alloc)
	}
}

// Within the edit-distance budget positions are still remapped.
func TestInvertSmallRewriteStillRemapsPosition(t *testing.T) {
	got := Invert("Unknown identifier at position 15", "SELECT a FROM db1.t WHERE b", "SELECT a FROM phys.`db1.t` WHERE b", nil, nil)
	if !strings.Contains(got, "position 15") {
		t.Fatalf("got %q", got)
	}
	got = Invert("error at position 30", "SELECT a FROM db1.t WHERE b", "SELECT a FROM phys.`db1.t` WHERE b", nil, nil)
	if !strings.Contains(got, "position 23") {
		t.Fatalf("got %q", got)
	}
}

// Equal-length inputs that differ throughout reach the edit-distance cap
// rather than the length shortcut; they too stay within budget.
func TestBuildOffsetMapHighEditDistanceIsBounded(t *testing.T) {
	for _, pair := range [][2]string{
		{strings.Repeat("ab", 100<<10), strings.Repeat("ba", 100<<10)},
		{strings.Repeat("a", 200<<10) + "x", "y" + strings.Repeat("a", 200<<10)},
		{strings.Repeat("abc", 60<<10), strings.Repeat("xyz", 60<<10)},
	} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		_ = buildOffsetMap(pair[0], pair[1])
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
			t.Fatalf("buildOffsetMap allocated %d bytes", alloc)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("buildOffsetMap took %v", elapsed)
		}
	}
}

// Within the bounds the windowed trace yields exactly the unbounded map.
func TestBuildOffsetMapMatchesUnboundedDiff(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := "ab .`x\"y_"
	gen := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	for i := 0; i < 2000; i++ {
		a, b := gen(rng.Intn(60)), gen(rng.Intn(60))
		if rng.Intn(2) == 0 { // a mostly-shared pair, like a rewrite
			b = a[:len(a)/2] + gen(rng.Intn(8)) + a[len(a)/2:]
		}
		want := referenceOffsetMap(a, b)
		if got := buildOffsetMap(a, b); !reflect.DeepEqual(got, want) {
			t.Fatalf("buildOffsetMap(%q, %q) = %v, want %v", a, b, got, want)
		}
	}
}

// referenceOffsetMap is the unbounded Myers diff buildOffsetMap was before it
// was bounded (F-c65daeca21), kept as the differential oracle.
func referenceOffsetMap(rewritten, original string) []int {
	N, M := len(rewritten), len(original)
	posMap := make([]int, N+1)
	posMap[N] = M
	if N == 0 {
		return posMap
	}
	if M == 0 {
		for i := 0; i < N; i++ {
			posMap[i] = 0
		}
		return posMap
	}

	MAX := N + M
	kIdx := func(k int) int { return k + MAX }
	V := make([]int, 2*MAX+1)
	var trace [][]int

	foundD := -1
	for d := 0; d <= MAX; d++ {
		snap := make([]int, len(V))
		copy(snap, V)
		trace = append(trace, snap)
		done := false
		for k := -d; k <= d && !done; k += 2 {
			var x int
			down := (k == -d) || (k != d && V[kIdx(k-1)] < V[kIdx(k+1)])
			if down {
				x = V[kIdx(k+1)]
			} else {
				x = V[kIdx(k-1)] + 1
			}
			y := x - k
			for x < N && y < M && rewritten[x] == original[y] {
				x++
				y++
			}
			V[kIdx(k)] = x
			if x >= N && y >= M {
				foundD = d
				done = true
			}
		}
		if done {
			break
		}
	}

	if foundD < 0 {
		for i := 0; i < N; i++ {
			posMap[i] = M
		}
		return posMap
	}

	x, y := N, M
	for d := foundD; d > 0; d-- {
		Vp := trace[d]
		k := x - y
		var down bool
		switch {
		case k == -d:
			down = true
		case k == d:
			down = false
		default:
			down = Vp[kIdx(k-1)] < Vp[kIdx(k+1)]
		}
		prevK := k - 1
		if down {
			prevK = k + 1
		}
		prevX := Vp[kIdx(prevK)]
		prevY := prevX - prevK
		slideStartX := prevX + 1
		slideStartY := prevY
		if down {
			slideStartX = prevX
			slideStartY = prevY + 1
		}
		for x > slideStartX && y > slideStartY {
			x--
			y--
			if x < N {
				posMap[x] = y
			}
		}
		if down {
			y = prevY
		} else {
			if prevX < N {
				posMap[prevX] = prevY
			}
			x = prevX
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		if x < N {
			posMap[x] = y
		}
	}
	for x > 0 {
		x--
		posMap[x] = 0
	}
	return posMap
}
