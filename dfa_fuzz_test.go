package grok

import (
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// TestUTF8ByteSeqExhaustive verifies appendUTF8ByteSeqs over ALL Unicode codepoints 0..0x10FFFF.
func TestUTF8ByteSeqExhaustive(t *testing.T) {
	ranges := [][2]rune{
		{0x0000, unicode.MaxRune},
		{0x0000, '\n' - 1},
		{'\n' + 1, unicode.MaxRune},
		{0x007F, 0x0080},
		{0x0080, 0x07FF},
		{0x0085, 0x07FE},
		{0x0800, 0xD7FF},
		{0x0801, 0x08FE},
		{0xD7FE, 0xE002},
		{0xD800, 0xDFFF},
		{0xE000, 0xFFFF},
		{0x10000, 0x10FFFF},
		{0x10001, 0x10FFFE},
		{0x4E00, 0x9FFF}, // CJK Unified Ideographs
		{0x0041, 0x1F600},
	}

	var buf [4]byte
	for _, rg := range ranges {
		var seqs []utf8ByteSeq
		appendUTF8ByteSeqs(rg[0], rg[1], &seqs)

		for r := rune(0); r <= unicode.MaxRune; r++ {
			if r >= 0xD800 && r <= 0xDFFF {
				continue
			}
			want := r >= rg[0] && r <= rg[1]
			n := utf8.EncodeRune(buf[:], r)
			matched := 0
			for _, s := range seqs {
				if int(s.n) != n {
					continue
				}
				ok := true
				for i := 0; i < n; i++ {
					if buf[i] < s.lo[i] || buf[i] > s.hi[i] {
						ok = false
						break
					}
				}
				if ok {
					matched++
				}
			}
			if want && matched != 1 {
				t.Fatalf("range [%#x..%#x] rune %#x: expected 1 match, got %d", rg[0], rg[1], r, matched)
			}
			if !want && matched != 0 {
				t.Fatalf("range [%#x..%#x] rune %#x: expected 0 matches, got %d", rg[0], rg[1], r, matched)
			}
		}
	}
}

func checkFullEngineParity(t testing.TB, expr string, eng *dfaEngine, re *regexp.Regexp, input string) {
	t.Helper()

	want := re.FindStringSubmatchIndex(input)
	wantMatch := re.MatchString(input)

	// 1. Full engine findSubmatchInto
	sc := eng.getScratch()
	matched, fb, _ := eng.findSubmatchInto(sc, input)
	var got []int
	if fb != FallbackNone {
		got = re.FindStringSubmatchIndex(input)
	} else if matched {
		got = make([]int, eng.numCap)
		copy(got, sc.caps[:eng.numCap])
	}
	eng.putScratch(sc)

	if !intSlicesEqual(want, got) {
		t.Fatalf("findSubmatchInto mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  got:     %v",
			expr, input, []byte(input), want, got)
	}

	// 2. Boolean matchString
	gotMatch, _ := eng.matchString(input, re)
	if gotMatch != wantMatch {
		t.Fatalf("matchString mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  got:     %v",
			expr, input, []byte(input), wantMatch, gotMatch)
	}

	// 3. Also directly test Forward+Reverse Lazy DFA + Windowed Backtracker (including provenStart soundness!)
	sc2 := eng.getScratch()
	end, provenStart, fst := sc2.fwdCache.searchForward(eng.nfa, input, 0, eng.nfa.isAnchoredStart, false)
	if fst != dfaFallbackUTF8 && fst != dfaFallbackThrash {
		if fst == dfaNoMatch {
			if want != nil {
				eng.putScratch(sc2)
				t.Fatalf("lazyDFA false negative\n  pattern: %q\n  input:   %q (%x)\n  want:    %v",
					expr, input, []byte(input), want)
			}
		} else {
			if want == nil || end != want[1] {
				eng.putScratch(sc2)
				t.Fatalf("forward lazyDFA end mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  gotEnd:  %d",
					expr, input, []byte(input), want, end)
			}
			if provenStart >= 0 && want[0] != provenStart {
				eng.putScratch(sc2)
				t.Fatalf("forward lazyDFA unsound provenStart=%d\n  pattern: %q\n  input:   %q (%x)\n  want:    %v",
					provenStart, expr, input, []byte(input), want)
			}
			start := provenStart
			if start < 0 {
				rev := eng.getRevNFA()
				var rst dfaStatus
				start, rst = sc2.revCache.searchReverse(rev, input, end)
				if rst == dfaFallbackUTF8 || rst == dfaFallbackThrash {
					eng.putScratch(sc2)
					return
				}
				if rst != dfaMatch || start != want[0] {
					eng.putScratch(sc2)
					t.Fatalf("reverse lazyDFA start mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  gotStart:%d (rst=%d)",
						expr, input, []byte(input), want, start, rst)
				}
			}
			bst := runBacktrack(eng.nfa, sc2, input, start, end, true)
			if bst != btFallback {
				if bst != btMatch || !intSlicesEqual(want, sc2.caps[:eng.numCap]) {
					gotBT := append([]int(nil), sc2.caps[:eng.numCap]...)
					eng.putScratch(sc2)
					t.Fatalf("windowed backtracker mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  gotBT:   %v (bst=%d)",
						expr, input, []byte(input), want, gotBT, bst)
				}
			}
		}
	}
	// 4. Also verify searchForward with nonzero literalPrefix startPos + provenStart soundness.
	if !eng.nfa.isAnchoredStart && len(eng.nfa.literalPrefix) > 0 {
		if sp := indexLiteral(input, eng.nfa.literalPrefix, 0); sp > 0 {
			end2, ps2, fst2 := sc2.fwdCache.searchForward(eng.nfa, input, sp, false, false)
			if fst2 != dfaFallbackUTF8 && fst2 != dfaFallbackThrash {
				if fst2 == dfaNoMatch {
					if want != nil {
						eng.putScratch(sc2)
						t.Fatalf("nonzero startPos=%d false negative\n  pattern: %q\n  input:   %q (%x)\n  want:    %v",
							sp, expr, input, []byte(input), want)
					}
				} else {
					if want == nil || end2 != want[1] {
						eng.putScratch(sc2)
						t.Fatalf("nonzero startPos=%d end mismatch\n  pattern: %q\n  input:   %q (%x)\n  want:    %v\n  gotEnd:  %d",
							sp, expr, input, []byte(input), want, end2)
					}
					if ps2 >= 0 && want[0] != ps2 {
						eng.putScratch(sc2)
						t.Fatalf("nonzero startPos=%d unsound provenStart=%d\n  pattern: %q\n  input:   %q (%x)\n  want:    %v",
							sp, ps2, expr, input, []byte(input), want)
					}
				}
			}
		}
	}
	eng.putScratch(sc2)
}

func intSlicesEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestDFAAdversarialParity tests tricky edge cases: Leftmost-First priority, lookarounds,
// empty matches, UTF-8 boundaries, invalid UTF-8, case folding, repeated captures, and cache thrashing.
func TestDFAAdversarialParity(t *testing.T) {
	patterns := []string{
		// Empty & zero-width
		``, `^`, `$`, `^$`, `\A`, `\z`, `\A\z`, `(?m)^`, `(?m)$`, `(?m)^$`,
		`\b`, `\B`, `\b\w+\b`, `\B\w+\B`, `a\b`, `a\B`, `\ba`, `\Ba`,
		`(?m)^a$`, `(?m)^a`, `(?m)a$`, `a\z`, `\Aa`, `a\z|b`, `xa\z|a`, `^a\z|a`, `^aa\B|a`,
		// Leftmost-First & non-greedy & unanchored start priority
		`a|ab`, `ab|a`, `a.*?c|b`, `a.*c|b`, `a.*?b`, `a.*b`, `a.*?b|x.*b`,
		`(?:a.*x)|(?:b.*y)|(?:b)`, `(?:a.*x)|(?:b)|(?:b.*y)`,
		`(?:a.*z)|(?:b(?:c|cd))|(?:cd)`, `a(?:b|bc)|bc`, `a(?:bc|b)|bc`,
		`a..x|b`, `a.*x|b`, `a.*|b`, `a.*b|b`, `a.*?b|ba`, `ab|b`, `a|ba`, `a.*|ba`,
		`(?U)a.*b`, `(?U)(a*)(b*)`, `(?U)a+b+`,
		// Captures: empty, optional, nested, repeated, {0}, ambiguous
		`(a){0}`, `(a){0}b`, `((a)|b)+`, `(?:(a)|(b))*`, `(a?)*`, `(a*)*`,
		`(a?){2}`, `(a?){2}b`, `((a)?){2}`, `((a)|a)b`, `((?:)|)a`, `(?:(?P<x>a?)|)a`,
		`^(?P<x>a*b|a*)`, `^(?P<x>a*b|)`, `^(?P<x>a*b)?`, `^(?P<x>a+)(?:c)?`,
		`^(?P<x>a+)cd|^(?P<x2>a+)`, `^(?P<x>a)(?:b(?P<y>c))?`, `^(?P<x>a)(?:(?P<y>b?))`,
		`^((?P<x>a)+)b`, `^((?P<x>a)+)a`, `^(?:(?P<x>a)|(?P<y>b))*$`, `^(?:(?P<x>a)|b)*$`,
		`^(?P<x>a|ab)`, `^(?P<x>ab|a)`, `^(?P<x>abc|a)`, `^(?:(?P<x>a)b|a)`, `^(?:a(?P<x>b)c|a)`,
		`(?P<x>.*)`, `^(?P<x>.*)$`, `(?s)(?P<x>.*)`, `^(?P<x>[0-9]+(?:\.[0-9]+)?)`,
		`(foo)?(bar)?(baz)?`, `(a|aa|aaa)+b`, `(?P<a1>a+)(?P<a2>a+)`,
		// Unicode, UTF-8, case folding, negated classes, dot
		`.`, `(?s).`, `[^\n]+`, `[^a]+`, `[^a-z]+`, `\S+`, `\s+`, `\d+`, `\D+`, `\w+`, `\W+`,
		`é`, `中文`, `[α-ω]+`, `\p{Han}+`, `(?i)abc`, `(?i)k`, `(?i)s`, `(?i)[a-z]+`,
		`(?i:foo)bar`, `[\x{FFFD}]`, `[\x{D800}-\x{DFFF}]`, `[^\x00-\x{10FFFF}]`, `[^\s\S]`,
		`a^b`, `a\Ab`, `\zb`, `^abc`, `^abc$`, `^abc.`, `^abc[^a]`, `^abc[a-z]`,
		`^a\B`, `^a\b`, `foo.*bar`, `foo\d+bar`, `(?m)^foo`, `(?m)^foo$`,
		// Cache-stressing NFA with exponential DFA state space (tests bounded cache + flush)
		`[01]*1[01]{10}`, `([ab]*a[ab]{8})`,
	}

	inputs := []string{
		``, `a`, `b`, `c`, `ab`, `ba`, `aa`, `aaa`, `abc`, `abd`, `ac`, `axb`, `axbxb`,
		`abX`, `abXc`, `abXd`, `abpx`, `abpy`, `aby`, `abcd`, `axb1b`, `bab`, `xab`, `xaa`, `abbc`,
		"a ", "a\n", "\n", "\n\n", "a\n\nb", "foo", "bar\nfoo", "barfoo", "foo bar",
		"foo1 foo2 bar", "fooX foo123bar", "fooX fooY foo123bar",
		"123", "123.", "123.45", "hello", "aé", "é", "éa", "é\na", "中文测试", "αβγ",
		`k`, `K`, "\u212a", `s`, `S`, "\u017f", `AbC`, `FOObar`, `FOOBAR`,
		// Invalid UTF-8 sequences
		"\xff", "\x80", "\xbf", "\xc0\xaf", "\xc1\xbf", "\xc2", "\xc3", "\xc3a",
		"\xe0\x80\x80", "\xe0\x9f\xbf", "\xed\xa0\x80", "\xed\xbf\xbf",
		"\xf0\x80\x80\x80", "\xf4\x90\x80\x80", "\xf5",
		"a\xff", "\xffa", "a\xffb", "a\xc3", "a\xc3\xc3", "a\xc3b", "abc\xe4\xb8",
		"\xfffoo", "\xc3foo", "\xc3\xc3\xa9", "\xe0\xc3\xa9", "\xff\na", "abc\xed\xa0\x80",
		"\xef\xbf\xbd", "a\xef\xbf\xbd",
		// Cache-thrash binary strings
		strings.Repeat("01", 60) + "100110011001",
		strings.Repeat("ab", 50) + "aababababab",
	}

	for _, expr := range patterns {
		re := regexp.MustCompile(expr)
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		if eng == nil {
			t.Fatalf("compileDFAEngine returned nil for %q", expr)
		}
		for _, in := range inputs {
			checkFullEngineParity(t, expr, eng, re, in)
		}
	}
}

// TestDFADifferentialMillion executes >= 1,000,000 deterministic seeded random
// (regex, input) evaluations comparing our LazyDFA+OnePass+Backtracker engine
// byte-for-byte against Go stdlib regexp.FindStringSubmatchIndex & MatchString.
func TestDFADifferentialMillion(t *testing.T) {
	rng := rand.New(rand.NewSource(20261228))

	const numPatterns = 2500
	const inputsPerPattern = 410 // 2500 * 410 = 1,025,000 evaluations!

	totalEvals := 0
	for p := 0; p < numPatterns; p++ {
		expr := generateRandomRegex(rng, 0)
		re, err := regexp.Compile(expr)
		if err != nil {
			continue
		}
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		if eng == nil {
			t.Fatalf("compileDFAEngine nil for valid pattern %q", expr)
		}

		for i := 0; i < inputsPerPattern; i++ {
			input := generateRandomInput(rng, i)
			checkFullEngineParity(t, expr, eng, re, input)
			totalEvals++
		}
	}

	if totalEvals < 1000000 {
		t.Fatalf("expected >= 1,000,000 evaluations, got %d", totalEvals)
	}
	t.Logf("Verified %d differential (regex, input) evaluations with 0 mismatches", totalEvals)
}

func generateRandomRegex(rng *rand.Rand, depth int) string {
	// Wrap with optional mode flags at top level.
	if depth == 0 && rng.Intn(5) == 0 {
		flags := []string{"(?i)", "(?m)", "(?s)", "(?U)", "(?im)", "(?is)", "(?ms)", "(?ims)"}
		return flags[rng.Intn(len(flags))] + generateRandomRegex(rng, 1)
	}

	if depth >= 3 {
		return generateRandomAtom(rng)
	}

	switch rng.Intn(6) {
	case 0, 1: // Concatenation
		n := 2 + rng.Intn(3)
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(generateRandomRegex(rng, depth+1))
		}
		return b.String()
	case 2: // Alternation
		n := 2 + rng.Intn(2)
		parts := make([]string, n)
		for i := 0; i < n; i++ {
			parts[i] = generateRandomRegex(rng, depth+1)
		}
		if rng.Intn(2) == 0 {
			return "(" + strings.Join(parts, "|") + ")"
		}
		return "(?:" + strings.Join(parts, "|") + ")"
	case 3: // Quantifier
		sub := generateRandomRegex(rng, depth+1)
		quants := []string{"*", "+", "?", "*?", "+?", "??", "{0,2}", "{1,3}", "{2}", "{0,1}"}
		q := quants[rng.Intn(len(quants))]
		return "(?:" + sub + ")" + q
	case 4: // Capturing group
		return "(" + generateRandomRegex(rng, depth+1) + ")"
	default:
		return generateRandomAtom(rng)
	}
}

func generateRandomAtom(rng *rand.Rand) string {
	atoms := []string{
		"a", "b", "c", "ab", "bc", "0", "1", " ", "\n", "-", ":", "_",
		".", `\d`, `\w`, `\s`, `\S`, `\W`, `\D`,
		"[a-c]", "[^a]", "[^a-b]", "[0-9a-f]", "[a-zA-Z_]", "[^\\n]",
		"^", "$", `\A`, `\z`, `\b`, `\B`, "",
		"é", "中", "[a-cé]", "[^é]", `(?i:a)`, `(?i:k)`,
	}
	return atoms[rng.Intn(len(atoms))]
}

func generateRandomInput(rng *rand.Rand, idx int) string {
	// Include structured edge cases for the first few inputs of every pattern.
	switch idx {
	case 0:
		return ""
	case 1:
		return "a"
	case 2:
		return "ab"
	case 3:
		return "abXc"
	case 4:
		return "a\nb\n"
	case 5:
		return "aé"
	case 6:
		return "\xffa"
	case 7:
		return "a\xc3b"
	case 8:
		return "a\xe4\xb8"
	case 9:
		return "a\xed\xa0\x80b"
	}

	alphabet := []string{
		"a", "b", "c", "0", "1", " ", "\n", "-", ":", "_", "X", "A", "K",
		"é", "中", "\u212a", "\u017f",
	}
	invalid := []string{"\x80", "\xc3", "\xe0\x80", "\xed\xa0\x80", "\xff"}

	n := rng.Intn(18)
	var b strings.Builder
	// Inject invalid UTF-8 in ~8% of inputs to exercise fallback soundness thoroughly.
	allowInvalid := rng.Intn(12) == 0
	for i := 0; i < n; i++ {
		if allowInvalid && rng.Intn(5) == 0 {
			b.WriteString(invalid[rng.Intn(len(invalid))])
		} else {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
	}
	return b.String()
}

// TestDFAGrokPatternsParityAndRoutes verifies parity against stdlib regexp across ALL
// built-in and test fixture Grok patterns and reports honest engine route attribution.
func TestDFAGrokPatternsParityAndRoutes(t *testing.T) {
	type routeEntry struct {
		name  string
		route execRoute
		insts int
		cls   int
		pref  string
		req   string
	}
	var entries []routeEntry

	record := func(name string, g *GrokRegexp, line string) {
		t.Helper()
		want := g.re.FindStringSubmatchIndex(line)
		got, route := g.findSubmatchIndexWithRoute(line)
		if !intSlicesEqual(want, got) {
			t.Fatalf("%s parity mismatch:\n  want: %v\n  got:  %v", name, want, got)
		}
		for i := 0; i < 6; i++ {
			got, route = g.findSubmatchIndexWithRoute(line)
			if !intSlicesEqual(want, got) {
				t.Fatalf("%s repeat %d parity mismatch:\n  want: %v\n  got:  %v", name, i, want, got)
			}
		}
		var insts, cls int
		var pref, req string
		if g.engine != nil {
			insts = len(g.engine.nfa.insts)
			cls = g.engine.nfa.numClasses
			pref = g.engine.nfa.literalPrefix
			req = g.engine.nfa.requiredLiteral
		}
		entries = append(entries, routeEntry{
			name: name, route: route, insts: insts, cls: cls, pref: pref, req: req,
		})
	}

	for _, f := range loadCommonPatternFixtures(t) {
		record("common/"+f.name, f.matcher, f.line)
	}
	for _, f := range loadOfficialLogFixtures(t) {
		record("official/"+f.name, f.matcher, f.line)
	}
	datakitFixtures, _ := loadMatchedDatakitFixtures(t)
	for _, f := range datakitFixtures {
		record("datakit/"+f.name, f.matcher, f.line)
	}

	counts := map[execRoute]int{}
	for _, e := range entries {
		counts[e.route]++
		t.Logf("%-48s route=%-18s insts=%-4d classes=%-3d pref=%q req=%q",
			e.name, e.route, e.insts, e.cls, e.pref, e.req)
	}
	t.Logf("TOTAL=%d lazy_dfa_backtrack=%d prefilter_reject=%d stdlib_fallback=%d",
		len(entries),
		counts[routeLazyDFABacktrack],
		counts[routePrefilterReject],
		counts[routeStdlibFallback],
	)
}

// FuzzDFAParity is a Go native fuzz target verifying byte-for-byte parity against stdlib regexp.
func FuzzDFAParity(f *testing.F) {
	seeds := [][2]string{
		{`a|ab`, `ab`},
		{`ab|a`, `ab`},
		{`a.*?c|b`, `abXc`},
		{`a.*?c|b`, `abX`},
		{`\b\w+\b`, `hello world`},
		{`\B`, `aé`},
		{`(?m)^(?P<k>\w+)=(?P<v>.*)$`, "a=1\nb=2"},
		{`(?i)k+`, "kK\u212a"},
		{`.*`, "abc\xffdef"},
		{`((a)|b)+`, "aba"},
		{`(a?){2}b`, "ab"},
		{`xa\z|a`, "xab"},
		{`^[0-9]+(\.[0-9]+)?`, "123."},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}

	f.Fuzz(func(t *testing.T, expr, input string) {
		if len(expr) > 256 || len(input) > 2048 {
			return
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return
		}
		eng := compileDFAEngine(expr, len(re.SubexpNames())*2)
		if eng == nil {
			return
		}
		want := re.FindStringSubmatchIndex(input)
		sc := eng.getScratch()
		matched, fb, _ := eng.findSubmatchInto(sc, input)
		var got []int
		if fb != FallbackNone {
			got = re.FindStringSubmatchIndex(input)
		} else if matched {
			got = make([]int, eng.numCap)
			copy(got, sc.caps[:eng.numCap])
		}
		eng.putScratch(sc)

		if !intSlicesEqual(want, got) {
			t.Fatalf("FuzzDFAParity mismatch:\n  expr:  %q\n  input: %q (%x)\n  want:  %v\n  got:   %v",
				expr, input, []byte(input), want, got)
		}
		gotM, _ := eng.matchString(input, re)
		if wantM := re.MatchString(input); gotM != wantM {
			t.Fatalf("FuzzDFAParity matchString mismatch:\n  expr:  %q\n  input: %q (%x)\n  want:  %v\n  got:   %v",
				expr, input, []byte(input), wantM, gotM)
		}
		_ = fmt.Sprint()
	})
}
