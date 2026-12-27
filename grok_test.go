package grok

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDenormalizeGlobalPatterns(t *testing.T) {
	if denormalized, errs := DenormalizePatternsFromMap(defalutPatterns); len(errs) != 0 {
		t.Error(errs)
	} else {
		if len(defalutPatterns) != len(denormalized) {
			t.Error("len(GlobalPatterns) != len(denormalized)")
		}
		for k := range denormalized {
			if _, ok := defalutPatterns[k]; !ok {
				t.Errorf("%s not exists", k)
			}
		}
	}
}

func TestNormalizeAnonymousCaptures(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: `(DEBUG|INFO|WARN|ERROR|FATAL)`, want: `(?:DEBUG|INFO|WARN|ERROR|FATAL)`},
		{in: `([.0-9a-z]*)`, want: `(?:[.0-9a-z]*)`},
		{in: `(foo)(bar)`, want: `(?:foo)(?:bar)`},
		{in: `(foo(?:bar))(baz)`, want: `(?:foo(?:bar))(?:baz)`},
		{in: `(?:LOG|ERROR)`, want: `(?:LOG|ERROR)`},
		{in: `(?P<name>LOG|ERROR)`, want: `(?P<name>LOG|ERROR)`},
		{in: `\(`, want: `\(`},
		{in: `[()]`, want: `[()]`},
		{in: `[]()]`, want: `[]()]`},
		{in: `[^]()]`, want: `[^]()]`},
		{in: `[[]()`, want: `[[](?:)`},
		{in: `[[:digit:]()]`, want: `[[:digit:]()]`},
		{in: `[[:^digit:]](foo)`, want: `[[:^digit:]](?:foo)`},
		{in: `[:](foo)`, want: `[:](?:foo)`},
		{in: `[^:](foo)`, want: `[^:](?:foo)`},
		{in: `[^a:](foo)`, want: `[^a:](?:foo)`},
		{in: `[^^](foo)`, want: `[^^](?:foo)`},
		{in: `\Q(foo)\E`, want: `\Q(foo)\E`},
		{in: `\Q(foo)\E(bar)`, want: `\Q(foo)\E(?:bar)`},
		{in: `\Qfoo\\E(bar)`, want: `\Qfoo\\E(?:bar)`},
		{in: `\Q(unterminated)`, want: `\Q(unterminated)`},
		{in: `((foo))\1`, want: `((foo))\1`},
	}

	for _, tc := range cases {
		if got := normalizeAnonymousCaptures(tc.in); got != tc.want {
			t.Fatalf("normalizeAnonymousCaptures(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCharClassInverseEscapesParity(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["ANY"] = `[\s\S]*`
	patterns["NONDIGITS"] = `[\D]*`
	patterns["NONWORDS"] = `[\W]*`

	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	storage := PatternStorage{denorm}

	cases := []struct {
		name      string
		pattern   string
		line      string
		trimSpace bool
	}{
		{
			name:      "dot all style class trims full capture",
			pattern:   `%{ANY:item}`,
			line:      " not_space ",
			trimSpace: true,
		},
		{
			name:      "dot all style class preserves full capture",
			pattern:   `%{ANY:item}`,
			line:      " not_space ",
			trimSpace: false,
		},
		{
			name:      "inverse digit class",
			pattern:   `%{NONDIGITS:item}`,
			line:      "abc- ",
			trimSpace: false,
		},
		{
			name:      "inverse word class",
			pattern:   `%{NONWORDS:item}`,
			line:      " -\t",
			trimSpace: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, storage)
			if err != nil {
				t.Fatal(err)
			}
			assertRunParity(t, matcher, tc.line, tc.trimSpace)
		})
	}
}

func TestRegexSyntaxFeatures(t *testing.T) {
	cases := []struct {
		name       string
		customName string
		customRe   string
		pattern    string
		line       string
		want       string
		wantMatch  bool
	}{
		{
			name:       "non ascii char class",
			customName: "EACUTE",
			customRe:   `[é]`,
			pattern:    `%{EACUTE:item}`,
			line:       "é",
			want:       "é",
			wantMatch:  true,
		},
		{
			name:       "hex escape char class",
			customName: "HEXPROG",
			customRe:   `[\x21-\x5a\x5c\x5e-\x7e]+`,
			pattern:    `%{HEXPROG:item}`,
			line:       "!AZ",
			want:       "!AZ",
			wantMatch:  true,
		},
		{
			name:       "default PROG hex escape char class",
			customName: "",
			customRe:   "",
			pattern:    `%{PROG:item}`,
			line:       "!AZ",
			want:       "!AZ",
			wantMatch:  true,
		},
		{
			name:       "posix char class",
			customName: "POSIXD",
			customRe:   `[[:digit:]]+`,
			pattern:    `%{POSIXD:item}`,
			line:       "5",
			want:       "5",
			wantMatch:  true,
		},
		{
			name:       "unicode property char class",
			customName: "HAN",
			customRe:   `[\p{Han}]+`,
			pattern:    `%{HAN:item}`,
			line:       "中",
			want:       "中",
			wantMatch:  true,
		},
		{
			name:       "raw digit escape",
			customName: "DIGIT",
			customRe:   `\d`,
			pattern:    `%{DIGIT:item}`,
			line:       "5",
			want:       "5",
			wantMatch:  true,
		},
		{
			name:       "raw form feed escape",
			customName: "FORMFEED",
			customRe:   `\f`,
			pattern:    `%{FORMFEED:item}`,
			line:       "\f",
			want:       "\f",
			wantMatch:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patterns := CopyDefalutPatterns()
			if tc.customName != "" {
				patterns[tc.customName] = tc.customRe
			}
			denorm, errs := DenormalizePatternsFromMap(patterns)
			if len(errs) > 0 {
				t.Fatal(errs)
			}

			g, err := CompilePattern(tc.pattern, PatternStorage{denorm})
			if err != nil {
				t.Fatal(err)
			}

			ret, err := g.Run(tc.line, false)
			if !tc.wantMatch {
				assert.ErrorIs(t, err, ErrMismatch)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assert.Equal(t, tc.want, ret[g.nameIndex["item"]])
		})
	}
}

func TestSingleDotMatchesRegexp(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["DOT"] = `.`
	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	storage := PatternStorage{denorm}

	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "custom alias",
			pattern: `%{DOT:item}`,
			lines:   []string{"x", "é", "\xff", "\n"},
		},
		{
			name:    "literal middle",
			pattern: `a.c`,
			lines:   []string{"abc", "xxabc", "aéc", "xxaéc", "a\nc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, storage)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.lines {
				assertRunParity(t, matcher, line, false)
			}
		})
	}
}

func TestDefaultPatternNegativeCases(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		line    string
		want    bool
	}{
		{
			name:    "ip does not accept hostname",
			pattern: `%{IP:item}`,
			line:    "example.com",
			want:    false,
		},
		{
			name:    "path requires path syntax",
			pattern: `%{PATH:item}`,
			line:    "plain-token",
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				t.Fatal(err)
			}

			_, err = g.Run(tc.line, false)
			if tc.want {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrMismatch)
			}
		})
	}
}

func TestGreedyLinesMatchesAcrossNewline(t *testing.T) {
	pattern := `%{GREEDYLINES:item}END`
	line := "alpha\nbetaEND"

	matcher, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	assertRunParity(t, matcher, line, false)
}

func TestNegatedCharClassMatchesRegexp(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["SINGLE_NOTHASH"] = `[^#]`
	patterns["NOTHASH"] = `[^#]+`
	patterns["NONDIGITS"] = `[^0-9]+`

	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	storage := PatternStorage{denorm}

	cases := []struct {
		name    string
		pattern string
		line    string
	}{
		{
			name:    "single excluded char mismatches",
			pattern: `%{SINGLE_NOTHASH:item}`,
			line:    "#",
		},
		{
			name:    "single ascii char matches",
			pattern: `%{SINGLE_NOTHASH:item}`,
			line:    "a",
		},
		{
			name:    "single unicode char matches whole rune",
			pattern: `%{SINGLE_NOTHASH:item}`,
			line:    "é",
		},
		{
			name:    "excluded char mismatches",
			pattern: `%{NOTHASH:item}`,
			line:    "#",
		},
		{
			name:    "ascii text matches",
			pattern: `%{NOTHASH:item}`,
			line:    "abc",
		},
		{
			name:    "unicode text matches",
			pattern: `%{NOTHASH:item}`,
			line:    "é",
		},
		{
			name:    "excluded digit mismatches",
			pattern: `%{NONDIGITS:item}`,
			line:    "5",
		},
		{
			name:    "non digit text matches",
			pattern: `%{NONDIGITS:item}`,
			line:    "abc-",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, storage)
			if err != nil {
				t.Fatal(err)
			}
			assertRunParity(t, matcher, tc.line, false)
		})
	}
}

func TestEndAnchorMatchesRegexp(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "word",
			pattern: `%{WORD:item}$`,
			lines:   []string{"abc", "abc "},
		},
		{
			name:    "access shape",
			pattern: `%{IPORHOST:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code} %{INT:bytes}$`,
			lines: []string{
				`127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`,
				`127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207 trailing`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.lines {
				assertRunParity(t, matcher, line, false)
			}
		})
	}
}

func TestWhitespaceCharClassMatchesRegexpSpace(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["SP"] = `[\s]+`
	patterns["TAB"] = `[\t]+`
	patterns["CTRL"] = `[\t-\r]+`

	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	storage := PatternStorage{denorm}

	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "regexp space",
			pattern: `%{SP:item}`,
			lines:   []string{" \t\n\r\f", "\v"},
		},
		{
			name:    "escaped tab",
			pattern: `%{TAB:item}`,
			lines:   []string{"\t\t", "tt"},
		},
		{
			name:    "escaped range",
			pattern: `%{CTRL:item}`,
			lines:   []string{"\n", "x"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, storage)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.lines {
				assertRunParity(t, matcher, line, false)
			}
		})
	}
}

func TestNotSpaceMatchesRegexpSpace(t *testing.T) {
	matcher, err := CompilePattern(`%{NOTSPACE:item}`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"x", "\v", " "} {
		assertRunParity(t, matcher, line, false)
	}
}

func TestTopLevelSearchMatchesRegexp(t *testing.T) {
	g, err := CompilePattern(`level=%{LOGLEVEL:level} msg="%{GREEDYDATA:msg}"`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	line := `  prefix level=INFO msg="中文 message" suffix`
	assertRunParity(t, g, line, true)
}

func TestDelimitedPatterns(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		line    string
		want    map[string]string
	}{
		{
			name:    "literal delimiters",
			pattern: `a=%{DATA:a} b=%{DATA:b} msg=%{GREEDYDATA:c}`,
			line:    `a=alpha b=beta msg=hello world`,
			want: map[string]string{
				"a": "alpha",
				"b": "beta",
				"c": "hello world",
			},
		},
		{
			name:    "notspace delimiters",
			pattern: `%{NOTSPACE:a} %{NOTSPACE:b} %{GREEDYDATA:c}`,
			line:    `alpha beta hello world`,
			want: map[string]string{
				"a": "alpha",
				"b": "beta",
				"c": "hello world",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matcher, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				t.Fatal(err)
			}
			assertRunParity(t, matcher, tc.line, true)

			ret, err := matcher.Run(tc.line, true)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range tc.want {
				assert.Equal(t, want, ret[matcher.nameIndex[name]])
			}
		})
	}
}

func TestAnchoredPatternKeepsStartSemantics(t *testing.T) {
	g, err := CompilePattern(`^level=%{LOGLEVEL:level} msg="%{GREEDYDATA:msg}"`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `prefix level=INFO msg="anchored"`
	_, err = g.Run(line, true)
	assert.ErrorIs(t, err, ErrMismatch)
}

func TestTimestampAndHTTPDateMalformedInput(t *testing.T) {
	timestampPattern := `%{TIMESTAMP_ISO8601:time} \[%{LOGLEVEL:level}\] \[%{NOTSPACE:thread}\] %{NOTSPACE:logger} - %{GREEDYDATA:msg}`
	timestampLine := `0000-0-0 0000:0+0 [WAR] [0] 0 - `

	matcher, err := CompilePattern(timestampPattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	_, err = matcher.Run(timestampLine, false)
	assert.ErrorIs(t, err, ErrMismatch)

	httpPattern := `%{IPORHOST:client} - - \[%{HTTPDATE:time}\] "%{WORD:method} %{URIPATHPARAM:path} HTTP/%{NUMBER:http_version}" %{INT:status} %{INT:bytes} "%{GREEDYDATA:referrer}" "%{GREEDYDATA:agent}"`
	httpLine := `0 - - [//000000:00:00000000] "0 0 HTTP/0" 0 0 "" ""`
	matcher, err = CompilePattern(httpPattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	_, err = matcher.Run(httpLine, false)
	assert.ErrorIs(t, err, ErrMismatch)
}

func TestGreedyDataStopsAtNewline(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["date"] = `%{YEAR}-%{MONTHNUM}-%{MONTHDAY} %{TIME}`
	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) != 0 {
		t.Fatal(errs)
	}

	pattern := `%{date:time}\[%{LOGLEVEL:status}\] %{GREEDYDATA:msg}`
	line := "00-1-1 0:00:00[INFO] 0\n"
	matcher, err := CompilePattern(pattern, PatternStorage{denorm})
	if err != nil {
		t.Fatal(err)
	}
	assertRunParity(t, matcher, line, false)
}

func TestParse(t *testing.T) {
	patternINT, err := DenormalizePattern(defalutPatterns["INT"])
	if err != nil {
		t.Error(err)
	}

	patterns := map[string]*GrokPattern{
		"INT": patternINT,
	}

	denormalized, errs := DenormalizePatternsFromMap(defalutPatterns, patterns)
	if len(errs) != 0 {
		t.Error(errs)
	}
	g, err := CompilePattern("%{DAY:day}", PatternStorage{denormalized})
	if err != nil {
		t.Error(err)
	}
	ret, err := g.Run("Tue qds", true)
	if err != nil {
		t.Error(err)
	}

	if v, ok := g.GetValByName("day", ret); !ok || v != "Tue" {
		t.Fatalf("day should be 'Tue' have '%s'", v)
	}
}

func TestParseFromPathPattern(t *testing.T) {
	pathPatterns, err := LoadPatternsFromPath("./patterns")
	if err != nil {
		t.Error(err)
	}
	de, errs := DenormalizePatternsFromMap(pathPatterns)
	if len(errs) != 0 {
		t.Error(errs)
	}
	g, err := CompilePattern("%{DAY:day}", PatternStorage{de})
	if err != nil {
		t.Error(err)
	}
	ret, err := g.Run("Tue qds", true)
	if err != nil {
		t.Error(err)
	}

	if v, ok := g.GetValByName("day", ret); !ok || v != "Tue" {
		t.Fatalf("day should be 'Tue' have '%s'", v)
	}
}

func TestLoadPatternsFromPathErr(t *testing.T) {
	_, err := LoadPatternsFromPath("./Lorem ipsum Minim qui in.")
	if err == nil {
		t.Fatalf("LoadPatternsFromPath should return an error when path is invalid")
	}
}

func TestDenormalizeMissingPatternError(t *testing.T) {
	_, err := DenormalizePattern("%{DOES_NOT_EXIST:x}")
	assert.EqualError(t, err, "no pattern found for %{DOES_NOT_EXIST}")

	_, err = DenormalizePattern("%{DOES_NOT_EXIST:x}", PatternStorage{defalutDenormalizedPatterns})
	assert.EqualError(t, err, "no pattern found for %{DOES_NOT_EXIST}")
}

func TestCompilePattern2(t *testing.T) {
	gP, err := DenormalizePattern("%{INT:num:int}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "%{INT:num:int}", gP.Pattern())
	g, err := CompilePattern2(gP, nil)
	if err != nil {
		t.Fatal(err)
	}
	assert.True(t, g.WithTypeInfo())
	ret, err := g.RunWithTypeInfo("42", true)
	if err != nil {
		t.Fatal(err)
	}
	val, ok := g.GetValAnyByName("num", ret)
	assert.True(t, ok)
	assert.Equal(t, int64(42), val)
	_, ok = g.GetValAnyByName("missing", ret)
	assert.False(t, ok)
	_, ok = g.GetValAnyByName("num", nil)
	assert.False(t, ok)

	rawRet, err := g.Run("42", true)
	if err != nil {
		t.Fatal(err)
	}
	castVal, ok := g.GetValCastByName("num", rawRet)
	assert.True(t, ok)
	assert.Equal(t, int64(42), castVal)
	_, ok = g.GetValCastByName("missing", rawRet)
	assert.False(t, ok)
	_, ok = g.GetValCastByName("num", nil)
	assert.False(t, ok)

	_, ok = g.GetValByName("missing", rawRet)
	assert.False(t, ok)
	_, ok = g.GetValByName("num", nil)
	assert.False(t, ok)

	_, err = CompilePattern2(nil, nil)
	assert.ErrorIs(t, err, ErrNotCompiled)
}

func TestPatternStorageAndCopyDefaults(t *testing.T) {
	de := CopyDenormalizedDefalutPatterns()
	assert.NotEmpty(t, de)

	custom := map[string]*GrokPattern{}
	storage := PatternStorage{de, custom}
	gp, err := DenormalizePattern(`[A-Z]{3}`)
	if err != nil {
		t.Fatal(err)
	}
	storage.SetPattern("CODE3", gp)

	got, ok := storage.GetPattern("CODE3")
	assert.True(t, ok)
	assert.Equal(t, gp, got)

	g, err := CompilePattern("%{CODE3:code}", storage)
	if err != nil {
		t.Fatal(err)
	}
	ret, err := g.Run("ABC", true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, []string{"ABC"}, ret)

	_, err = CompilePattern("%{INT:x:badtype}", storage)
	assert.Error(t, err)

	_, err = CompilePattern("(unclosed", storage)
	assert.Error(t, err)
}

func TestRunWithTypeInfo(t *testing.T) {
	tCase := []struct {
		data string
		ptn  string
		ret  []any
	}{
		{
			data: `1
true 1.1`,
			ptn: `%{INT:A:int}
%{WORD:B:bool} %{BASE10NUM:C:float}`,
			ret: []any{
				int64(1),
				true,
				float64(1.1),
			},
		},
		{
			data: `1
true 1.1`,
			ptn: `%{INT:A:int}
%{WORD:B:bool} %{BASE10NUM:C:int}`,
			ret: []any{
				int64(1),
				true,
				int64(0),
			},
		},
		{
			data: `1 ijk123abc
true 1.1`,
			ptn: `%{INT:A:int} %{WORD:S:string}
%{WORD:B:bool} %{BASE10NUM:C:int}`,
			ret: []any{
				int64(1),
				"ijk123abc",
				true,
				int64(0),
			},
		},
		{
			data: `1
true 1.1`,
			ptn: `%{INT:A}
%{WORD:B:bool} %{BASE10NUM:C:int}`,
			ret: []any{
				"1",
				true,
				int64(0),
			},
		},
	}

	for _, item := range tCase {
		t.Run(item.ptn, func(t *testing.T) {
			g, err := CompilePattern(item.ptn, PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				t.Fatal(err)
			}
			v, err := g.RunWithTypeInfo(item.data, true)
			if err != nil {
				t.Fatal(err)
			}
			assert.Equal(t, item.ret, v)
		})
	}
}

func TestRunWithTypeInfoLogfmt(t *testing.T) {
	pattern := `time=%{TIMESTAMP_ISO8601:time} status=%{INT:status:int} duration=%{NUMBER:duration:float} ok=%{WORD:ok:bool} bytes=%{INT:bytes:int} msg="%{GREEDYDATA:msg}"`
	line := `time=2026-04-22T10:11:12.123+08:00 status=200 duration=12.4 ok=true bytes=532 msg="request completed"`

	matcher, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	assertTypedRunParity(t, matcher, line, true)

	ret, err := matcher.RunWithTypeInfo(line, true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, []any{"2026-04-22T10:11:12.123+08:00", int64(200), float64(12.4), true, int64(532), "request completed"}, ret)
}

func TestCommonApacheLogRawRequest(t *testing.T) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "-" 404 -`
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	clientIP, ok := g.GetValByName("clientip", ret)
	if !ok || clientIP != "127.0.0.1" {
		t.Fatalf("unexpected clientip: %v %q", ok, clientIP)
	}

	rawRequest, ok := g.GetValByName("rawrequest", ret)
	if !ok || rawRequest != "-" {
		t.Fatalf("unexpected rawrequest: %v %q", ok, rawRequest)
	}

	if verb, _ := g.GetValByName("verb", ret); verb != "" {
		t.Fatalf("unexpected verb: %q", verb)
	}
	if bytes, _ := g.GetValByName("bytes", ret); bytes != "" {
		t.Fatalf("unexpected bytes: %q", bytes)
	}
}

func TestCustomOverriddenPatternDefinitions(t *testing.T) {
	t.Run("custom COMMONAPACHELOG", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["COMMONAPACHELOG"] = `%{WORD:foo}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		matcher, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 200 42`
		assertRunParity(t, matcher, line, true)
		ret, err := matcher.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "127", ret[matcher.nameIndex["foo"]])
	})

	t.Run("overridden WORD in COMMONAPACHELOG", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["WORD"] = `%{INT}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		matcher, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		line := `127.0.0.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`
		assertRunParity(t, matcher, line, true)
		ret, err := matcher.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Empty(t, ret[matcher.nameIndex["verb"]])
		assert.Equal(t, "GET /apache_pb.gif HTTP/1.0", ret[matcher.nameIndex["rawrequest"]])
	})

	t.Run("overridden DATA", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["DATA"] = `%{INT}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		pattern := `%{DATA:time} \[%{LOGLEVEL:status}\] %{GREEDYDATA:msg}`
		matcher, err := CompilePattern(pattern, PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		assertRunParity(t, matcher, `not-int [INFO] hello`, true)
	})

	t.Run("overridden solrReporter", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["solrReporter"] = `%{INT}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		pattern := `%{TIMESTAMP_ISO8601:time}%{SPACE}%{LOGLEVEL:status}%{SPACE}\(%{NOTSPACE:thread}\)%{SPACE}\[%{SPACE}%{NOTSPACE}?\]%{SPACE}%{solrReporter:reporter}.*`
		matcher, err := CompilePattern(pattern, PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		assertRunParity(t, matcher, `2024-01-02T03:04:05Z INFO (thread-1) [   ] org.apache.solr.Core message`, true)
	})

	t.Run("overridden WORD in mysql", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["WORD"] = `%{INT}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		pattern := `%{TIMESTAMP_ISO8601:time}\s+%{INT:thread_id}\s+%{WORD:operation}\s+%{GREEDYDATA:raw_query}`
		matcher, err := CompilePattern(pattern, PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		assertRunParity(t, matcher, `2026-04-24T10:31:42.981+08:00 183742 SELECT SELECT * FROM orders`, true)
	})

	t.Run("overridden nested YEAR", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["APPDATE"] = `%{YEAR}[./]%{MONTHNUM}[./]%{MONTHDAY} %{TIME}`
		patterns["UPBLOCK"] = `(upstream: "%{GREEDYDATA:upstream}", )?`
		patterns["YEAR"] = `[A-Z]+`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		pattern := `%{APPDATE:time} \[%{LOGLEVEL:level}\] %{GREEDYDATA:msg}, client: %{IPORHOST:client}, server: %{NOTSPACE:server}, request: "%{WORD:method} %{GREEDYDATA:path} HTTP/%{NUMBER:http_version}", %{UPBLOCK}host: "%{NOTSPACE:host}"`
		matcher, err := CompilePattern(pattern, PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		assertRunParity(t, matcher, `2026/04/22 10:11:12 [error] upstream timed out, client: 10.0.0.8, server: gateway.local, request: "GET /api/orders HTTP/1.1", host: "demo.local"`, true)
	})

	t.Run("overridden WORD in postfix", func(t *testing.T) {
		patterns := CopyDefalutPatterns()
		patterns["QUEUEID"] = `[0-9A-F]{10,11}`
		patterns["WORD"] = `%{INT}`
		denorm, errs := DenormalizePatternsFromMap(patterns)
		if len(errs) != 0 {
			t.Fatalf("denormalize custom patterns: %v", errs)
		}

		postfixPattern := `%{SYSLOGTIMESTAMP:timestamp} %{SYSLOGHOST:host} %{WORD:program}\[%{POSINT:pid}\]: %{QUEUEID:queue_id}: %{GREEDYDATA:msg}`
		matcher, err := CompilePattern(postfixPattern, PatternStorage{denorm})
		if err != nil {
			t.Fatal(err)
		}
		assertRunParity(t, matcher, `Apr 22 10:11:12 mail-01 postfix[12345]: 3F4A2BC901: status=deferred`, true)
	})
}

func TestRawRegexCharClassLeadingBracketLiteralIsPreserved(t *testing.T) {
	g, err := CompilePattern(`[]()]`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := g.Run(")", true); err != nil {
		t.Fatalf("expected literal class match, got %v", err)
	}
	if _, err := g.Run(":", true); err != ErrMismatch {
		t.Fatalf("expected mismatch for outside class, got %v", err)
	}
}

func TestRawRegexPOSIXCharClassIsPreserved(t *testing.T) {
	g, err := CompilePattern(`[[:digit:]()]`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	for _, line := range []string{"5", ")"} {
		if _, err := g.Run(line, true); err != nil {
			t.Fatalf("expected POSIX class match for %q, got %v", line, err)
		}
	}
	for _, line := range []string{":", "?"} {
		if _, err := g.Run(line, true); err != ErrMismatch {
			t.Fatalf("expected mismatch for outside POSIX class %q, got %v", line, err)
		}
	}
}

func TestRawRegexQuotedLiteralIsPreserved(t *testing.T) {
	g, err := CompilePattern(`\Q(foo)\E`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := g.Run("(foo)", true); err != nil {
		t.Fatalf("expected quoted literal match, got %v", err)
	}
	if _, err := g.Run("(?:foo)", true); err != ErrMismatch {
		t.Fatalf("expected mismatch for rewritten group text, got %v", err)
	}
}

func TestCompositePattern(t *testing.T) {
	pattern := `%{NOTSPACE:remote_addr} - %{NOTSPACE:remote_user} \[%{DATA:time_local}\] "%{WORD:method} %{NOTSPACE:request} HTTP/%{NUMBER:http_version}" %{INT:status} %{INT:body_bytes_sent}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "127.0.0.1", ret[g.nameIndex["remote_addr"]])
	assert.Equal(t, "admin", ret[g.nameIndex["remote_user"]])
	assert.Equal(t, "GET", ret[g.nameIndex["method"]])
	assert.Equal(t, "/index.php", ret[g.nameIndex["request"]])
	assert.Equal(t, "1.1", ret[g.nameIndex["http_version"]])
	assert.Equal(t, "404", ret[g.nameIndex["status"]])
	assert.Equal(t, "207", ret[g.nameIndex["body_bytes_sent"]])
}

func TestSQLServerPattern(t *testing.T) {
	pattern := `%{TIMESTAMP_ISO8601:time} %{NOTSPACE:origin}\s+%{GREEDYDATA:msg}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `2024-06-21 09:14:18.123+00:00 sqlservr        Error: login failed for user test`
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "2024-06-21 09:14:18.123+00:00", ret[g.nameIndex["time"]])
	assert.Equal(t, "sqlservr", ret[g.nameIndex["origin"]])
	assert.Equal(t, "Error: login failed for user test", ret[g.nameIndex["msg"]])
}

func TestApacheAccessPattern(t *testing.T) {
	pattern := `%{GREEDYDATA:ip_or_host} - - \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{NUMBER:http_code} `
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `127.0.0.1 - - [17/May/2021:14:51:09 +0800] "GET /server-status?auto HTTP/1.1" 200 `
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "127.0.0.1", ret[g.nameIndex["ip_or_host"]])
	assert.Equal(t, "GET", ret[g.nameIndex["http_method"]])
	assert.Equal(t, "/server-status?auto", ret[g.nameIndex["http_url"]])
	assert.Equal(t, "1.1", ret[g.nameIndex["http_version"]])
	assert.Equal(t, "200", ret[g.nameIndex["http_code"]])
}

func TestApacheErrorPatterns(t *testing.T) {
	t.Run("pid and tid", func(t *testing.T) {
		pattern := `\[%{HTTPDERROR_DATE:time}\] \[%{GREEDYDATA:type}:%{GREEDYDATA:status}\] \[pid %{GREEDYDATA:pid}:tid %{GREEDYDATA:tid}\] `
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		line := `[Wed Jun 02 16:32:14.123456 2021] [authz_core:error] [pid 1234:tid 140735] `
		assertRunParity(t, g, line, true)
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "Wed Jun 02 16:32:14.123456 2021", ret[g.nameIndex["time"]])
		assert.Equal(t, "authz_core", ret[g.nameIndex["type"]])
		assert.Equal(t, "error", ret[g.nameIndex["status"]])
		assert.Equal(t, "1234", ret[g.nameIndex["pid"]])
		assert.Equal(t, "140735", ret[g.nameIndex["tid"]])
	})

	t.Run("pid only", func(t *testing.T) {
		pattern := `\[%{HTTPDERROR_DATE:time}\] \[%{GREEDYDATA:type}:%{GREEDYDATA:status}\] \[pid %{INT:pid}\] `
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		line := `[Tue May 19 18:39:45.272121 2021] [access_compat:error] [pid 9802] `
		assertRunParity(t, g, line, true)
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "Tue May 19 18:39:45.272121 2021", ret[g.nameIndex["time"]])
		assert.Equal(t, "access_compat", ret[g.nameIndex["type"]])
		assert.Equal(t, "error", ret[g.nameIndex["status"]])
		assert.Equal(t, "9802", ret[g.nameIndex["pid"]])
	})
}

func TestElasticsearchSlowPatterns(t *testing.T) {
	t.Run("search slow log", func(t *testing.T) {
		pattern := `^\[%{TIMESTAMP_ISO8601:time}\]\[%{LOGLEVEL:status}%{SPACE}\]\[i.s.s.(query|fetch)%{SPACE}\] (\[%{HOSTNAME:nodeId}\] )?\[%{NOTSPACE:index}\]\[%{INT}\] took\[.*\], took_millis\[%{INT:duration}\].*`
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		line := `[2021-06-01T11:56:06,712][WARN ][i.s.s.query              ] [master] [shopping][0] took[36.3ms], took_millis[36], total_hits[5 hits], types[], stats[], search_type[QUERY_THEN_FETCH], total_shards[1], source[{"query":{"match":{"name":{"query":"Nariko","operator":"OR","prefix_length":0,"max_expansions":50,"fuzzy_transpositions":true,"lenient":false,"zero_terms_query":"NONE","auto_generate_synonyms_phrase_query":true,"boost":1.0}}},"sort":[{"price":{"order":"desc"}}]}], id[],`
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2021-06-01T11:56:06,712", ret[g.nameIndex["time"]])
		assert.Equal(t, "WARN", ret[g.nameIndex["status"]])
		assert.Equal(t, "master", ret[g.nameIndex["nodeId"]])
		assert.Equal(t, "shopping", ret[g.nameIndex["index"]])
		assert.Equal(t, "36", ret[g.nameIndex["duration"]])
	})

	t.Run("index slow log", func(t *testing.T) {
		pattern := `^\[%{TIMESTAMP_ISO8601:time}\]\[%{LOGLEVEL:status}%{SPACE}\]\[i.i.s.index%{SPACE}\] (\[%{HOSTNAME:nodeId}\] )?\[%{NOTSPACE:index}/%{NOTSPACE}\] took\[.*\], took_millis\[%{INT:duration}\].*`
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		line := `[2021-06-01T11:56:19,084][WARN ][i.i.s.index              ] [master] [shopping/X17jbNZ4SoS65zKTU9ZAJg] took[34.1ms], took_millis[34], type[_doc], id[LgC3xXkBLT9WrDT1Dovp], routing[], source[{"price":222,"name":"hello"}]`
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2021-06-01T11:56:19,084", ret[g.nameIndex["time"]])
		assert.Equal(t, "WARN", ret[g.nameIndex["status"]])
		assert.Equal(t, "master", ret[g.nameIndex["nodeId"]])
		assert.Equal(t, "shopping", ret[g.nameIndex["index"]])
		assert.Equal(t, "34", ret[g.nameIndex["duration"]])
	})
}

func TestRunToReusesCallerBuffer(t *testing.T) {
	g, err := CompilePattern(`%{WORD:name} %{INT:code}`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	buf := []string{"old-name", "old-code"}
	ret, err := g.RunTo("HELLO 42", true, buf[:0])
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 2, g.MatchCount())
	assert.Equal(t, "HELLO", ret[g.nameIndex["name"]])
	assert.Equal(t, "42", ret[g.nameIndex["code"]])
	assert.Equal(t, &buf[:2][0], &ret[0])
}

func TestURIHostAndIPv6Captures(t *testing.T) {
	t.Run("urihost with port", func(t *testing.T) {
		g, err := CompilePattern(`%{URIHOST:h}`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}
		line := "example.com:8080"
		assertRunParity(t, g, line, true)
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "example.com:8080", ret[g.nameIndex["h"]])
		assert.Equal(t, "8080", ret[g.nameIndex["port"]])
	})

	t.Run("ipv6 zone identifier", func(t *testing.T) {
		g, err := CompilePattern(`%{IPORHOST:h}`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}
		line := "fe80::1%eth0"
		assertRunParity(t, g, line, true)
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, line, ret[g.nameIndex["h"]])
	})
}

func TestTerminalGreedyDataDoesNotCrossNewline(t *testing.T) {
	g, err := CompilePattern(`%{WORD:name} %{GREEDYDATA:msg}`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := "foo bar\nbaz"
	assertRunParity(t, g, line, true)
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "bar", ret[g.nameIndex["msg"]])
}

func TestElasticsearchDefaultPattern(t *testing.T) {
	pattern := `^\[%{TIMESTAMP_ISO8601:time}\]\[%{LOGLEVEL:status}%{SPACE}\]\[%{NOTSPACE:name}%{SPACE}\]%{SPACE}(\[%{HOSTNAME:nodeId}\])?.*`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	cases := []string{
		`[2021-06-01T11:45:15,927][WARN ][o.e.c.r.a.DiskThresholdMonitor] [master] high disk watermark [90%] exceeded`,
		`[2021-06-01T11:45:15,927][WARN ][o.e.c.r.a.DiskThresholdMonitor] high disk watermark [90%] exceeded`,
	}
	for _, line := range cases {
		assertRunParity(t, g, line, true)
	}

	ret, err := g.Run(cases[0], true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "2021-06-01T11:45:15,927", ret[g.nameIndex["time"]])
	assert.Equal(t, "WARN", ret[g.nameIndex["status"]])
	assert.Equal(t, "o.e.c.r.a.DiskThresholdMonitor", ret[g.nameIndex["name"]])
	assert.Equal(t, "master", ret[g.nameIndex["nodeId"]])
}

func TestKingbaseDefaultPattern(t *testing.T) {
	patterns := CopyDefalutPatterns()
	patterns["log_date"] = `%{YEAR}-%{MONTHNUM}-%{MONTHDAY}%{SPACE}%{HOUR}:%{MINUTE}:%{SECOND}%{SPACE}(?:CST|UTC)`
	patterns["status"] = `(LOG|ERROR|FATAL|PANIC|WARNING|NOTICE|INFO)`
	denorm, errs := DenormalizePatternsFromMap(patterns)
	if len(errs) != 0 {
		t.Fatal(errs)
	}

	g, err := CompilePattern(`%{log_date:time}%{SPACE}\[%{INT:process_id}\]%{SPACE}%{status:status}:\s+%{GREEDYDATA:msg}`, PatternStorage{denorm})
	if err != nil {
		t.Fatal(err)
	}

	line := `2025-06-17 13:07:10.952 UTC [999] ERROR:  relation "sys_stat_activity" does not exist at character 240`
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "2025-06-17 13:07:10.952 UTC", ret[g.nameIndex["time"]])
	assert.Equal(t, "999", ret[g.nameIndex["process_id"]])
	assert.Equal(t, "ERROR", ret[g.nameIndex["status"]])
	assert.Equal(t, `relation "sys_stat_activity" does not exist at character 240`, ret[g.nameIndex["msg"]])
}

func TestNginxAccessPattern(t *testing.T) {
	pattern := `%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code} %{INT:bytes}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := `127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`
	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "127.0.0.1", ret[g.nameIndex["client_ip"]])
	assert.Equal(t, "-", ret[g.nameIndex["http_ident"]])
	assert.Equal(t, "admin", ret[g.nameIndex["http_auth"]])
	assert.Equal(t, "23/Apr/2014:22:58:32 +0200", ret[g.nameIndex["time"]])
	assert.Equal(t, "GET", ret[g.nameIndex["http_method"]])
	assert.Equal(t, "/index.php?a=1", ret[g.nameIndex["http_url"]])
	assert.Equal(t, "1.1", ret[g.nameIndex["http_version"]])
	assert.Equal(t, "404", ret[g.nameIndex["status_code"]])
	assert.Equal(t, "207", ret[g.nameIndex["bytes"]])
}

func TestJenkinsAndOptionalPatterns(t *testing.T) {
	t.Run("jenkins", func(t *testing.T) {
		pattern := `%{TIMESTAMP_ISO8601:time} \[id=%{GREEDYDATA:id}\]\t%{GREEDYDATA:status}\t`
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		line := `2021-05-18 03:08:58.053+0000 [id=32]	INFO	jenkins.InitReactorRunner$1#onAttained: Started all plugins`
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2021-05-18 03:08:58.053+0000", ret[g.nameIndex["time"]])
		assert.Equal(t, "32", ret[g.nameIndex["id"]])
		assert.Equal(t, "INFO", ret[g.nameIndex["status"]])
	})

	t.Run("optional ref", func(t *testing.T) {
		g, err := CompilePattern(`prefix %{WORD:name}? suffix`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		ret, err := g.Run(`prefix hello suffix`, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "hello", ret[g.nameIndex["name"]])

		ret, err = g.Run(`prefix  suffix`, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "", ret[g.nameIndex["name"]])
	})

	t.Run("optional host in brackets", func(t *testing.T) {
		g, err := CompilePattern(`\[%{HOST:host}?\]`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		ret, err := g.Run(`[example.com]`, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "example.com", ret[g.nameIndex["host"]])

		ret, err = g.Run(`[]`, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "", ret[g.nameIndex["host"]])
	})

	t.Run("HTTPD20_ERRORLOG", func(t *testing.T) {
		g, err := CompilePattern(`%{HTTPD20_ERRORLOG}`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}

		cases := []string{
			`[Wed Jun 02 16:32:14.123456 2021] [error] [client 127.0.0.1] client denied by server configuration: /var/www/html/private`,
			`[Wed Jun 02 16:32:14.123456 2021] [error] client denied by server configuration: /var/www/html/private`,
		}
		for _, line := range cases {
			assertRunParity(t, g, line, true)
		}
	})
}

func TestDatakitSpecificCollectorFixtures(t *testing.T) {
	t.Run("postgresql", func(t *testing.T) {
		var script, line string
		for _, c := range loadDatakitFixtureCases(t) {
			if c.Collector != "postgresql" {
				continue
			}
			script = c.Pipelines["postgresql"]
			line = c.Examples["postgresql"]["PostgreSQL log"]
			break
		}
		if script == "" || line == "" {
			t.Fatal("expected postgresql fixture data")
		}

		compiled, err := compileDatakitPipeline(script)
		if err != nil {
			t.Fatal(err)
		}
		g := compiled.patterns[0].matcher
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2021-05-31 15:23:45.110 CST", ret[g.nameIndex["time"]])
		assert.Equal(t, "74305", ret[g.nameIndex["process_id"]])
		assert.Equal(t, "test", ret[g.nameIndex["db_name"]])
		assert.Equal(t, "pgAdmin 4 - DB:postgres", ret[g.nameIndex["application_name"]])
		assert.Equal(t, "postgres", ret[g.nameIndex["user"]])
		assert.Equal(t, "127.0.0.1", ret[g.nameIndex["remote_host"]])
		assert.Equal(t, "60b48f01.12241", ret[g.nameIndex["session_id"]])
		assert.Equal(t, "LOG", ret[g.nameIndex["status"]])
	})

	t.Run("redis", func(t *testing.T) {
		fixture := mustDatakitFixtureByName(t, "redis/redis/redis/Redis_log")
		ret, err := fixture.matcher.Run(fixture.line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "122", ret[fixture.matcher.nameIndex["pid"]])
		assert.Equal(t, "M", ret[fixture.matcher.nameIndex["role"]])
		assert.Equal(t, "14 May 2019 19:11:40.164", ret[fixture.matcher.nameIndex["time"]])
		assert.Equal(t, "*", ret[fixture.matcher.nameIndex["serverity"]])
		assert.Equal(t, "Background saving terminated with success", ret[fixture.matcher.nameIndex["msg"]])
	})

	t.Run("consul", func(t *testing.T) {
		fixture := mustDatakitFixtureByName(t, "consul/consul/consul/Consul_log")
		ret, err := fixture.matcher.Run(fixture.line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2021-09-18T19:30:23.522+0800", ret[fixture.matcher.nameIndex["date"]])
		assert.Equal(t, "INFO", ret[fixture.matcher.nameIndex["level"]])
		assert.Equal(t, "agent.server.connect", ret[fixture.matcher.nameIndex["character"]])
		assert.Equal(t, "initialized primary datacenter CA with provider: provider=consul", ret[fixture.matcher.nameIndex["msg"]])

		badLines := []string{
			"Sep 01 00:00:000 consul[0]:00-1-1T0:00:0+0[WARN]0:0",
			"0Sep 1 0:00:00 0 consul[1]:00-1-1T0:00:00+0[WARN]0:",
			"Sep 1 0:00:00A: consul[1]:00-1-1T0:00:00+0[INFO]0:",
			"Sep 1 0:00:00A:0: consul[1]:00-1-1T0:00:00+0[INFO]0:",
			"Sep 1 0:00:00 0000000000000000000000000000000000000000000000000000000000000000 consul[1]:00-1-1T0:00:00+0[WARN]0:",
		}
		for _, bad := range badLines {
			_, err := fixture.matcher.Run(bad, true)
			assert.ErrorIs(t, err, ErrMismatch)
		}
	})

	t.Run("mysql slow", func(t *testing.T) {
		fixture := mustDatakitFixtureByName(t, "mysql/mysql/mysql/MySQL_slow_log")
		ret, err := fixture.matcher.Run(fixture.line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2019-11-27T10:43:13.460744Z", ret[fixture.matcher.nameIndex["time"]])
		assert.Equal(t, "root[root]", ret[fixture.matcher.nameIndex["db_user"]])
		assert.Equal(t, "localhost", ret[fixture.matcher.nameIndex["db_host"]])
		assert.Equal(t, "1.2.3.4", ret[fixture.matcher.nameIndex["db_ip"]])
		assert.Equal(t, "35", ret[fixture.matcher.nameIndex["query_id"]])
		assert.Equal(t, "0.214922", ret[fixture.matcher.nameIndex["query_time"]])
		assert.Equal(t, "123456", ret[fixture.matcher.nameIndex["bytes_sent"]])
		assert.Equal(t, "SET timestamp=1574851393;\nSELECT * FROM fruit f1, fruit f2, fruit f3, fruit f4, fruit f5", ret[fixture.matcher.nameIndex["db_slow_statement"]])

		badLine := "# Time: 00-1-1 000000,000000\n# User@Host: 0000000000 @ 000000000 [0000000]  Id:   000\n# Query_time: 00000000 Lock_time: 0. Rows_sent: 00 Rows_examined: 0\n"
		_, err = fixture.matcher.Run(badLine, true)
		assert.ErrorIs(t, err, ErrMismatch)
	})

	t.Run("solr", func(t *testing.T) {
		fixture := mustDatakitFixtureByName(t, "solr/solr/solr/Solr_log")
		ret, err := fixture.matcher.Run(fixture.line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "2013-10-01 12:33:08.319", ret[fixture.matcher.nameIndex["time"]])
		assert.Equal(t, "INFO", ret[fixture.matcher.nameIndex["status"]])
		assert.Equal(t, "org.apache.solr.core.SolrCore", ret[fixture.matcher.nameIndex["thread"]])
		assert.Equal(t, "webapp.reporter", ret[fixture.matcher.nameIndex["reporter"]])
	})

	t.Run("nginx access edge cases", func(t *testing.T) {
		fixture := mustDatakitFixtureByName(t, "nginx/nginx/nginx/Nginx_access_log")
		lines := []string{
			fixture.line,
			`127.0.0.  0 0 [01/May/0000:00:00:00 00000] "000 0000000000000 HTTP/000" 000 00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000`,
			`127.0. - - [24/Mar/2021:13:54:19 0] "GET /basic_status HTTP/+.0" 000 00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000`,
		}
		for _, line := range lines {
			assertRunParity(t, fixture.matcher, line, true)
		}
	})
}

func TestUTFMessageTrimmedLikeRegexp(t *testing.T) {
	pattern := `%{TIMESTAMP_ISO8601:time} \[%{LOGLEVEL:status}\] %{GREEDYDATA:msg}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	line := "2024-06-21 09:14:18+00:00 [INFO] \u3000中文告警：磁盘空间不足\u3000"
	assertRunParity(t, g, line, true)

	ret, err := g.Run(line, true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "2024-06-21 09:14:18+00:00", ret[g.nameIndex["time"]])
	assert.Equal(t, "INFO", ret[g.nameIndex["status"]])
	assert.Equal(t, "中文告警：磁盘空间不足", ret[g.nameIndex["msg"]])
}

func TestBuiltinPatternSetsParity(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "MONTH",
			pattern: `%{MONTH:month}`,
			lines: []string{
				"Jan", "Januar", "Feb", "Februar",
				"Mar", "Mär", "März", "Mr", "Mrz",
				"Ma", "Mai", "Jun", "Juni",
				"Ot", "Oct", "Okt", "Dec", "Dez", "Dezember", "nope",
			},
		},
		{
			name:    "DAY",
			pattern: `%{DAY:day}`,
			lines: []string{
				"Mon", "Monday", "Tue", "Tuesday", "Wed", "Wednesday",
				"Thu", "Thursday", "Fri", "Friday", "Sat", "Saturday",
				"Sun", "Sunday", "Thur", "nope",
			},
		},
		{
			name:    "HOSTNAME",
			pattern: `%{HOSTNAME:host}`,
			lines:   []string{"master", "node-1.example.com", "127.0.0.1", "shopping][0"},
		},
		{
			name:    "LOGLEVEL",
			pattern: `%{LOGLEVEL:status}`,
			lines: []string{
				"alert", "TRACE", "debug", "notice", "INFO",
				"war", "warn", "warning",
				"er", "err", "error",
				"cri", "crit", "critical",
				"fatal", "SEVERE", "emerg", "emergency",
				"verbose", "WAr",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.lines {
				assertRunParity(t, g, line, true)
			}
		})
	}
}

func TestMultilineAndCaseInsensitivePatterns(t *testing.T) {
	t.Run("multiline line anchors", func(t *testing.T) {
		g, err := CompilePattern(`(?m)^foo$`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.Run("bar\nfoo\nbaz", true); err != nil {
			t.Fatalf("expected multiline line-anchor match, got %v", err)
		}
	})

	t.Run("case insensitive group", func(t *testing.T) {
		g, err := CompilePattern(`(?P<x>(?i)foo)`, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}
		ret, err := g.Run("FOO", true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "FOO", ret[g.nameIndex["x"]])
	})

	t.Run("istio access pattern", func(t *testing.T) {
		pattern := `\[%{TIMESTAMP_ISO8601:start_time}\] "%{GREEDYDATA:http_method} %{GREEDYDATA:http_path} %{GREEDYDATA:protocol}" %{GREEDYDATA:response_code} %{GREEDYDATA:response_flags} %{GREEDYDATA:response_code_details} %{GREEDYDATA:connection_termination_details} "%{GREEDYDATA:upstream_transport_failure_reason}" %{GREEDYDATA:bytes_received} %{GREEDYDATA:bytes_sent} %{GREEDYDATA:duration} %{GREEDYDATA:resp_upstream_service_time} "%{GREEDYDATA:req_x_forwarded_for}" "%{GREEDYDATA:req_user_agent}" "%{GREEDYDATA:req_x_request_id}" "%{GREEDYDATA:req_authority}" "%{GREEDYDATA:upstream_host}" %{GREEDYDATA:upstream_cluster} %{GREEDYDATA:upstream_local_address} %{GREEDYDATA:downstream_local_address} %{GREEDYDATA:downstream_remote_address} %{GREEDYDATA:requested_server_name} %{GREEDYDATA:route_name}`
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatal(err)
		}
		line := `[2026-06-02T23:51:30.123Z] "GET /api/v1/query?x=1 HTTP/1.1" 200 - via_upstream - "-" 0 1234 12000 11 "10.0.0.1" "curl/8.0" "req-1" "example.com" "10.0.0.2:8080" outbound|8080||svc.ns.svc.cluster.local 10.0.0.3:39000 10.0.0.4:8080 10.0.0.5:56789 - default`
		ret, err := g.Run(line, true)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "GET", ret[g.nameIndex["http_method"]])
		assert.Equal(t, "12000", ret[g.nameIndex["duration"]])
	})
}

func TestFastPathCompatNoOp(t *testing.T) {
	g, err := CompilePattern(`%{WORD:name} %{INT:code:int}`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, g.FastPathDisabled())
	g.DisableFastPath()
	assert.True(t, g.FastPathDisabled())

	ret, err := g.Run("ok 200", true)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, []string{"ok", "200"}, ret)
}

func TestRunWithMetaAlwaysReportsRegexp(t *testing.T) {
	pattern := `%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version:float}" %{INT:status_code:int} %{INT:bytes:int}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}
	assert.NotZero(t, g.PatternHash())

	line := `127.0.0.1 - - [21/Jul/2021:14:14:38 +0800] "GET /?1 HTTP/1.1" 200 2178`
	mismatch := `does not match`

	checkMeta := func(t *testing.T, meta RunMeta) {
		t.Helper()
		assert.Equal(t, RunPathRegexp, meta.Path)
		assert.Equal(t, FallbackNone, meta.FallbackReason)
		assert.Equal(t, 0, meta.WorkUnits)
		assert.Equal(t, g.PatternHash(), meta.PatternHash)
	}

	t.Run("RunWithMeta match and mismatch", func(t *testing.T) {
		var meta RunMeta
		ret, err := g.RunWithMeta(line, true, &meta)
		assert.NoError(t, err)
		assert.Equal(t, "127.0.0.1", ret[g.nameIndex["client_ip"]])
		checkMeta(t, meta)

		meta = RunMeta{Path: RunPathFastPath, FallbackReason: FallbackBudgetExceeded, WorkUnits: 99}
		_, err = g.RunWithMeta(mismatch, true, &meta)
		assert.ErrorIs(t, err, ErrMismatch)
		checkMeta(t, meta)
	})

	t.Run("RunWithTypeInfoWithMeta match and mismatch", func(t *testing.T) {
		var meta RunMeta
		ret, err := g.RunWithTypeInfoWithMeta(line, true, &meta)
		assert.NoError(t, err)
		assert.Equal(t, int64(200), ret[g.nameIndex["status_code"]])
		assert.Equal(t, float64(1.1), ret[g.nameIndex["http_version"]])
		checkMeta(t, meta)

		_, err = g.RunWithTypeInfoWithMeta(mismatch, true, &meta)
		assert.ErrorIs(t, err, ErrMismatch)
		checkMeta(t, meta)
	})

	t.Run("RunToWithMeta match and mismatch", func(t *testing.T) {
		buf := make([]string, 0, g.MatchCount())
		var meta RunMeta
		ret, err := g.RunToWithMeta(line, true, buf, &meta)
		assert.NoError(t, err)
		assert.Equal(t, "GET", ret[g.nameIndex["http_method"]])
		checkMeta(t, meta)

		_, err = g.RunToWithMeta(mismatch, true, buf, &meta)
		assert.ErrorIs(t, err, ErrMismatch)
		checkMeta(t, meta)
	})

	t.Run("RunWithTypeInfoToWithMeta match and mismatch", func(t *testing.T) {
		buf := make([]any, 0, g.MatchCount())
		var meta RunMeta
		ret, err := g.RunWithTypeInfoToWithMeta(line, true, buf, &meta)
		assert.NoError(t, err)
		assert.Equal(t, int64(2178), ret[g.nameIndex["bytes"]])
		checkMeta(t, meta)

		_, err = g.RunWithTypeInfoToWithMeta(mismatch, true, buf, &meta)
		assert.ErrorIs(t, err, ErrMismatch)
		checkMeta(t, meta)
	})

	t.Run("enum strings and uncompiled matcher", func(t *testing.T) {
		assert.Equal(t, "regexp", RunPathRegexp.String())
		assert.Equal(t, "fast_path", RunPathFastPath.String())
		assert.Equal(t, "fallback", RunPathFallback.String())
		assert.Equal(t, "", RunPath(0).String())

		assert.Equal(t, "none", FallbackNone.String())
		assert.Equal(t, "compile_risk", FallbackCompileRisk.String())
		assert.Equal(t, "budget_exceeded", FallbackBudgetExceeded.String())
		assert.Equal(t, "fast_path_disabled", FallbackFastPathDisabled.String())
		assert.Equal(t, "fast_path_mismatch", FallbackFastPathMismatch.String())
		assert.Equal(t, "", FallbackReason(99).String())

		var uncompiled GrokRegexp
		var meta RunMeta
		_, err := uncompiled.RunWithMeta(line, true, &meta)
		assert.ErrorIs(t, err, ErrNotCompiled)
		assert.Equal(t, RunPathRegexp, meta.Path)
		assert.Equal(t, FallbackNone, meta.FallbackReason)
		assert.Equal(t, 0, meta.WorkUnits)
	})
}

func TestCompiledRegexpCacheBounded(t *testing.T) {
	const totalPatterns = maxCompiledRegexpCacheEntries + 512

	for i := 0; i < totalPatterns; i++ {
		pattern := fmt.Sprintf(`^cache_seq_%d (?P<val>\d+)$`, i)
		g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatalf("compile pattern %d: %v", i, err)
		}
		if n := compiledRegexpCache.len(); n > maxCompiledRegexpCacheEntries {
			t.Fatalf("cache exceeded cap: len=%d cap=%d", n, maxCompiledRegexpCacheEntries)
		}
		if i == 0 || i == totalPatterns-1 {
			ret, err := g.Run(fmt.Sprintf("cache_seq_%d 42", i), true)
			if err != nil {
				t.Fatalf("run pattern %d: %v", i, err)
			}
			assert.Equal(t, []string{"42"}, ret)
		}
	}

	var wg sync.WaitGroup
	const workers = 8
	const perWorker = 600
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				pattern := fmt.Sprintf(`^cache_conc_%d_%d (?P<val>\w+)$`, worker, i)
				g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
				if err != nil {
					errCh <- err
					return
				}
				if n := compiledRegexpCache.len(); n > maxCompiledRegexpCacheEntries {
					errCh <- fmt.Errorf("cache exceeded cap under concurrency: len=%d cap=%d", n, maxCompiledRegexpCacheEntries)
					return
				}
				ret, err := g.Run(fmt.Sprintf("cache_conc_%d_%d ok", worker, i), true)
				if err != nil {
					errCh <- err
					return
				}
				if len(ret) != 1 || ret[0] != "ok" {
					errCh <- fmt.Errorf("unexpected result for worker %d iter %d: %v", worker, i, ret)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	if n := compiledRegexpCache.len(); n > maxCompiledRegexpCacheEntries {
		t.Fatalf("final cache len exceeded cap: len=%d cap=%d", n, maxCompiledRegexpCacheEntries)
	}
}

func TestSyntheticRegressionInputsMatchRawRegexp(t *testing.T) {
	pattern := `%{TIMESTAMP_ISO8601:time} \[%{LOGLEVEL:level}\] \[%{NOTSPACE:thread}\] %{NOTSPACE:logger} status=%{INT:status:int} - %{GREEDYLINES:msg}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	stackFrame := "\n\tat com.example.service.OrderProcessor.handle(OrderProcessor.java:142)"
	stackTrace16K := strings.Repeat(stackFrame, (16*1024)/len(stackFrame)+1)
	prefix16K := strings.Repeat("noise-prefix ", (16*1024)/len("noise-prefix ")+1)
	mismatch16K := strings.Repeat("unmatched-log-payload ", (16*1024)/len("unmatched-log-payload ")+1)

	cases := []struct {
		name      string
		line      string
		wantMatch bool
	}{
		{
			name:      "normal_log",
			line:      `2026-04-22T10:11:12.123Z [ERROR] [worker-1] com.example.OrderService status=500 - database timeout`,
			wantMatch: true,
		},
		{
			name:      "16kib_stack_trace",
			line:      `2026-04-22T10:11:12.123Z [ERROR] [worker-1] com.example.OrderService status=500 - NullPointerException` + stackTrace16K,
			wantMatch: true,
		},
		{
			name:      "16kib_prefix",
			line:      prefix16K + `2026-04-22T10:11:12.123Z [WARN] [worker-2] com.example.OrderService status=429 - rate limited`,
			wantMatch: true,
		},
		{
			name:      "16kib_mismatch",
			line:      mismatch16K,
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRunParity(t, g, tc.line, true)
			assertTypedRunParity(t, g, tc.line, true)

			_, err := g.Run(tc.line, true)
			if tc.wantMatch {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrMismatch)
			}
		})
	}
}

func TestRunToReuseBuffer(t *testing.T) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]string, 0, g.MatchCount()+4)
	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`

	ret, err := g.RunTo(line, true, buf)
	if err != nil {
		t.Fatal(err)
	}

	if len(ret) != g.MatchCount() {
		t.Fatalf("unexpected len: %d", len(ret))
	}

	clientIP, ok := g.GetValByName("clientip", ret)
	if !ok || clientIP != "127.0.0.1" {
		t.Fatalf("unexpected clientip: %v %q", ok, clientIP)
	}

	if cap(ret) != cap(buf) {
		t.Fatalf("buffer was not reused")
	}
}

func TestRunWithTypeInfoToReuseBuffer(t *testing.T) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]any, 0, g.MatchCount()+2)
	ret, err := g.RunWithTypeInfoTo("1 true 1.1", true, buf)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []any{int64(1), true, float64(1.1)}, ret)
	if cap(ret) != cap(buf) {
		t.Fatalf("buffer was not reused")
	}
}

func TestStringBufferPoolClearsReferencesOnPut(t *testing.T) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	pool := g.newStringBufferPool()
	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`

	buf := pool.get()
	ret, err := g.runTo(line, true, buf.Values)
	if err != nil {
		t.Fatal(err)
	}
	if ret[0] == "" {
		t.Fatal("expected populated buffer")
	}
	buf.Values = ret

	pool.put(buf)
	reused := pool.get()
	reused.Values = reused.Values[:g.matchCount()]
	for i, v := range reused.Values {
		if v != "" {
			t.Fatalf("string pool retained value at %d: %q", i, v)
		}
	}
}

func TestAnyBufferPoolClearsReferencesOnPut(t *testing.T) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	pool := g.newAnyBufferPool()

	buf := pool.get()
	ret, err := g.runWithTypeInfoTo("1 true 1.1", true, buf.Values)
	if err != nil {
		t.Fatal(err)
	}
	if ret[0] == nil {
		t.Fatal("expected populated buffer")
	}
	buf.Values = ret

	pool.put(buf)
	reused := pool.get()
	reused.Values = reused.Values[:g.matchCount()]
	for i, v := range reused.Values {
		if v != nil {
			t.Fatalf("any pool retained value at %d: %#v", i, v)
		}
	}
}

func TestStringBufferPoolRun(t *testing.T) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	pool := g.newStringBufferPool()
	buf, err := pool.run(g, `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.put(buf)

	clientIP, ok := g.GetValByName("clientip", buf.Values)
	if !ok || clientIP != "127.0.0.1" {
		t.Fatalf("unexpected clientip: %v %q", ok, clientIP)
	}
}

func TestAnyBufferPoolRun(t *testing.T) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	pool := g.newAnyBufferPool()
	buf, err := pool.run(g, "1 true 1.1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.put(buf)

	assert.Equal(t, []any{int64(1), true, float64(1.1)}, buf.Values)
}

func BenchmarkFindStringSubmatch(b *testing.B) {
	re := regexp.MustCompile(`(\w+):(\w+):(\w+):(\w+):(\w+):(\w+)`)

	str := "hello:world:foo:hello:world:foo"
	b.Run("FindStringSubmatch", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			match := re.FindStringSubmatch(str)
			if len(match) != 7 {
				b.Fatal(match)
			}
		}
	})

	b.Run("FindStringSubmatchIndex", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			match := re.FindStringSubmatchIndex(str)
			m := make([]string, 0, 6)
			for j := 1; j < 7; j++ {
				m = append(m, str[match[2*j]:match[2*j+1]])
			}
			_ = m
		}
	})
}

func BenchmarkFromMap(b *testing.B) {
	pathPatterns, err := LoadPatternsFromPath("./patterns")
	if err != nil {
		b.Error(err)
	}

	for n := 0; n < b.N; n++ {
		de, errs := DenormalizePatternsFromMap(pathPatterns)
		if len(errs) != 0 {
			b.Error(err)
			b.Error(de)
		}
	}
}

func BenchmarkCompilePatternCommonApacheLog(b *testing.B) {
	for n := 0; n < b.N; n++ {
		g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			b.Fatal(err)
		}
		if g == nil {
			b.Fatal("nil grok regexp")
		}
	}
}

func BenchmarkRunCommonApacheLog(b *testing.B) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, err := g.Run(line, true)
		if err != nil {
			b.Fatal(err)
		}
		if len(ret) == 0 {
			b.Fatal("empty result")
		}
	}
}

func BenchmarkCompilePatternCommonApacheLogParallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
			if err != nil {
				b.Fatal(err)
			}
			if g == nil {
				b.Fatal("nil grok regexp")
			}
		}
	})
}

func BenchmarkRunCommonApacheLogParallel(b *testing.B) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ret, runErr := g.Run(line, true)
			if runErr != nil {
				b.Fatal(runErr)
			}
			if len(ret) == 0 {
				b.Fatal("empty result")
			}
		}
	})
}

func BenchmarkRunWithTypeInfo(b *testing.B) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := "1 true 1.1"
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, err := g.RunWithTypeInfo(line, true)
		if err != nil {
			b.Fatal(err)
		}
		if len(ret) != 3 {
			b.Fatal(ret)
		}
	}
}

func BenchmarkRunWithTypeInfoPipelineAccess(b *testing.B) {
	pattern := `%{IPORHOST:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code:int} %{INT:bytes:int}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /api/orders?id=42 HTTP/1.1" 200 532`
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, err := g.RunWithTypeInfo(line, true)
		if err != nil {
			b.Fatal(err)
		}
		if len(ret) != 9 {
			b.Fatal(ret)
		}
	}
}

func BenchmarkRunCommonApacheLogTo(b *testing.B) {
	g, err := CompilePattern("%{COMMONAPACHELOG}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `127.0.0.1 - - [23/Apr/2014:22:58:32 +0200] "GET /index.php HTTP/1.1" 404 207`
	buf := make([]string, 0, g.matchCount())
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, runErr := g.runTo(line, true, buf)
		if runErr != nil {
			b.Fatal(runErr)
		}
		if len(ret) == 0 {
			b.Fatal("empty result")
		}
	}
}

func BenchmarkRunWithTypeInfoTo(b *testing.B) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := "1 true 1.1"
	buf := make([]any, 0, g.matchCount())
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, runErr := g.runWithTypeInfoTo(line, true, buf)
		if runErr != nil {
			b.Fatal(runErr)
		}
		if len(ret) != 3 {
			b.Fatal(ret)
		}
	}
}

func BenchmarkRunNginxAccess(b *testing.B) {
	pattern := `%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code} %{INT:bytes}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, runErr := g.Run(line, true)
		if runErr != nil {
			b.Fatal(runErr)
		}
		if len(ret) == 0 {
			b.Fatal("empty result")
		}
	}
}

func BenchmarkRunAmbiguousIstioAccess(b *testing.B) {
	pattern := `\[%{TIMESTAMP_ISO8601:start_time}\] "%{GREEDYDATA:http_method} %{GREEDYDATA:http_path} %{GREEDYDATA:protocol}" %{GREEDYDATA:response_code} %{GREEDYDATA:response_flags} %{GREEDYDATA:response_code_details} %{GREEDYDATA:connection_termination_details} "%{GREEDYDATA:upstream_transport_failure_reason}" %{GREEDYDATA:bytes_received} %{GREEDYDATA:bytes_sent} %{GREEDYDATA:duration} %{GREEDYDATA:resp_upstream_service_time} "%{GREEDYDATA:req_x_forwarded_for}" "%{GREEDYDATA:req_user_agent}" "%{GREEDYDATA:req_x_request_id}" "%{GREEDYDATA:req_authority}" "%{GREEDYDATA:upstream_host}" %{GREEDYDATA:upstream_cluster} %{GREEDYDATA:upstream_local_address} %{GREEDYDATA:downstream_local_address} %{GREEDYDATA:downstream_remote_address} %{GREEDYDATA:requested_server_name} %{GREEDYDATA:route_name}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `[2026-06-02T23:51:30.123Z] "GET /api/v1/query?x=1 HTTP/1.1" 200 - via_upstream - "-" 0 1234 12000 11 "10.0.0.1" "curl/8.0" "req-1" "example.com" "10.0.0.2:8080" outbound|8080||svc.ns.svc.cluster.local 10.0.0.3:39000 10.0.0.4:8080 10.0.0.5:56789 - default`
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, runErr := g.Run(line, true)
		if runErr != nil {
			b.Fatal(runErr)
		}
		if len(ret) == 0 {
			b.Fatal("empty result")
		}
	}
}

func BenchmarkSyntheticRegression(b *testing.B) {
	pattern := `%{TIMESTAMP_ISO8601:time} \[%{LOGLEVEL:level}\] \[%{NOTSPACE:thread}\] %{NOTSPACE:logger} status=%{INT:status:int} - %{GREEDYLINES:msg}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	stackFrame := "\n\tat com.example.service.OrderProcessor.handle(OrderProcessor.java:142)"
	stackTrace16K := strings.Repeat(stackFrame, (16*1024)/len(stackFrame)+1)
	prefix16K := strings.Repeat("noise-prefix ", (16*1024)/len("noise-prefix ")+1)
	mismatch16K := strings.Repeat("unmatched-log-payload ", (16*1024)/len("unmatched-log-payload ")+1)

	cases := []struct {
		name      string
		line      string
		wantMatch bool
	}{
		{
			name:      "normal_log",
			line:      `2026-04-22T10:11:12.123Z [ERROR] [worker-1] com.example.OrderService status=500 - database timeout`,
			wantMatch: true,
		},
		{
			name:      "16kib_stack_trace",
			line:      `2026-04-22T10:11:12.123Z [ERROR] [worker-1] com.example.OrderService status=500 - NullPointerException` + stackTrace16K,
			wantMatch: true,
		},
		{
			name:      "16kib_prefix",
			line:      prefix16K + `2026-04-22T10:11:12.123Z [WARN] [worker-2] com.example.OrderService status=429 - rate limited`,
			wantMatch: true,
		},
		{
			name:      "16kib_mismatch",
			line:      mismatch16K,
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			buf := make([]any, 0, g.MatchCount())
			for i := 0; i < b.N; i++ {
				_, runErr := g.RunWithTypeInfoTo(tc.line, true, buf)
				if tc.wantMatch && runErr != nil {
					b.Fatal(runErr)
				}
				if !tc.wantMatch && runErr != ErrMismatch {
					b.Fatalf("expected ErrMismatch, got %v", runErr)
				}
			}
		})
	}
}

func assertRunEachParity(t testing.TB, g *GrokRegexp, line string, trimSpace bool) {
	t.Helper()

	wantStr, wantStrErr := g.Run(line, trimSpace)
	wantAny, wantAnyErr := g.RunWithTypeInfo(line, trimSpace)
	assert.Equal(t, wantStrErr, wantAnyErr)

	var (
		gotRaw  []string
		gotCast []any
		meta    RunMeta
	)

	err := g.RunEachWithMeta(line, trimSpace, &meta, func(idx int, name string, raw string, kind ValueKind) bool {
		assert.Equal(t, len(gotRaw), idx)
		assert.Equal(t, g.MatchName(idx), name)
		assert.Equal(t, g.MatchKind(idx), kind)

		gotRaw = append(gotRaw, raw)
		switch kind {
		case ValueKindInt:
			gotCast = append(gotCast, ParseInt(raw))
		case ValueKindFloat:
			gotCast = append(gotCast, ParseFloat(raw))
		case ValueKindBool:
			gotCast = append(gotCast, ParseBool(raw))
		case ValueKindRaw:
			gotCast = append(gotCast, raw)
		default:
			t.Fatalf("unexpected ValueKind: %v", kind)
		}
		return true
	})

	assert.Equal(t, RunPathRegexp, meta.Path)
	assert.Equal(t, FallbackNone, meta.FallbackReason)
	assert.Equal(t, g.PatternHash(), meta.PatternHash)
	assert.Equal(t, 0, meta.WorkUnits)

	if wantStrErr != nil {
		assert.ErrorIs(t, err, wantStrErr)
		assert.Empty(t, gotRaw)
		return
	}

	assert.NoError(t, err)
	assert.Equal(t, len(wantStr), len(gotRaw))
	if len(wantStr) > 0 {
		assert.Equal(t, wantStr, gotRaw)
		assert.Equal(t, wantAny, gotCast)
	}

	// Verify RunEach without meta matches identically.
	var gotRawNoMeta []string
	err2 := g.RunEach(line, trimSpace, func(idx int, name string, raw string, kind ValueKind) bool {
		gotRawNoMeta = append(gotRawNoMeta, raw)
		return true
	})
	assert.NoError(t, err2)
	assert.Equal(t, gotRaw, gotRawNoMeta)
}

func TestValueKindAndMatchKind(t *testing.T) {
	assert.Equal(t, "raw", ValueKindRaw.String())
	assert.Equal(t, "int", ValueKindInt.String())
	assert.Equal(t, "float", ValueKindFloat.String())
	assert.Equal(t, "bool", ValueKindBool.String())
	assert.Equal(t, "", ValueKind(99).String())

	var nilG *GrokRegexp
	assert.Equal(t, ValueKindRaw, nilG.MatchKind(0))
	assert.Equal(t, ValueKindRaw, nilG.MatchKind(-1))

	var zeroG GrokRegexp
	assert.Equal(t, ValueKindRaw, zeroG.MatchKind(0))

	store := PatternStorage{CopyDenormalizedDefalutPatterns()}
	g, err := CompilePattern(
		`%{WORD:raw_f} %{WORD:str_f:string} %{INT:int_f:int} %{BASE10NUM:flt_f:float} %{WORD:bool_f:bool}`,
		store,
	)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 5, g.MatchCount())
	assert.Equal(t, ValueKindRaw, g.MatchKind(0))
	assert.Equal(t, ValueKindRaw, g.MatchKind(1))
	assert.Equal(t, ValueKindInt, g.MatchKind(2))
	assert.Equal(t, ValueKindFloat, g.MatchKind(3))
	assert.Equal(t, ValueKindBool, g.MatchKind(4))
	assert.Equal(t, ValueKindRaw, g.MatchKind(-1))
	assert.Equal(t, ValueKindRaw, g.MatchKind(5))

	allocs := testing.AllocsPerRun(100, func() {
		for i := 0; i < g.MatchCount(); i++ {
			_ = g.MatchKind(i)
		}
	})
	assert.Equal(t, float64(0), allocs)
}

func TestParseHelpersParityWithCastValue(t *testing.T) {
	intInputs := []string{"0", "42", "-17", "0x2a", "0755", "", "not_an_int", "999999999999999999999999999"}
	for _, s := range intInputs {
		want, ok := castValue(s, ValueKindInt)
		assert.True(t, ok)
		assert.Equal(t, want, ParseInt(s), "ParseInt(%q)", s)
	}

	floatInputs := []string{"0", "3.14", "-0.5", "1e10", "", "not_a_float", "1e9999"}
	for _, s := range floatInputs {
		want, ok := castValue(s, ValueKindFloat)
		assert.True(t, ok)
		assert.Equal(t, want, ParseFloat(s), "ParseFloat(%q)", s)
	}

	boolInputs := []string{"true", "false", "1", "0", "TRUE", "FALSE", "T", "F", "", "yes", "invalid"}
	for _, s := range boolInputs {
		want, ok := castValue(s, ValueKindBool)
		assert.True(t, ok)
		assert.Equal(t, want, ParseBool(s), "ParseBool(%q)", s)
	}
}

func TestRunEachEdgeCases(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	t.Run("nil receiver and uncompiled receiver", func(t *testing.T) {
		var nilG *GrokRegexp
		called := false
		var meta RunMeta
		err := nilG.RunEachWithMeta("hello", true, &meta, func(int, string, string, ValueKind) bool {
			called = true
			return true
		})
		assert.ErrorIs(t, err, ErrNotCompiled)
		assert.False(t, called)
		assert.Equal(t, RunPathRegexp, meta.Path)
		assert.Equal(t, FallbackNone, meta.FallbackReason)
		assert.Equal(t, uint64(0), meta.PatternHash)

		err = nilG.RunEach("hello", true, nil)
		assert.ErrorIs(t, err, ErrNotCompiled)

		emptyG := &GrokRegexp{}
		err = emptyG.RunEach("hello", true, func(int, string, string, ValueKind) bool {
			called = true
			return true
		})
		assert.ErrorIs(t, err, ErrNotCompiled)
		assert.False(t, called)
	})

	t.Run("zero named captures", func(t *testing.T) {
		g, err := CompilePattern(`hello \d+`, store)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, g.MatchCount())

		called := false
		var meta RunMeta
		err = g.RunEachWithMeta("hello 123", true, &meta, func(int, string, string, ValueKind) bool {
			called = true
			return true
		})
		assert.NoError(t, err)
		assert.False(t, called)
		assert.Equal(t, RunPathRegexp, meta.Path)
		assert.Equal(t, g.PatternHash(), meta.PatternHash)

		err = g.RunEach("goodbye", true, func(int, string, string, ValueKind) bool {
			called = true
			return true
		})
		assert.ErrorIs(t, err, ErrMismatch)
		assert.False(t, called)
	})

	t.Run("nil callback", func(t *testing.T) {
		g, err := CompilePattern(`%{WORD:k}=%{INT:v:int}`, store)
		if err != nil {
			t.Fatal(err)
		}
		var meta RunMeta
		err = g.RunEachWithMeta("count=42", true, &meta, nil)
		assert.NoError(t, err)
		assert.Equal(t, RunPathRegexp, meta.Path)
		assert.Equal(t, g.PatternHash(), meta.PatternHash)

		err = g.RunEach("no_match_here", true, nil)
		assert.ErrorIs(t, err, ErrMismatch)
	})

	t.Run("early stop returns nil", func(t *testing.T) {
		g, err := CompilePattern(`%{WORD:a} %{INT:b:int} %{BASE10NUM:c:float} %{WORD:d:bool}`, store)
		if err != nil {
			t.Fatal(err)
		}

		for stopAt := 0; stopAt < g.MatchCount(); stopAt++ {
			var visited []int
			err := g.RunEach("foo 10 2.5 true", true, func(idx int, name string, raw string, kind ValueKind) bool {
				visited = append(visited, idx)
				return idx < stopAt
			})
			assert.NoError(t, err)
			assert.Equal(t, stopAt+1, len(visited))
			assert.Equal(t, stopAt, visited[len(visited)-1])
		}
	})

	t.Run("trimSpace true and false including unicode whitespace", func(t *testing.T) {
		g, err := CompilePattern(`\[(?P<a>[^\]]+)\] \[(?P<b>[^\]]+)\]`, store)
		if err != nil {
			t.Fatal(err)
		}
		line := "[  hello \t] [\u3000world\u00a0]"
		assertRunEachParity(t, g, line, true)
		assertRunEachParity(t, g, line, false)
	})

	t.Run("optional unmatched captures", func(t *testing.T) {
		g, err := CompilePattern(`%{WORD:a}(?: %{INT:b:int})?(?: %{WORD:c:bool})?`, store)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{"only", "only 42", "only 42 true", "!!!"} {
			assertRunEachParity(t, g, line, true)
			assertRunEachParity(t, g, line, false)
		}
	})

	t.Run("duplicate capture names", func(t *testing.T) {
		g, err := CompilePattern(`(?P<x>\w+) (?P<y>\d+) (?P<x>\w+)`, store)
		if err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, []string{"x", "y", "x"}, g.MatchNames())
		assertRunEachParity(t, g, "first 99 second", true)
		assertRunEachParity(t, g, "first 99 second", false)

		typedDup, err := CompilePattern(`%{INT:n:int}-%{INT:n:int}`, store)
		if err != nil {
			t.Fatal(err)
		}
		assertRunEachParity(t, typedDup, "11-22", true)
	})
}

func TestRunEachFixturesParity(t *testing.T) {
	t.Run("common patterns", func(t *testing.T) {
		for _, f := range loadCommonPatternFixtures(t) {
			assertRunEachParity(t, f.matcher, f.line, true)
			assertRunEachParity(t, f.matcher, f.line, false)
			assertRunEachParity(t, f.matcher, "___guaranteed_mismatch___", true)
		}
	})

	t.Run("typed mutation fixtures", func(t *testing.T) {
		for _, f := range loadTypedMutationFixtures(t) {
			for _, line := range f.lines {
				assertRunEachParity(t, f.matcher, line, true)
				assertRunEachParity(t, f.matcher, line, false)
			}
		}
	})

	t.Run("realistic patterns", func(t *testing.T) {
		for _, f := range loadRealisticPatternFixtures(t) {
			assertRunEachParity(t, f.matcher, f.line, true)
			assertRunEachParity(t, f.matcher, f.line, false)
		}
	})

	t.Run("official log cases", func(t *testing.T) {
		for _, f := range loadOfficialLogFixtures(t) {
			assertRunEachParity(t, f.matcher, f.line, true)
			assertRunEachParity(t, f.matcher, f.line, false)
		}
	})

	t.Run("datakit pipeline fixtures", func(t *testing.T) {
		fixtures, _ := loadMatchedDatakitFixtures(t)
		for _, f := range fixtures {
			assertRunEachParity(t, f.matcher, f.line, true)
			assertRunEachParity(t, f.matcher, f.line, false)
		}
	})
}

func BenchmarkRunEach(b *testing.B) {
	g, err := CompilePattern("%{INT:A:int} %{WORD:B:bool} %{BASE10NUM:C:float}", PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := "1 true 1.1"
	var (
		sinkInt   int64
		sinkFloat float64
		sinkBool  bool
		sinkStr   string
	)
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		err := g.RunEach(line, true, func(_ int, _ string, raw string, kind ValueKind) bool {
			switch kind {
			case ValueKindInt:
				sinkInt += ParseInt(raw)
			case ValueKindFloat:
				sinkFloat += ParseFloat(raw)
			case ValueKindBool:
				sinkBool = ParseBool(raw)
			default:
				sinkStr = raw
			}
			return true
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	_, _, _, _ = sinkInt, sinkFloat, sinkBool, sinkStr
}

func BenchmarkRunWithTypeInfoToPipelineAccess(b *testing.B) {
	pattern := `%{IPORHOST:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code:int} %{INT:bytes:int}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /api/orders?id=42 HTTP/1.1" 200 532`
	buf := make([]any, 0, g.MatchCount())
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		ret, err := g.RunWithTypeInfoTo(line, true, buf)
		if err != nil {
			b.Fatal(err)
		}
		if len(ret) != 9 {
			b.Fatal(ret)
		}
	}
}

func BenchmarkRunEachPipelineAccess(b *testing.B) {
	pattern := `%{IPORHOST:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \[%{HTTPDATE:time}\] "%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}" %{INT:status_code:int} %{INT:bytes:int}`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /api/orders?id=42 HTTP/1.1" 200 532`
	var (
		sinkInt int64
		sinkLen int
	)
	b.ReportAllocs()
	b.ResetTimer()

	for n := 0; n < b.N; n++ {
		err := g.RunEach(line, true, func(_ int, _ string, raw string, kind ValueKind) bool {
			if kind == ValueKindInt {
				sinkInt += ParseInt(raw)
			} else {
				sinkLen += len(raw)
			}
			return true
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	_, _ = sinkInt, sinkLen
}

func BenchmarkRunWithTypeInfoTypedKV(b *testing.B) {
	pattern := `^svc=%{NOTSPACE:svc} host=%{NOTSPACE:host} path=%{NOTSPACE:path} status=%{INT:status:int} bytes=%{INT:bytes:int} latency=%{BASE10NUM:latency:float} ok=%{WORD:ok:bool}$`
	g, err := CompilePattern(pattern, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		b.Fatal(err)
	}

	line := `svc=checkout host=api-01 path=/v1/orders status=200 bytes=1420 latency=12.45 ok=true`
	buf := make([]any, 0, g.MatchCount())
	b.Run("RunWithTypeInfo", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			ret, err := g.RunWithTypeInfo(line, true)
			if err != nil || len(ret) != 7 {
				b.Fatal(err, ret)
			}
		}
	})
	b.Run("RunWithTypeInfoTo", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			ret, err := g.RunWithTypeInfoTo(line, true, buf)
			if err != nil || len(ret) != 7 {
				b.Fatal(err, ret)
			}
		}
	})
	b.Run("RunEach", func(b *testing.B) {
		var (
			sinkInt   int64
			sinkFloat float64
			sinkBool  bool
			sinkLen   int
		)
		b.ReportAllocs()
		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			err := g.RunEach(line, true, func(_ int, _ string, raw string, kind ValueKind) bool {
				switch kind {
				case ValueKindInt:
					sinkInt += ParseInt(raw)
				case ValueKindFloat:
					sinkFloat += ParseFloat(raw)
				case ValueKindBool:
					sinkBool = ParseBool(raw)
				default:
					sinkLen += len(raw)
				}
				return true
			})
			if err != nil {
				b.Fatal(err)
			}
		}
		_, _, _, _ = sinkInt, sinkFloat, sinkBool, sinkLen
	})
}
