package grok

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrokNilReceiversAndNilStorages(t *testing.T) {
	var nilG *GrokRegexp
	assert.Equal(t, 0, nilG.MatchCount())
	assert.Nil(t, nilG.MatchNames())
	assert.Equal(t, "", nilG.MatchName(0))
	assert.Equal(t, "", nilG.MatchName(-1))
	assert.False(t, nilG.WithTypeInfo())
	assert.Equal(t, uint64(0), nilG.PatternHash())
	assert.True(t, nilG.FastPathDisabled())
	nilG.DisableFastPath()

	_, ok := nilG.GetValByName("x", []string{"1"})
	assert.False(t, ok)
	_, ok = nilG.GetValAnyByName("x", []any{"1"})
	assert.False(t, ok)
	_, ok = nilG.GetValCastByName("x", []string{"1"})
	assert.False(t, ok)

	var meta RunMeta
	_, err := nilG.Run("hello", true)
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunTo("hello", true, make([]string, 0, 2))
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunWithMeta("hello", true, &meta)
	assert.ErrorIs(t, err, ErrNotCompiled)
	assert.Equal(t, RunPathRegexp, meta.Path)
	assert.Equal(t, FallbackNone, meta.FallbackReason)
	assert.Equal(t, uint64(0), meta.PatternHash)
	_, err = nilG.RunToWithMeta("hello", true, nil, &meta)
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunWithTypeInfo("hello", true)
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunWithTypeInfoTo("hello", true, make([]any, 0, 2))
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunWithTypeInfoWithMeta("hello", true, &meta)
	assert.ErrorIs(t, err, ErrNotCompiled)
	_, err = nilG.RunWithTypeInfoToWithMeta("hello", true, nil, &meta)
	assert.ErrorIs(t, err, ErrNotCompiled)

	var nilP *GrokPattern
	assert.Equal(t, "", nilP.Pattern())
	assert.Equal(t, "", nilP.Denormalized())
	assert.Empty(t, nilP.TypedVar())

	// Nil interfaces and typed-nil storage pointers must return errors instead of panicking.
	_, err = DenormalizePattern("%{WORD:x}", nil)
	assert.Error(t, err)
	_, err = CompilePattern("%{WORD:x}", nil)
	assert.Error(t, err)

	var typedNil *PatternStorage
	_, err = DenormalizePattern("%{WORD:x}", typedNil)
	assert.Error(t, err)
	_, err = CompilePattern("%{WORD:x}", typedNil)
	assert.Error(t, err)

	// Nil entry inside storage map must not panic and should fall through to later storages.
	nilEntryStorage := PatternStorage{
		{"WORD": nil},
		CopyDenormalizedDefalutPatterns(),
	}
	gp, err := DenormalizePattern("%{WORD:x}", nilEntryStorage)
	require.NoError(t, err)
	assert.Contains(t, gp.Denormalized(), "(?P<x>")

	// PatternStorage with nil map initializes cleanly on SetPattern.
	ps := PatternStorage{nil}
	ps.SetPattern("CUSTOM", gp)
	got, ok := ps.GetPattern("CUSTOM")
	assert.True(t, ok)
	assert.Equal(t, gp, got)

	// Variadic storages searched in order.
	emptyStore := PatternStorage{}
	defaultStore := PatternStorage{CopyDenormalizedDefalutPatterns()}
	gp2, err := DenormalizePattern("%{INT:num:int}", nil, emptyStore, defaultStore)
	require.NoError(t, err)
	assert.Equal(t, GTypeInt, gp2.TypedVar()["num"])
}

func TestSharedStateMutationIsolation(t *testing.T) {
	a, err := CompilePattern(`(?P<x>foo) (?P<y>bar)`, nil)
	require.NoError(t, err)
	b, err := CompilePattern(`(?P<x>foo) (?P<y>bar)`, nil)
	require.NoError(t, err)

	namesA := a.MatchNames()
	require.Equal(t, []string{"x", "y"}, namesA)
	namesA[0] = "corrupted"

	assert.Equal(t, []string{"x", "y"}, a.MatchNames())
	assert.Equal(t, []string{"x", "y"}, b.MatchNames())
	assert.Equal(t, "x", a.MatchName(0))
	assert.Equal(t, "y", a.MatchName(1))
	assert.Equal(t, "", a.MatchName(-1))
	assert.Equal(t, "", a.MatchName(2))

	// Mutating copied default denormalized patterns must not affect global defaults.
	c1 := CopyDenormalizedDefalutPatterns()
	origWord := c1["WORD"].Denormalized()
	require.NotEmpty(t, origWord)
	*c1["WORD"] = GrokPattern{}

	c2 := CopyDenormalizedDefalutPatterns()
	assert.Equal(t, origWord, c2["WORD"].Denormalized())
}

func TestWalkPatternRefsNestedAndLinear(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	t.Run("nested ref after invalid open", func(t *testing.T) {
		gp, err := DenormalizePattern(`%{bad%{WORD:x}}`, store)
		require.NoError(t, err)
		assert.Contains(t, gp.Denormalized(), "(?P<x>")

		g, err := CompilePattern(`%{bad-%{WORD:x}}`, store)
		require.NoError(t, err)
		ret, err := g.Run("%{bad-hello}", false)
		require.NoError(t, err)
		v, ok := g.GetValByName("x", ret)
		assert.True(t, ok)
		assert.Equal(t, "hello", v)
	})

	t.Run("nested ref missing pattern detected", func(t *testing.T) {
		_, err := DenormalizePattern(`%{%{MISSING_PAT}}`, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MISSING_PAT")
	})

	t.Run("broken prefix before valid ref", func(t *testing.T) {
		g, err := CompilePattern(`%{broken %{INT:n:int}`, store)
		require.NoError(t, err)
		ret, err := g.RunWithTypeInfo("%{broken 42", false)
		require.NoError(t, err)
		v, ok := g.GetValAnyByName("n", ret)
		assert.True(t, ok)
		assert.Equal(t, int64(42), v)
	})

	t.Run("many repeated opens stay linear", func(t *testing.T) {
		in := strings.Repeat("%{", 20000) + "%{WORD:x}" + "}"
		start := time.Now()
		gp, err := DenormalizePattern(in, store)
		require.NoError(t, err)
		assert.Contains(t, gp.Denormalized(), "(?P<x>")
		assert.Less(t, time.Since(start), time.Second)
	})
}

func TestPatternExpansionLimitsPreventDoS(t *testing.T) {
	t.Run("billion laughs exponential map expansion bounded", func(t *testing.T) {
		m := map[string]string{"P00": "abcdefgh"}
		for i := 1; i <= 26; i++ {
			prev := fmt.Sprintf("%%{P%02d}", i-1)
			m[fmt.Sprintf("P%02d", i)] = prev + prev
		}

		start := time.Now()
		resolved, invalid := DenormalizePatternsFromMap(m)
		elapsed := time.Since(start)

		assert.Less(t, elapsed, 2*time.Second)
		assert.NotEmpty(t, invalid)
		assert.Contains(t, invalid["P26"], ErrPatternTooLarge.Error())
		assert.Contains(t, resolved, "P00")
		for name, gp := range resolved {
			assert.LessOrEqual(t, len(gp.Denormalized()), maxDenormalizedPatternBytes, "pattern %s exceeded limit", name)
		}
	})

	t.Run("direct DenormalizePattern size bound", func(t *testing.T) {
		chunk := &GrokPattern{
			pattern:      strings.Repeat("a", 64*1024),
			denormalized: strings.Repeat("a", 64*1024),
		}
		store := PatternStorage{{"BIG": chunk}}
		input := strings.Repeat("%{BIG}", 80) // ~5 MiB > 4 MiB cap
		_, err := DenormalizePattern(input, store)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrPatternTooLarge))
	})

	t.Run("deep dependency chain bounded identically regardless of key sort order", func(t *testing.T) {
		const chainLen = maxPatternExpansionDepth + 20

		// Reverse lexical names: deepest root Z0000 visited first.
		rev := make(map[string]string, chainLen+1)
		rev[fmt.Sprintf("Z%04d", chainLen)] = "ok"
		for i := chainLen - 1; i >= 0; i-- {
			rev[fmt.Sprintf("Z%04d", i)] = fmt.Sprintf("%%{Z%04d}", i+1)
		}
		revResolved, revInvalid := DenormalizePatternsFromMap(rev)
		assert.Contains(t, revInvalid["Z0000"], ErrPatternTooDeep.Error())
		revLeaf := fmt.Sprintf("Z%04d", chainLen)
		assert.Contains(t, revResolved, revLeaf)
		assert.NotContains(t, revInvalid, revLeaf)
		assert.Len(t, revResolved, maxPatternExpansionDepth)
		assert.Len(t, revInvalid, chainLen+1-maxPatternExpansionDepth)

		// Forward lexical names: leaf A0000 visited first; DAG height must still reject A0128..A0148.
		fwd := make(map[string]string, chainLen+1)
		fwd["A0000"] = "ok"
		for i := 1; i <= chainLen; i++ {
			fwd[fmt.Sprintf("A%04d", i)] = fmt.Sprintf("%%{A%04d}", i-1)
		}
		fwdResolved, fwdInvalid := DenormalizePatternsFromMap(fwd)
		assert.Contains(t, fwdInvalid[fmt.Sprintf("A%04d", chainLen)], ErrPatternTooDeep.Error())
		assert.Contains(t, fwdInvalid[fmt.Sprintf("A%04d", maxPatternExpansionDepth)], ErrPatternTooDeep.Error())
		assert.Contains(t, fwdResolved, "A0000")
		assert.Contains(t, fwdResolved, fmt.Sprintf("A%04d", maxPatternExpansionDepth-1))
		assert.Len(t, fwdResolved, maxPatternExpansionDepth)
		assert.Len(t, fwdInvalid, chainLen+1-maxPatternExpansionDepth)
	})

	t.Run("many nodes reaching downstream cycle memoize without losing cycle diagnostics", func(t *testing.T) {
		const fanIn = 500
		m := map[string]string{
			"CYC_A": "%{CYC_B}",
			"CYC_B": "%{CYC_C}",
			"CYC_C": "%{CYC_A}",
		}
		m["N0000"] = "%{CYC_A}"
		for i := 1; i < fanIn; i++ {
			m[fmt.Sprintf("N%04d", i)] = fmt.Sprintf("%%{N%04d}", i-1)
		}
		start := time.Now()
		resolved, invalid := DenormalizePatternsFromMap(m)
		assert.Empty(t, resolved)
		assert.Len(t, invalid, fanIn+3)
		assert.Equal(t, "circular dependency: pattern CYC_A -> CYC_B -> CYC_C -> CYC_A", invalid["CYC_A"])
		assert.Equal(t, "circular dependency: pattern CYC_B -> CYC_C -> CYC_A -> CYC_B", invalid["CYC_B"])
		assert.Equal(t, "circular dependency: pattern CYC_C -> CYC_A -> CYC_B -> CYC_C", invalid["CYC_C"])
		assert.Contains(t, invalid[fmt.Sprintf("N%04d", fanIn-1)], "circular dependency:")
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("long failing chain stays fast via failure memoization", func(t *testing.T) {
		const n = 500
		m := make(map[string]string, n)
		m["F000"] = "%{DOES_NOT_EXIST}"
		for i := 1; i < n; i++ {
			m[fmt.Sprintf("F%03d", i)] = fmt.Sprintf("%%{F%03d}", i-1)
		}

		start := time.Now()
		resolved, invalid := DenormalizePatternsFromMap(m)
		assert.Empty(t, resolved)
		assert.Len(t, invalid, n)
		assert.Less(t, time.Since(start), time.Second)
	})
}

func TestLoadPatternsFromPathHardening(t *testing.T) {
	t.Run("directory with subdirectory and >64KiB pattern line", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "patterns[bracket]")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested_subdir"), 0o755))

		largeRegex := strings.Repeat("a", 80*1024)
		content := "# comment\nFIRST foo\nLARGE " + largeRegex + "\nLAST bar\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "01-custom"), []byte(content), 0o600))

		pats, err := LoadPatternsFromPath(dir)
		require.NoError(t, err)
		assert.Equal(t, "foo", pats["FIRST"])
		assert.Equal(t, largeRegex, pats["LARGE"])
		assert.Equal(t, "bar", pats["LAST"])
	})

	t.Run("single file path", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "single")
		require.NoError(t, os.WriteFile(file, []byte("ONE 1\nTWO 2\n"), 0o600))

		pats, err := LoadPatternsFromPath(file)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"ONE": "1", "TWO": "2"}, pats)
	})

	t.Run("line exceeding max scanner limit returns error", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "oversized")
		tooLong := "HUGE " + strings.Repeat("x", maxPatternFileLineBytes+1024) + "\n"
		require.NoError(t, os.WriteFile(file, []byte(tooLong), 0o600))

		_, err := LoadPatternsFromPath(file)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read pattern file")
	})
}

func TestCompiledRegexpCacheClockAndSingleflight(t *testing.T) {
	t.Run("hot patterns survive cold stream beyond cache capacity", func(t *testing.T) {
		hotKey := `^hot_clock_survivor (?P<id>\d+)$`
		hot1, err := CompilePattern(hotKey, nil)
		require.NoError(t, err)

		for i := 0; i < maxCompiledRegexpCacheEntries+500; i++ {
			if i%256 == 0 {
				// Keep touching hot pattern so CLOCK reference bit stays set.
				_, err := CompilePattern(hotKey, nil)
				require.NoError(t, err)
			}
			_, err := CompilePattern(fmt.Sprintf(`^cold_stream_%d (?P<v>\w+)$`, i), nil)
			require.NoError(t, err)
		}

		hot2, err := CompilePattern(hotKey, nil)
		require.NoError(t, err)
		assert.Same(t, hot1.re, hot2.re, "hot pattern should remain cached across cold stream")
		assert.LessOrEqual(t, compiledRegexpCache.len(), maxCompiledRegexpCacheEntries)
	})

	t.Run("concurrent identical cold misses coalesce compilation", func(t *testing.T) {
		key := fmt.Sprintf(`^singleflight_test_%d (?P<v>\d+)$`, time.Now().UnixNano())
		const workers = 32
		startCh := make(chan struct{})
		results := make([]*GrokRegexp, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				results[idx], errs[idx] = CompilePattern(key, nil)
			}(i)
		}
		close(startCh)
		wg.Wait()

		for i := 0; i < workers; i++ {
			require.NoError(t, errs[i])
			assert.Same(t, results[0].re, results[i].re)
		}
	})

	t.Run("oversized regexp bypasses global cache cleanly", func(t *testing.T) {
		hugeLiteral := "^" + strings.Repeat("a", maxCachedRegexpBytes+1024) + "$"
		g, err := CompilePattern(hugeLiteral, nil)
		require.NoError(t, err)
		_, err = g.Run(strings.Repeat("a", maxCachedRegexpBytes+1024), false)
		require.NoError(t, err)
		_, err = g.Run("mismatch", false)
		assert.ErrorIs(t, err, ErrMismatch)
	})

	t.Run("singleflight leader panic wakes waiters with non-nil error and clears inflight", func(t *testing.T) {
		store := compiledRegexpCacheStore{entries: make(map[string]int)}
		entered := make(chan struct{})
		release := make(chan struct{})

		var leaderPanicked bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					leaderPanicked = true
				}
			}()
			_, _ = store.getOrCompileWith("panic_key", func(string) (*compiledRegexpMeta, error) {
				close(entered)
				<-release
				panic("simulated compile panic")
			})
		}()

		<-entered

		const waiters = 4
		waiterMetas := make([]*compiledRegexpMeta, waiters)
		waiterErrs := make([]error, waiters)
		var waiterWG sync.WaitGroup
		for i := 0; i < waiters; i++ {
			waiterWG.Add(1)
			go func(idx int) {
				defer waiterWG.Done()
				waiterMetas[idx], waiterErrs[idx] = store.getOrCompileWith("panic_key", compileRegexpMeta)
			}(i)
		}

		// Wait briefly for waiters to register on inflight call.
		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()
		waiterWG.Wait()

		assert.True(t, leaderPanicked, "leader should propagate panic")
		for i := 0; i < waiters; i++ {
			assert.Nil(t, waiterMetas[i])
			require.Error(t, waiterErrs[i], "waiter %d must receive error instead of (nil, nil)", i)
			assert.Contains(t, waiterErrs[i].Error(), "simulated compile panic")
		}

		// Subsequent compilation for the same key must succeed cleanly.
		meta, err := store.getOrCompileWith("panic_key", compileRegexpMeta)
		require.NoError(t, err)
		require.NotNil(t, meta)
	})
}

func TestZeroCaptureFastPathAndReuse(t *testing.T) {
	g, err := CompilePattern(`^ERROR: .*$`, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, g.MatchCount())
	assert.Empty(t, g.MatchNames())

	ret, err := g.Run("ERROR: disk full", true)
	require.NoError(t, err)
	assert.Empty(t, ret)

	buf := make([]string, 0, 4)
	retTo, err := g.RunTo("ERROR: disk full", true, buf)
	require.NoError(t, err)
	assert.Empty(t, retTo)
	assert.Equal(t, 4, cap(retTo))

	retAny, err := g.RunWithTypeInfo("ERROR: disk full", true)
	require.NoError(t, err)
	assert.Empty(t, retAny)

	anyBuf := make([]any, 0, 4)
	retAnyTo, err := g.RunWithTypeInfoTo("ERROR: disk full", true, anyBuf)
	require.NoError(t, err)
	assert.Empty(t, retAnyTo)
	assert.Equal(t, 4, cap(retAnyTo))

	_, err = g.Run("INFO: ok", true)
	assert.ErrorIs(t, err, ErrMismatch)
	_, err = g.RunWithTypeInfo("INFO: ok", true)
	assert.ErrorIs(t, err, ErrMismatch)

	allocs := testing.AllocsPerRun(100, func() {
		_, err := g.RunTo("ERROR: disk full", true, buf)
		if err != nil {
			t.Fatal(err)
		}
	})
	assert.Equal(t, float64(0), allocs, "zero-capture RunTo should not allocate")
}

func TestMultilineJavaGoAndAlternatingBufferReuse(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	t.Run("go panic multiline parity", func(t *testing.T) {
		g, err := CompilePattern(`^panic: %{DATA:reason}\n\ngoroutine %{INT:gid:int} \[%{DATA:state}\]:\n%{GREEDYLINES:stack}$`, store)
		require.NoError(t, err)

		goPanic := "panic: runtime error: index out of range [3] with length 3\n\ngoroutine 42 [running]:\nmain.handle()\n\t/app/main.go:88 +0x120\ncreated by main.serve\n\t/app/server.go:41 +0x64"
		assertRunParity(t, g, goPanic, true)
		assertTypedRunParity(t, g, goPanic, true)

		vals, err := g.RunWithTypeInfo(goPanic, true)
		require.NoError(t, err)
		gid, ok := g.GetValAnyByName("gid", vals)
		assert.True(t, ok)
		assert.Equal(t, int64(42), gid)
	})

	t.Run("long prefix size matrix and invalid UTF-8 parity", func(t *testing.T) {
		g, err := CompilePattern(`%{TIMESTAMP_ISO8601:ts} \[%{LOGLEVEL:level}\] status=%{INT:status:int} msg=%{GREEDYLINES:msg}`, store)
		require.NoError(t, err)

		for _, size := range []int{256, 4096, 16384, 65536} {
			prefix := strings.Repeat("noise ", size/6+1)
			line := prefix + "2026-04-24T10:11:12Z [ERROR] status=503 msg=upstream\xffreset"
			assertRunParity(t, g, line, true)
			assertTypedRunParity(t, g, line, true)
		}
	})

	t.Run("alternating match mismatch match with reused dst", func(t *testing.T) {
		g, err := CompilePattern(`user=%{WORD:user} code=%{INT:code:int}(?: tag=%{WORD:tag})?`, store)
		require.NoError(t, err)

		sBuf := make([]string, 0, g.MatchCount())
		aBuf := make([]any, 0, g.MatchCount())

		r1, err := g.RunTo("user=alice code=200 tag=vip", true, sBuf)
		require.NoError(t, err)
		assert.Equal(t, []string{"alice", "200", "vip"}, r1)

		_, err = g.RunTo("not matching at all", true, r1[:0])
		assert.ErrorIs(t, err, ErrMismatch)

		r2, err := g.RunTo("user=bob code=404", true, r1[:0])
		require.NoError(t, err)
		assert.Equal(t, []string{"bob", "404", ""}, r2)

		t1, err := g.RunWithTypeInfoTo("user=alice code=200 tag=vip", true, aBuf)
		require.NoError(t, err)
		assert.Equal(t, []any{"alice", int64(200), "vip"}, t1)

		_, err = g.RunWithTypeInfoTo("mismatch", true, t1[:0])
		assert.ErrorIs(t, err, ErrMismatch)

		t2, err := g.RunWithTypeInfoTo("user=bob code=404", true, t1[:0])
		require.NoError(t, err)
		assert.Equal(t, []any{"bob", int64(404), ""}, t2)
	})
}

func FuzzDenormalizeAndMatch(f *testing.F) {
	f.Add(`%{WORD:w} %{INT:n:int}`, "hello 42", true)
	f.Add(`%{bad%{WORD:x}}`, "%{badok}", false)
	f.Add(`^ERROR: .*$`, "ERROR: boom", true)
	f.Add(`(foo|bar) (?P<k>\w+)`, "foo baz", true)
	f.Add(`[[:digit:]()] %{NOTSPACE:v}`, "(1) test\xff", true)
	f.Add(`\Q(lit)\E %{INT:x:int}`, "(lit) 123", false)

	defaultStore := PatternStorage{CopyDenormalizedDefalutPatterns()}

	f.Fuzz(func(t *testing.T, pattern string, line string, trimSpace bool) {
		if len(pattern) > 2048 || len(line) > 8192 {
			return
		}
		g, err := CompilePattern(pattern, defaultStore)
		if err != nil {
			return
		}
		assertRunParity(t, g, line, trimSpace)
		assertTypedRunParity(t, g, line, trimSpace)
	})
}
