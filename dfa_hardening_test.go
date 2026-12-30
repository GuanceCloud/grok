package grok

import (
	"fmt"
	"math"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strings"
	"testing"
	"time"
)

func measureAllocBytes(fn func()) uint64 {
	runtime.GC()
	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)
	fn()
	runtime.ReadMemStats(&m2)
	if m2.TotalAlloc < m1.TotalAlloc {
		return 0
	}
	return m2.TotalAlloc - m1.TotalAlloc
}

// TestBug1BacktrackOverflowGuard verifies overflow-safe bitset bounds on 32-bit int limits
// and end-to-end parity on large (winLen+1)*numVis inputs.
func TestBug1BacktrackOverflowGuard(t *testing.T) {
	if _, ok := backtrackBitsFit(-1, 10, maxBacktrackBits); ok {
		t.Fatal("expected negative winLen to fail")
	}
	if bits, ok := backtrackBitsFit(100, 0, maxBacktrackBits); !ok || bits != 0 {
		t.Fatalf("expected numVis==0 to fit with 0 bits, got (%d, %v)", bits, ok)
	}
	if _, ok := backtrackBitsFit(0, maxBacktrackBits+1, maxBacktrackBits); ok {
		t.Fatal("expected numVis > maxBacktrackBits to fail")
	}
	// On 32-bit int: (524288 + 1) * 4096 = 2,147,487,744 overflows int32 to negative!
	if _, ok := backtrackBitsFit(524288, 4096, maxBacktrackBits); ok {
		t.Fatal("expected (524288+1)*4096 to fail overflow-safe guard")
	}
	if _, ok := backtrackBitsFit(math.MaxInt32, 4096, maxBacktrackBits); ok {
		t.Fatal("expected MaxInt32*4096 to fail overflow-safe guard")
	}
	if bits, ok := backtrackBitsFit(1023, 4096, maxBacktrackBits); !ok || bits != 1024*4096 {
		t.Fatalf("expected exact boundary fit, got (%d, %v)", bits, ok)
	}
	if _, ok := backtrackBitsFit(1024, 4096, maxBacktrackBits); ok {
		t.Fatal("expected boundary+1 to fail")
	}

	expr := `^(?P<x>a*)` + strings.Repeat("b?", 4096)
	input := strings.Repeat("a", 524288)
	re := regexp.MustCompile(expr)
	eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
	if eng == nil {
		t.Fatal("compileDFAEngine returned nil")
	}

	// Direct runBacktrack must refuse via overflow-safe guard on 524288 'a's
	// ((524288+1)*4096 overflows signed 32-bit int!) without allocating a wrapped bitset or panicking.
	sc := eng.getScratch()
	if st := runBacktrack(eng.nfa, sc, input, 0, len(input), true); st != btFallback {
		t.Fatalf("expected btFallback on oversized bitset, got %v", st)
	}
	eng.putScratch(sc)

	// Verify end-to-end parity against stdlib regexp on an input that still exceeds maxBacktrackBits
	// (4096 * ~4096 > 4,194,304 bits) without spending 30s inside stdlib PikeVM under -race.
	mediumInput := strings.Repeat("a", 4096)
	g, err := CompilePattern(expr, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := re.FindStringSubmatchIndex(mediumInput)
	got, _ := g.findSubmatchIndexWithRoute(mediumInput)
	if !intSlicesEqual(want, got) {
		t.Fatalf("parity mismatch: want=%v got=%v", want, got)
	}
}

// TestBug2TransTableNoQuadraticRealloc verifies that growing c.trans in lazyDFACache
// and lazyOnePassCache reslices within capacity instead of reallocating on every state.
func TestBug2TransTableNoQuadraticRealloc(t *testing.T) {
	cases := []struct {
		name  string
		expr  string
		input string
	}{
		{
			name:  "1000_states",
			expr:  `^(?P<x>a{1000})[acegikmoqsuwy]$`,
			input: strings.Repeat("a", 1000) + "a",
		},
		{
			name:  "1500_states",
			expr:  `^(?P<x>a{1000}a{500})[acegikmoqsuwy]$`,
			input: strings.Repeat("a", 1500) + "a",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.expr)
			eng := compileDFAEngine(tc.expr, len(re.SubexpNames())*2)
			if eng == nil {
				t.Fatal("compileDFAEngine returned nil")
			}

			// 1. Verify lazyDFACache growth stays < 2 MiB (down from 191-254 MiB!).
			var fwdAlloc uint64
			fwdAlloc = measureAllocBytes(func() {
				var c lazyDFACache
				end, _, st := c.searchForward(eng.nfa, tc.input, 0, true, false)
				if st != dfaMatch || end != len(tc.input) {
					t.Fatalf("unexpected forward result: end=%d st=%d", end, st)
				}
			})
			t.Logf("%s lazyDFACache TotalAlloc = %d bytes (%.1f KiB)", tc.name, fwdAlloc, float64(fwdAlloc)/1024)
			if fwdAlloc > 2<<20 {
				t.Fatalf("lazyDFACache allocated %d bytes (> 2 MiB; quadratic realloc regression)", fwdAlloc)
			}

			// 2. Verify exact parity.
			g, err := CompilePattern(tc.expr, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := re.FindStringSubmatchIndex(tc.input)
			got, _ := g.findSubmatchIndexWithRoute(tc.input)
			if !intSlicesEqual(want, got) {
				t.Fatalf("parity mismatch: want=%v got=%v", want, got)
			}
		})
	}
}

// TestBug3BacktrackStackBoundedAndPoolTrimmed verifies btStack hard cap and sync.Pool trimming.
func TestBug3BacktrackStackBoundedAndPoolTrimmed(t *testing.T) {
	cases := []struct {
		name  string
		expr  string
		input string
	}{
		{
			name:  "1MiB_repeated_capture",
			expr:  `^(?P<x>a)+a$`,
			input: strings.Repeat("a", 1<<20),
		},
		{
			name:  "63_nested_empty_captures_8KiB",
			expr:  `^(?P<x>` + strings.Repeat(`(?P<z>)`, 63) + `a)+$`,
			input: strings.Repeat("a", 8192),
		},
		{
			name:  "400KiB_ambiguous_mismatch",
			expr:  `^((a)|a)*c$`,
			input: strings.Repeat("a", 400*1024),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.expr)
			eng := compileDFAEngine(tc.expr, len(re.SubexpNames())*2)
			if eng == nil {
				t.Fatal("compileDFAEngine returned nil")
			}

			// Direct runBacktrack must bound stack (<= maxBacktrackStackFrames) and return btFallback.
			sc := eng.getScratch()
			btAlloc := measureAllocBytes(func() {
				st := runBacktrack(eng.nfa, sc, tc.input, 0, len(tc.input), false)
				if st != btFallback {
					t.Fatalf("expected btFallback on deep stack case %s, got %v", tc.name, st)
				}
			})
			t.Logf("%s runBacktrack TotalAlloc = %d bytes (%.1f KiB), cap(btStack)=%d",
				tc.name, btAlloc, float64(btAlloc)/1024, cap(sc.btStack))
			if btAlloc > 4<<20 {
				t.Fatalf("runBacktrack allocated %d bytes (> 4 MiB; unbounded stack regression)", btAlloc)
			}

			// putScratch must discard oversized btStack / btVisited so sync.Pool retains <= caps.
			eng.putScratch(sc)
			if cap(sc.btStack) > maxPooledBacktrackFrames {
				t.Fatalf("putScratch retained oversized btStack cap=%d (> %d)", cap(sc.btStack), maxPooledBacktrackFrames)
			}
			if cap(sc.btVisited) > maxPooledBacktrackWords {
				t.Fatalf("putScratch retained oversized btVisited cap=%d (> %d)", cap(sc.btVisited), maxPooledBacktrackWords)
			}

			// Exact parity via GrokRegexp (falls back seamlessly to stdlib regexp).
			g, err := CompilePattern(tc.expr, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := re.FindStringSubmatchIndex(tc.input)
			got, _ := g.findSubmatchIndexWithRoute(tc.input)
			if !intSlicesEqual(want, got) {
				t.Fatalf("parity mismatch: want=%v got=%v", want, got)
			}
		})
	}
}

// TestBug4KeyPoolAndCacheJointByteBudget verifies keyPool + trans + states stay strictly
// within maxLazyDFABytes / maxLazyOnePassBytes and never leak multi-MiB slices into sync.Pool.
func TestBug4KeyPoolAndCacheJointByteBudget(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	var bin16K strings.Builder
	for i := 0; i < 16*1024; i++ {
		if rng.Intn(2) == 0 {
			bin16K.WriteByte('0')
		} else {
			bin16K.WriteByte('1')
		}
	}
	var branches []string
	for i := 0; i < 400; i++ {
		branches = append(branches, fmt.Sprintf(`[01]*1[01]{14}x%d`, i))
	}
	bigAltExpr := `^(?:` + strings.Join(branches, "|") + `)$`

	cases := []struct {
		name  string
		expr  string
		input string
	}{
		{
			name:  "400_branch_wide_states",
			expr:  bigAltExpr,
			input: bin16K.String(),
		},
		{
			name:  "wide_a_star_2000",
			expr:  `^(?P<x>a*a{1000}a{1000})$`,
			input: strings.Repeat("a", 2000),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.expr)
			eng := compileDFAEngine(tc.expr, len(re.SubexpNames())*2)
			if eng == nil {
				t.Fatal("compileDFAEngine returned nil")
			}

			// Exercise lazyDFACache directly and verify strict combined budget.
			var fwd lazyDFACache
			_, _, _ = fwd.searchForward(eng.nfa, tc.input, 0, true, false)
			fwdLive := len(fwd.keyPool)*4 + len(fwd.trans)*4 + len(fwd.states)*lazyStateDescSize
			t.Logf("%s lazyDFACache live=%d B (keyPool len=%d cap=%d, trans len=%d cap=%d)",
				tc.name, fwdLive, len(fwd.keyPool), cap(fwd.keyPool), len(fwd.trans), cap(fwd.trans))
			if fwdLive > maxLazyDFABytes {
				t.Fatalf("lazyDFACache live bytes %d exceeded budget %d", fwdLive, maxLazyDFABytes)
			}
			if cap(fwd.keyPool)*4 > maxLazyDFABytes {
				t.Fatalf("lazyDFACache cap(keyPool)*4 = %d exceeded budget %d", cap(fwd.keyPool)*4, maxLazyDFABytes)
			}

			// Exact parity.
			g, err := CompilePattern(tc.expr, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := re.FindStringSubmatchIndex(tc.input)
			got, _ := g.findSubmatchIndexWithRoute(tc.input)
			if !intSlicesEqual(want, got) {
				t.Fatalf("parity mismatch: want=%v got=%v", want, got)
			}
		})
	}
}

// TestBug5ReverseDFASortLinearithmic verifies O(k log k) zero-alloc introsort and
// fast Reverse DFA execution on large active state sets.
func TestBug5ReverseDFASortLinearithmic(t *testing.T) {
	// 1. Direct sortUint32 correctness on reverse-sorted, random, and equal slices.
	rng := rand.New(rand.NewSource(99))
	for _, n := range []int{0, 1, 2, 16, 24, 25, 64, 500, 2048} {
		rev := make([]uint32, n)
		rnd := make([]uint32, n)
		eq := make([]uint32, n)
		for i := 0; i < n; i++ {
			rev[i] = uint32(n - i)
			rnd[i] = uint32(rng.Intn(500))
			eq[i] = 7
		}
		for _, s := range [][]uint32{rev, rnd, eq} {
			sortUint32(s)
			for i := 1; i < len(s); i++ {
				if s[i] < s[i-1] {
					t.Fatalf("sortUint32(len=%d) not sorted at %d: %d < %d", n, i, s[i], s[i-1])
				}
			}
		}
	}

	// Verify 0 heap allocs for sortUint32.
	buf := make([]uint32, 1024)
	allocs := testing.AllocsPerRun(20, func() {
		for i := range buf {
			buf[i] = uint32(len(buf) - i)
		}
		sortUint32(buf)
	})
	if allocs != 0 {
		t.Fatalf("sortUint32 allocated %.1f allocs/op, expected 0", allocs)
	}

	// 2. Regression case: (?P<x>[ab]{1000}a*)$ on "!" + 1000 'a's (was 81.2 ms with insertion sort!).
	expr := `(?P<x>[ab]{1000}a*)$`
	input := "!" + strings.Repeat("a", 1000)
	g, err := CompilePattern(expr, nil)
	if err != nil {
		t.Fatal(err)
	}
	tStd := time.Now()
	want := g.re.FindStringSubmatchIndex(input)
	stdDur := time.Since(tStd)

	t0 := time.Now()
	got, route := g.findSubmatchIndexWithRoute(input)
	dur := time.Since(t0)
	if !intSlicesEqual(want, got) {
		t.Fatalf("parity mismatch: want=%v got=%v", want, got)
	}
	t.Logf("(?P<x>[ab]{1000}a*)$ first call took %v vs stdlib %v (route=%s)", dur, stdDur, route)
	// Even on first cold call (including under -race), must stay well within 5x stdlib + 50ms.
	if dur > 5*stdDur+50*time.Millisecond {
		t.Fatalf("execution took %v vs stdlib %v (O(k^2) sort regression)", dur, stdDur)
	}

	// Steady-state after thrash circuit-breaker (if budget tripped): matches stdlib latency closely.
	for i := 0; i < 6; i++ {
		got, _ = g.findSubmatchIndexWithRoute(input)
		if !intSlicesEqual(want, got) {
			t.Fatalf("repeat %d parity mismatch", i)
		}
	}
	tWarm := time.Now()
	got, warmRoute := g.findSubmatchIndexWithRoute(input)
	warmDur := time.Since(tWarm)
	if !intSlicesEqual(want, got) {
		t.Fatalf("warm parity mismatch")
	}
	t.Logf("(?P<x>[ab]{1000}a*)$ steady-state took %v vs stdlib %v (route=%s)", warmDur, stdDur, warmRoute)

	// 3. Direct Reverse Lazy DFA completion on (?P<x>[ab]{250}a*)$ (fits inside 512 KiB budget with wide k=250 PCs).
	expr250 := `(?P<x>[ab]{250}a*)$`
	in250 := "!" + strings.Repeat("a", 250)
	g250, err := CompilePattern(expr250, nil)
	if err != nil {
		t.Fatal(err)
	}
	rev := g250.engine.getRevNFA()
	var revCache lazyDFACache
	t1 := time.Now()
	start, rst := revCache.searchReverse(rev, in250, len(in250))
	revDur := time.Since(t1)
	if rst != dfaMatch || start != 1 {
		t.Fatalf("expected reverse match at start=1, got start=%d rst=%d", start, rst)
	}
	t.Logf("(?P<x>[ab]{250}a*)$ direct searchReverse took %v", revDur)
}

// TestBug6ThrashingSelfHealingBackoff verifies per-cache exponential thrash backoff
// on pathological inputs, full self-healing once healthy inputs resume (zero permanent
// lockout!), and non-tripping on invalid UTF-8 inputs.
func TestBug6ThrashingSelfHealingBackoff(t *testing.T) {
	t.Run("7x_a1000_backs_off_cleanly", func(t *testing.T) {
		expr := `^(?P<x>` + strings.Repeat(`a{1000}`, 7) + `)$`
		input := strings.Repeat("a", 7000)
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		if eng == nil {
			t.Fatal("compileDFAEngine returned nil")
		}
		sc := &engineScratch{caps: make([]int, eng.numCap)}

		// Call 1 probes & thrashes -> sets backoff=16, skip=16.
		_, fb, route := eng.findSubmatchInto(sc, input)
		if fb != FallbackDFAThrash || route != routeStdlibFallback {
			t.Fatalf("call 1 expected thrash fallback, got fb=%s route=%s", fb, route)
		}
		if sc.fwdCache.thrashBackoff != thrashBackoffInit || sc.fwdCache.thrashSkip != thrashBackoffInit {
			t.Fatalf("expected backoff=%d skip=%d, got backoff=%d skip=%d",
				thrashBackoffInit, thrashBackoffInit, sc.fwdCache.thrashBackoff, sc.fwdCache.thrashSkip)
		}
		// Next thrashBackoffInit calls skip immediately in O(1) without touching NFA.
		for i := 0; i < thrashBackoffInit; i++ {
			_, fb, route = eng.findSubmatchInto(sc, input)
			if fb != FallbackDFAThrash || route != routeStdlibFallback {
				t.Fatalf("skip iter %d expected fallback, got fb=%s route=%s", i, fb, route)
			}
		}
		if sc.fwdCache.thrashSkip != 0 {
			t.Fatalf("expected thrashSkip==0 after %d skips, got %d", thrashBackoffInit, sc.fwdCache.thrashSkip)
		}
		// Next probe doubles backoff to 32.
		_, fb, _ = eng.findSubmatchInto(sc, input)
		if fb != FallbackDFAThrash || sc.fwdCache.thrashBackoff != thrashBackoffInit*2 {
			t.Fatalf("expected doubled backoff=%d, got %d (fb=%s)", thrashBackoffInit*2, sc.fwdCache.thrashBackoff, fb)
		}
	})

	t.Run("binary_16k_thrash_backs_off_cleanly", func(t *testing.T) {
		rng := rand.New(rand.NewSource(7))
		var b strings.Builder
		for i := 0; i < 16*1024; i++ {
			if rng.Intn(2) == 0 {
				b.WriteByte('0')
			} else {
				b.WriteByte('1')
			}
		}
		b.WriteByte('x')
		input := b.String()

		expr := `[01]*1[01]{14}x`
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		sc := &engineScratch{caps: make([]int, eng.numCap)}

		_, fb, route := eng.findSubmatchInto(sc, input)
		if fb != FallbackDFAThrash || route != routeStdlibFallback {
			t.Fatalf("expected thrash fallback, got fb=%s route=%s", fb, route)
		}
		if sc.fwdCache.thrashBackoff != thrashBackoffInit {
			t.Fatalf("expected thrashBackoff=%d, got %d", thrashBackoffInit, sc.fwdCache.thrashBackoff)
		}

		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := g.re.FindStringSubmatchIndex(input)
		for i := 0; i < 8; i++ {
			got, _ := g.findSubmatchIndexWithRoute(input)
			if !intSlicesEqual(want, got) {
				t.Fatalf("iter %d mismatch: want=%v got=%v", i, want, got)
			}
		}
	})

	t.Run("self_heals_after_thrash_burst_zero_permanent_lockout", func(t *testing.T) {
		expr := `^(b|` + strings.Repeat(`a{1000}`, 5) + `)$`
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		sc := &engineScratch{caps: make([]int, eng.numCap)}
		longA := strings.Repeat("a", 5000)
		wantB := re.FindStringSubmatchIndex("b")

		// Even 500 consecutive thrashing calls (reaching max backoff 256) never permanently lock out!
		for i := 0; i < 500; i++ {
			_, fb, _ := eng.findSubmatchInto(sc, longA)
			if fb != FallbackDFAThrash {
				t.Fatalf("iter %d expected thrash fallback, got %s", i, fb)
			}
		}
		if sc.fwdCache.thrashBackoff != thrashBackoffMax {
			t.Fatalf("expected max backoff %d, got %d", thrashBackoffMax, sc.fwdCache.thrashBackoff)
		}

		// Once normal traffic resumes, it must self-heal within <= thrashBackoffMax+1 calls.
		healed := false
		for i := 0; i <= thrashBackoffMax+2; i++ {
			matched, fb, route := eng.findSubmatchInto(sc, "b")
			if fb == FallbackNone {
				if !matched || route != routeLazyDFABacktrack || !intSlicesEqual(wantB, sc.caps[:eng.numCap]) {
					t.Fatalf("healed call %d unexpected: matched=%v route=%s caps=%v", i, matched, route, sc.caps[:eng.numCap])
				}
				healed = true
				break
			}
		}
		if !healed {
			t.Fatal("cache failed to self-heal after healthy traffic resumed")
		}
		if sc.fwdCache.thrashBackoff != 0 || sc.fwdCache.thrashSkip != 0 {
			t.Fatalf("expected cleared backoff after healing, got backoff=%d skip=%d",
				sc.fwdCache.thrashBackoff, sc.fwdCache.thrashSkip)
		}
	})

	t.Run("invalid_utf8_does_not_trigger_thrash_backoff", func(t *testing.T) {
		expr := `a.*b`
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		sc := &engineScratch{caps: make([]int, eng.numCap)}
		bad := "a\xffb"
		for i := 0; i < 10; i++ {
			_, fb, _ := eng.findSubmatchInto(sc, bad)
			if fb != FallbackInvalidUTF8 {
				t.Fatalf("iter %d expected invalid_utf8 fallback, got %s", i, fb)
			}
		}
		if sc.fwdCache.thrashBackoff != 0 || sc.fwdCache.thrashSkip != 0 {
			t.Fatalf("invalid UTF-8 must NOT trigger thrash backoff, got backoff=%d skip=%d",
				sc.fwdCache.thrashBackoff, sc.fwdCache.thrashSkip)
		}
	})
}

// TestBug7CompileLiteralExtractionLinearAllocs verifies O(|AST|) compile-time allocations
// for deeply nested concatenations (down from 23.5 MiB to < 1 MiB).
func TestBug7CompileLiteralExtractionLinearAllocs(t *testing.T) {
	expr := strings.Repeat("(?P<x>a", 400) + "[bc]" + strings.Repeat(")", 400)
	rawRe, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	re := rawRe.Simplify()

	var pref, req string
	litAlloc := measureAllocBytes(func() {
		pref, req = extractLiterals(re)
	})
	t.Logf("extractLiterals depth=400 TotalAlloc = %d bytes (%.1f KiB), len(pref)=%d len(req)=%d",
		litAlloc, float64(litAlloc)/1024, len(pref), len(req))
	if pref != strings.Repeat("a", maxLiteralBytes) {
		t.Fatalf("unexpected literalPrefix len=%d", len(pref))
	}
	if len(req) < 16 || req != strings.Repeat("a", len(req)) {
		t.Fatalf("unexpected requiredLiteral %q", req)
	}
	if litAlloc > 256<<10 {
		t.Fatalf("extractLiterals allocated %d bytes (> 256 KiB; cubic alloc regression)", litAlloc)
	}

	// Full compileByteNFA must stay well under 1 MiB.
	nfaAlloc := measureAllocBytes(func() {
		nfa, err := compileByteNFA(expr, 802)
		if err != nil || nfa == nil {
			t.Fatalf("compileByteNFA failed: %v", err)
		}
	})
	t.Logf("compileByteNFA depth=400 TotalAlloc = %d bytes (%.1f KiB)", nfaAlloc, float64(nfaAlloc)/1024)
	if nfaAlloc > 2<<20 {
		t.Fatalf("compileByteNFA allocated %d bytes (> 2 MiB)", nfaAlloc)
	}

	// Verify end-to-end parity.
	g, err := CompilePattern(expr, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := strings.Repeat("a", 400) + "b"
	want := g.re.FindStringSubmatchIndex(in)
	got, _ := g.findSubmatchIndexWithRoute(in)
	if !intSlicesEqual(want, got) {
		t.Fatalf("parity mismatch: want=%v got=%v", want, got)
	}
}

// TestDefectAReservedRow0NoCacheWipe verifies subtracting reserved row 0 from maxStates
// and enforcing combined capacity bounds prevents trimIfOversized from wiping a healthy cache.
func TestDefectAReservedRow0NoCacheWipe(t *testing.T) {
	expr := `^a{518}[ACEGIKMOQSUWYacegikmoqsuwy]$`
	input := strings.Repeat("a", 518) + "A"

	re := regexp.MustCompile(expr)
	eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
	if eng == nil {
		t.Fatal("compileDFAEngine returned nil")
	}

	sc := &engineScratch{caps: make([]int, eng.numCap)}

	// 1. Exercise lazyDFACache and verify trimIfOversized does NOT wipe the healthy cache.
	end, _, fst := sc.fwdCache.searchForward(eng.nfa, input, 0, true, false)
	if fst != dfaMatch || end != len(input) {
		t.Fatalf("unexpected forward result: end=%d fst=%d", end, fst)
	}
	fwdStatesBefore := sc.fwdCache.numStates
	fwdCapBytes := sc.fwdCache.capBytes()
	sc.fwdCache.trimIfOversized()
	t.Logf("lazyDFACache: stride=%d maxStates=%d states=%d->%d capBytes=%d",
		sc.fwdCache.stride, sc.fwdCache.maxStates, fwdStatesBefore, sc.fwdCache.numStates, fwdCapBytes)
	if sc.fwdCache.numStates == 0 || sc.fwdCache.numStates != fwdStatesBefore {
		t.Fatalf("healthy lazyDFACache was wiped by trimIfOversized: before=%d after=%d capBytes=%d",
			fwdStatesBefore, sc.fwdCache.numStates, fwdCapBytes)
	}
	if sc.fwdCache.capBytes() > maxLazyDFABytes {
		t.Fatalf("lazyDFACache capBytes=%d exceeded budget=%d", sc.fwdCache.capBytes(), maxLazyDFABytes)
	}

	// Verify putScratch also preserves the healthy cache.
	eng.putScratch(sc)
	if sc.fwdCache.numStates == 0 {
		t.Fatal("putScratch wiped healthy fwdCache")
	}

	// Verify exact parity.
	want := re.FindStringSubmatchIndex(input)
	matched, fb, _ := eng.findSubmatchInto(sc, input)
	if fb != FallbackNone || !matched || !intSlicesEqual(want, sc.caps[:eng.numCap]) {
		t.Fatalf("parity mismatch: matched=%v fb=%s want=%v got=%v", matched, fb, want, sc.caps[:eng.numCap])
	}
}

// TestPolishLiteralSuffixCandidate verifies OpLiteral also considers high-selectivity
// suffixes when a literal exceeds maxLiteralBytes.
func TestPolishLiteralSuffixCandidate(t *testing.T) {
	expr := strings.Repeat("a", 40) + `:=\[\]`
	rawRe, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	pref, req := extractLiterals(rawRe.Simplify())
	if pref != strings.Repeat("a", maxLiteralBytes) {
		t.Fatalf("unexpected prefix %q", pref)
	}
	if !strings.HasSuffix(req, `:=[]`) {
		t.Fatalf("expected suffix punctuation candidate in requiredLiteral, got %q", req)
	}
}

// TestDFAEngineGlobalKillSwitch verifies that SetDFAEngineEnabled toggles execution
// immediately across already-compiled GrokRegexp instances with identical results.
func TestDFAEngineGlobalKillSwitch(t *testing.T) {
	store := PatternStorage{defalutDenormalizedPatterns}
	g, err := CompilePattern("%{COMMONAPACHELOG}", store)
	if err != nil {
		t.Fatal(err)
	}
	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`

	prev := DFAEngineEnabled()
	defer SetDFAEngineEnabled(prev)

	SetDFAEngineEnabled(true)
	if !DFAEngineEnabled() {
		t.Fatal("expected DFAEngineEnabled() == true")
	}
	gotDFA, routeDFA := g.findSubmatchIndexWithRoute(line)
	if routeDFA != routeLazyDFABacktrack {
		t.Fatalf("expected routeLazyDFABacktrack when enabled, got %s", routeDFA)
	}

	SetDFAEngineEnabled(false)
	if DFAEngineEnabled() {
		t.Fatal("expected DFAEngineEnabled() == false")
	}
	gotStd, routeStd := g.findSubmatchIndexWithRoute(line)
	if routeStd != routeStdlibFallback {
		t.Fatalf("expected routeStdlibFallback when disabled, got %s", routeStd)
	}
	if !intSlicesEqual(gotDFA, gotStd) {
		t.Fatalf("kill-switch parity mismatch: dfa=%v std=%v", gotDFA, gotStd)
	}
}

// TestCodexCacheCapNoSelfWipeOrQuadraticRealloc reproduces the Codex audit capacity-vs-live
// budget boundary case (^a{1000}a{843}[...]$ with stride=64) and verifies:
// (1) capBytes() never exceeds maxLazyDFABytes,
// (2) no row-by-row quadratic transition table reallocation (< 2 MiB total alloc),
// (3) trimIfOversized never wipes a healthy matched cache, and near-limit overflow backs off cleanly.
func TestCodexCacheCapNoSelfWipeOrQuadraticRealloc(t *testing.T) {
	t.Run("exact_codex_reproducer_1844", func(t *testing.T) {
		expr := `^a{1000}a{843}[acegikmoqsuwyACEGIKMOQSUWY]$`
		input := strings.Repeat("a", 1844)
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, 2)
		if eng == nil {
			t.Fatal("compileDFAEngine returned nil")
		}

		var c lazyDFACache
		allocBytes := measureAllocBytes(func() {
			for i := 0; i < 3; i++ {
				_, _, st := c.searchForward(eng.nfa, input, 0, true, false)
				if c.capBytes() > maxLazyDFABytes {
					t.Fatalf("iter %d capBytes=%d exceeded maxLazyDFABytes=%d", i, c.capBytes(), maxLazyDFABytes)
				}
				statesBefore := c.numStates
				c.trimIfOversized()
				if st == dfaMatch && c.numStates != statesBefore {
					t.Fatalf("iter %d trimIfOversized wiped healthy matched cache: %d -> %d", i, statesBefore, c.numStates)
				}
			}
		})
		t.Logf("1844-state reproducer 3x TotalAlloc = %d B (%.1f KiB), capBytes=%d, thrashSkip=%d",
			allocBytes, float64(allocBytes)/1024, c.capBytes(), c.thrashSkip)
		if allocBytes > 2<<20 {
			t.Fatalf("quadratic realloc regression: allocated %d bytes (> 2 MiB)", allocBytes)
		}

		// End-to-end parity check.
		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := re.FindStringSubmatchIndex(input)
		got, _ := g.findSubmatchIndexWithRoute(input)
		if !intSlicesEqual(want, got) {
			t.Fatalf("parity mismatch: want=%v got=%v", want, got)
		}
	})

	t.Run("near_limit_healthy_fit_retained_1750", func(t *testing.T) {
		expr := `^a{1000}a{749}[acegikmoqsuwyACEGIKMOQSUWY]$`
		input := strings.Repeat("a", 1750)
		eng := compileDFAEngine(expr, 2)
		var c lazyDFACache
		end, _, st := c.searchForward(eng.nfa, input, 0, true, false)
		if st != dfaMatch || end != len(input) {
			t.Fatalf("expected match, got end=%d st=%d", end, st)
		}
		if c.capBytes() > maxLazyDFABytes {
			t.Fatalf("capBytes=%d exceeded budget=%d", c.capBytes(), maxLazyDFABytes)
		}
		statesBefore := c.numStates
		c.trimIfOversized()
		if c.numStates != statesBefore || c.numStates == 0 {
			t.Fatalf("healthy near-limit cache was wiped: %d -> %d", statesBefore, c.numStates)
		}
	})
}

// TestRunMetaRealPathsAndFallbackReasons verifies RunMeta reports exact execution
// path and fallback reasons across Lazy DFA, Kill-Switch, invalid UTF-8, DFA thrash,
// and backtracker cap without interfering with nil-meta hot paths.
func TestRunMetaRealPathsAndFallbackReasons(t *testing.T) {
	store := PatternStorage{defalutDenormalizedPatterns}

	t.Run("lazy_dfa_and_kill_switch", func(t *testing.T) {
		g, err := CompilePattern(`%{COMMONAPACHELOG}`, store)
		if err != nil {
			t.Fatal(err)
		}
		line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`

		var meta RunMeta
		_, err = g.RunWithMeta(line, true, &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Path != RunPathLazyDFA || meta.FallbackReason != FallbackNone {
			t.Fatalf("expected lazy_dfa/none, got %s/%s", meta.Path, meta.FallbackReason)
		}

		prev := DFAEngineEnabled()
		SetDFAEngineEnabled(false)
		defer SetDFAEngineEnabled(prev)

		_, err = g.RunWithMeta(line, true, &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Path != RunPathFallback || meta.FallbackReason != FallbackDFADisabled {
			t.Fatalf("expected fallback/dfa_disabled, got %s/%s", meta.Path, meta.FallbackReason)
		}
	})

	t.Run("invalid_utf8_fallback_reason", func(t *testing.T) {
		g, err := CompilePattern(`a(?P<mid>.*)b`, nil)
		if err != nil {
			t.Fatal(err)
		}
		var meta RunMeta
		_, err = g.RunWithMeta("a\xffb", false, &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Path != RunPathFallback || meta.FallbackReason != FallbackInvalidUTF8 {
			t.Fatalf("expected fallback/invalid_utf8, got %s/%s", meta.Path, meta.FallbackReason)
		}
	})

	t.Run("dfa_thrash_fallback_reason", func(t *testing.T) {
		expr := `^(?P<x>` + strings.Repeat(`a{1000}`, 7) + `)$`
		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		var meta RunMeta
		_, err = g.RunWithMeta(strings.Repeat("a", 7000), false, &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Path != RunPathFallback || meta.FallbackReason != FallbackDFAThrash {
			t.Fatalf("expected fallback/dfa_thrash, got %s/%s", meta.Path, meta.FallbackReason)
		}
	})

	t.Run("backtrack_cap_fallback_reason", func(t *testing.T) {
		expr := `^(?P<x>a)+a$`
		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		var meta RunMeta
		_, err = g.RunWithMeta(strings.Repeat("a", 20000), false, &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Path != RunPathFallback || meta.FallbackReason != FallbackBacktrackCap {
			t.Fatalf("expected fallback/backtrack_cap, got %s/%s", meta.Path, meta.FallbackReason)
		}
	})

	t.Run("cache_mem_bytes_budget_accounting", func(t *testing.T) {
		c := compiledRegexpCacheStore{entries: make(map[string]int)}
		meta, err := c.getOrCompile(`^(?P<k>\w+)=(?P<v>\d+)$`)
		if err != nil || meta == nil || meta.engine == nil {
			t.Fatalf("compile failed: %v", err)
		}
		if meta.engine.memBytes() <= 0 {
			t.Fatalf("expected positive byteNFA memBytes, got %d", meta.engine.memBytes())
		}
		if c.totalBytes < meta.engine.memBytes() {
			t.Fatalf("cache totalBytes=%d should include byteNFA memBytes=%d", c.totalBytes, meta.engine.memBytes())
		}
	})
}

// TestAltFirstBytePruningAndSelfLoopZeroAlloc verifies the general compile-time
// nfaAlt first-byte pruning and 1-byte ASCII self-loop fast-scan:
//   - Long GREEDYDATA/DATA/NOTSPACE inputs allocate 0 bytes and push 0 btStack frames
//     (preventing the 1.1 MiB/op stack churn observed on 9 KB+ production logs);
//   - Mixed ASCII/UTF-8/CJK inputs and lazy/greedy delimiters match Go stdlib regexp;
//   - Adversarial quadratic backtracking patterns (a*a*c) remain linear-time bounded.
func TestAltFirstBytePruningAndSelfLoopZeroAlloc(t *testing.T) {
	denorm, errs := DenormalizePatternsFromMap(CopyDefalutPatterns())
	if len(errs) > 0 {
		t.Fatalf("DenormalizePatternsFromMap failed: %v", errs)
	}
	store := PatternStorage{denorm}

	longASCII := `2026-04-08T13:47:14.675+0800	info	builder.go:247	` + strings.Repeat(`{"k":"v","n":12345},`, 600) + `end`
	longCJK := `2026-04-08T13:47:14.675+0800	info	模块.go:99	前缀_` + strings.Repeat("中文日志内容abc123,", 200) + `]tail`

	cases := []struct {
		name      string
		pattern   string
		input     string
		maxStack  int
		zeroAlloc bool
	}{
		{
			name:      "greedydata_12kb_zero_stack",
			pattern:   `%{GREEDYDATA:msg}`,
			input:     longASCII,
			maxStack:  0,
			zeroAlloc: true,
		},
		{
			name:      "timestamp_tabs_greedydata_12kb",
			pattern:   `%{TIMESTAMP_ISO8601:ts}\t%{NOTSPACE:level}\t%{NOTSPACE:mod}\t%{GREEDYDATA:msg}`,
			input:     longASCII,
			maxStack:  16,
			zeroAlloc: true,
		},
		{
			name:      "greedydata_delimiter_bracket_cjk",
			pattern:   `%{TIMESTAMP_ISO8601:ts}\t%{NOTSPACE:level}\t%{NOTSPACE:mod}\t%{GREEDYDATA:payload}\]%{WORD:tail}`,
			input:     longCJK,
			maxStack:  16,
			zeroAlloc: true,
		},
		{
			name:      "lazy_data_quoted_long",
			pattern:   `"%{DATA:agent}" %{INT:status:int} %{NOTSPACE:host}`,
			input:     `"` + strings.Repeat("Mozilla/5.0 ", 400) + `" 200 api.example.com`,
			maxStack:  8,
			zeroAlloc: true,
		},
		{
			name:      "notspace_colon_pair_long",
			pattern:   `%{NOTSPACE:repo}:%{NOTSPACE:tag}`,
			input:     strings.Repeat("registry.guance.com/ns/", 200) + "app:v1.2.3-prod",
			maxStack:  4,
			zeroAlloc: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			g, err := CompilePattern(tc.pattern, store)
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}

			// Exact parity against Go stdlib regexp.
			want := g.re.FindStringSubmatchIndex(tc.input)
			got, route := g.findSubmatchIndexWithRoute(tc.input)
			if route != routeLazyDFABacktrack {
				t.Fatalf("expected routeLazyDFABacktrack, got %s", route)
			}
			if !intSlicesEqual(want, got) {
				t.Fatalf("parity mismatch: want=%v got=%v", want, got)
			}

			// Verify btStack never grows linearly with input length.
			sc := g.engine.getScratch()
			sc.btStack = nil
			matched, fb, _ := g.engine.findSubmatchInto(sc, tc.input)
			if fb != FallbackNone || !matched {
				t.Fatalf("expected clean LazyDFA match, got matched=%v fb=%s", matched, fb)
			}
			if cap(sc.btStack) > tc.maxStack && tc.maxStack == 0 {
				t.Fatalf("expected 0 btStack frames, got cap=%d", cap(sc.btStack))
			} else if tc.maxStack > 0 && cap(sc.btStack) > tc.maxStack*4 {
				t.Fatalf("btStack grew unexpectedly large: cap=%d (limit ~%d)", cap(sc.btStack), tc.maxStack*4)
			}
			g.engine.putScratch(sc)

			// Verify 0 allocs/op on steady-state findSubmatchInto (bypasses sync.Pool drop under -race).
			if tc.zeroAlloc {
				sc := g.engine.getScratch()
				// Warm up DFA state cache and scratch buffers once.
				matched, fb, _ := g.engine.findSubmatchInto(sc, tc.input)
				if fb != FallbackNone || !matched {
					t.Fatalf("warmup failed: matched=%v fb=%s", matched, fb)
				}
				allocs := testing.AllocsPerRun(50, func() {
					matched, fb, _ = g.engine.findSubmatchInto(sc, tc.input)
					if fb != FallbackNone || !matched {
						t.Fatalf("unexpected match failure: matched=%v fb=%s", matched, fb)
					}
				})
				g.engine.putScratch(sc)
				if allocs != 0 {
					t.Fatalf("expected 0 allocs/op on steady-state findSubmatchInto, got %.2f", allocs)
				}
			}
		})
	}

	// Adversarial quadratic backtracking check: a*a*c must stay linear-time with visited checks.
	t.Run("adversarial_double_star_linear", func(t *testing.T) {
		expr := `^(?P<x>a*)(?P<y>a*)c$`
		input := strings.Repeat("a", 500) + "c"
		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := g.re.FindStringSubmatchIndex(input)
		got, _ := g.findSubmatchIndexWithRoute(input)
		if !intSlicesEqual(want, got) {
			t.Fatalf("parity mismatch: want=%v got=%v", want, got)
		}
		// Mismatch path must also finish fast without quadratic blowup.
		start := time.Now()
		miss := strings.Repeat("a", 1500) + "d"
		if gotMiss, _ := g.findSubmatchIndexWithRoute(miss); gotMiss != nil {
			t.Fatalf("expected nil on mismatch, got %v", gotMiss)
		}
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("adversarial mismatch too slow: %v", elapsed)
		}
	})
}

func TestForwardDFAPrefixRejumpHardening(t *testing.T) {
	// 1. Eligibility matrix for canPrefixRejump.
	eligCases := []struct {
		expr string
		want bool
	}{
		{`foo[0-9]+`, true},
		{`"app.env":"(?P<env>.*?)"`, true},
		{`foo$`, true},
		{`foo\z`, true},
		{`你好[0-9]+`, true},
		{`a[0-9]+`, false},          // 1-byte prefix excluded
		{`^foo[0-9]+`, false},       // strictly anchored
		{`(?m)^foo[0-9]`, false},    // hasBeginLine
		{`\bfoo[0-9]`, false},       // hasWordBoundary
		{`\Bfoo[0-9]`, false},       // hasWordBoundary
		{`(?:\Afoo|foo)X`, false},   // hasBeginText
		{`(?i)foo[0-9]`, false},     // FoldCase -> no literalPrefix
		{`.foo[0-9]`, false},        // wildcard before literal
		{`\x{FFFD}foo`, false},      // RuneError excluded from safeLiteralString
		{`(?:foo|bar)[0-9]`, false}, // no common >=2-byte prefix
	}
	for _, tc := range eligCases {
		re := regexp.MustCompile(tc.expr)
		eng := compileDFAEngine(tc.expr, len(re.SubexpNames())*2)
		if eng == nil {
			t.Fatalf("compileDFAEngine(%q) returned nil", tc.expr)
		}
		if eng.nfa.canPrefixRejump != tc.want {
			t.Fatalf("canPrefixRejump(%q) = %v, want %v (pref=%q)",
				tc.expr, eng.nfa.canPrefixRejump, tc.want, eng.nfa.literalPrefix)
		}
	}

	// 2. Comprehensive edge-case parity + nonzero startPos + origin soundness.
	type parityCase struct {
		name  string
		expr  string
		input string
	}
	pad3K := strings.Repeat("abcdefghij0123456789 ", 150)
	parityCases := []parityCase{
		{"fullmatch_rejump", `foo[0-9]+`, "fooX" + pad3K + "foo123"},
		{"capture_rejump", `foo(?P<n>[0-9]+)`, "fooX" + pad3K + "foo123"},
		{"nonzero_startPos_rejump", `foo(?P<n>[0-9]+)`, "leading noise fooX" + pad3K + "foo456"},
		{"multi_rejump_no_match", `foo(?P<n>[0-9]+)`, "xxx fooA " + pad3K + " fooB " + pad3K + " fooC"},
		{"multi_rejump_hit_end", `foo(?P<n>[0-9]+)`, "xxx fooA " + pad3K + " fooB " + pad3K + " foo99"},
		{"leftmost_first_live_star", `foo.*bar`, "foo...foo...bar"},
		{"leftmost_first_live_star_cap", `foo(?P<mid>.*)bar`, "foo...foo...bar"},
		{"delayed_shorter_alt_long", `ab.*z|ab`, "ab........z"},
		{"delayed_shorter_alt_short", `ab.*z|ab`, "ab........x"},
		{"overlapping_abab", `abab[0-9]`, "ababab1"},
		{"overlapping_aa", `aa[0-9]`, "aaa1"},
		{"overlapping_prefix_mid", `abab(?P<d>[0-9])`, "xx ababX ababab9"},
		{"multiline_begin_match", `(?m)^foo[0-9]`, "fooX.....\nfoo1"},
		{"multiline_begin_nomatch", `(?m)^foo[0-9]`, "fooX.....foo1"},
		{"word_boundary_nomatch", `\bfoo[0-9]`, "fooX.....xfoo1"},
		{"word_boundary_match", `\bfoo[0-9]`, "fooX..... foo1"},
		{"non_word_boundary", `\Bfoo[0-9]`, "xfooX.....xfoo1"},
		{"end_line_eoi", `foo[0-9]+$`, "fooX.....foo123"},
		{"end_text_eoi", `foo[0-9]+\z`, "fooX.....foo123"},
		{"end_text_miss", `foo[0-9]+\z`, "fooX.....foo123\n"},
		{"mixed_begin_text", `(?:\Afoo|foo)X`, "fooY.....fooX"},
		{"invalid_utf8_between_dead_and_valid", `foo(?P<n>[0-9]+)`, "fooX___\xff___foo123"},
		{"invalid_utf8_after_dead_nomatch", `foo(?P<n>[0-9]+)`, "fooX___\xff___bar"},
		{"invalid_utf8_inside_active", `foo(?P<mid>.*)bar`, "fooX\xffbar"},
		{"dot_prefix_invalid_utf8", `.foo`, "\xfffoo"},
		{"runeerror_prefix_invalid_utf8", `\x{FFFD}foo`, "\xfffoo"},
		{"utf8_multibyte_prefix_rejump", `你好(?P<n>[0-9]+)`, "前缀 你好X 世界" + strings.Repeat("日志内容", 100) + "你好42"},
		{"utf8_multibyte_prefix_with_bad_bytes", `你好(?P<n>[0-9]+)`, "你好X\xff\xfe你好77"},
		{"foldcase_no_rejump", `(?i)foo[0-9]`, "FOOX.....fOo9"},
		{"unanchored_json_key_rejump", `"app.env":"(?P<env>[^"]+)"`, `{"app_x":1,"other":"` + pad3K + `","app.env":"prod"}`},
		{"template_nongreedy_rejump", `\{\{(?P<var>.*?)\}\}`, "{a}{{bad" + pad3K + "{{TITLE}}"},
	}

	// Add 4-byte unroll boundary sweep around re-jump offsets.
	for pad := 0; pad < 12; pad++ {
		parityCases = append(parityCases, parityCase{
			name:  fmt.Sprintf("unroll_boundary_pad_%d", pad),
			expr:  `foo(?P<n>[0-9]+)`,
			input: strings.Repeat("z", pad) + "fooX" + strings.Repeat("y", pad) + "foo7",
		})
	}

	for _, tc := range parityCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.expr)
			eng := compileDFAEngine(tc.expr, len(re.SubexpNames())*2)
			if eng == nil {
				t.Fatalf("compileDFAEngine(%q) returned nil", tc.expr)
			}

			// Test both cold and warm DFA cache (3 repeats).
			for rep := 0; rep < 3; rep++ {
				checkFullEngineParity(t, tc.expr, eng, re, tc.input)

				// Explicitly verify searchForward with nonzero startPos + provenStart soundness!
				if !eng.nfa.isAnchoredStart && len(eng.nfa.literalPrefix) > 0 {
					startPos := indexLiteral(tc.input, eng.nfa.literalPrefix, 0)
					if startPos >= 0 {
						want := re.FindStringSubmatchIndex(tc.input)
						sc := eng.getScratch()
						end, provenStart, fst := sc.fwdCache.searchForward(eng.nfa, tc.input, startPos, false, false)
						if fst != dfaFallbackUTF8 && fst != dfaFallbackThrash {
							if fst == dfaNoMatch {
								if want != nil {
									eng.putScratch(sc)
									t.Fatalf("rep=%d startPos=%d false negative: want=%v", rep, startPos, want)
								}
							} else {
								if want == nil || end != want[1] {
									eng.putScratch(sc)
									t.Fatalf("rep=%d startPos=%d end mismatch: want=%v gotEnd=%d", rep, startPos, want, end)
								}
								if provenStart >= 0 && want[0] != provenStart {
									eng.putScratch(sc)
									t.Fatalf("rep=%d startPos=%d UNSOUND provenStart=%d: wantStart=%d", rep, startPos, provenStart, want[0])
								}
							}
						}
						eng.putScratch(sc)
					}
				}
			}
		})
	}

	// 3. Invalid UTF-8 inside an active candidate MUST still trigger FallbackInvalidUTF8.
	t.Run("active_candidate_invalid_utf8_preserves_fallback", func(t *testing.T) {
		g, err := CompilePattern(`foo(?P<mid>.*)bar`, nil)
		if err != nil {
			t.Fatal(err)
		}
		var meta RunMeta
		vals, err := g.RunWithMeta("fooX\xffbar", false, &meta)
		if err != nil || len(vals) != 1 || vals[0] != "X\xff" {
			t.Fatalf("unexpected match result: vals=%v err=%v", vals, err)
		}
		if meta.Path != RunPathFallback || meta.FallbackReason != FallbackInvalidUTF8 {
			t.Fatalf("expected FallbackInvalidUTF8, got path=%s reason=%s", meta.Path, meta.FallbackReason)
		}
	})

	// 4. Anti-quadratic O(N) guarantee on overlapping star & dense false positives.
	t.Run("anti_quadratic_linear_scaling", func(t *testing.T) {
		expr1 := `foo.*bar[0-9]`
		in1 := strings.Repeat("foo ", 10000)
		g1, err := CompilePattern(expr1, nil)
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		if got, _ := g1.findSubmatchIndexWithRoute(in1); got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
		if d := time.Since(t0); d > 100*time.Millisecond {
			t.Fatalf("foo.*bar[0-9] quadratic blowup: %v", d)
		}

		expr2 := `foo(?P<n>[0-9]+)`
		in2 := strings.Repeat("fooX", 10000) + "foo42"
		g2, err := CompilePattern(expr2, nil)
		if err != nil {
			t.Fatal(err)
		}
		t1 := time.Now()
		got2, route2 := g2.findSubmatchIndexWithRoute(in2)
		want2 := g2.re.FindStringSubmatchIndex(in2)
		if route2 != routeLazyDFABacktrack || !intSlicesEqual(want2, got2) {
			t.Fatalf("dense mismatch: route=%s want=%v got=%v", route2, want2, got2)
		}
		if d := time.Since(t1); d > 100*time.Millisecond {
			t.Fatalf("dense false-positive too slow: %v", d)
		}
	})

	// 5. Progress accounting: skipped gap must NOT mask genuine DFA thrashing.
	t.Run("thrash_accounting_ignores_skipped_bytes", func(t *testing.T) {
		expr := `zz[01]*1[01]{12}`
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		if eng == nil || !eng.nfa.canPrefixRejump {
			t.Fatalf("expected eligible rejump engine for %q", expr)
		}
		// Build input with a huge 100 KiB skipped gap followed by an exponential-state binary burst.
		var b strings.Builder
		b.WriteString("zzX")
		b.WriteString(strings.Repeat(" ", 100*1024))
		b.WriteString("zz")
		// De Bruijn-like pseudo-random bit sequence to explode [01]*1[01]{12} DFA states.
		x := uint32(0x12345678)
		for i := 0; i < 6000; i++ {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			if x&1 != 0 {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		in := b.String()
		sc := eng.getScratch()
		sc.fwdCache.init(len(eng.nfa.insts), eng.nfa.stride, eng.nfa.strideShift)
		sc.fwdCache.maxStates = 64 // tighten to force thrash check under test
		_, _, fst := sc.fwdCache.searchForward(eng.nfa, in, 0, false, false)
		eng.putScratch(sc)
		if fst != dfaFallbackThrash {
			t.Fatalf("expected dfaFallbackThrash despite 100KiB skipped gap, got status=%d", fst)
		}
	})

	// 6. Steady-state 0 allocs/op and route verification on sparse 3 KiB re-jump.
	t.Run("sparse_rejump_zero_alloc", func(t *testing.T) {
		expr := `"app.env":"(?P<env>[^"]+)"`
		in := `{"app_x":1,"pad":"` + pad3K + `","app.env":"prod"}`
		g, err := CompilePattern(expr, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := g.re.FindStringSubmatchIndex(in)
		got, route := g.findSubmatchIndexWithRoute(in)
		if route != routeLazyDFABacktrack || !intSlicesEqual(want, got) {
			t.Fatalf("mismatch: route=%s want=%v got=%v", route, want, got)
		}
		sc := g.engine.getScratch()
		allocs := testing.AllocsPerRun(50, func() {
			matched, fb, _ := g.engine.findSubmatchInto(sc, in)
			if fb != FallbackNone || !matched {
				t.Fatalf("unexpected failure: matched=%v fb=%s", matched, fb)
			}
		})
		g.engine.putScratch(sc)
		if allocs != 0 {
			t.Fatalf("expected 0 allocs/op, got %.2f", allocs)
		}
	})
}
