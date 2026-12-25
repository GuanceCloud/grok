package grok

import (
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type typedMutationFixture struct {
	name    string
	matcher *GrokRegexp
	lines   []string
}

func TestCommonComposedPatternsMutationParity(t *testing.T) {
	fixtures := loadCommonPatternFixtures(t)
	extraLines := map[string][]string{
		"go_logfmt_service": {
			`  time=2026-04-22T10:11:12.123+08:00 level=ERROR logger=checkout.worker msg="sync failed for order 42" err="dial tcp 10.0.0.8:443: i/o timeout"  `,
		},
		"java_logback": {
			`0000-0-0 0000:0+0 [WAR] [0] 0 - `,
		},
		"k8s_controller_runtime": {
			`00-1-1 0000INFO00 0 controller=0resource=name=0namespace=0`,
		},
		"zap_console": {
			`INFO 0000-01-01T00000:000000000000000000000000000000000000000000000000000000000000`,
		},
	}

	for _, fixture := range fixtures {
		lines := append([]string{fixture.line, fixture.line + "\n"}, extraLines[fixture.name]...)
		for idx, line := range lines {
			t.Run(fixture.name+"/mut_"+string(rune('a'+idx)), func(t *testing.T) {
				assertRunParity(t, fixture.matcher, line, idx != 0)
			})
		}
	}
}

func TestDatakitFixturesMutationParity(t *testing.T) {
	fixtures, _ := loadMatchedDatakitFixtures(t)
	extraLines := map[string][]string{
		"apache/apache/apache/Apache_access_log": {
			` - - [1/MA/00:0:00:0 0] "0000  HTTP/0" 0 `,
		},
		"dameng/dameng/dameng/dameng_log": {
			"00-1-1 0:00:0[INFO] 0\n",
			"00-1-1 0:00:0[INFO]\v",
		},
		"elasticsearch/elasticsearch/elasticsearch/ElasticSearch_log": {
			`[00-1-1 0000][WAR][0]]0`,
		},
		"nginx/nginx/nginx/Nginx_error_log2": {
			`00.1/1 0:70:0 [emerg] `,
		},
	}

	for _, fixture := range fixtures {
		lines := append([]string{fixture.line}, extraLines[fixture.name]...)
		for idx, line := range lines {
			t.Run(fixture.name+"/mut_"+string(rune('a'+idx)), func(t *testing.T) {
				assertRunParity(t, fixture.matcher, line, idx == 0)
			})
		}
	}
}

func TestTypedPatternsMutationParity(t *testing.T) {
	fixtures := loadTypedMutationFixtures(t)
	for _, fixture := range fixtures {
		for idx, line := range fixture.lines {
			t.Run(fixture.name+"/mut_"+string(rune('a'+idx)), func(t *testing.T) {
				assertTypedRunParity(t, fixture.matcher, line, idx == 0)
			})
		}
	}
}

func TestAccessPatternsSearchAndTypedParity(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "nginx_access_unanchored",
			pattern: `%{NOTSPACE:client_ip:string} %{NOTSPACE:http_ident:string} %{NOTSPACE:http_auth:string} \[%{HTTPDATE:time:string}\] "%{DATA:http_method:string} %{GREEDYDATA:http_url:string} HTTP/%{NUMBER:http_version:float}" %{INT:status_code:int} %{INT:bytes:int}`,
			lines: []string{
				`127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`,
				`prefix 127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`,
				`127.0.0.1  admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" 404 207`,
				`127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/+.1" 404 207`,
				`127.0.0.1 - admin [23/Apr/2014:22:58:32 +0200] "GET /index.php?a=1 HTTP/1.1" x 207`,
			},
		},
		{
			name:    "apache_fixture_access",
			pattern: `%{IPORHOST:client:string} - - \[%{HTTPDATE:time:string}\] "%{WORD:method:string} %{URIPATHPARAM:path:string} HTTP/%{NUMBER:http_version:float}" %{INT:status:int}`,
			lines: []string{
				`10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/1.1" 200`,
				`prefix 10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/1.1" 200`,
				`10.0.0.8  - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/1.1" 200`,
				`10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/+.1" 200`,
				`10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/1.1" x`,
			},
		},
	}

	for _, tc := range cases {
		matcher, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatalf("%s compile: %v", tc.name, err)
		}
		for idx, line := range tc.lines {
			t.Run(tc.name+"/mut_"+string(rune('a'+idx)), func(t *testing.T) {
				assertRunParity(t, matcher, line, true)
				assertTypedRunParity(t, matcher, line, true)
			})
		}
	}
}

func loadTypedMutationFixtures(t testing.TB) []typedMutationFixture {
	t.Helper()

	cases := []struct {
		name    string
		pattern string
		lines   []string
	}{
		{
			name:    "pipeline_access",
			pattern: `%{IPORHOST:client:string} - - \[%{HTTPDATE:time:string}\] "%{WORD:method:string} %{URIPATHPARAM:path:string} HTTP/%{NUMBER:http_version:float}" %{INT:status:int} %{INT:bytes:int} "%{GREEDYDATA:referrer:string}" "%{GREEDYDATA:agent:string}"`,
			lines: []string{
				`10.0.0.8 - - [22/Apr/2026:10:11:12 +0800] "GET /healthz HTTP/1.1" 200 2 "-" "curl/8.0.1"`,
				`0 - - [//000000:00:00000000] "0 0 HTTP/0" 0 0 "" ""`,
				`! - - [1/Apr/0000:0:00:0 0] "0 / HTTP/0" 0 0 "" ""`,
			},
		},
		{
			name:    "worker_status",
			pattern: `%{TIMESTAMP_ISO8601:time:string} %{LOGLEVEL:level:string} ok=%{WORD:ok:bool} retries=%{INT:retries:int} duration=%{BASE10NUM:duration:float} trace=%{NOTSPACE:trace:string}`,
			lines: []string{
				`2026-04-22T10:11:12Z INFO ok=true retries=2 duration=12.4 trace=req-42`,
				`2026-04-22T10:11:12z INFO ok=true retries=2 duration=12.4 trace=req-42`,
			},
		},
	}

	fixtures := make([]typedMutationFixture, 0, len(cases))
	for _, tc := range cases {
		matcher, err := CompilePattern(tc.pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatalf("%s compile: %v", tc.name, err)
		}

		fixtures = append(fixtures, typedMutationFixture{
			name:    tc.name,
			matcher: matcher,
			lines:   tc.lines,
		})
	}

	return fixtures
}

func runRawRegexp(t testing.TB, g *GrokRegexp, line string, trimSpace bool) ([]string, error) {
	t.Helper()

	rawRe, err := regexp.Compile(g.grokPattern.Denormalized())
	if err != nil {
		t.Fatalf("compile raw regexp: %v", err)
	}
	sub := rawRe.FindStringSubmatch(line)
	if len(sub) == 0 {
		return nil, ErrMismatch
	}
	subexpNames := rawRe.SubexpNames()
	indexByName := make(map[string]int, len(subexpNames))
	out := make([]string, 0, len(subexpNames))
	for i, name := range subexpNames {
		if name == "" {
			continue
		}
		val := sub[i]
		if trimSpace {
			val = strings.TrimSpace(val)
		}
		if j, ok := indexByName[name]; ok {
			out[j] = val
		} else {
			indexByName[name] = len(out)
		}
		out = append(out, val)
	}
	return out, nil
}

func runRawRegexpTyped(t testing.TB, g *GrokRegexp, line string, trimSpace bool) ([]any, error) {
	t.Helper()

	raw, err := runRawRegexp(t, g, line, trimSpace)
	if err != nil {
		return nil, err
	}
	typedVars := g.grokPattern.TypedVar()
	names := g.MatchNames()
	out := make([]any, len(raw))
	for i, val := range raw {
		switch typedVars[names[i]] {
		case GTypeInt:
			v, _ := strconv.ParseInt(val, 0, 64)
			out[i] = v
		case GTypeFloat:
			v, _ := strconv.ParseFloat(val, 64)
			out[i] = v
		case GTypeBool:
			v, _ := strconv.ParseBool(val)
			out[i] = v
		default:
			out[i] = val
		}
	}
	return out, nil
}

func assertRunParity(t testing.TB, matcher *GrokRegexp, line string, trimSpace bool) {
	t.Helper()

	gotRet, gotErr := matcher.Run(line, trimSpace)
	wantRet, wantErr := runRawRegexp(t, matcher, line, trimSpace)
	assertParity(t, gotRet, gotErr, wantRet, wantErr)

	buf := make([]string, matcher.MatchCount())
	for i := range buf {
		buf[i] = "stale"
	}
	toRet, toErr := matcher.RunTo(line, trimSpace, buf[:0])
	assertParity(t, toRet, toErr, wantRet, wantErr)
}

func assertTypedRunParity(t testing.TB, matcher *GrokRegexp, line string, trimSpace bool) {
	t.Helper()

	gotRet, gotErr := matcher.RunWithTypeInfo(line, trimSpace)
	wantRet, wantErr := runRawRegexpTyped(t, matcher, line, trimSpace)
	assertParity(t, gotRet, gotErr, wantRet, wantErr)

	buf := make([]any, matcher.MatchCount())
	for i := range buf {
		buf[i] = "stale"
	}
	toRet, toErr := matcher.RunWithTypeInfoTo(line, trimSpace, buf[:0])
	assertParity(t, toRet, toErr, wantRet, wantErr)
}

func assertParity(t testing.TB, gotRet any, gotErr error, wantRet any, wantErr error) {
	t.Helper()

	if !sameMatchError(gotErr, wantErr) {
		t.Fatalf("error mismatch: got=%v want=%v", gotErr, wantErr)
	}
	if gotErr != nil {
		return
	}
	if s1, ok1 := gotRet.([]string); ok1 {
		if s2, ok2 := wantRet.([]string); ok2 && len(s1) == 0 && len(s2) == 0 {
			return
		}
	}
	if s1, ok1 := gotRet.([]any); ok1 {
		if s2, ok2 := wantRet.([]any); ok2 && len(s1) == 0 && len(s2) == 0 {
			return
		}
	}
	if !reflect.DeepEqual(gotRet, wantRet) {
		t.Fatalf("result mismatch: got=%#v want=%#v", gotRet, wantRet)
	}
}

func sameMatchError(a error, b error) bool {
	switch {
	case a == nil || b == nil:
		return a == b
	case errors.Is(a, ErrMismatch) || errors.Is(b, ErrMismatch):
		return errors.Is(a, ErrMismatch) && errors.Is(b, ErrMismatch)
	default:
		return a.Error() == b.Error()
	}
}
